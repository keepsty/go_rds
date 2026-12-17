package services

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"

	commonModels "github.com/keepsty/go_rds/internal/common/models"
	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/database/clickhouse"
	"github.com/keepsty/go_rds/internal/database/doris"
	"github.com/keepsty/go_rds/internal/database/tidb"
	"github.com/keepsty/go_rds/internal/global"
	"github.com/keepsty/go_rds/internal/inspect/checker"
	"github.com/keepsty/go_rds/pkg/utils"

	"github.com/gin-gonic/gin"
)

// dasRegistry 本模块专用 Registry；包内懒初始化（sync.Once），不依赖 bootstrap/app 注册。
var (
	registryOnce sync.Once
	dasRegistry  *database.Registry
)

func getRegistry() *database.Registry {
	registryOnce.Do(func() {
		dasRegistry = database.NewRegistry()
		dasRegistry.Register(tidb.New())
		dasRegistry.Register(tidb.NewMySQL())
		dasRegistry.Register(clickhouse.New())
		dasRegistry.Register(doris.New()) // 预注册，das 尚无 Doris 端点
	})
	return dasRegistry
}

// dasSupportedSQLTypes das 执行链显式支持类型白名单。
//
// TODO(GORDS Wave 后续): B8 迁移脚本执行后 insight_instances.db_type ENUM 将含
// Doris，本函数若仅凭 CapSQLQuery 能力检查会放行 Doris 查询，但 MySQL 式
// hint/limit 重写（parser.Rewrite）尚未在 Doris 上验证，故在此显式钉住白名单。
// Doris das 端点落地（含重写链验证）时移除本白名单限制。
var dasSupportedSQLTypes = map[string]struct{}{
	"MySQL":          {},
	"TiDB":           {},
	dbTypeClickHouse: {},
}

// dbTypeClickHouse insight_instances.db_type 的 ClickHouse 取值常量
// （替代散落的硬编码字符串）。
const dbTypeClickHouse = "ClickHouse"

// sqlAdapterFor 返回指定 db_type 的 SQL 适配器，并校验 CapSQLQuery 能力。
// db_type 取自 insight_instances.db_type（ENUM），取值与 database.DatabaseType
// 常量一致（MySQL/TiDB/ClickHouse）。
func sqlAdapterFor(dbType string) (database.SQLAdapter, error) {
	if _, ok := dasSupportedSQLTypes[dbType]; !ok {
		// Doris：与前端门控文案一致，明确提示通道仍在接入
		if strings.EqualFold(dbType, "Doris") {
			return nil, fmt.Errorf("Doris 查询通道接入中")
		}
		return nil, fmt.Errorf("DB类型 %s 暂不支持通过适配层执行查询", dbType)
	}
	t := database.DatabaseType(dbType)
	if err := getRegistry().RequireCapability(t, database.CapSQLQuery); err != nil {
		return nil, fmt.Errorf("DB类型 %s 暂不支持通过适配层执行查询: %w", dbType, err)
	}
	a, err := getRegistry().Get(t)
	if err != nil {
		return nil, fmt.Errorf("DB类型 %s 暂不支持通过适配层执行查询: %w", dbType, err)
	}
	sqlAdapter, ok := a.(database.SQLAdapter)
	if !ok {
		return nil, fmt.Errorf("DB类型 %s 的适配器未实现 SQLAdapter", dbType)
	}
	return sqlAdapter, nil
}

// executeViaAdapter 通过统一适配层执行单条查询，并把结果转换为 das 历史
// 响应格式（见 toResponseRows）。仅替换执行通道：密码解密沿用原逻辑；
// 不设语句级超时与行数上限（对齐原 dao 仅依赖请求 ctx 取消、返回全部行的
// 行为；查询超时由 SQL 重写阶段注入的 hint 承担）。
func executeViaAdapter(
	ctx context.Context,
	dbType string,
	instanceCfg commonModels.InsightInstances,
	schema, sqlText, requestID string,
	sessionParams map[string]string,
) (*[]string, *[]map[string]interface{}, error) {
	adapter, err := sqlAdapterFor(dbType)
	if err != nil {
		return nil, nil, err
	}
	// 解密密码（与原 ExecuteApi.Execute 一致，位于计时范围内）
	plainPassword, err := utils.Decrypt(instanceCfg.Password)
	if err != nil {
		return nil, nil, err
	}
	cfg := database.ConnectionConfig{
		Host:          instanceCfg.Hostname,
		Port:          instanceCfg.Port,
		User:          instanceCfg.User,
		Password:      plainPassword,
		Schema:        schema, // 目标库，等价于原 dao.DB.Database / dao.ClickhouseDB.Database
		SessionParams: sessionParams,
	}
	// GetDBConfig 仅 Scan 了 hostname/port/user/password，嵌入 Model 为 nil，
	// 仅在可用时填充 InstanceID（标识用途，不参与连接）
	if instanceCfg.Model != nil {
		cfg.InstanceID = uint(instanceCfg.Model.ID)
	}
	req := database.QueryRequest{
		SQL:       sqlText,
		MaxRows:   0, // 不限行数，对齐原 dao 返回全部行的行为
		Timeout:   0, // 不额外限制语句超时，对齐原 dao 仅依赖请求 ctx 取消的行为
		RequestID: requestID,
	}
	res, err := adapter.Query(ctx, cfg, req)
	if err != nil {
		return nil, nil, err
	}
	columns, rows := toResponseRows(res)
	return columns, rows, nil
}

// runSelectRiskAudit 对 SELECT/UNION 语句执行风险审核（C2，见
// checker/select.go 规则 SEL-001~SEL-004）。调用点位于执行链 SQL 重写之后、
// 执行之前。
//
// 审核对象为用户提交的原始 SQL：重写 SQL 经 RestoreSQL 还原 AST 时会剥离
// 用户注释（SEL-004 注释混淆检测必须基于原始文本），而 AST 语义规则
// （SEL-001~SEL-003）对两者等价。审核凭据取自实例配置并即时解密。
//
// 拒绝语义：
//   - 审核通过（Pass=true）→ 放行；
//   - 未通过且 RiskLevel=L2（WARN 提示，SEL-001 全表扫描/SEL-002 跨库访问
//     均映射 L2）→ 放行，保持授权内可执行语义（记 Warn 日志供审计追溯）；
//   - 未通过且 RiskLevel 为 L3/L4（SEL-003 系统库表/SEL-004 注释混淆与
//     多语句分片）→ 返回错误终止执行，错误文案含命中规则与 RiskLevel；
//     调用方审计记录已在 Run 开头创建，照写不回滚；
//   - ClickHouse 通道跳过完整审核（显式决策，见函数内注释），但保留
//     SEL-004 纯词法检查（checker.CheckSelectObfuscation），命中即拒绝；
//   - 审核基础设施异常（checker.Audit 返回 err）：MySQL/TiDB 审核链路完整，
//     异常即终止执行。
func runSelectRiskAudit(
	ctx context.Context,
	dbType string,
	originalSQL, schema, operator, requestID string,
	instanceID uuid.UUID,
	instanceCfg commonModels.InsightInstances,
	c *gin.Context,
) error {
	// ClickHouse 通道跳过完整审核（最终结论，C5 收口）：checker 审核引擎依赖
	// MySQL 协议取 DB 变量（dao.GetDBVars）为结构性依赖，对 CH 实例必然失败；
	// CH 方言审核规则属后续版本，跳过完整审核是显式决策而非临时豁免。但
	// SEL-004 注释混淆检测为纯词法检查（不依赖 DBVars/AST/建连，见
	// checker.CheckSelectObfuscation），对 CH SELECT 同样启用，防止注释混淆
	// 注入；多语句已在执行链 validateStatementNum 限定为单条（TiDB parser
	// 解析失败更早拒绝）。豁免记 Info 日志供审计追溯"为什么没审核"。
	if strings.EqualFold(dbType, dbTypeClickHouse) {
		if err := checker.CheckSelectObfuscation(originalSQL); err != nil {
			return err
		}
		logSelectAuditExemption(requestID, instanceID, dbType, operator, schema)
		return nil
	}
	plainPassword, err := utils.Decrypt(instanceCfg.Password)
	if err != nil {
		return fmt.Errorf("SELECT风险审核解密实例密码失败: %s", err.Error())
	}
	auditResult, err := checker.Audit(ctx, checker.AuditRequest{
		DBType:     dbType,
		SQL:        originalSQL,
		Schema:     schema,
		Operator:   operator,
		RequestID:  requestID,
		InstanceID: instanceID,
		DbUser:     instanceCfg.User,
		DbPassword: plainPassword,
		DbHost:     instanceCfg.Hostname,
		DbPort:     instanceCfg.Port,
		C:          c,
	})
	if err != nil {
		return fmt.Errorf("SELECT风险审核执行失败: %s", err.Error())
	}
	if !auditResult.Pass {
		if auditResult.RiskLevel == checker.RiskLevelL2 {
			// L2 提示放行：记审计日志（规则编号 + 实例标识）供追溯
			global.App.Log.WithFields(logrus.Fields{
				"request_id":  requestID,
				"instance_id": instanceID,
				"schema":      schema,
				"risk_level":  auditResult.RiskLevel,
				"rule_ids":    auditRuleIDs(auditResult),
			}).Warn("SELECT风险审核命中L2提示，按授权内可执行语义放行")
			return nil
		}
		return fmt.Errorf("SELECT语句未通过风险审核（RiskLevel=%s）: %s",
			auditResult.RiskLevel, formatSelectAuditRejections(auditResult))
	}
	return nil
}

// logSelectAuditExemption 记录 das 执行链审核豁免日志（Info 级）：ClickHouse
// 通道跳过完整 SEL 风险审核时调用，记录 request_id/instance_id/db_type/
// operator/schema，审计可完整回答"谁/对哪个实例/为什么没审核"。
// global.App.Log 未初始化时静默跳过（仅测试场景可能发生；生产环境
// bootstrap.InitializeLog 必然初始化）。
func logSelectAuditExemption(requestID string, instanceID uuid.UUID, dbType, operator, schema string) {
	if global.App == nil || global.App.Log == nil {
		return
	}
	global.App.Log.WithFields(logrus.Fields{
		"request_id":  requestID,
		"instance_id": instanceID,
		"db_type":     dbType,
		"operator":    operator,
		"schema":      schema,
		"reason":      "ClickHouse方言审核规则未建（显式决策），SEL-004词法检查已执行",
	}).Info("SELECT风险审核豁免：ClickHouse通道跳过完整审核")
}

// auditRuleIDs 拼接命中规则编号列表（日志字段用）。
func auditRuleIDs(result checker.AuditResult) string {
	ids := make([]string, 0, len(result.Hits))
	for _, hit := range result.Hits {
		ids = append(ids, hit.RuleID)
	}
	return strings.Join(ids, ",")
}

// formatSelectAuditRejections 拼接未通过命中的规则编号与原因（错误文案）。
func formatSelectAuditRejections(result checker.AuditResult) string {
	parts := make([]string, 0, len(result.Hits))
	for _, hit := range result.Hits {
		parts = append(parts, fmt.Sprintf("[%s] %s", hit.RuleID, hit.Reason))
	}
	return strings.Join(parts, "；")
}

// toResponseRows 将适配层 QueryResult 转换为 das 历史响应格式：
// *[]string 列名 + *[]map[string]interface{} 行数组。
//
// 契约对齐 das/dao/db.go Query（MySQL/TiDB）与 dao/clickhouse.go Query（ClickHouse）：
//   - 行 map 键为列名，值与行切片按下标对齐；
//   - 重复列名自动追加别名（"列名_UUID[别名]"，uuid v4），首个出现保留原生列名，
//     且重命名结果在列名切片上累积（跨行生效），与原 dao 逐行改写 columns 的
//     行为完全一致；
//   - NULL（nil）保持 nil，JSON 序列化为 null；
//   - 无结果行时返回非 nil 空切片（JSON 序列化为 [] 而非 null）。
//
// ClickHouse 适配器已在 stringifyRow 按同一规则完成重命名，本函数对其结果幂等。
func toResponseRows(res database.QueryResult) (*[]string, *[]map[string]interface{}) {
	columns := res.Columns
	if columns == nil {
		columns = []string{}
	}
	rows := make([]map[string]interface{}, 0, len(res.Rows))
	for _, row := range res.Rows {
		vmap := make(map[string]interface{}, len(columns))
		for i, v := range row {
			// 解决 select 1 as id,2 as id,3 as id 列名重复的问题，自动加别名
			if _, ok := vmap[columns[i]]; ok {
				columns[i] = fmt.Sprintf("%s_%s[别名]", columns[i], uuid.New())
			}
			vmap[columns[i]] = v
		}
		rows = append(rows, vmap)
	}
	return &columns, &rows
}
