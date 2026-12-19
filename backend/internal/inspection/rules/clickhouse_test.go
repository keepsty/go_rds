// clickhouse_test.go 为 ClickHouse 巡检规则的离线测试（GORDS 阶段 E /
// E3b）：全部基于 mock SQLAdapter，不依赖真实 ClickHouse 连接。覆盖：
//   - 构造函数契约（NewClickHouseRules 的 ID/ApplyTo 集合）；
//   - 磁盘多行逐盘判定取最严重 / total_space=0 跳过 / 列缺失 / 解析失败；
//   - 只读副本与 mutations 计数的阈值三档与失败关闭路径。
package rules

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/models"
)

// mockCHSQL SQLAdapter 离线 mock：按 SQL 原文分发预置响应（与 E3a 的
// mockSQLAdapter 独立实现，命名区分避免同包符号冲突）。
type mockCHSQL struct {
	responses map[string]database.QueryResult // key: SQL 原文
	err       error                           // 非nil 时所有查询返回该错误
}

func (m *mockCHSQL) Query(_ context.Context, _ database.ConnectionConfig, req database.QueryRequest) (database.QueryResult, error) {
	if m.err != nil {
		return database.QueryResult{}, m.err
	}
	res, ok := m.responses[req.SQL]
	if !ok {
		return database.QueryResult{}, errors.New("mockCHSQL: 未配置 SQL: " + req.SQL)
	}
	return res, nil
}

func (m *mockCHSQL) Explain(context.Context, database.ConnectionConfig, database.QueryRequest) (database.QueryResult, error) {
	return database.QueryResult{}, errors.New("mockCHSQL: Explain 未实现")
}

func (m *mockCHSQL) Type() database.DatabaseType { return database.TypeClickHouse }

func (m *mockCHSQL) Capabilities() []database.Capability {
	return []database.Capability{database.CapSQLQuery, database.CapMetadata}
}

func (m *mockCHSQL) Ping(context.Context, database.ConnectionConfig) error { return nil }

func (m *mockCHSQL) Close() error { return nil }

func chTestCfg() database.ConnectionConfig {
	return database.ConnectionConfig{InstanceID: 7, Host: "127.0.0.1", Port: 9000}
}

// chTableResult 按列名 + 字符串行构造 QueryResult（适配层约定列值统一
// 字符串化，与真实 ClickHouse adapter 输出形态一致）。
func chTableResult(columns []string, rows ...[]string) database.QueryResult {
	out := make([][]any, 0, len(rows))
	for _, r := range rows {
		cells := make([]any, 0, len(r))
		for _, v := range r {
			cells = append(cells, v)
		}
		out = append(out, cells)
	}
	return database.QueryResult{Columns: columns, Rows: out}
}

// chCountResult count() 单行单列结果（模拟 ruleutil.QueryOne 消费形态）。
func chCountResult(v string) database.QueryResult {
	return database.QueryResult{Columns: []string{"count()"}, Rows: [][]any{{v}}}
}

// mustCHCheck 执行规则并断言成功返回。
func mustCHCheck(t *testing.T, r chRuleChecker, a database.Adapter) models.ItemResult {
	t.Helper()
	item, err := r.Check(context.Background(), chTestCfg(), a)
	if err != nil {
		t.Fatalf("Check 返回意外错误: %v", err)
	}
	return item
}

// chRuleChecker 测试内最小接口（三条 CH 规则同构方法集）。
type chRuleChecker interface {
	Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error)
}

// assertCHFilled 断言 ItemResult 契约字段全填充，与 assertRedisFilled
// 同职责、独立实现。
func assertCHFilled(t *testing.T, item models.ItemResult, wantSeverity string) {
	t.Helper()
	if item.Severity != wantSeverity {
		t.Fatalf("severity = %q, want %q (item=%+v)", item.Severity, wantSeverity, item)
	}
	for name, v := range map[string]string{
		"Value":      item.Value,
		"Threshold":  item.Threshold,
		"Advice":     item.Advice,
		"Category":   item.Category,
		"FindingKey": item.FindingKey,
	} {
		if v == "" {
			t.Fatalf("字段 %s 未填充 (item=%+v)", name, item)
		}
	}
}

// TestNewClickHouseRulesContract 断言构造函数返回的规则集契约：
// 数量、ID 顺序、ApplyTo 均为 TypeClickHouse。
func TestNewClickHouseRulesContract(t *testing.T) {
	list := NewClickHouseRules()
	wantIDs := []string{"CH-DISK-001", "CH-RO-002", "CH-MUT-003"}
	if len(list) != len(wantIDs) {
		t.Fatalf("NewClickHouseRules 返回 %d 条规则, want %d", len(list), len(wantIDs))
	}
	for i, r := range list {
		if r.ID() != wantIDs[i] {
			t.Fatalf("规则[%d] ID = %q, want %q", i, r.ID(), wantIDs[i])
		}
		applyTo := r.ApplyTo()
		if len(applyTo) != 1 || applyTo[0] != database.TypeClickHouse {
			t.Fatalf("规则 %s ApplyTo = %v, want [TypeClickHouse]", r.ID(), applyTo)
		}
	}
}

// ---------- CH-DISK-001 ----------

func chDiskMock(rows ...[]string) *mockCHSQL {
	return &mockCHSQL{responses: map[string]database.QueryResult{
		chDiskUsageSQL: chTableResult([]string{"database", "disk_name", "total_space", "free_space"}, rows...),
	}}
}

func TestCHDiskUsage(t *testing.T) {
	r := chDiskUsageRule{}

	cases := []struct {
		name     string
		rows     [][]string
		wantSev  string
		wantSubs string // Value 或 Detail 应包含的关键子串
	}{
		{
			"多盘取最紧张-critical",
			[][]string{{"db", "data0", "100", "30"}, {"db", "data1", "100", "5"}},
			models.SeverityCritical, "data1",
		},
		{
			"多盘取最紧张-warning",
			[][]string{{"db", "data0", "100", "95"}, {"db", "data1", "100", "15"}},
			models.SeverityWarning, "data1",
		},
		{
			"全部健康",
			[][]string{{"db", "data0", "100", "45"}, {"db", "data1", "100", "60"}},
			models.SeverityOK, "data0",
		},
		{
			"恰好10%边界(不算critical)",
			[][]string{{"db", "data0", "100", "10"}},
			models.SeverityWarning, "data0",
		},
		{
			"恰好20%边界(不算warning)",
			[][]string{{"db", "data0", "100", "20"}},
			models.SeverityOK, "data0",
		},
		{
			"total_space=0跳过其余盘正常判定",
			[][]string{{"db", "odd", "0", "0"}, {"db", "data0", "100", "50"}},
			models.SeverityOK, "跳过",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			item := mustCHCheck(t, r, chDiskMock(c.rows...))
			assertCHFilled(t, item, c.wantSev)
			// 关键子串（最紧张盘名 / "跳过"说明）应出现在 Value+Detail 中。
			if combined := item.Value + " " + item.Detail; !strings.Contains(combined, c.wantSubs) {
				t.Fatalf("Value=%q Detail=%q, want 包含 %q", item.Value, item.Detail, c.wantSubs)
			}
			if item.Category != "disk" || item.FindingKey != "disk_usage" {
				t.Fatalf("契约字段不符: %+v", item)
			}
		})
	}

	t.Run("逐盘明细覆盖多盘", func(t *testing.T) {
		item := mustCHCheck(t, r, chDiskMock([]string{"db", "data0", "100", "30"}, []string{"db", "data1", "100", "5"}))
		for _, disk := range []string{"data0", "data1"} {
			if !strings.Contains(item.Detail, disk) {
				t.Fatalf("Detail = %q, want 包含逐盘明细 %s", item.Detail, disk)
			}
		}
	})
}

func TestCHDiskUsageErrors(t *testing.T) {
	r := chDiskUsageRule{}

	t.Run("空结果", func(t *testing.T) {
		mock := &mockCHSQL{responses: map[string]database.QueryResult{
			chDiskUsageSQL: chTableResult([]string{"database", "disk_name", "total_space", "free_space"}),
		}}
		if _, err := r.Check(context.Background(), chTestCfg(), mock); err == nil {
			t.Fatal("空结果应返回 error（失败关闭）")
		}
	})
	t.Run("全部total_space=0", func(t *testing.T) {
		if _, err := r.Check(context.Background(), chTestCfg(), chDiskMock([]string{"db", "odd", "0", "0"})); err == nil {
			t.Fatal("全部盘 total_space=0 应返回 error")
		}
	})
	t.Run("缺少free_space列", func(t *testing.T) {
		mock := &mockCHSQL{responses: map[string]database.QueryResult{
			chDiskUsageSQL: chTableResult([]string{"database", "disk_name", "total_space"}, []string{"db", "data0", "100"}),
		}}
		if _, err := r.Check(context.Background(), chTestCfg(), mock); err == nil {
			t.Fatal("缺少 free_space 列应返回 error")
		}
	})
	t.Run("free_space非数值", func(t *testing.T) {
		mock := &mockCHSQL{responses: map[string]database.QueryResult{
			chDiskUsageSQL: chTableResult([]string{"database", "disk_name", "total_space", "free_space"},
				[]string{"db", "data0", "100", "abc"}),
		}}
		if _, err := r.Check(context.Background(), chTestCfg(), mock); err == nil {
			t.Fatal("free_space=abc 应返回 error")
		}
	})
	t.Run("查询错误", func(t *testing.T) {
		if _, err := r.Check(context.Background(), chTestCfg(), &mockCHSQL{err: errors.New("dial failed")}); err == nil {
			t.Fatal("查询错误应返回 error")
		}
	})
	t.Run("非SQLAdapter", func(t *testing.T) {
		if _, err := r.Check(context.Background(), chTestCfg(), nil); err == nil {
			t.Fatal("nil adapter 应返回 error")
		}
	})
}

// ---------- CH-RO-002 ----------

func chReplicasMock(v string) *mockCHSQL {
	return &mockCHSQL{responses: map[string]database.QueryResult{
		chReadonlyReplicasSQL: chCountResult(v),
	}}
}

func TestCHReadonlyReplicas(t *testing.T) {
	r := chReadonlyReplicasRule{}

	cases := []struct {
		name    string
		count   string
		wantSev string
	}{
		{"无只读副本", "0", models.SeverityOK},
		{"恰好1只读副本", "1", models.SeverityCritical},
		{"多张只读副本", "3", models.SeverityCritical},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			item := mustCHCheck(t, r, chReplicasMock(c.count))
			assertCHFilled(t, item, c.wantSev)
			if item.Category != "replication" || item.FindingKey != "readonly_replicas" {
				t.Fatalf("契约字段不符: %+v", item)
			}
			if c.wantSev == models.SeverityCritical && !strings.Contains(item.Value, c.count) {
				t.Fatalf("Value = %q, want 包含计数 %s", item.Value, c.count)
			}
		})
	}
}

func TestCHReadonlyReplicasErrors(t *testing.T) {
	r := chReadonlyReplicasRule{}

	t.Run("count非数值", func(t *testing.T) {
		if _, err := r.Check(context.Background(), chTestCfg(), chReplicasMock("abc")); err == nil {
			t.Fatal("count=abc 应返回 error")
		}
	})
	t.Run("空结果", func(t *testing.T) {
		mock := &mockCHSQL{responses: map[string]database.QueryResult{
			chReadonlyReplicasSQL: chTableResult([]string{"count()"}),
		}}
		if _, err := r.Check(context.Background(), chTestCfg(), mock); err == nil {
			t.Fatal("空结果（QueryOne 无行）应返回 error")
		}
	})
	t.Run("查询错误", func(t *testing.T) {
		if _, err := r.Check(context.Background(), chTestCfg(), &mockCHSQL{err: errors.New("timeout")}); err == nil {
			t.Fatal("查询错误应返回 error")
		}
	})
	t.Run("非SQLAdapter", func(t *testing.T) {
		if _, err := r.Check(context.Background(), chTestCfg(), &mockRedisKV{}); err == nil {
			t.Fatal("KVAdapter 未实现 SQLAdapter 应返回 error")
		}
	})
}

// ---------- CH-MUT-003 ----------

func chMutationsMock(v string) *mockCHSQL {
	return &mockCHSQL{responses: map[string]database.QueryResult{
		chMutationsBacklogSQL: chCountResult(v),
	}}
}

func TestCHMutationsBacklog(t *testing.T) {
	r := chMutationsBacklogRule{}

	cases := []struct {
		name    string
		count   string
		wantSev string
	}{
		{"5条健康", "5", models.SeverityOK},
		{"恰好10条预警边界", "10", models.SeverityWarning},
		{"49条预警", "49", models.SeverityWarning},
		{"恰好50条严重边界", "50", models.SeverityCritical},
		{"120条严重", "120", models.SeverityCritical},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			item := mustCHCheck(t, r, chMutationsMock(c.count))
			assertCHFilled(t, item, c.wantSev)
			if item.Category != "mutations" || item.FindingKey != "mutations_backlog" {
				t.Fatalf("契约字段不符: %+v", item)
			}
		})
	}
}

func TestCHMutationsBacklogErrors(t *testing.T) {
	r := chMutationsBacklogRule{}

	t.Run("count负数", func(t *testing.T) {
		if _, err := r.Check(context.Background(), chTestCfg(), chMutationsMock("-1")); err == nil {
			t.Fatal("count=-1 应返回 error")
		}
	})
	t.Run("查询错误", func(t *testing.T) {
		if _, err := r.Check(context.Background(), chTestCfg(), &mockCHSQL{err: errors.New("dns fail")}); err == nil {
			t.Fatal("查询错误应返回 error")
		}
	})
	t.Run("非SQLAdapter", func(t *testing.T) {
		if _, err := r.Check(context.Background(), chTestCfg(), nil); err == nil {
			t.Fatal("nil adapter 应返回 error")
		}
	})
}
