package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/governance"
	"github.com/keepsty/go_rds/internal/inspection/models"
	"github.com/keepsty/go_rds/internal/inspection/registry"
)

// ---------- 测试替身 ----------

// fakeAdapter 适配器替身：能力集可配置。
type fakeAdapter struct {
	dbType database.DatabaseType
	caps   []database.Capability
}

func (f *fakeAdapter) Type() database.DatabaseType                           { return f.dbType }
func (f *fakeAdapter) Capabilities() []database.Capability                   { return f.caps }
func (f *fakeAdapter) Ping(context.Context, database.ConnectionConfig) error { return nil }
func (f *fakeAdapter) Close() error                                          { return nil }

// scriptedRule 按脚本返回的规则替身：behavior 决定 Check 行为。
type scriptedRule struct {
	id      string
	applyTo []database.DatabaseType
	// behavior: "item" 返回 item 字段；"error" 返回 err；"panic" panic；
	// "block" 阻塞直到 ctx 取消。
	behavior string
	item     models.ItemResult
	err      error
}

func (s *scriptedRule) ID() string                       { return s.id }
func (s *scriptedRule) ApplyTo() []database.DatabaseType { return s.applyTo }

func (s *scriptedRule) Check(ctx context.Context, _ database.ConnectionConfig, _ database.Adapter) (models.ItemResult, error) {
	switch s.behavior {
	case "error":
		return s.item, s.err
	case "panic":
		panic("规则内部爆炸")
	case "block":
		<-ctx.Done()
		return models.ItemResult{}, ctx.Err()
	default:
		return s.item, nil
	}
}

func itemRule(id string, severity string, types ...database.DatabaseType) *scriptedRule {
	return &scriptedRule{
		id:       id,
		applyTo:  types,
		behavior: "item",
		item:     models.ItemResult{RuleID: id, Severity: severity, Detail: "detail-" + id},
	}
}

// newTestEngine 组装引擎：注册适配器 + 规则，存储闭包记录调用。
func newTestEngine(t *testing.T, adapter database.Adapter, rules ...registry.Rule) (*Engine, *[]models.InspectionResult) {
	t.Helper()

	adapters := database.NewRegistry()
	if adapter != nil {
		adapters.Register(adapter)
	}

	rulesReg := registry.NewRegistry()
	for _, r := range rules {
		rulesReg.Register(r)
	}

	var saved []models.InspectionResult
	save := func(_ context.Context, res *models.InspectionResult) error {
		saved = append(saved, *res)
		return nil
	}
	return NewEngine(rulesReg, adapters, save, WithRuleTimeout(200*time.Millisecond)), &saved
}

func mysqlCfg() database.ConnectionConfig {
	return database.ConnectionConfig{InstanceID: 42, Host: "10.0.0.1", Port: 3306}
}

func decodeItems(t *testing.T, res models.InspectionResult) []models.ItemResult {
	t.Helper()
	var items []models.ItemResult
	if err := json.Unmarshal([]byte(res.ItemsJSON), &items); err != nil {
		t.Fatalf("ItemsJSON 反序列化失败: %v (raw=%q)", err, res.ItemsJSON)
	}
	return items
}

func severityOf(t *testing.T, res models.InspectionResult, ruleID string) string {
	t.Helper()
	for _, it := range decodeItems(t, res) {
		if it.RuleID == ruleID {
			return it.Severity
		}
	}
	t.Fatalf("未找到巡检项 %s", ruleID)
	return ""
}

// ---------- 用例 ----------

func TestRunOKWarningCriticalCompleted(t *testing.T) {
	e, saved := newTestEngine(t,
		&fakeAdapter{dbType: database.TypeMySQL, caps: []database.Capability{database.CapMetadata}},
		itemRule("MYSQL-A-001", models.SeverityOK, database.TypeMySQL),
		itemRule("MYSQL-B-002", models.SeverityWarning, database.TypeMySQL),
		itemRule("MYSQL-C-003", models.SeverityCritical, database.TypeMySQL),
	)

	res, err := e.Run(context.Background(), mysqlCfg(), database.TypeMySQL)
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if res.Status != models.StatusCompleted {
		t.Fatalf("Status = %q, 期望 completed（发现 critical 不是执行失败）", res.Status)
	}
	if res.Score != 0 {
		t.Fatalf("Score = %d, E1 恒为 0（评分留白 E4）", res.Score)
	}
	if res.InstanceID != 42 || res.DBType != string(database.TypeMySQL) {
		t.Fatalf("InstanceID/DBType 不符: %+v", res)
	}
	if res.RuleVersion != registry.DefaultRuleVersion {
		t.Fatalf("RuleVersion = %q, 期望 %q", res.RuleVersion, registry.DefaultRuleVersion)
	}
	if res.StartedAt.After(res.FinishedAt) {
		t.Fatalf("StartedAt(%v) 晚于 FinishedAt(%v)", res.StartedAt, res.FinishedAt)
	}
	if len(*saved) != 1 || (*saved)[0].Status != models.StatusCompleted {
		t.Fatalf("落库调用不符: %+v", *saved)
	}
}

func TestRunItemsSortedByRuleID(t *testing.T) {
	e, _ := newTestEngine(t,
		&fakeAdapter{dbType: database.TypeMySQL, caps: []database.Capability{database.CapMetadata}},
		itemRule("MYSQL-C-003", models.SeverityOK, database.TypeMySQL),
		itemRule("MYSQL-A-001", models.SeverityOK, database.TypeMySQL),
		itemRule("MYSQL-B-002", models.SeverityOK, database.TypeMySQL),
	)

	res, err := e.Run(context.Background(), mysqlCfg(), database.TypeMySQL)
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	items := decodeItems(t, res)
	if len(items) != 3 {
		t.Fatalf("巡检项数 = %d, 期望 3", len(items))
	}
	want := []string{"MYSQL-A-001", "MYSQL-B-002", "MYSQL-C-003"}
	for i, id := range want {
		if items[i].RuleID != id {
			t.Fatalf("巡检项[%d] = %s, 期望 %s（按 ID 字典序）", i, items[i].RuleID, id)
		}
	}
}

func TestRunUnknownStatesPartial(t *testing.T) {
	cases := []struct {
		name           string
		rule           *scriptedRule
		detailContains string
	}{
		{"规则返回 error", &scriptedRule{
			id: "MYSQL-E-005", applyTo: []database.DatabaseType{database.TypeMySQL},
			behavior: "error", err: errors.New("连接被拒绝"),
		}, "连接被拒绝"},
		{"规则 panic", &scriptedRule{
			id: "MYSQL-P-006", applyTo: []database.DatabaseType{database.TypeMySQL},
			behavior: "panic",
		}, "panic"},
		{"规则阻塞至超时", &scriptedRule{
			id: "MYSQL-T-007", applyTo: []database.DatabaseType{database.TypeMySQL},
			behavior: "block",
		}, ""},
		{"规则返回非法 severity", &scriptedRule{
			id: "MYSQL-BAD-008", applyTo: []database.DatabaseType{database.TypeMySQL},
			behavior: "item", item: models.ItemResult{Severity: "green"},
		}, "非法 severity"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := newTestEngine(t,
				&fakeAdapter{dbType: database.TypeMySQL, caps: []database.Capability{database.CapMetadata}},
				tc.rule,
			)
			res, err := e.Run(context.Background(), mysqlCfg(), database.TypeMySQL)
			if err != nil {
				t.Fatalf("Run 返回错误: %v", err)
			}
			if res.Status != models.StatusPartial {
				t.Fatalf("Status = %q, 期望 partial（失败关闭：unknown 不得算 completed）", res.Status)
			}
			sev := severityOf(t, res, tc.rule.ID())
			if sev != models.SeverityUnknown {
				t.Fatalf("severity = %q, 期望 unknown", sev)
			}
			if tc.detailContains != "" {
				found := false
				for _, it := range decodeItems(t, res) {
					if it.RuleID == tc.rule.ID() && strings.Contains(it.Detail, tc.detailContains) {
						found = true
					}
				}
				if !found {
					t.Fatalf("Detail 未包含 %q: %+v", tc.detailContains, decodeItems(t, res))
				}
			}
		})
	}
}

func TestRunPartialWhenMixed(t *testing.T) {
	// ok 与 unknown 混合 → partial（整体结果不完整）。
	e, _ := newTestEngine(t,
		&fakeAdapter{dbType: database.TypeMySQL, caps: []database.Capability{database.CapMetadata}},
		itemRule("MYSQL-A-001", models.SeverityOK, database.TypeMySQL),
		&scriptedRule{id: "MYSQL-E-005", applyTo: []database.DatabaseType{database.TypeMySQL},
			behavior: "error", err: errors.New("boom")},
	)
	res, err := e.Run(context.Background(), mysqlCfg(), database.TypeMySQL)
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if res.Status != models.StatusPartial {
		t.Fatalf("Status = %q, 期望 partial", res.Status)
	}
}

func TestRunSingleRuleTimeout(t *testing.T) {
	e, _ := newTestEngine(t,
		&fakeAdapter{dbType: database.TypeMySQL, caps: []database.Capability{database.CapMetadata}},
		&scriptedRule{id: "MYSQL-T-007", applyTo: []database.DatabaseType{database.TypeMySQL}, behavior: "block"},
	)

	start := time.Now()
	res, err := e.Run(context.Background(), mysqlCfg(), database.TypeMySQL)
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("单规则超时未生效，Run 耗时 %v", elapsed)
	}
	if res.Status != models.StatusPartial {
		t.Fatalf("Status = %q, 期望 partial", res.Status)
	}
}

func TestRunUnsupportedTypeNotApplicable(t *testing.T) {
	cases := []struct {
		name    string
		adapter database.Adapter
		dbType  database.DatabaseType
	}{
		{
			// 现状 Redis 仅声明 kv 能力，未声明 metadata.read → 不可巡检。
			name:    "未声明 metadata.read（Redis 现状）",
			adapter: &fakeAdapter{dbType: database.TypeRedis, caps: []database.Capability{database.CapKVRead, database.CapKVWrite}},
			dbType:  database.TypeRedis,
		},
		{
			name:    "适配器未注册",
			adapter: nil,
			dbType:  database.TypeRedis,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, saved := newTestEngine(t, tc.adapter,
				itemRule("MYSQL-A-001", models.SeverityOK, database.TypeMySQL),
			)
			res, err := e.Run(context.Background(), mysqlCfg(), tc.dbType)
			if err != nil {
				t.Fatalf("不可巡检应返回 not_applicable 结果而非错误: %v", err)
			}
			if res.Status != models.StatusCompleted {
				t.Fatalf("Status = %q, 期望 completed", res.Status)
			}
			items := decodeItems(t, res)
			if len(items) != 1 || items[0].Severity != models.SeverityNotApplicable {
				t.Fatalf("巡检项不符: %+v", items)
			}
			if items[0].RuleID != capabilityRuleID {
				t.Fatalf("伪巡检项 ID = %q, 期望 %q", items[0].RuleID, capabilityRuleID)
			}
			if len(*saved) != 1 {
				t.Fatalf("not_applicable 结果也应落库, saved=%d", len(*saved))
			}
		})
	}
}

func TestRunRulesFilteredByType(t *testing.T) {
	// 注册 MySQL 规则，对 TiDB 实例执行：ByType 过滤后无规则 →
	// completed 且无巡检项（能力门控已通过，只是无规则适用）。
	e, _ := newTestEngine(t,
		&fakeAdapter{dbType: database.TypeTiDB, caps: []database.Capability{database.CapMetadata}},
		itemRule("MYSQL-A-001", models.SeverityOK, database.TypeMySQL),
	)
	res, err := e.Run(context.Background(), mysqlCfg(), database.TypeTiDB)
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if res.Status != models.StatusCompleted {
		t.Fatalf("Status = %q, 期望 completed", res.Status)
	}
	if items := decodeItems(t, res); len(items) != 0 {
		t.Fatalf("巡检项数 = %d, 期望 0", len(items))
	}
}

func TestRunSaveErrorReturnsResultAndError(t *testing.T) {
	adapters := database.NewRegistry()
	adapters.Register(&fakeAdapter{dbType: database.TypeMySQL, caps: []database.Capability{database.CapMetadata}})
	rulesReg := registry.NewRegistry()
	rulesReg.Register(itemRule("MYSQL-A-001", models.SeverityOK, database.TypeMySQL))

	saveErr := errors.New("磁盘已满")
	e := NewEngine(rulesReg, adapters, func(context.Context, *models.InspectionResult) error {
		return saveErr
	})

	res, err := e.Run(context.Background(), mysqlCfg(), database.TypeMySQL)
	if err == nil {
		t.Fatal("落库失败应返回错误")
	}
	if !errors.Is(err, saveErr) {
		t.Fatalf("错误应透传 saveErr: %v", err)
	}
	if res.Status != models.StatusCompleted || res.InstanceID != 42 {
		t.Fatalf("落库失败时结果仍应返回: %+v", res)
	}
}

func TestRunFailedWhenContextCancelled(t *testing.T) {
	e, saved := newTestEngine(t,
		&fakeAdapter{dbType: database.TypeMySQL, caps: []database.Capability{database.CapMetadata}},
		itemRule("MYSQL-A-001", models.SeverityOK, database.TypeMySQL),
	)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := e.Run(ctx, mysqlCfg(), database.TypeMySQL)
	if err == nil {
		t.Fatal("ctx 已取消应返回错误")
	}
	if res.Status != models.StatusFailed {
		t.Fatalf("Status = %q, 期望 failed", res.Status)
	}
	if res.ErrorMsg == "" {
		t.Fatal("failed 状态应填充 ErrorMsg")
	}
	if len(*saved) != 0 {
		t.Fatal("failed 状态不应落库")
	}
}

func TestRunParentCancelPropagatesToRule(t *testing.T) {
	// 父 ctx 取消传导到规则 ctx：规则感知取消返回 error → unknown。
	e, _ := newTestEngine(t,
		&fakeAdapter{dbType: database.TypeMySQL, caps: []database.Capability{database.CapMetadata}},
		&scriptedRule{id: "MYSQL-T-009", applyTo: []database.DatabaseType{database.TypeMySQL}, behavior: "block"},
	)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	res, err := e.Run(ctx, mysqlCfg(), database.TypeMySQL)
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	if res.Status != models.StatusPartial {
		t.Fatalf("Status = %q, 期望 partial", res.Status)
	}
}

func TestRunInvalidSeverityDropsFields(t *testing.T) {
	// 非法 severity 收敛为 unknown 时，伴随数据（Value/Threshold/Advice/
	// Detail）整体不可信——全部丢弃，只留规则标识与收敛说明。
	e, _ := newTestEngine(t,
		&fakeAdapter{dbType: database.TypeMySQL, caps: []database.Capability{database.CapMetadata}},
		&scriptedRule{
			id: "MYSQL-BAD-008", applyTo: []database.DatabaseType{database.TypeMySQL},
			behavior: "item",
			item: models.ItemResult{
				Severity: "green", Value: "123", Threshold: "100",
				Advice: "扩容", Detail: "原始 detail",
			},
		},
	)
	res, err := e.Run(context.Background(), mysqlCfg(), database.TypeMySQL)
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	items := decodeItems(t, res)
	if len(items) != 1 {
		t.Fatalf("巡检项数 = %d, 期望 1", len(items))
	}
	it := items[0]
	if it.Severity != models.SeverityUnknown {
		t.Fatalf("severity = %q, 期望 unknown", it.Severity)
	}
	if it.Value != "" || it.Threshold != "" || it.Advice != "" || it.Detail == "原始 detail" {
		t.Fatalf("不可信字段应全部丢弃: %+v", it)
	}
	if !strings.Contains(it.Detail, "green") {
		t.Fatalf("Detail 应说明收敛原因与原值: %q", it.Detail)
	}
}

func TestRunFingerprintWiring(t *testing.T) {
	// E2a 治理接线：FindingKey 非空 → engine 计算 fingerprint 填入
	// ItemsJSON；Category 缺省归 general；不写 finding_status（engine
	// 只产出，治理状态由 API 驱动）。
	const digest = "0123456789abcdef0123456789abcdef" // 32-hex 原样保留
	e, saved := newTestEngine(t,
		&fakeAdapter{dbType: database.TypeMySQL, caps: []database.Capability{database.CapMetadata}},
		&scriptedRule{
			id: "MYSQL-F-010", applyTo: []database.DatabaseType{database.TypeMySQL}, behavior: "item",
			item: models.ItemResult{
				RuleID: "MYSQL-F-010", Severity: models.SeverityWarning,
				Category: "slow_queries", FindingKey: digest,
				Detail: "慢 SQL",
			},
		},
		&scriptedRule{
			id: "MYSQL-F-011", applyTo: []database.DatabaseType{database.TypeMySQL}, behavior: "item",
			item: models.ItemResult{
				RuleID: "MYSQL-F-011", Severity: models.SeverityCritical,
				FindingKey: "db1.orders", // 明文实体 → md5
				Detail:     "表膨胀",
			},
		},
		itemRule("MYSQL-A-001", models.SeverityOK, database.TypeMySQL), // 无 FindingKey/Category
	)

	res, err := e.Run(context.Background(), mysqlCfg(), database.TypeMySQL)
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}

	items := decodeItems(t, res)
	byID := map[string]models.ItemResult{}
	for _, it := range items {
		byID[it.RuleID] = it
	}

	it010 := byID["MYSQL-F-010"]
	// 三处一致原则：32-hex digest 原样作为指纹落 ItemsJSON。
	if it010.Fingerprint != digest {
		t.Fatalf("32-hex FindingKey 指纹 = %q, 期望原样保留 %q", it010.Fingerprint, digest)
	}
	if it010.Category != "slow_queries" {
		t.Fatalf("Category = %q, 期望规则自带值不被覆盖", it010.Category)
	}

	it011 := byID["MYSQL-F-011"]
	wantMD5 := governance.Fingerprint("db1.orders")
	if len(wantMD5) != 32 || it011.Fingerprint != wantMD5 {
		t.Fatalf("明文 FindingKey 指纹 = %q, 期望 md5 = %q", it011.Fingerprint, wantMD5)
	}
	if it011.Category != models.GeneralCategory {
		t.Fatalf("空 Category 应归 general, got %q", it011.Category)
	}

	itA := byID["MYSQL-A-001"]
	if itA.FindingKey != "" || itA.Fingerprint != "" {
		t.Fatalf("空 FindingKey 不应有指纹: %+v", itA)
	}

	// 落库副本（ItemsJSON 序列化文本）同样携带指纹——落库/推送/统计
	// 三处同源。
	saved0 := (*saved)[0]
	var savedItems []map[string]any
	if err := json.Unmarshal([]byte(saved0.ItemsJSON), &savedItems); err != nil {
		t.Fatalf("落库 ItemsJSON 反序列化失败: %v", err)
	}
	found := false
	for _, m := range savedItems {
		if m["rule_id"] == "MYSQL-F-010" && m["fingerprint"] == digest {
			found = true
		}
	}
	if !found {
		t.Fatalf("落库 ItemsJSON 未携带指纹: %s", saved0.ItemsJSON)
	}
}

func TestRunCapabilityItemHasNoFingerprint(t *testing.T) {
	// 引擎级伪巡检项（能力门控）无 FindingKey → 无指纹，空指纹
	// 不参与治理（§17.1 空指纹过滤口径）。
	e, _ := newTestEngine(t,
		&fakeAdapter{dbType: database.TypeRedis, caps: []database.Capability{database.CapKVRead}},
		itemRule("MYSQL-A-001", models.SeverityOK, database.TypeMySQL),
	)
	res, err := e.Run(context.Background(), mysqlCfg(), database.TypeRedis)
	if err != nil {
		t.Fatalf("Run 返回错误: %v", err)
	}
	items := decodeItems(t, res)
	if len(items) != 1 || items[0].Fingerprint != "" || items[0].FindingKey != "" {
		t.Fatalf("能力门控伪巡检项不应有指纹: %+v", items)
	}
}

// TestFallbackItemsJSONValid 序列化兜底 payload 本身必须可反序列化且
// 语义正确（rule_id=ENGINE-JSON、severity=unknown）。
func TestFallbackItemsJSONValid(t *testing.T) {
	raw := fallbackItemsJSON(errors.New("json: unsupported value"))
	var items []models.ItemResult
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("兜底 JSON 反序列化失败: %v (raw=%s)", err, raw)
	}
	if len(items) != 1 {
		t.Fatalf("兜底项数 = %d, 期望 1", len(items))
	}
	if items[0].RuleID != "ENGINE-JSON" || items[0].Severity != models.SeverityUnknown {
		t.Fatalf("兜底项不符: %+v", items[0])
	}
	if !strings.Contains(items[0].Detail, "json: unsupported value") {
		t.Fatalf("兜底 Detail 应含失败原因: %q", items[0].Detail)
	}
}

func TestNewEnginePanicsOnNil(t *testing.T) {
	rules := registry.NewRegistry()
	adapters := database.NewRegistry()
	save := func(context.Context, *models.InspectionResult) error { return nil }

	assertPanic(t, "nil 规则注册中心", func() { NewEngine(nil, adapters, save) })
	assertPanic(t, "nil 适配器注册中心", func() { NewEngine(rules, nil, save) })
	assertPanic(t, "nil 存储闭包", func() { NewEngine(rules, adapters, nil) })
}

func assertPanic(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s: 期望 panic，实际未触发", name)
		}
	}()
	fn()
}
