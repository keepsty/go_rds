package services

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"

	commonModels "github.com/keepsty/go_rds/internal/common/models"
	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/database/clickhouse"
	"github.com/keepsty/go_rds/internal/database/doris"
	"github.com/keepsty/go_rds/internal/database/tidb"
	"github.com/keepsty/go_rds/pkg/utils"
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
	"MySQL":      {},
	"TiDB":       {},
	"ClickHouse": {},
}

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
