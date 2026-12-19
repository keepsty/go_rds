package rules

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/models"
)

// ---------- 测试替身（tidb_test.go 共用） ----------

// mockResp 按 SQL 关键词路由的预置响应。
type mockResp struct {
	cols      []string
	rows      [][]any
	err       error
	truncated bool // 模拟结果集被 MaxRows 截断（Truncated）
}

// mockSQLAdapter SQLAdapter 替身：按 SQL 包含的关键词路由到预置响应，
// 未命中关键词返回明确错误（保证测试只消费预置数据，不出现静默空结果）。
// queries 记录已执行 SQL，供回退路径断言。
type mockSQLAdapter struct {
	dbType  database.DatabaseType
	routes  map[string]mockResp
	queries []string
}

func (m *mockSQLAdapter) Query(ctx context.Context, _ database.ConnectionConfig, req database.QueryRequest) (database.QueryResult, error) {
	if err := ctx.Err(); err != nil {
		return database.QueryResult{}, err
	}
	m.queries = append(m.queries, req.SQL)
	for key, r := range m.routes {
		if strings.Contains(req.SQL, key) {
			if r.err != nil {
				return database.QueryResult{}, r.err
			}
			return database.QueryResult{Columns: r.cols, Rows: r.rows, Truncated: r.truncated}, nil
		}
	}
	return database.QueryResult{}, fmt.Errorf("mock: 未预置 SQL 响应: %s", req.SQL)
}

func (m *mockSQLAdapter) Explain(context.Context, database.ConnectionConfig, database.QueryRequest) (database.QueryResult, error) {
	return database.QueryResult{}, nil
}
func (m *mockSQLAdapter) Type() database.DatabaseType { return m.dbType }
func (m *mockSQLAdapter) Capabilities() []database.Capability {
	return []database.Capability{database.CapMetadata}
}
func (m *mockSQLAdapter) Ping(context.Context, database.ConnectionConfig) error { return nil }
func (m *mockSQLAdapter) Close() error                                          { return nil }

// executed 判断某 SQL 片段是否已被执行过（回退路径断言用）。
func (m *mockSQLAdapter) executed(fragment string) bool {
	for _, q := range m.queries {
		if strings.Contains(q, fragment) {
			return true
		}
	}
	return false
}

// nonSQLAdapter 仅实现 Adapter（非 SQLAdapter），用于断言失败路径。
type nonSQLAdapter struct{}

func (nonSQLAdapter) Type() database.DatabaseType                           { return database.TypeRedis }
func (nonSQLAdapter) Capabilities() []database.Capability                   { return nil }
func (nonSQLAdapter) Ping(context.Context, database.ConnectionConfig) error { return nil }
func (nonSQLAdapter) Close() error                                          { return nil }

// statusRow 构造 SHOW STATUS/VARIABLES 类两列结果。
func statusRow(name, value string) mockResp {
	return mockResp{
		cols: []string{"Variable_name", "Value"},
		rows: [][]any{{name, value}},
	}
}

func testCfg() database.ConnectionConfig {
	return database.ConnectionConfig{InstanceID: 7, Host: "10.0.0.8", Port: 3306}
}

// assertFilled 校验 ItemResult 契约完整性：五态 severity、四要素填充、
// Fingerprint 未由规则填写（引擎派生字段）。
func assertFilled(t *testing.T, item models.ItemResult, wantSeverity string) {
	t.Helper()
	if item.Severity != wantSeverity {
		t.Fatalf("severity = %q, 期望 %q", item.Severity, wantSeverity)
	}
	if !models.ValidSeverity(item.Severity) {
		t.Fatalf("severity %q 非五态合法值", item.Severity)
	}
	if item.RuleID == "" {
		t.Fatal("RuleID 未填充")
	}
	if item.Category == "" {
		t.Fatal("Category 未填充")
	}
	if item.FindingKey == "" {
		t.Fatal("FindingKey 未填充（实例级指标名）")
	}
	if item.Value == "" {
		t.Fatal("Value 未填充")
	}
	if item.Threshold == "" {
		t.Fatal("Threshold 未填充")
	}
	if item.Advice == "" {
		t.Fatal("Advice 未填充")
	}
	if item.Detail == "" {
		t.Fatal("Detail 未填充")
	}
	if item.Fingerprint != "" {
		t.Fatalf("Fingerprint = %q, 规则不得填写（引擎派生字段）", item.Fingerprint)
	}
}

// ---------- MYSQL-CONN-001 ----------

func TestConnectionsUsageSeverityMatrix(t *testing.T) {
	cases := []struct {
		name     string
		used     string
		maxConn  string
		expected string
	}{
		{"50% ok", "50", "100", models.SeverityOK},
		{"79% ok（临界之下）", "79", "100", models.SeverityOK},
		{"80% 边界 warning", "80", "100", models.SeverityWarning},
		{"85% warning", "85", "100", models.SeverityWarning},
		{"89% warning（临界之下）", "89", "100", models.SeverityWarning},
		{"90% 边界 critical", "90", "100", models.SeverityCritical},
		{"98% critical", "98", "100", models.SeverityCritical},
		{"非整数基数 warning（49/60）", "49", "60", models.SeverityWarning},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
				"'Threads_connected'": statusRow("Threads_connected", tc.used),
				"'max_connections'":   statusRow("max_connections", tc.maxConn),
			}}
			item, err := (connectionsUsageRule{}).Check(context.Background(), testCfg(), a)
			if err != nil {
				t.Fatalf("Check 返回错误: %v", err)
			}
			assertFilled(t, item, tc.expected)
			if !strings.Contains(item.Value, tc.used) || !strings.Contains(item.Value, tc.maxConn) {
				t.Fatalf("Value = %q, 应同时包含 used=%s 与 max=%s", item.Value, tc.used, tc.maxConn)
			}
			if item.FindingKey != "connections_usage" {
				t.Fatalf("FindingKey = %q, 期望 connections_usage", item.FindingKey)
			}
			if item.Category != "connections" {
				t.Fatalf("Category = %q, 期望 connections", item.Category)
			}
			if item.RuleID != "MYSQL-CONN-001" {
				t.Fatalf("RuleID = %q, 期望 MYSQL-CONN-001", item.RuleID)
			}
		})
	}
}

func TestConnectionsUsageApplyToBothTypes(t *testing.T) {
	// 同一 Rule 实例 ApplyTo MySQL + TiDB（不是两条规则）。
	applyTo := connectionsUsageRule{}.ApplyTo()
	if len(applyTo) != 2 {
		t.Fatalf("ApplyTo 长度 = %d, 期望 2", len(applyTo))
	}
	if applyTo[0] != database.TypeMySQL || applyTo[1] != database.TypeTiDB {
		t.Fatalf("ApplyTo = %v, 期望 [MySQL TiDB]", applyTo)
	}
}

func TestConnectionsUsageErrors(t *testing.T) {
	cases := []struct {
		name string
		a    database.Adapter
	}{
		{"状态查询失败", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"'Threads_connected'": {err: errors.New("连接被拒绝")},
			"'max_connections'":   statusRow("max_connections", "500"),
		}}},
		{"变量查询失败", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"'Threads_connected'": statusRow("Threads_connected", "100"),
			"'max_connections'":   {err: errors.New("查询超时")},
		}}},
		{"状态值非法", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"'Threads_connected'": statusRow("Threads_connected", "abc"),
			"'max_connections'":   statusRow("max_connections", "500"),
		}}},
		{"max_connections 为 NULL", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"'Threads_connected'": statusRow("Threads_connected", "100"),
			"'max_connections'":   {cols: []string{"Variable_name", "Value"}, rows: [][]any{{"max_connections", nil}}},
		}}},
		{"max_connections 为 0", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"'Threads_connected'": statusRow("Threads_connected", "100"),
			"'max_connections'":   statusRow("max_connections", "0"),
		}}},
		{"空结果集", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"'Threads_connected'": {cols: []string{"Variable_name", "Value"}},
			"'max_connections'":   statusRow("max_connections", "500"),
		}}},
		{"结果缺 Value 列", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"'Threads_connected'": {cols: []string{"Variable_name"}, rows: [][]any{{"Threads_connected"}}},
			"'max_connections'":   statusRow("max_connections", "500"),
		}}},
		{"断言失败（非 SQL 适配器）", nonSQLAdapter{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item, err := (connectionsUsageRule{}).Check(context.Background(), testCfg(), tc.a)
			if err == nil {
				t.Fatalf("期望错误，实际返回 severity=%q（失败关闭：不得伪装 ok）", item.Severity)
			}
		})
	}
}

func TestRuleRespectsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a := &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
		"'Threads_connected'": statusRow("Threads_connected", "50"),
		"'max_connections'":   statusRow("max_connections", "100"),
	}}
	if _, err := (connectionsUsageRule{}).Check(ctx, testCfg(), a); err == nil {
		t.Fatal("ctx 已取消应返回错误")
	}
	if _, err := (slowQueriesRule{}).Check(ctx, testCfg(), a); err == nil {
		t.Fatal("ctx 已取消应返回错误")
	}
	if _, err := (longTxnRule{}).Check(ctx, testCfg(), a); err == nil {
		t.Fatal("ctx 已取消应返回错误")
	}
	if _, err := (lockWaitsRule{}).Check(ctx, testCfg(), a); err == nil {
		t.Fatal("ctx 已取消应返回错误")
	}
	if _, err := (ddlJobsRule{}).Check(ctx, testCfg(), a); err == nil {
		t.Fatal("ctx 已取消应返回错误")
	}
}

// ---------- MYSQL-SLOW-002 ----------

func TestSlowQueriesSeverityMatrix(t *testing.T) {
	cases := []struct {
		name     string
		count    string
		expected string
	}{
		{"99 ok（临界之下）", "99", models.SeverityOK},
		{"100 边界 warning", "100", models.SeverityWarning},
		{"300 warning", "300", models.SeverityWarning},
		{"499 warning（临界之下）", "499", models.SeverityWarning},
		{"500 边界 critical", "500", models.SeverityCritical},
		{"1200 critical", "1200", models.SeverityCritical},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
				"'Slow_queries'": statusRow("Slow_queries", tc.count),
				"'Uptime'":       statusRow("Uptime", "3600"),
			}}
			item, err := (slowQueriesRule{}).Check(context.Background(), testCfg(), a)
			if err != nil {
				t.Fatalf("Check 返回错误: %v", err)
			}
			assertFilled(t, item, tc.expected)
			if item.Value != tc.count {
				t.Fatalf("Value = %q, 期望纯计数 %q", item.Value, tc.count)
			}
			if !strings.Contains(item.Detail, "Uptime=3600") {
				t.Fatalf("Detail 应说明 Uptime 口径: %q", item.Detail)
			}
			if item.FindingKey != "slow_queries_total" {
				t.Fatalf("FindingKey = %q, 期望 slow_queries_total", item.FindingKey)
			}
			if item.Category != "slow_queries" {
				t.Fatalf("Category = %q, 期望 slow_queries", item.Category)
			}
		})
	}
}

func TestSlowQueriesErrors(t *testing.T) {
	cases := []struct {
		name string
		a    database.Adapter
	}{
		{"计数查询失败", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"'Slow_queries'": {err: errors.New("连接被拒绝")},
			"'Uptime'":       statusRow("Uptime", "3600"),
		}}},
		{"Uptime 查询失败", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"'Slow_queries'": statusRow("Slow_queries", "10"),
			"'Uptime'":       {err: errors.New("连接被拒绝")},
		}}},
		{"计数非法", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"'Slow_queries'": statusRow("Slow_queries", "1e3"),
			"'Uptime'":       statusRow("Uptime", "3600"),
		}}},
		{"断言失败（非 SQL 适配器）", nonSQLAdapter{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := (slowQueriesRule{}).Check(context.Background(), testCfg(), tc.a); err == nil {
				t.Fatal("期望错误（失败关闭）")
			}
		})
	}
}

// ---------- MYSQL-TXN-003 ----------

func TestLongTxnSeverityMatrix(t *testing.T) {
	cases := []struct {
		name         string
		count        string
		oldestSecond string
		expected     string
	}{
		{"无长事务 ok", "0", "0", models.SeverityOK},
		{"1 条边界 warning", "1", "65", models.SeverityWarning},
		{"4 条 warning（临界之下）", "4", "120", models.SeverityWarning},
		{"5 条边界 critical", "5", "300", models.SeverityCritical},
		{"12 条 critical", "12", "3600", models.SeverityCritical},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
				"innodb_trx": {rows: [][]any{{tc.count, tc.oldestSecond}}},
			}}
			item, err := (longTxnRule{}).Check(context.Background(), testCfg(), a)
			if err != nil {
				t.Fatalf("Check 返回错误: %v", err)
			}
			assertFilled(t, item, tc.expected)
			if item.Value != tc.count {
				t.Fatalf("Value = %q, 期望 %q", item.Value, tc.count)
			}
			if item.Severity == models.SeverityOK {
				if !strings.Contains(item.Detail, "无") {
					t.Fatalf("ok Detail 应说明无长事务: %q", item.Detail)
				}
			} else if !strings.Contains(item.Detail, tc.oldestSecond) {
				// Detail 列出最老事务时长。
				t.Fatalf("Detail 应包含最老事务时长 %s 秒: %q", tc.oldestSecond, item.Detail)
			}
			if item.FindingKey != "long_transactions" {
				t.Fatalf("FindingKey = %q, 期望 long_transactions", item.FindingKey)
			}
			if item.Category != "transactions" {
				t.Fatalf("Category = %q, 期望 transactions", item.Category)
			}
			// 阈值窗口与判定常量一致（60s），避免实现漂移。
			if !strings.Contains(a.queries[0], "INTERVAL 60 SECOND") {
				t.Fatalf("查询窗口漂移: %q", a.queries[0])
			}
		})
	}
}

func TestLongTxnErrors(t *testing.T) {
	cases := []struct {
		name string
		a    database.Adapter
	}{
		{"查询失败", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"innodb_trx": {err: errors.New("Unknown table 'information_schema.innodb_trx'")},
		}}},
		{"空结果", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"innodb_trx": {cols: []string{"cnt", "oldest"}},
		}}},
		{"列数不足", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"innodb_trx": {rows: [][]any{{"1"}}},
		}}},
		{"计数非法", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"innodb_trx": {rows: [][]any{{"x", "60"}}},
		}}},
		{"时长非法", &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"innodb_trx": {rows: [][]any{{"1", "NULL_STR"}}},
		}}},
		{"断言失败（非 SQL 适配器）", nonSQLAdapter{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := (longTxnRule{}).Check(context.Background(), testCfg(), tc.a); err == nil {
				t.Fatal("期望错误（失败关闭）")
			}
		})
	}
}

// ---------- MYSQL-LOCK-004 ----------

func TestLockWaits80Path(t *testing.T) {
	cases := []struct {
		name     string
		count    string
		expected string
	}{
		{"无锁等待 ok", "0", models.SeverityOK},
		{"1 条边界 warning", "1", models.SeverityWarning},
		{"多条 warning", "7", models.SeverityWarning},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
				"data_lock_waits": {rows: [][]any{{tc.count}}},
			}}
			item, err := (lockWaitsRule{}).Check(context.Background(), testCfg(), a)
			if err != nil {
				t.Fatalf("Check 返回错误: %v", err)
			}
			assertFilled(t, item, tc.expected)
			if !strings.Contains(item.Detail, "performance_schema.data_lock_waits") {
				t.Fatalf("Detail 应说明 8.0 数据来源: %q", item.Detail)
			}
			if a.executed("innodb_lock_waits") {
				t.Fatal("8.0 路径不应回退查询 5.7 视图")
			}
			if item.FindingKey != "lock_waits" {
				t.Fatalf("FindingKey = %q, 期望 lock_waits", item.FindingKey)
			}
			if item.Category != "locks" {
				t.Fatalf("Category = %q, 期望 locks", item.Category)
			}
		})
	}
}

func TestLockWaits57Fallback(t *testing.T) {
	// MySQL 5.7 无 performance_schema.data_lock_waits（errno 1146）→
	// 回退 information_schema.innodb_lock_waits。
	a := &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
		"data_lock_waits":   {err: errors.New("Error 1146 (42S02): Table 'performance_schema.data_lock_waits' doesn't exist")},
		"innodb_lock_waits": {rows: [][]any{{"2"}}},
	}}
	item, err := (lockWaitsRule{}).Check(context.Background(), testCfg(), a)
	if err != nil {
		t.Fatalf("回退路径不应报错: %v", err)
	}
	assertFilled(t, item, models.SeverityWarning)
	if !strings.Contains(item.Detail, "innodb_lock_waits") {
		t.Fatalf("Detail 应说明 5.7 回退数据来源: %q", item.Detail)
	}
	if !a.executed("data_lock_waits") || !a.executed("innodb_lock_waits") {
		t.Fatalf("应先查 8.0 视图再回退: %v", a.queries)
	}
}

func TestLockWaitsErrors(t *testing.T) {
	t.Run("两代视图均失败", func(t *testing.T) {
		firstErr := errors.New("Error 1146: Table ... doesn't exist")
		a := &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"data_lock_waits":   {err: firstErr},
			"innodb_lock_waits": {err: errors.New("连接被拒绝")},
		}}
		_, err := (lockWaitsRule{}).Check(context.Background(), testCfg(), a)
		if err == nil {
			t.Fatal("期望错误（失败关闭）")
		}
		// 诊断链保留：首个 8.0 错误经 %w 包裹，errors.Is 可追溯。
		if !errors.Is(err, firstErr) {
			t.Fatalf("错误链应可追溯首个 8.0 错误: %v", err)
		}
		// 错误文案同时携带两段信息（8.0 视图 + 5.7 回退视图及原因）。
		if !strings.Contains(err.Error(), lockWaitsQuery80) || !strings.Contains(err.Error(), lockWaitsQuery57) {
			t.Fatalf("错误文案应同时包含 8.0 与 5.7 视图信息: %v", err)
		}
		if !strings.Contains(err.Error(), "连接被拒绝") {
			t.Fatalf("错误文案应包含回退查询的失败原因: %v", err)
		}
	})

	t.Run("非不支持类错误不回退", func(t *testing.T) {
		a := &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"data_lock_waits":   {err: errors.New("连接被拒绝")},
			"innodb_lock_waits": {rows: [][]any{{"0"}}},
		}}
		if _, err := (lockWaitsRule{}).Check(context.Background(), testCfg(), a); err == nil {
			t.Fatal("连接类错误应上抛，不应回退")
		}
		if a.executed("innodb_lock_waits") {
			t.Fatal("连接类错误不应触发回退查询")
		}
	})

	t.Run("1054 Unknown column 也触发回退", func(t *testing.T) {
		a := &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"data_lock_waits":   {err: errors.New("Error 1054 (42S22): Unknown column 'OWNER_TRX_ID' in 'data_lock_waits'")},
			"innodb_lock_waits": {rows: [][]any{{"0"}}},
		}}
		item, err := (lockWaitsRule{}).Check(context.Background(), testCfg(), a)
		if err != nil {
			t.Fatalf("1054 回退路径不应报错: %v", err)
		}
		if item.Severity != models.SeverityOK {
			t.Fatalf("severity = %q, 期望 ok", item.Severity)
		}
	})

	t.Run("计数值非法", func(t *testing.T) {
		a := &mockSQLAdapter{dbType: database.TypeMySQL, routes: map[string]mockResp{
			"data_lock_waits": {rows: [][]any{{"many"}}},
		}}
		if _, err := (lockWaitsRule{}).Check(context.Background(), testCfg(), a); err == nil {
			t.Fatal("期望错误（失败关闭）")
		}
	})

	t.Run("断言失败（非 SQL 适配器）", func(t *testing.T) {
		if _, err := (lockWaitsRule{}).Check(context.Background(), testCfg(), nonSQLAdapter{}); err == nil {
			t.Fatal("期望错误（失败关闭）")
		}
	})
}
