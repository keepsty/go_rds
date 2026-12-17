package clickhouse

import (
	dbclickhouse "github.com/keepsty/go_rds/internal/database/clickhouse"
	"github.com/keepsty/go_rds/internal/orders/api/base"
)

// ExecuteClickHouseDDL ClickHouse DDL 执行器（CREATE/DROP/ALTER 等结构变更）。
type ExecuteClickHouseDDL struct {
	*base.DBConfig
}

// Run 执行 DDL。ALTER 类 DDL 在 MergeTree 表上可能产生异步 mutation，
// 提交后按 system.mutations 跟踪；元数据类 ALTER 同步完成，无需跟踪。
func (e *ExecuteClickHouseDDL) Run() (data base.ReturnData, err error) {
	// 风险守卫（防线性质）：CH 工单审核在提交链路被豁免（C5 ShouldAudit），
	// 此处为执行侧最后一道；tidb 侧同类守卫是 AST 定型、天然免疫注释混淆，
	// CH 侧为词法防线——先做引号态感知的注释剥离再匹配，注释混淆形态单独拒绝。
	if err := dbclickhouse.CheckDropDatabaseGuard(e.SQL); err != nil {
		return data, err
	}
	return runClickHouseSQL(e.DBConfig)
}
