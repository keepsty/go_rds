package models

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// testDB 打开内存 SQLite 并建表（与生产 MySQL 由 AutoMigrate 建表同构；
// 复用 go.mod 既有 gorm.io/driver/sqlite，不引入新依赖）。
func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("打开内存库失败: %v", err)
	}
	if err := db.AutoMigrate(&InspectionResult{}); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	return db
}

func TestValidSeverity(t *testing.T) {
	for _, s := range []string{SeverityOK, SeverityWarning, SeverityCritical, SeverityUnknown, SeverityNotApplicable} {
		if !ValidSeverity(s) {
			t.Errorf("ValidSeverity(%q) = false, 期望 true", s)
		}
	}
	for _, s := range []string{"", "green", "OK", "warn", "critical "} {
		if ValidSeverity(s) {
			t.Errorf("ValidSeverity(%q) = true, 期望 false", s)
		}
	}
}

func TestStatusConstants(t *testing.T) {
	// 三态非空、取值符合列宽语义、互异——评分逻辑（E4）按 Status 分支，
	// 值漂移会静默改变语义。
	statuses := []string{StatusCompleted, StatusPartial, StatusFailed}
	for _, s := range statuses {
		if s == "" {
			t.Error("状态常量不应为空串")
		}
	}
	if StatusCompleted != "completed" {
		t.Errorf("StatusCompleted = %q, 期望 %q", StatusCompleted, "completed")
	}
	if StatusPartial != "partial" {
		t.Errorf("StatusPartial = %q, 期望 %q", StatusPartial, "partial")
	}
	if StatusFailed != "failed" {
		t.Errorf("StatusFailed = %q, 期望 %q", StatusFailed, "failed")
	}
	seen := make(map[string]bool, len(statuses))
	for _, s := range statuses {
		if seen[s] {
			t.Errorf("状态常量重复: %q", s)
		}
		seen[s] = true
	}
}

func TestItemResultJSONRoundTrip(t *testing.T) {
	// 新字段（Category/FindingKey）参与序列化；旧字段语义不变。
	item := ItemResult{
		RuleID:     "MYSQL-A-001",
		Severity:   SeverityWarning,
		Detail:     "慢查询数超阈值",
		Value:      "120",
		Threshold:  "100",
		Advice:     "优化索引",
		Category:   "slow_queries",
		FindingKey: "0xdeadbeef",
	}
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	var back ItemResult
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	if back != item {
		t.Fatalf("round trip 不符: got %+v want %+v", back, item)
	}

	// omitempty：空 Category/FindingKey 不出现在 JSON（与 E1 存量数据兼容）。
	old := ItemResult{RuleID: "R", Severity: SeverityOK}
	rawOld, _ := json.Marshal(old)
	for _, key := range []string{"category", "finding_key"} {
		if jsonMapHas(rawOld, key) {
			t.Errorf("空值字段 %s 不应序列化: %s", key, rawOld)
		}
	}
}

func jsonMapHas(raw []byte, key string) bool {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	_, ok := m[key]
	return ok
}

func TestItemResultBackwardCompatUnmarshal(t *testing.T) {
	// E1 存量 ItemsJSON（无新字段）反序列化后新字段为零值，不报错。
	legacy := `[{"rule_id":"MYSQL-A-001","severity":"ok","detail":"d","value":"1","threshold":"2","advice":"a"}]`
	var items []ItemResult
	if err := json.Unmarshal([]byte(legacy), &items); err != nil {
		t.Fatalf("存量 JSON 反序列化失败: %v", err)
	}
	if len(items) != 1 || items[0].Category != "" || items[0].FindingKey != "" {
		t.Fatalf("存量数据兼容不符: %+v", items)
	}
}

func TestSaveAndGetLatestResult(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	// 空库 → ErrRecordNotFound。
	if _, err := GetLatestResult(ctx, db, 1); err != gorm.ErrRecordNotFound {
		t.Fatalf("空库应返回 ErrRecordNotFound, got %v", err)
	}

	// nil db → ErrInvalidDB。
	if err := SaveResult(ctx, nil, &InspectionResult{}); err != gorm.ErrInvalidDB {
		t.Fatalf("nil db 应返回 ErrInvalidDB, got %v", err)
	}
	if _, err := GetLatestResult(ctx, nil, 1); err != gorm.ErrInvalidDB {
		t.Fatalf("nil db 应返回 ErrInvalidDB, got %v", err)
	}
	if _, _, err := ListResults(ctx, nil, 1, 0, 10); err != gorm.ErrInvalidDB {
		t.Fatalf("nil db 应返回 ErrInvalidDB, got %v", err)
	}

	r1 := InspectionResult{InstanceID: 7, DBType: "mysql", Status: StatusCompleted, StartedAt: time.Now(), FinishedAt: time.Now(), ItemsJSON: "[]"}
	r2 := InspectionResult{InstanceID: 7, DBType: "mysql", Status: StatusPartial, StartedAt: time.Now(), FinishedAt: time.Now(), ItemsJSON: "[]"}
	if err := SaveResult(ctx, db, &r1); err != nil {
		t.Fatalf("写入 r1 失败: %v", err)
	}
	if err := SaveResult(ctx, db, &r2); err != nil {
		t.Fatalf("写入 r2 失败: %v", err)
	}

	latest, err := GetLatestResult(ctx, db, 7)
	if err != nil {
		t.Fatalf("GetLatestResult 失败: %v", err)
	}
	if latest.ID != r2.ID || latest.Status != StatusPartial {
		t.Fatalf("最新结果不符: %+v (want id=%d partial)", latest, r2.ID)
	}

	// 其他实例隔离。
	if _, err := GetLatestResult(ctx, db, 8); err != gorm.ErrRecordNotFound {
		t.Fatalf("其他实例应 ErrRecordNotFound, got %v", err)
	}
}

func TestListResultsPaging(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		r := InspectionResult{InstanceID: 9, DBType: "mysql", Status: StatusCompleted, StartedAt: time.Now(), FinishedAt: time.Now(), ItemsJSON: "[]"}
		if err := SaveResult(ctx, db, &r); err != nil {
			t.Fatalf("写入失败: %v", err)
		}
	}

	rows, total, err := ListResults(ctx, db, 9, 1, 2)
	if err != nil {
		t.Fatalf("ListResults 失败: %v", err)
	}
	if total != 5 {
		t.Fatalf("total = %d, 期望 5", total)
	}
	if len(rows) != 2 {
		t.Fatalf("页大小 = %d, 期望 2", len(rows))
	}
	// id 倒序：第 2 页应为 id 4、3（第 1 页为 5）。
	if rows[0].ID != 4 || rows[1].ID != 3 {
		t.Fatalf("分页顺序不符: %d,%d (期望 4,3)", rows[0].ID, rows[1].ID)
	}

	// limit<=0 默认 10，offset<0 归 0。
	rows, total, err = ListResults(ctx, db, 9, -1, 0)
	if err != nil || total != 5 || len(rows) != 5 {
		t.Fatalf("默认分页不符: rows=%d total=%d err=%v", len(rows), total, err)
	}
}
