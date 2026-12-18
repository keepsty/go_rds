package tidb

import (
	"context"
	"database/sql"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/slowquery/collect"
)

// ---------- time 解析与游标 ----------

func TestParseSlowTime(t *testing.T) {
	cases := []struct {
		in      string
		want    string // 期望的格式化结果（毫秒精度，空串表示应失败）
		wantErr bool
	}{
		{"2026-01-02 15:04:05.000", "2026-01-02 15:04:05.000", false},
		{"2026-01-02 15:04:05.123", "2026-01-02 15:04:05.123", false},
		// 6 位小数（微秒精度，部分版本可能出现）也能解析
		{"2026-01-02 15:04:05.123456", "2026-01-02 15:04:05.123", false},
		{"2026-01-02 15:04:05", "2026-01-02 15:04:05.000", false},
		{" 2026-01-02 15:04:05.123 ", "2026-01-02 15:04:05.123", false},
		{"", "", true},
		{"not-a-time", "", true},
		{"2026-13-40 99:99:99", "", true},
	}
	for _, c := range cases {
		got, err := parseSlowTime(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseSlowTime(%q) 应返回错误", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseSlowTime(%q) 意外错误: %v", c.in, err)
			continue
		}
		if formatted := formatCursor(got); formatted != c.want {
			t.Errorf("parseSlowTime(%q) 格式化 = %q, want %q", c.in, formatted, c.want)
		}
	}
}

func TestFormatCursorTruncatesToMS(t *testing.T) {
	// 微秒精度的解析结果规范化到毫秒精度（游标格式约定）
	parsed, err := parseSlowTime("2026-01-02 15:04:05.123999")
	if err != nil {
		t.Fatalf("意外错误: %v", err)
	}
	if got := formatCursor(parsed); got != "2026-01-02 15:04:05.123" {
		t.Errorf("formatCursor = %q, want 2026-01-02 15:04:05.123", got)
	}
}

func TestNextCursor(t *testing.T) {
	cursor, _ := parseSlowTime("2026-01-02 15:04:05.100")
	cursorTime := &cursor
	last, _ := parseSlowTime("2026-01-02 15:04:06.200")

	// 正常推进：取本批最大 time
	if got := nextCursor(cursorTime, last, false); got != "2026-01-02 15:04:06.200" {
		t.Errorf("nextCursor = %q", got)
	}
	// 未取满：即使最大 time 与游标同毫秒也不跳毫秒（下轮 >= 重取，幂等去重）
	same, _ := parseSlowTime("2026-01-02 15:04:05.100")
	if got := nextCursor(cursorTime, same, false); got != "2026-01-02 15:04:05.100" {
		t.Errorf("未取满时不应跳毫秒: %q", got)
	}
	// 取满且停滞在同一毫秒（> batchLimit 行同毫秒的极端场景）：+1ms 强制单调推进
	if got := nextCursor(cursorTime, same, true); got != "2026-01-02 15:04:05.101" {
		t.Errorf("停滞场景应 +1ms: %q", got)
	}
	// 首采（cursorTime 为 nil）：无停滞判定，直接取最大 time
	if got := nextCursor(nil, same, true); got != "2026-01-02 15:04:05.100" {
		t.Errorf("首采场景 = %q", got)
	}
}

// ---------- SQL 构造 ----------

func TestBuildFetchSQL(t *testing.T) {
	full := buildFetchSQL(fullColumns)
	for _, want := range []string{
		"information_schema.cluster_slow_query",
		"Result_rows",
		"WHERE time >= ?",
		"ORDER BY time",
		"LIMIT ?",
	} {
		if !strings.Contains(full, want) {
			t.Errorf("全列集 SQL 缺少 %q:\n%s", want, full)
		}
	}

	min := buildFetchSQL(minColumns)
	if strings.Contains(min, "Result_rows") {
		t.Errorf("最小列集 SQL 不应包含 Result_rows:\n%s", min)
	}
	for _, want := range []string{
		"Query_time", "Total_keys", "Process_keys", "txn_start_ts",
		"WHERE time >= ?", "ORDER BY time", "LIMIT ?",
	} {
		if !strings.Contains(min, want) {
			t.Errorf("最小列集 SQL 缺少 %q:\n%s", want, min)
		}
	}
}

func TestIsUnknownColumnErr(t *testing.T) {
	if !isUnknownColumnErr(strErr("Error 1054 (42S22): Unknown column 'Result_rows' in 'field list'")) {
		t.Error("Unknown column 错误应被识别")
	}
	if isUnknownColumnErr(strErr("connection refused")) {
		t.Error("非 Unknown column 错误不应被识别")
	}
	if isUnknownColumnErr(nil) {
		t.Error("nil 不应被识别")
	}
}

type strErr string

func (e strErr) Error() string { return string(e) }

// ---------- 行映射 ----------

func colMap(kv map[string]string) map[string]sql.NullString {
	m := make(map[string]sql.NullString, len(kv))
	for k, v := range kv {
		m[k] = sql.NullString{String: v, Valid: true}
	}
	return m
}

func TestRowToEvent(t *testing.T) {
	raw, queryTime, ok := rowToEvent(9, colMap(map[string]string{
		"time":         "2026-01-02 15:04:05.123",
		"query":        "select * from t1 where id = ?",
		"Query_time":   "0.536517",
		"Total_keys":   "2048",
		"Process_keys": "1024",
		"Result_rows":  "17",
		"user":         "das_rw",
		"host":         "10.0.0.8:40012",
		"db":           "orders",
		"txn_start_ts": "449789923143884800",
	}))
	if !ok {
		t.Fatal("合法行不应跳过")
	}
	// Query_time 0.536517s → 536517µs
	if raw.DurationUS != 536_517 {
		t.Errorf("DurationUS = %d, want 536517", raw.DurationUS)
	}
	// ScanRows 取 Total_keys（Coprocessor 扫描 key 数，对齐 rows_examined 语义）
	if raw.ScanRows != 2048 || raw.ReturnRows != 17 {
		t.Errorf("ScanRows/ReturnRows = (%d,%d), want (2048,17)", raw.ScanRows, raw.ReturnRows)
	}
	if raw.UserHost != "das_rw@10.0.0.8:40012" {
		t.Errorf("UserHost = %q", raw.UserHost)
	}
	if raw.DBName != "orders" || raw.SQLText != "select * from t1 where id = ?" {
		t.Errorf("DBName/SQLText = (%q,%q)", raw.DBName, raw.SQLText)
	}
	if raw.Source != source || raw.SourceID != "449789923143884800" {
		t.Errorf("Source/SourceID = (%q,%q)", raw.Source, raw.SourceID)
	}
	if raw.DBType != string(database.TypeTiDB) || raw.InstanceID != 9 {
		t.Errorf("DBType/InstanceID = (%q,%d)", raw.DBType, raw.InstanceID)
	}
	if raw.ErrMsg != "" {
		t.Errorf("慢日志不携带错误信息，ErrMsg 应为空, got %q", raw.ErrMsg)
	}
	wantStart, _ := parseSlowTime("2026-01-02 15:04:05.123")
	if !queryTime.Equal(wantStart) || !raw.QueryStart.Equal(wantStart) {
		t.Errorf("QueryStart = %v, want %v", raw.QueryStart, wantStart)
	}
	ev := collect.Normalize(raw)
	if ev.FirstSeenTS != wantStart.Unix() {
		t.Errorf("FirstSeenTS = %d, want %d", ev.FirstSeenTS, wantStart.Unix())
	}
}

func TestRowToEventFallbackColumns(t *testing.T) {
	// 回退最小列集：无 Result_rows 键 → ReturnRows 保守保留 0（缺失语义）
	raw, _, ok := rowToEvent(1, colMap(map[string]string{
		"time":         "2026-01-02 15:04:05.000",
		"query":        "select 1",
		"Query_time":   "1.2",
		"Total_keys":   "0",
		"user":         "u1",
		"host":         "h1",
		"db":           "",
		"txn_start_ts": "123",
	}))
	if !ok {
		t.Fatal("最小列集行不应跳过")
	}
	if raw.DurationUS != 1_200_000 {
		t.Errorf("DurationUS = %d, want 1200000", raw.DurationUS)
	}
	if raw.ReturnRows != 0 {
		t.Errorf("回退列集 ReturnRows 应为 0, got %d", raw.ReturnRows)
	}
	if raw.UserHost != "u1@h1" || raw.DBName != "" {
		t.Errorf("UserHost/DBName = (%q,%q)", raw.UserHost, raw.DBName)
	}
}

func TestRowToEventSkipRules(t *testing.T) {
	// time 缺失/不可解析 → 跳过（QueryStartTS 红线）
	badTime := colMap(map[string]string{
		"time": "garbage", "query": "select 1",
		"Query_time": "0.5", "txn_start_ts": "1",
	})
	if _, _, ok := rowToEvent(1, badTime); ok {
		t.Error("time 不可解析的行应跳过")
	}
	// query 为空 → 跳过（无法生成指纹）
	emptyQuery := colMap(map[string]string{
		"time": "2026-01-02 15:04:05.123", "query": "  ",
		"Query_time": "0.5", "txn_start_ts": "1",
	})
	if _, _, ok := rowToEvent(1, emptyQuery); ok {
		t.Error("query 为空的行应跳过")
	}
}

func TestJoinUserHost(t *testing.T) {
	cases := []struct {
		user, host sql.NullString
		want       string
	}{
		{nullStr("u"), nullStr("h"), "u@h"},
		{nullStr("u"), sql.NullString{}, "u"},
		{sql.NullString{}, nullStr("h"), "h"},
		{sql.NullString{}, sql.NullString{}, ""},
		{nullStr(""), nullStr(""), ""},
	}
	for _, c := range cases {
		if got := joinUserHost(c.user, c.host); got != c.want {
			t.Errorf("joinUserHost(%v,%v) = %q, want %q", c.user, c.host, got, c.want)
		}
	}
}

// ---------- Fetch 参数校验（无需真实数据库） ----------

func TestFetchParamValidation(t *testing.T) {
	c := New()
	if _, _, err := c.Fetch(context.Background(), database.ConnectionConfig{}, "", 0); err == nil {
		t.Error("batchLimit<=0 应返回错误")
	}
	if _, _, err := c.Fetch(context.Background(), database.ConnectionConfig{}, "not-a-time", 10); err == nil {
		t.Error("非法游标应返回错误")
	}
	if c.Type() != database.TypeTiDB {
		t.Errorf("Type() = %q, want TiDB", c.Type())
	}
}

// ---------- 建连 ----------

func TestBuildDSN(t *testing.T) {
	dsn := buildDSN("127.0.0.1", 4000, "root", "pass", "", 0, nil)
	for _, want := range []string{
		"root:pass@tcp(127.0.0.1:4000)",
		"timeout=3s", // 默认拨号超时
	} {
		if !strings.Contains(dsn, want) {
			t.Errorf("DSN 缺少 %q: %s", want, dsn)
		}
	}
	dsn = buildDSN("h", 1, "u", "p", "db", 2*time.Second, map[string]string{"time_zone": "'+08:00'"})
	if !strings.Contains(dsn, "timeout=2s") || !strings.Contains(dsn, "time_zone") {
		t.Errorf("DSN 覆盖参数未生效: %s", dsn)
	}
}

func nullStr(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }

// ---------- 环境变量门控的真实采集测试 ----------

// TestFetchRealTiDB 需要真实 TiDB 实例（本环境无 TiDB，未设置时跳过）。
// 与 MySQL 门控测试约定分离，使用独立的 GORDS_TEST_TIDB_DSN。
func TestFetchRealTiDB(t *testing.T) {
	dsn := os.Getenv("GORDS_TEST_TIDB_DSN")
	if dsn == "" {
		t.Skip("SKIP: 环境变量 GORDS_TEST_TIDB_DSN 未设置，本环境无真实 TiDB 实例，跳过真实采集测试")
	}
	parsed, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("解析 GORDS_TEST_TIDB_DSN 失败: %v", err)
	}
	if parsed.Net != "tcp" {
		t.Fatalf("GORDS_TEST_TIDB_DSN 仅支持 tcp 网络，当前: %s", parsed.Net)
	}
	host, portStr, err := net.SplitHostPort(parsed.Addr)
	if err != nil {
		t.Fatalf("解析 DSN 地址失败: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("解析 DSN 端口失败: %v", err)
	}
	cfg := database.ConnectionConfig{
		Host:     host,
		Port:     port,
		User:     parsed.User,
		Password: parsed.Passwd,
		Timeout:  5 * time.Second,
	}

	// 造一条超过 tidb_slow_log_threshold 默认值（300ms）的慢语句
	adminDB, err := sql.Open(driverName, dsn)
	if err != nil {
		t.Fatalf("打开连接失败: %v", err)
	}
	defer adminDB.Close()
	if _, err := adminDB.Exec("SELECT SLEEP(0.4)"); err != nil {
		t.Fatalf("执行 SLEEP 失败: %v", err)
	}

	c := New()
	events, next, err := c.Fetch(context.Background(), cfg, "", 100)
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	var found bool
	for i := range events {
		if strings.Contains(events[i].SQLText, "SLEEP(0.4)") &&
			events[i].DurationUS >= 400_000 && events[i].DurationUS <= 700_000 {
			found = true
		}
	}
	if !found {
		t.Fatalf("应采集到 SLEEP(0.4) 慢语句，共 %d 条事件（游标 %q）", len(events), next)
	}
	if next == "" {
		t.Error("有事件时游标应推进")
	}
}
