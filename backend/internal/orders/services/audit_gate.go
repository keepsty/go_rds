package services

import (
	"strings"

	"github.com/sirupsen/logrus"

	"github.com/keepsty/go_rds/internal/global"
)

// 工单审核豁免原因常量（ShouldAudit 返回的豁免原因，豁免日志与测试共用，
// 保证文案单一事实源）。
const (
	// AuditReasonExport EXPORT 工单豁免原因
	AuditReasonExport = "EXPORT工单免DML/DDL规则审核（CheckSqlType已限定EXPORT工单仅能提交SELECT语句，语法/语句类型检查保留）"
	// AuditReasonClickHouse ClickHouse DML/DDL 工单豁免原因
	AuditReasonClickHouse = "ClickHouse方言审核规则未建，DML/DDL工单跳过审核（显式决策，豁免日志留痕）"
)

// 豁免日志来源标识（区分豁免发生在哪条链路）。
const (
	ExemptionSourceSyntaxCheck = "syntax_check" // 【语法检查】接口（syntax.go）
	ExemptionSourceOrderCommit = "order_commit" // 工单提交接口（commit.go）
)

// ShouldAudit 工单审核口径的唯一判定（syntax.go 与 commit.go 共用）。
// 返回 (是否需要调用审核引擎, 豁免原因)：audit=true 时 reason 为空串；
// audit=false 时 reason 为豁免原因（调用方必须记豁免日志，见
// LogAuditExemption），保证审计可追溯"为什么没审核"。
//
// 口径矩阵（sql_type × db_type，依据见各分支注释）：
//
//	EXPORT   × MySQL/TiDB/ClickHouse → 免审核（原因 AuditReasonExport）
//	DML/DDL  × ClickHouse            → 免审核（原因 AuditReasonClickHouse）
//	DML/DDL  × MySQL/TiDB            → 审核
//	未知组合（表单 binding 已限定取值，此处为纵深防御）→ 审核（失败关闭）
//
// 依据：
//   - EXPORT 工单：pkg/parser.CheckSqlType（commit.go/syntax.go 在调用本函数
//     之前执行）已限定 EXPORT 工单只能提交 SELECT 语句，语法与语句类型检查
//     均已保留；DML/DDL 规则集（建表/索引/DML 影响行数等）不适用于纯导出。
//   - ClickHouse DML/DDL：checker 审核引擎结构性依赖 MySQL 协议取 DB 变量
//     （inspect/controllers/dao GetDBVars），对 CH 实例必然失败；CH 方言规则
//     未建，属后续版本。跳过是显式决策而非临时豁免，每次豁免记 Info 日志。
//     das 执行链对 CH SELECT 保留 SEL-004 纯词法检查（不依赖 DBVars，见
//     das/services/adapter_registry.go runSelectRiskAudit）。
//   - MySQL/TiDB 全类型：审核引擎规则集完整覆盖，失败关闭（解析失败/审核
//     异常一律拒绝提交，见 commit.go inspectSQL 与 checker/entry.go）。
func ShouldAudit(sqlType, dbType string) (bool, string) {
	if strings.EqualFold(sqlType, "EXPORT") {
		return false, AuditReasonExport
	}
	if strings.EqualFold(dbType, "ClickHouse") {
		return false, AuditReasonClickHouse
	}
	// 未知 sql_type/db_type 组合不放豁免（失败关闭）：交给审核引擎处理，
	// 引擎对未识别语句/连接失败均返回拒绝或错误，不会误放行。
	return true, ""
}

// LogAuditExemption 记录工单审核豁免审计日志（Info 级）。每次豁免必须调用，
// 记录工单号/操作人/实例/sql_type/db_type/原因/链路来源，审计可完整回答
// "谁/对哪个实例/什么类型/为什么没审核"。
//
// orderID 为工单号；【语法检查】链路在工单创建之前，无工单号，传空串（以
// 操作人/实例字段辅助定位）。global.App.Log 未初始化时静默跳过（仅测试
// 场景可能发生；生产环境 bootstrap.InitializeLog 必然初始化）。
func LogAuditExemption(orderID, operator, instanceID, sqlType, dbType, reason, source string) {
	if global.App == nil || global.App.Log == nil {
		return
	}
	fields := logrus.Fields{
		"operator":    operator,
		"instance_id": instanceID,
		"sql_type":    sqlType,
		"db_type":     dbType,
		"reason":      reason,
		"source":      source,
	}
	if orderID != "" {
		fields["order_id"] = orderID
	}
	global.App.Log.WithFields(fields).Info("工单审核豁免：跳过审核引擎调用")
}
