package rules

import (
	"github.com/keepsty/go_rds/internal/inspection/registry"
)

// DefaultRegistry 返回注册全部内置规则的 Registry（E4 bootstrap/调度
// 接线使用）。
//
// 注册清单（15 条规则，5 个数据库族）：
//   - MYSQL-CONN-001 / SLOW-002 / TXN-003 / LOCK-004（MySQL + TiDB 共用）
//   - TIDB-DDL-001（TiDB 专属）
//   - REDIS-MEM-001 / HIT-002 / CONN-003 / PERSIST-004（Redis，E3b）
//   - CH-DISK-001 / RO-002 / MUT-003（ClickHouse，E3b）
//   - DORIS-FE-001 / DISK-002 / TABLET-003（Doris，E3c）
//
// 注意：ApplyTo 覆盖同类型的规则 ID 必须全局唯一——MySQL 系四条是
// 同一 Rule 实例 ApplyTo 两个类型，不是两条规则；Registry.Register
// 对重复 ID fail-fast（panic），注册成功即保证唯一性与 ApplyTo 非空。
func DefaultRegistry() *registry.Registry {
	reg := registry.NewRegistry()
	// MySQL/TiDB（E3a 本包实现）
	reg.Register(connectionsUsageRule{})
	reg.Register(slowQueriesRule{})
	reg.Register(longTxnRule{})
	reg.Register(lockWaitsRule{})
	reg.Register(ddlJobsRule{})
	// Redis / ClickHouse / Doris（E3b/E3c 并行产出，构造函数约定
	// func() []registry.Rule、本包统一聚合注册）
	for _, r := range NewRedisRules() {
		reg.Register(r)
	}
	for _, r := range NewClickHouseRules() {
		reg.Register(r)
	}
	for _, r := range NewDorisRules() {
		reg.Register(r)
	}
	return reg
}
