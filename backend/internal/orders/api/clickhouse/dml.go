package clickhouse

import (
	"github.com/keepsty/go_rds/internal/orders/api/base"
)

// ExecuteClickHouseDML ClickHouse DML 执行器（INSERT 等 DML 及
// ALTER DELETE/UPDATE 等 mutation 类变更）。
type ExecuteClickHouseDML struct {
	*base.DBConfig
}

// Run 执行 DML。mutation 类语句提交后异步执行，轮询 system.mutations 跟踪；
// 驱动不返回影响行数（AffectedRows 恒为 0）；mutation 不可逆，不生成回滚 SQL。
func (e *ExecuteClickHouseDML) Run() (data base.ReturnData, err error) {
	return runClickHouseSQL(e.DBConfig)
}
