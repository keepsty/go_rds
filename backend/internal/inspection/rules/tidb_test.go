package rules

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/models"
	"github.com/keepsty/go_rds/internal/inspection/registry"
)

// ---------- TIDB-DDL-001 ----------

// ddlResp 构造 ADMIN SHOW DDL JOBS 类结果（state 列大小写模拟 TiDB 返回）。
func ddlResp(states ...string) mockResp {
	rows := make([][]any, 0, len(states))
	for _, s := range states {
		if s == "\x00" { // 约定：NULL 单元格
			rows = append(rows, []any{1, "test_db", "ADD INDEX", nil})
			continue
		}
		rows = append(rows, []any{100, "test_db", "ADD INDEX", s})
	}
	return mockResp{
		cols: []string{"Job_ID", "DB_NAME", "TABLE_NAME", "STATE"},
		rows: rows,
	}
}

func runningCount(states ...string) int {
	n := 0
	for _, s := range states {
		if s == "running" || s == "queueing" {
			n++
		}
	}
	return n
}

func TestDDLJobsSeverityMatrix(t *testing.T) {
	cases := []struct {
		name     string
		states   []string
		expected string
	}{
		{"空队列 ok", []string{}, models.SeverityOK},
		{"2 条 ok（临界之下）", []string{"running", "synced"}, models.SeverityOK},
		{"3 条边界 warning", []string{"running", "queueing", "running"}, models.SeverityWarning},
		{"9 条 warning（临界之下）", []string{
			"running", "running", "running", "queueing", "queueing",
			"synced", "done", "cancelled", "running",
		}, models.SeverityWarning},
		{"10 条边界 critical", []string{
			"running", "running", "running", "queueing", "queueing",
			"running", "running", "queueing", "running", "running",
		}, models.SeverityCritical},
		{"15 条 critical", []string{
			"running", "running", "running", "running", "running",
			"queueing", "queueing", "queueing", "queueing", "queueing",
			"running", "running", "running", "running", "running",
		}, models.SeverityCritical},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &mockSQLAdapter{dbType: database.TypeTiDB, routes: map[string]mockResp{
				"ADMIN SHOW DDL JOBS": ddlResp(tc.states...),
			}}
			item, err := (ddlJobsRule{}).Check(context.Background(), testCfg(), a)
			if err != nil {
				t.Fatalf("Check 返回错误: %v", err)
			}
			assertFilled(t, item, tc.expected)
			if item.Value != strconv.Itoa(runningCount(tc.states...)) {
				t.Fatalf("Value = %q, 期望 %d", item.Value, runningCount(tc.states...))
			}
			if item.FindingKey != "running_ddl" {
				t.Fatalf("FindingKey = %q, 期望 running_ddl", item.FindingKey)
			}
			if item.Category != "ddl" {
				t.Fatalf("Category = %q, 期望 ddl", item.Category)
			}
			if item.RuleID != "TIDB-DDL-001" {
				t.Fatalf("RuleID = %q, 期望 TIDB-DDL-001", item.RuleID)
			}
		})
	}
}

func TestDDLJobsStateCaseInsensitive(t *testing.T) {
	// TiDB 返回大写 STATE 值也应正确统计；2 条 running/queueing 未达
	// 预警阈值（3）→ ok。
	a := &mockSQLAdapter{dbType: database.TypeTiDB, routes: map[string]mockResp{
		"ADMIN SHOW DDL JOBS": ddlResp("RUNNING", "Queueing", "synced"),
	}}
	item, err := (ddlJobsRule{}).Check(context.Background(), testCfg(), a)
	if err != nil {
		t.Fatalf("Check 返回错误: %v", err)
	}
	if item.Severity != models.SeverityOK {
		t.Fatalf("severity = %q, 期望 ok（2 条 running/queueing）", item.Severity)
	}
	if item.Value != "2" {
		t.Fatalf("Value = %q, 期望 2", item.Value)
	}
}

func TestDDLJobsStateColumnMissing(t *testing.T) {
	// TiDB 版本差异导致列集变化：不猜测列序，明确失败（unknown）。
	a := &mockSQLAdapter{dbType: database.TypeTiDB, routes: map[string]mockResp{
		"ADMIN SHOW DDL JOBS": mockResp{
			cols: []string{"Job_ID", "DB_NAME", "SCHEMA_STATE"},
			rows: [][]any{{1, "test_db", "public"}},
		},
	}}
	item, err := (ddlJobsRule{}).Check(context.Background(), testCfg(), a)
	if err == nil {
		t.Fatalf("state 列缺失应返回错误（失败关闭），实际 severity=%q", item.Severity)
	}
}

func TestDDLJobsTruncatedFailClosed(t *testing.T) {
	// 结果集被 MaxRows 截断时计数不可信（running/queueing 会被少算，
	// 截断计数可能伪装成"队列空闲"）——按失败关闭返回 error → unknown
	//（对齐 doris.go 对 Truncated 的防御处理）。
	a := &mockSQLAdapter{dbType: database.TypeTiDB, routes: map[string]mockResp{
		"ADMIN SHOW DDL JOBS": {cols: []string{"Job_ID", "STATE"}, rows: [][]any{{1, "running"}}, truncated: true},
	}}
	item, err := (ddlJobsRule{}).Check(context.Background(), testCfg(), a)
	if err == nil {
		t.Fatalf("Truncated 应失败关闭，实际 severity=%q", item.Severity)
	}
	if !strings.Contains(err.Error(), "截断") {
		t.Fatalf("错误文案应说明截断原因: %v", err)
	}
}

func TestDDLJobsErrors(t *testing.T) {
	cases := []struct {
		name string
		a    database.Adapter
	}{
		{"查询失败", &mockSQLAdapter{dbType: database.TypeTiDB, routes: map[string]mockResp{
			"ADMIN SHOW DDL JOBS": {err: errors.New("连接被拒绝")},
		}}},
		{"断言失败（非 SQL 适配器）", nonSQLAdapter{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := (ddlJobsRule{}).Check(context.Background(), testCfg(), tc.a); err == nil {
				t.Fatal("期望错误（失败关闭）")
			}
		})
	}
}

// ---------- DefaultRegistry ----------

func TestDefaultRegistryComposition(t *testing.T) {
	// 全量聚合断言：15 条规则（MySQL 系 4 条经 ApplyTo 覆盖 MySQL+TiDB，
	// 其余为各数据库族专属），ByType 过滤计数以构造函数实际返回为准：
	// MySQL=4 / TiDB=5 / Redis=4 / ClickHouse=3 / Doris=3 / 其他=0。
	reg := DefaultRegistry()
	if reg == nil {
		t.Fatal("DefaultRegistry 返回 nil")
	}

	tidbRules := reg.ByType(database.TypeTiDB)
	if len(tidbRules) != 5 {
		t.Fatalf("TiDB 规则数 = %d, 期望 5（4 条 MySQL 系共用 + TIDB-DDL-001）", len(tidbRules))
	}
	mysqlRules := reg.ByType(database.TypeMySQL)
	if len(mysqlRules) != 4 {
		t.Fatalf("MySQL 规则数 = %d, 期望 4", len(mysqlRules))
	}
	redisRules := reg.ByType(database.TypeRedis)
	if len(redisRules) != 4 {
		t.Fatalf("Redis 规则数 = %d, 期望 4（NewRedisRules）", len(redisRules))
	}
	chRules := reg.ByType(database.TypeClickHouse)
	if len(chRules) != 3 {
		t.Fatalf("ClickHouse 规则数 = %d, 期望 3（NewClickHouseRules）", len(chRules))
	}
	dorisRules := reg.ByType(database.TypeDoris)
	if len(dorisRules) != 3 {
		t.Fatalf("Doris 规则数 = %d, 期望 3（NewDorisRules）", len(dorisRules))
	}
	if n := len(reg.ByType("Oracle")); n != 0 {
		t.Fatalf("未支持类型规则数 = %d, 期望 0", n)
	}

	// TiDB 规则集 = MySQL 全集 + TIDB-DDL-001，按 ID 字典序。
	wantTiDB := []string{
		"MYSQL-CONN-001", "MYSQL-LOCK-004", "MYSQL-SLOW-002",
		"MYSQL-TXN-003", "TIDB-DDL-001",
	}
	for i, id := range wantTiDB {
		if tidbRules[i].ID() != id {
			t.Fatalf("TiDB 规则[%d] = %q, 期望 %q（字典序）", i, tidbRules[i].ID(), id)
		}
	}
	wantMySQL := []string{"MYSQL-CONN-001", "MYSQL-LOCK-004", "MYSQL-SLOW-002", "MYSQL-TXN-003"}
	for i, id := range wantMySQL {
		if mysqlRules[i].ID() != id {
			t.Fatalf("MySQL 规则[%d] = %q, 期望 %q（字典序）", i, mysqlRules[i].ID(), id)
		}
	}

	// E3b/E3c 规则族 ID 与 ApplyTo 断言（构造函数返回顺序，经
	// ByType 过滤后仍应各自出现且仅适用于本族类型）。
	wantRedis := []string{"REDIS-CONN-003", "REDIS-HIT-002", "REDIS-MEM-001", "REDIS-PERSIST-004"}
	for i, id := range wantRedis {
		if redisRules[i].ID() != id {
			t.Fatalf("Redis 规则[%d] = %q, 期望 %q（字典序）", i, redisRules[i].ID(), id)
		}
	}
	wantCH := []string{"CH-DISK-001", "CH-MUT-003", "CH-RO-002"}
	for i, id := range wantCH {
		if chRules[i].ID() != id {
			t.Fatalf("ClickHouse 规则[%d] = %q, 期望 %q（字典序）", i, chRules[i].ID(), id)
		}
	}
	wantDoris := []string{"DORIS-DISK-002", "DORIS-FE-001", "DORIS-TABLET-003"}
	for i, id := range wantDoris {
		if dorisRules[i].ID() != id {
			t.Fatalf("Doris 规则[%d] = %q, 期望 %q（字典序）", i, dorisRules[i].ID(), id)
		}
	}

	// 全局 ID 唯一性：全族并集去重后应为 15 个。
	seen := map[string]bool{}
	for _, rs := range [][]registry.Rule{mysqlRules, tidbRules, redisRules, chRules, dorisRules} {
		for _, r := range rs {
			seen[r.ID()] = true
		}
	}
	if len(seen) != 15 {
		t.Fatalf("全族规则 ID 去重后 = %d, 期望 15（存在跨族重复 ID）", len(seen))
	}
}

func TestDefaultRegistryRulesWellFormed(t *testing.T) {
	// Register 的 fail-fast 已保证 ID 非空/唯一/ApplyTo 非空；此处再断言
	// 版本与规则集一致性（E4 接线前置校验）。
	reg := DefaultRegistry()
	if reg.Version() != registry.DefaultRuleVersion {
		t.Fatalf("Version = %q, 期望 %q", reg.Version(), registry.DefaultRuleVersion)
	}
	for _, dbType := range []database.DatabaseType{database.TypeMySQL, database.TypeTiDB} {
		for _, rule := range reg.ByType(dbType) {
			if rule.ID() == "" {
				t.Fatalf("%s 存在空 ID 规则", dbType)
			}
			if len(rule.ApplyTo()) == 0 {
				t.Fatalf("规则 %s ApplyTo 为空", rule.ID())
			}
		}
	}
}

// TestDefaultRegistryRulesRunAgainstTiDBAdapter 冒烟：默认规则集对 TiDB
// mock 适配器逐条执行（含 HEALTHY 数据），确认注册的规则可被 engine
// 按 ByType 消费（返回值合法性由各规则自身测试覆盖）。
func TestDefaultRegistryRulesRunAgainstTiDBAdapter(t *testing.T) {
	a := &mockSQLAdapter{dbType: database.TypeTiDB, routes: map[string]mockResp{
		"'Threads_connected'": statusRow("Threads_connected", "10"),
		"'max_connections'":   statusRow("max_connections", "500"),
		"'Slow_queries'":      statusRow("Slow_queries", "3"),
		"'Uptime'":            statusRow("Uptime", "86400"),
		"innodb_trx":          {rows: [][]any{{"0", "0"}}},
		"data_lock_waits":     {rows: [][]any{{"0"}}},
		"ADMIN SHOW DDL JOBS": ddlResp("synced", "done"),
	}}
	for _, rule := range DefaultRegistry().ByType(database.TypeTiDB) {
		item, err := rule.Check(context.Background(), testCfg(), a)
		if err != nil {
			t.Fatalf("规则 %s 执行失败: %v", rule.ID(), err)
		}
		if !models.ValidSeverity(item.Severity) {
			t.Fatalf("规则 %s 返回非法 severity %q", rule.ID(), item.Severity)
		}
	}
}
