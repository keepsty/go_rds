// Doris 巡检规则测试（GORDS 阶段 E / E3c）——全离线 mock SQLAdapter，
// 不依赖任何真实 Doris 实例。
//
// 覆盖面（任务要求）：
//   - 每规则三档阈值边界（ok/warning/critical 精确边界值）；
//   - 列缺失回退 unknown / 畸形行降级；
//   - 查询 error 路径（Check 返回 error，不吞）；
//   - SHOW 输出解析（含文本兜底与畸形行）；
//   - 构造函数签名断言。
package rules

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/models"
	"github.com/keepsty/go_rds/internal/inspection/registry"
)

// ---- mock（全部 doris 前缀，避免与并行在制的 mysql/tidb 测试声明冲突） ----

// dorisMockSQLAdapter 按语句原样路由结果的离线 mock。
type dorisMockSQLAdapter struct {
	results map[string]database.QueryResult
	errs    map[string]error
}

func (m dorisMockSQLAdapter) Type() database.DatabaseType { return database.TypeDoris }

func (m dorisMockSQLAdapter) Capabilities() []database.Capability {
	return []database.Capability{database.CapMetadata, database.CapSQLQuery}
}

func (m dorisMockSQLAdapter) Ping(context.Context, database.ConnectionConfig) error { return nil }
func (m dorisMockSQLAdapter) Close() error                                          { return nil }

func (m dorisMockSQLAdapter) Explain(_ context.Context, _ database.ConnectionConfig, _ database.QueryRequest) (database.QueryResult, error) {
	return database.QueryResult{}, nil
}

func (m dorisMockSQLAdapter) Query(_ context.Context, _ database.ConnectionConfig, req database.QueryRequest) (database.QueryResult, error) {
	if err, ok := m.errs[req.SQL]; ok {
		return database.QueryResult{}, err
	}
	if res, ok := m.results[req.SQL]; ok {
		return res, nil
	}
	return database.QueryResult{}, fmt.Errorf("dorisMock: 未注册语句: %s", req.SQL)
}

// dorisMockPlainAdapter 仅实现 Adapter（未实现 SQLAdapter），用于断言
// AsSQLAdapter 失败路径返回 unknown。
type dorisMockPlainAdapter struct{}

func (dorisMockPlainAdapter) Type() database.DatabaseType { return database.TypeDoris }
func (dorisMockPlainAdapter) Capabilities() []database.Capability {
	return []database.Capability{database.CapMetadata}
}
func (dorisMockPlainAdapter) Ping(context.Context, database.ConnectionConfig) error { return nil }
func (dorisMockPlainAdapter) Close() error                                          { return nil }

// dorisResult 快捷构造 QueryResult。
func dorisResult(columns []string, rows ...[]any) database.QueryResult {
	return database.QueryResult{Columns: columns, Rows: rows}
}

// dorisRuleIDs 构造函数应产出的规则 ID 集合（顺序无关）。
var dorisRuleIDs = map[string]bool{
	"DORIS-FE-001":     true,
	"DORIS-DISK-002":   true,
	"DORIS-TABLET-003": true,
}

// ---- 构造函数 ----

func TestNewDorisRules(t *testing.T) {
	// 编译期签名断言：E3a 聚合按此签名调用。
	var _ func() []registry.Rule = NewDorisRules

	rs := NewDorisRules()
	if len(rs) != 3 {
		t.Fatalf("规则数 = %d, 期望 3", len(rs))
	}

	seen := make(map[string]bool, len(rs))
	for _, r := range rs {
		if r == nil {
			t.Fatal("规则为 nil")
		}
		if !dorisRuleIDs[r.ID()] {
			t.Fatalf("未预期的规则 ID: %s", r.ID())
		}
		if seen[r.ID()] {
			t.Fatalf("规则 ID 重复: %s", r.ID())
		}
		seen[r.ID()] = true

		applyTo := r.ApplyTo()
		if len(applyTo) != 1 || applyTo[0] != database.TypeDoris {
			t.Fatalf("规则 %s ApplyTo = %v, 期望仅 [Doris]", r.ID(), applyTo)
		}
	}

	// 可注册性（ID 唯一 / ApplyTo 非空在 registry.Register 有校验）。
	reg := registry.NewRegistry()
	for _, r := range rs {
		reg.Register(r)
	}
}

// ---- DORIS-FE-001 ----

func dorisFEMock(feRes database.QueryResult, feErr error, beRes database.QueryResult, beErr error) *dorisMockSQLAdapter {
	m := &dorisMockSQLAdapter{
		results: map[string]database.QueryResult{},
		errs:    map[string]error{},
	}
	if feErr != nil {
		m.errs["SHOW FRONTENDS"] = feErr
	} else {
		m.results["SHOW FRONTENDS"] = feRes
	}
	if beErr != nil {
		m.errs["SHOW BACKENDS"] = beErr
	} else {
		m.results["SHOW BACKENDS"] = beRes
	}
	return m
}

func dorisFECols() []string {
	return []string{"Name", "Host", "EditLogPort", "Role", "IsMaster", "Alive"}
}

func dorisFEBECols() []string {
	return []string{"Alive", "HeartbeatPort", "BePort", "Host", "TabletNum"}
}

func TestDorisFEBEAlive_OK(t *testing.T) {
	m := dorisFEMock(dorisResult(dorisFECols(),
		[]any{"fe1", "10.0.0.1", "9010", "FOLLOWER", "true", "true"},
		[]any{"fe2", "10.0.0.2", "9010", "FOLLOWER", "false", "1"},
	), nil, dorisResult(dorisFEBECols(),
		[]any{"true", "9050", "9060", "10.1.0.1", "100"},
	), nil)

	res, err := dorisFEBEAliveRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err != nil {
		t.Fatalf("Check 返回 error: %v", err)
	}
	if res.Severity != models.SeverityOK {
		t.Fatalf("severity = %s, 期望 ok", res.Severity)
	}
	if res.FindingKey != "fe_be_alive" || res.Category != "availability" {
		t.Fatalf("FindingKey=%q Category=%q", res.FindingKey, res.Category)
	}
	if res.Value == "" || res.Threshold == "" || res.Advice == "" || res.Detail == "" {
		t.Fatalf("Value/Threshold/Advice/Detail 未填充: %+v", res)
	}
	if !strings.Contains(res.Detail, "FE=2") || !strings.Contains(res.Detail, "BE=1") {
		t.Fatalf("Detail 缺少节点计数: %s", res.Detail)
	}
}

func TestDorisFEBEAlive_DeadNodes(t *testing.T) {
	cases := []struct {
		name   string
		feRes  database.QueryResult
		beRes  database.QueryResult
		wantIn string // Detail 应包含的节点标识
	}{
		{
			name: "FE 存活=false",
			feRes: dorisResult(dorisFECols(),
				[]any{"fe1", "10.0.0.1", "9010", "FOLLOWER", "true", "true"},
				[]any{"fe2", "10.0.0.2", "9010", "FOLLOWER", "false", "false"},
			),
			beRes:  dorisResult(dorisFEBECols(), []any{"true", "9050", "9060", "10.1.0.1", "100"}),
			wantIn: "10.0.0.2",
		},
		{
			name: "BE 存活=false",
			feRes: dorisResult(dorisFECols(),
				[]any{"fe1", "10.0.0.1", "9010", "FOLLOWER", "true", "true"},
			),
			beRes: dorisResult(dorisFEBECols(),
				[]any{"true", "9050", "9060", "10.1.0.1", "100"},
				[]any{"0", "9050", "9060", "10.1.0.2", "100"},
			),
			wantIn: "10.1.0.2",
		},
		{
			name: "FE 与 BE 均有非存活",
			feRes: dorisResult(dorisFECols(),
				[]any{"fe1", "10.0.0.1", "9010", "FOLLOWER", "true", "false"},
			),
			beRes: dorisResult(dorisFEBECols(),
				[]any{"false", "9050", "9060", "10.1.0.1", "100"},
			),
			wantIn: "10.0.0.1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := dorisFEMock(tc.feRes, nil, tc.beRes, nil)
			res, err := dorisFEBEAliveRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
			if err != nil {
				t.Fatalf("Check 返回 error: %v", err)
			}
			if res.Severity != models.SeverityCritical {
				t.Fatalf("severity = %s, 期望 critical", res.Severity)
			}
			if !strings.Contains(res.Detail, tc.wantIn) {
				t.Fatalf("Detail 缺少非存活节点 %s: %s", tc.wantIn, res.Detail)
			}
		})
	}
}

func TestDorisFEBEAlive_MissingColumnUnknown(t *testing.T) {
	cases := []struct {
		name  string
		feRes database.QueryResult
		beRes database.QueryResult
	}{
		{
			name: "FE 缺 Alive 列",
			feRes: dorisResult([]string{"Name", "Host", "EditLogPort"},
				[]any{"fe1", "10.0.0.1", "9010"},
			),
			beRes: dorisResult(dorisFEBECols(), []any{"true", "9050", "9060", "10.1.0.1", "100"}),
		},
		{
			name: "BE 缺 Host/IP 列",
			feRes: dorisResult(dorisFECols(),
				[]any{"fe1", "10.0.0.1", "9010", "FOLLOWER", "true", "true"},
			),
			beRes: dorisResult([]string{"Alive", "HeartbeatPort", "TabletNum"},
				[]any{"true", "9050", "100"},
			),
		},
		{
			name:  "FE 零行",
			feRes: dorisResult(dorisFECols()),
			beRes: dorisResult(dorisFEBECols(), []any{"true", "9050", "9060", "10.1.0.1", "100"}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := dorisFEMock(tc.feRes, nil, tc.beRes, nil)
			res, err := dorisFEBEAliveRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
			if err != nil {
				t.Fatalf("Check 返回 error: %v", err)
			}
			if res.Severity != models.SeverityUnknown {
				t.Fatalf("severity = %s, 期望 unknown", res.Severity)
			}
			if res.Detail == "" {
				t.Fatal("unknown 结果缺少 Detail 说明")
			}
		})
	}
}

func TestDorisFEBEAlive_UnparseableAlive(t *testing.T) {
	// Alive 值畸形（"maybe"）→ 该节点不可信 → 规则整体 unknown（失败关闭）。
	m := dorisFEMock(dorisResult(dorisFECols(),
		[]any{"fe1", "10.0.0.1", "9010", "FOLLOWER", "true", "maybe"},
	), nil, dorisResult(dorisFEBECols(),
		[]any{"true", "9050", "9060", "10.1.0.1", "100"},
	), nil)

	res, err := dorisFEBEAliveRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err != nil {
		t.Fatalf("Check 返回 error: %v", err)
	}
	if res.Severity != models.SeverityUnknown {
		t.Fatalf("severity = %s, 期望 unknown", res.Severity)
	}
	if !strings.Contains(res.Detail, "10.0.0.1") {
		t.Fatalf("Detail 未列出不可解析节点: %s", res.Detail)
	}
}

func TestDorisFEBEAlive_QueryError(t *testing.T) {
	boom := errors.New("connection refused")
	m := dorisFEMock(database.QueryResult{}, boom, database.QueryResult{}, nil)
	_, err := dorisFEBEAliveRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err == nil {
		t.Fatal("FE 查询失败应返回 error，不得吞掉")
	}
	if !errors.Is(err, boom) && !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("error 未携带底层原因: %v", err)
	}

	m = dorisFEMock(dorisResult(dorisFECols(),
		[]any{"fe1", "10.0.0.1", "9010", "FOLLOWER", "true", "true"},
	), nil, database.QueryResult{}, boom)
	_, err = dorisFEBEAliveRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err == nil {
		t.Fatal("BE 查询失败应返回 error，不得吞掉")
	}
}

func TestDorisFEBEAlive_AdapterAndCtx(t *testing.T) {
	// 非 SQLAdapter → unknown（失败关闭），不 panic。
	res, err := dorisFEBEAliveRule{}.Check(context.Background(), database.ConnectionConfig{}, dorisMockPlainAdapter{})
	if err != nil {
		t.Fatalf("非 SQLAdapter 不应返回 error: %v", err)
	}
	if res.Severity != models.SeverityUnknown {
		t.Fatalf("severity = %s, 期望 unknown", res.Severity)
	}

	// ctx 已取消 → 返回 error（engine 收敛为 unknown）。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = dorisFEBEAliveRule{}.Check(ctx, database.ConnectionConfig{}, dorisMockSQLAdapter{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx 取消应透传 error, got %v", err)
	}
}

// ---- DORIS-DISK-002 ----

func dorisDiskMock(res database.QueryResult, err error) *dorisMockSQLAdapter {
	m := &dorisMockSQLAdapter{results: map[string]database.QueryResult{}, errs: map[string]error{}}
	if err != nil {
		m.errs["SHOW BACKENDS"] = err
	} else {
		m.results["SHOW BACKENDS"] = res
	}
	return m
}

func dorisDiskCols(pctCol string) []string {
	return []string{"Alive", "Host", pctCol, "TotalCapacity", "AvailCapacity"}
}

func TestDorisStorageUsage_Thresholds(t *testing.T) {
	// 直接百分比列路径的精确边界：80/90。
	cases := []struct {
		pct      string
		severity string
	}{
		{"12.34 %", models.SeverityOK},
		{"79.9%", models.SeverityOK},
		{"80 %", models.SeverityWarning},
		{"89.9%", models.SeverityWarning},
		{"90 %", models.SeverityCritical},
		{"95.5 %", models.SeverityCritical},
	}

	for _, tc := range cases {
		t.Run(tc.pct, func(t *testing.T) {
			m := dorisDiskMock(dorisResult(dorisDiskCols("MaxDiskUsedPct"),
				[]any{"true", "10.1.0.1", tc.pct, "1 TB", "800 GB"},
			), nil)
			res, err := dorisStorageUsageRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
			if err != nil {
				t.Fatalf("Check 返回 error: %v", err)
			}
			if res.Severity != tc.severity {
				t.Fatalf("pct=%s severity = %s, 期望 %s", tc.pct, res.Severity, tc.severity)
			}
			if res.FindingKey != "storage_usage" || res.Category != "disk" {
				t.Fatalf("FindingKey=%q Category=%q", res.FindingKey, res.Category)
			}
			if res.Value == "" || res.Threshold == "" || res.Advice == "" || res.Detail == "" {
				t.Fatalf("Value/Threshold/Advice/Detail 未填充: %+v", res)
			}
		})
	}
}

func TestDorisStorageUsage_CapacityPair(t *testing.T) {
	// 容量列对路径：(total-avail)/total。
	m := dorisDiskMock(dorisResult([]string{"Host", "TotalCapacity", "AvailCapacity"},
		[]any{"10.1.0.1", "100 GB", "5 GB"},
		[]any{"10.1.0.2", "100 GB", "80 GB"},
	), nil)
	res, err := dorisStorageUsageRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err != nil {
		t.Fatalf("Check 返回 error: %v", err)
	}
	if res.Severity != models.SeverityCritical {
		t.Fatalf("severity = %s, 期望 critical (95%%)", res.Severity)
	}
	if !strings.Contains(res.Value, "95.0%") || !strings.Contains(res.Value, "10.1.0.1") {
		t.Fatalf("Value 未反映最大使用率节点: %s", res.Value)
	}
	if !strings.Contains(res.Detail, "AvailCapacity/TotalCapacity") {
		t.Fatalf("Detail 未标注命中列来源: %s", res.Detail)
	}
}

func TestDorisStorageUsage_BytesPair(t *testing.T) {
	// 字节列对路径：used/total（纯数字按字节）。
	m := dorisDiskMock(dorisResult([]string{"Host", "MaxDiskUsedBytes", "TotalDiskUsedBytes"},
		[]any{"10.1.0.1", "8589934592", "10737418240"}, // 80%
	), nil)
	res, err := dorisStorageUsageRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err != nil {
		t.Fatalf("Check 返回 error: %v", err)
	}
	if res.Severity != models.SeverityWarning {
		t.Fatalf("severity = %s, 期望 warning (80%%)", res.Severity)
	}
	if !strings.Contains(res.Value, "80.0%") {
		t.Fatalf("Value 计算错误: %s", res.Value)
	}
}

func TestDorisStorageUsage_ColumnFallback(t *testing.T) {
	cases := []struct {
		name string
		res  database.QueryResult
	}{
		{
			name: "全部来源列缺失",
			res: dorisResult([]string{"Host", "TabletNum"},
				[]any{"10.1.0.1", "100"},
			),
		},
		{
			name: "容量值不可解析",
			res: dorisResult([]string{"Host", "TotalCapacity", "AvailCapacity"},
				[]any{"10.1.0.1", "abc GB", "5 GB"},
			),
		},
		{
			name: "零行",
			res:  dorisResult([]string{"Host"}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := dorisDiskMock(tc.res, nil)
			res, err := dorisStorageUsageRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
			if err != nil {
				t.Fatalf("Check 返回 error: %v", err)
			}
			if res.Severity != models.SeverityUnknown {
				t.Fatalf("severity = %s, 期望 unknown", res.Severity)
			}
			if res.Detail == "" {
				t.Fatal("unknown 结果缺少 Detail 说明")
			}
		})
	}
}

func TestDorisStorageUsage_PartialUnparseable(t *testing.T) {
	// 一行不可解析、一行 critical → 按 critical 定级，Detail 标注不可解析节点。
	m := dorisDiskMock(dorisResult([]string{"Host", "TotalCapacity", "AvailCapacity"},
		[]any{"10.1.0.1", "100 GB", "2 GB"},
		[]any{"10.1.0.2", "oops", "1 GB"},
	), nil)
	res, err := dorisStorageUsageRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err != nil {
		t.Fatalf("Check 返回 error: %v", err)
	}
	if res.Severity != models.SeverityCritical {
		t.Fatalf("severity = %s, 期望 critical", res.Severity)
	}
	if !strings.Contains(res.Detail, "10.1.0.2") {
		t.Fatalf("Detail 未标注不可解析节点: %s", res.Detail)
	}
}

func TestDorisStorageUsage_QueryErrorAndAdapter(t *testing.T) {
	boom := errors.New("boom")
	m := dorisDiskMock(database.QueryResult{}, boom)
	_, err := dorisStorageUsageRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err == nil {
		t.Fatal("查询失败应返回 error，不得吞掉")
	}

	res, err := dorisStorageUsageRule{}.Check(context.Background(), database.ConnectionConfig{}, dorisMockPlainAdapter{})
	if err != nil {
		t.Fatalf("非 SQLAdapter 不应返回 error: %v", err)
	}
	if res.Severity != models.SeverityUnknown {
		t.Fatalf("severity = %s, 期望 unknown", res.Severity)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = dorisStorageUsageRule{}.Check(ctx, database.ConnectionConfig{}, dorisMockSQLAdapter{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx 取消应透传 error, got %v", err)
	}
}

// ---- DORIS-TABLET-003 ----

func dorisTabletMock(res database.QueryResult, err error) *dorisMockSQLAdapter {
	m := &dorisMockSQLAdapter{results: map[string]database.QueryResult{}, errs: map[string]error{}}
	if err != nil {
		m.errs[dorisProcStatisticSQL] = err
	} else {
		m.results[dorisProcStatisticSQL] = res
	}
	return m
}

func dorisTabletCols() []string {
	return []string{"DbId", "UnhealthyTabletNum", "InconsistentTabletNum", "NumNormalTablet"}
}

func TestDorisTabletHealth_Thresholds(t *testing.T) {
	cases := []struct {
		name     string
		rows     [][]any
		severity string
	}{
		{
			name:     "总和 0",
			rows:     [][]any{{"10001", "0", "0", "100"}},
			severity: models.SeverityOK,
		},
		{
			name:     "总和 99（临界下）",
			rows:     [][]any{{"10001", "50", "0", "100"}, {"10002", "49", "0", "100"}},
			severity: models.SeverityOK,
		},
		{
			name:     "总和 100（warning 边界）",
			rows:     [][]any{{"10001", "100", "0", "100"}},
			severity: models.SeverityWarning,
		},
		{
			name:     "总和 999（warning 上）",
			rows:     [][]any{{"10001", "500", "0", "100"}, {"10002", "499", "0", "100"}},
			severity: models.SeverityWarning,
		},
		{
			name:     "总和 1000（critical 边界）",
			rows:     [][]any{{"10001", "600", "0", "100"}, {"10002", "400", "0", "100"}},
			severity: models.SeverityCritical,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := dorisTabletMock(dorisResult(dorisTabletCols(), tc.rows...), nil)
			res, err := dorisTabletHealthRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
			if err != nil {
				t.Fatalf("Check 返回 error: %v", err)
			}
			if res.Severity != tc.severity {
				t.Fatalf("severity = %s, 期望 %s", res.Severity, tc.severity)
			}
			if res.FindingKey != "unhealthy_tablets" || res.Category != "tablets" {
				t.Fatalf("FindingKey=%q Category=%q", res.FindingKey, res.Category)
			}
			if res.Value == "" || res.Threshold == "" || res.Advice == "" || res.Detail == "" {
				t.Fatalf("Value/Threshold/Advice/Detail 未填充: %+v", res)
			}
		})
	}
}

func TestDorisTabletHealth_StructuredDegradations(t *testing.T) {
	cases := []struct {
		name string
		res  database.QueryResult
	}{
		{
			name: "缺 UnhealthyTabletNum 列",
			res: dorisResult([]string{"DbId", "NumNormalTablet"},
				[]any{"10001", "100"},
			),
		},
		{
			name: "全部行 NULL",
			res: dorisResult(dorisTabletCols(),
				[]any{"10001", nil, "0", "100"},
				[]any{"10002", nil, "0", "100"},
			),
		},
		{
			name: "全部行非数字",
			res: dorisResult(dorisTabletCols(),
				[]any{"10001", "many", "0", "100"},
			),
		},
		{
			name: "零行",
			res:  dorisResult(dorisTabletCols()),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := dorisTabletMock(tc.res, nil)
			res, err := dorisTabletHealthRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
			if err != nil {
				t.Fatalf("Check 返回 error: %v", err)
			}
			if res.Severity != models.SeverityUnknown {
				t.Fatalf("severity = %s, 期望 unknown", res.Severity)
			}
			if res.Detail == "" {
				t.Fatal("unknown 结果缺少 Detail 说明")
			}
		})
	}
}

func TestDorisTabletHealth_PartialUnparseable(t *testing.T) {
	// 一行 NULL 降级、其余行合计超阈值 → 按 warning 定级且 Detail 标注。
	m := dorisTabletMock(dorisResult(dorisTabletCols(),
		[]any{"10001", "60", "0", "100"},
		[]any{"10002", nil, "0", "100"},
		[]any{"10003", "50", "0", "100"},
	), nil)
	res, err := dorisTabletHealthRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err != nil {
		t.Fatalf("Check 返回 error: %v", err)
	}
	if res.Severity != models.SeverityWarning {
		t.Fatalf("severity = %s, 期望 warning", res.Severity)
	}
	if !strings.Contains(res.Detail, "10002") {
		t.Fatalf("Detail 未标注不可解析行: %s", res.Detail)
	}
	if !strings.Contains(res.Value, "110") {
		t.Fatalf("Value 应为可解析行之和 110: %s", res.Value)
	}
}

func TestDorisTabletHealth_TextFallback(t *testing.T) {
	// 文本形式返回（无列名，单列文本行，首行表头）→ 兜底解析。
	m := dorisTabletMock(dorisResult(nil,
		[]any{"DbId\tUnhealthyTabletNum\tInconsistentTabletNum"},
		[]any{"10001\t120\t0"},
		[]any{"10002\t0\t0"},
	), nil)
	res, err := dorisTabletHealthRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err != nil {
		t.Fatalf("Check 返回 error: %v", err)
	}
	if res.Severity != models.SeverityWarning {
		t.Fatalf("severity = %s, 期望 warning (120)", res.Severity)
	}
	if !strings.Contains(res.Value, "120") {
		t.Fatalf("Value 解析错误: %s", res.Value)
	}
}

func TestDorisTabletHealth_TextFallbackMalformed(t *testing.T) {
	// 文本形式但表头不含 UnhealthyTabletNum → unknown。
	m := dorisTabletMock(dorisResult(nil,
		[]any{"garbage header line"},
		[]any{"10001\t120\t0"},
	), nil)
	res, err := dorisTabletHealthRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err != nil {
		t.Fatalf("Check 返回 error: %v", err)
	}
	if res.Severity != models.SeverityUnknown {
		t.Fatalf("severity = %s, 期望 unknown", res.Severity)
	}
}

func TestDorisTabletHealth_QueryErrorAndAdapter(t *testing.T) {
	boom := errors.New("boom")
	m := dorisTabletMock(database.QueryResult{}, boom)
	_, err := dorisTabletHealthRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err == nil {
		t.Fatal("查询失败应返回 error，不得吞掉")
	}

	res, err := dorisTabletHealthRule{}.Check(context.Background(), database.ConnectionConfig{}, dorisMockPlainAdapter{})
	if err != nil {
		t.Fatalf("非 SQLAdapter 不应返回 error: %v", err)
	}
	if res.Severity != models.SeverityUnknown {
		t.Fatalf("severity = %s, 期望 unknown", res.Severity)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = dorisTabletHealthRule{}.Check(ctx, database.ConnectionConfig{}, dorisMockSQLAdapter{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx 取消应透传 error, got %v", err)
	}
}

// ---- 解析小工具 ----

func TestDorisParseHelpers(t *testing.T) {
	if v, ok := dorisParseCapacity("809.600 GB"); !ok || v != 809.6*1024*1024*1024 {
		t.Fatalf("dorisParseCapacity(809.600 GB) = %v, %v", v, ok)
	}
	if v, ok := dorisParseCapacity("1024"); !ok || v != 1024 {
		t.Fatalf("dorisParseCapacity(1024) = %v, %v", v, ok)
	}
	if _, ok := dorisParseCapacity("abc GB"); ok {
		t.Fatal("非法容量不应解析成功")
	}
	if _, ok := dorisParseCapacity("1 XB"); ok {
		t.Fatal("未知单位不应解析成功")
	}

	if v, ok := dorisParsePercent("12.34 %"); !ok || v != 12.34 {
		t.Fatalf("dorisParsePercent = %v, %v", v, ok)
	}

	if alive, ok := dorisParseAlive("false"); !ok || alive {
		t.Fatalf("dorisParseAlive(false) = %v, %v", alive, ok)
	}
	if alive, ok := dorisParseAlive("1"); !ok || !alive {
		t.Fatalf("dorisParseAlive(1) = %v, %v", alive, ok)
	}
	if _, ok := dorisParseAlive("maybe"); ok {
		t.Fatal("畸形 Alive 值不应解析成功")
	}
}

// ---- 审查修复回归：畸形行 panic 守卫 / 负值 fail-open / src 实际列名 ----

func TestDorisTabletHealth_TextFallbackEmptyRows(t *testing.T) {
	// 空切片行与空串行跳过继续，不 panic；有效行正常求和。
	m := dorisTabletMock(dorisResult(nil,
		[]any{},
		[]any{"DbId\tUnhealthyTabletNum\tInconsistentTabletNum"},
		[]any{""},
		[]any{"10001\t120\t0"},
		[]any{},
		[]any{"10002\t0\t0"},
	), nil)
	res, err := dorisTabletHealthRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err != nil {
		t.Fatalf("Check 返回 error: %v", err)
	}
	if res.Severity != models.SeverityWarning {
		t.Fatalf("severity = %s, 期望 warning (120)", res.Severity)
	}
	if !strings.Contains(res.Value, "120") {
		t.Fatalf("Value 解析错误: %s", res.Value)
	}
}

func TestDorisTabletHealth_TextFallbackAllEmpty(t *testing.T) {
	// 全部行均为空切片/空串 → 无有效表头 → unknown。
	m := dorisTabletMock(dorisResult(nil,
		[]any{},
		[]any{""},
	), nil)
	res, err := dorisTabletHealthRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err != nil {
		t.Fatalf("Check 返回 error: %v", err)
	}
	if res.Severity != models.SeverityUnknown {
		t.Fatalf("severity = %s, 期望 unknown", res.Severity)
	}
}

func TestDorisTabletHealth_NegativeUnhealthy(t *testing.T) {
	// 负值行按不可信降级（防负值冲抵拉低总和 fail-open），其余行正常求和。
	m := dorisTabletMock(dorisResult(dorisTabletCols(),
		[]any{"10001", "60", "0", "100"},
		[]any{"10002", "-5", "0", "100"},
		[]any{"10003", "50", "0", "100"},
	), nil)
	res, err := dorisTabletHealthRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err != nil {
		t.Fatalf("Check 返回 error: %v", err)
	}
	if res.Severity != models.SeverityWarning {
		t.Fatalf("severity = %s, 期望 warning (110)", res.Severity)
	}
	if !strings.Contains(res.Value, "110") {
		t.Fatalf("Value 应为不含负值冲抵的 110: %s", res.Value)
	}
	if !strings.Contains(res.Detail, "负值") || !strings.Contains(res.Detail, "总和为下界") {
		t.Fatalf("Detail 未标注负值降级与下界说明: %s", res.Detail)
	}

	// 全部行负值 → parsed=0 → unknown。
	m = dorisTabletMock(dorisResult(dorisTabletCols(),
		[]any{"10001", "-1", "0", "100"},
	), nil)
	res, err = dorisTabletHealthRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err != nil {
		t.Fatalf("Check 返回 error: %v", err)
	}
	if res.Severity != models.SeverityUnknown {
		t.Fatalf("severity = %s, 期望 unknown", res.Severity)
	}
}

func TestDorisStorageUsage_UsedPctColumnSrc(t *testing.T) {
	// 命中 UsedPct 列时 src 应返回实际列名，不得误标为 MaxDiskUsedPct。
	m := dorisDiskMock(dorisResult([]string{"Host", "UsedPct"},
		[]any{"10.1.0.1", "85 %"},
	), nil)
	res, err := dorisStorageUsageRule{}.Check(context.Background(), database.ConnectionConfig{}, m)
	if err != nil {
		t.Fatalf("Check 返回 error: %v", err)
	}
	if res.Severity != models.SeverityWarning {
		t.Fatalf("severity = %s, 期望 warning (85%%)", res.Severity)
	}
	if !strings.Contains(res.Detail, "via UsedPct") {
		t.Fatalf("Detail 应标注实际命中列 UsedPct: %s", res.Detail)
	}
}
