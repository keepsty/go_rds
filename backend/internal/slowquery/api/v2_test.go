package api

import (
	"strings"
	"testing"
	"time"

	"github.com/keepsty/go_rds/internal/slowquery/models"
)

// modelsSlowQueryFixture Redis 链路标准模型样例。
func modelsSlowQueryFixture(ts time.Time) models.SlowQuery {
	return models.SlowQuery{
		InstanceID:   7,
		DBType:       "redis",
		DBName:       "db0",
		Fingerprint:  "fp1",
		SQLText:      "GET key",
		UserHost:     "ops@10.0.0.1",
		DurationUS:   1500,
		QueryStartTS: ts,
	}
}

// --- v2 表单解析 ---

func TestV2RecordsFormQuery(t *testing.T) {
	f := &V2RecordsForm{
		DBType: "mysql", Start: "2026-12-19 00:00:00", End: "2026-12-19 06:00:00",
		User: "root", DB: "orders", MinQueryTimeUS: 500000,
		Keyword: "SELECT", Page: 2, PageSize: 50,
	}
	q, err := f.Query()
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	st, _ := time.ParseInLocation("2006-01-02 15:04:05", "2026-12-19 00:00:00", time.Local)
	if !q.Start.Equal(st) || q.User != "root" || q.DB != "orders" ||
		q.MinQueryTimeUS != 500000 || q.Keyword != "SELECT" || q.Page != 2 || q.PageSize != 50 {
		t.Errorf("query mismatch: %+v", q)
	}

	// start 晚于 end 必须拒绝
	bad := &V2RecordsForm{DBType: "mysql", Start: "2026-12-19 06:00:00", End: "2026-12-19 00:00:00"}
	if _, err = bad.Query(); err == nil {
		t.Errorf("start>end must fail")
	}
	// 非法时间必须拒绝
	bad2 := &V2RecordsForm{DBType: "mysql", Start: "bogus", End: "2026-12-19 00:00:00"}
	if _, err = bad2.Query(); err == nil {
		t.Errorf("bogus start must fail")
	}
}

func TestV2TopDigestsFormQuery(t *testing.T) {
	f := &V2TopDigestsForm{
		DBType: "tidb", Start: "2026-12-19 00:00:00", End: "2026-12-19 23:59:59",
		Limit: 500, MinCount: 3,
	}
	q, err := f.Query()
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	// metric 缺省 total_time；limit 500 钳到 100
	if q.Metric != "total_time" || q.Limit != 100 || q.MinCount != 3 {
		t.Errorf("top query mismatch: %+v", q)
	}
	// 非法 metric 延迟到 clickstore 校验（Query 本身不校验 metric 取值，
	// 保证错误信息口径集中在 store 层）
}

func TestV2TrendFormGranularity(t *testing.T) {
	// auto：≤6h → 60
	f := &V2TrendForm{DBType: "mysql", Start: "2026-12-19 00:00:00", End: "2026-12-19 05:00:00", Granularity: "auto"}
	g, err := f.GranularitySeconds()
	if err != nil || g != 60 {
		t.Errorf("auto 5h granularity = %d err=%v, want 60", g, err)
	}
	// auto：≤7d → 3600
	f2 := &V2TrendForm{DBType: "mysql", Start: "2026-12-15 00:00:00", End: "2026-12-19 00:00:00"}
	if g, err = f2.GranularitySeconds(); err != nil || g != 3600 {
		t.Errorf("auto 4d granularity = %d err=%v, want 3600", g, err)
	}
	// auto：更长 → 86400
	f3 := &V2TrendForm{DBType: "mysql", Start: "2026-11-01 00:00:00", End: "2026-12-19 00:00:00"}
	if g, err = f3.GranularitySeconds(); err != nil || g != 86400 {
		t.Errorf("auto 48d granularity = %d err=%v, want 86400", g, err)
	}
	// 显式粒度
	f4 := &V2TrendForm{Start: "2026-12-19 00:00:00", End: "2026-12-19 01:00:00", Granularity: "3600"}
	if g, err = f4.GranularitySeconds(); err != nil || g != 3600 {
		t.Errorf("explicit granularity = %d err=%v, want 3600", g, err)
	}
	// 非法粒度
	f5 := &V2TrendForm{Start: "2026-12-19 00:00:00", End: "2026-12-19 01:00:00", Granularity: "777"}
	if _, err = f5.GranularitySeconds(); err == nil {
		t.Errorf("bogus granularity must fail")
	}
}

// --- Redis 链路映射（统一契约：含 query_hash=md5(query)） ---

func TestMapRedisRecord(t *testing.T) {
	ts := time.Date(2026, 12, 19, 9, 0, 0, 0, time.Local)
	fixture := modelsSlowQueryFixture(ts)
	rec := mapRedisRecord(&fixture)
	if rec.EventTime != "2026-12-19 09:00:00" ||
		rec.InstanceID != 7 || rec.DBType != "redis" || rec.DB != "db0" ||
		rec.QueryTimeUS != 1500 || rec.Digest != "fp1" {
		t.Errorf("redis mapping mismatch: %+v", rec)
	}
	if rec.QueryHash != md5Hex("GET key") || len(rec.QueryHash) != 32 {
		t.Errorf("redis query_hash must be md5(query): %q", rec.QueryHash)
	}
	if rec.Plan != "" {
		t.Errorf("redis plan must be empty: %q", rec.Plan)
	}
}

func TestMD5Hex(t *testing.T) {
	// md5("abc") 标准向量
	if got := md5Hex("abc"); got != "900150983cd24fb0d6963f7d28e17f72" {
		t.Errorf("md5Hex(abc) = %q", got)
	}
}

// --- 审查修复回归：Redis 链路筛选校验 / 截断口径 / CSV 公式注入 ---

func TestListRedisRecordsRejectsUnsupportedFilters(t *testing.T) {
	// v1 存储无 user/keyword 列：必须显式报错而非静默丢弃筛选得到未过滤全量
	f := &V2RecordsForm{DBType: "redis", Start: "2026-12-19 00:00:00", End: "2026-12-19 01:00:00", User: "ops"}
	_, _, err := listRedisRecords(f)
	if err == nil || !strings.Contains(err.Error(), "user/keyword") {
		t.Errorf("user 筛选必须被拒绝: %v", err)
	}
	f2 := &V2RecordsForm{DBType: "redis", Start: "2026-12-19 00:00:00", End: "2026-12-19 01:00:00", Keyword: "GET"}
	_, _, err = listRedisRecords(f2)
	if err == nil || !strings.Contains(err.Error(), "user/keyword") {
		t.Errorf("keyword 筛选必须被拒绝: %v", err)
	}
	// 导出路径复用同一校验（exportRedisRecords → listRedisRecords）
	f3 := &V2ExportForm{V2RecordsForm: V2RecordsForm{
		DBType: "redis", Start: "2026-12-19 00:00:00", End: "2026-12-19 01:00:00", User: "ops",
	}}
	if _, _, err = listV2Export(f3); err == nil || !strings.Contains(err.Error(), "user/keyword") {
		t.Errorf("导出路径必须同样拒绝: %v", err)
	}
}

func TestEscapeCSVFormula(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""}, // 空串不动
		{"=cmd|' /C calc'!A0", "'=cmd|' /C calc'!A0"}, // 公式注入
		{"+SUM(A1)", "'+SUM(A1)"},
		{"-1+2", "'-1+2"},
		{"@import", "'@import"},
		{"SELECT 1", "SELECT 1"},                       // 普通文本不动
		{"2026-12-19 09:00:00", "2026-12-19 09:00:00"}, // 时间列不动
		{"\tTAB", "'\tTAB"},                            // 制表符开头（Excel 截断注入面）
	}
	for _, c := range cases {
		if got := escapeCSVFormula(c.in); got != c.want {
			t.Errorf("escapeCSVFormula(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
