package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/slowquery/collect"
	"github.com/keepsty/go_rds/internal/slowquery/models"
)

// 编译期断言：满足 collect.Collector 契约。
var _ collect.Collector = (*Collector)(nil)

func TestType(t *testing.T) {
	if got := New().Type(); got != database.TypeClickHouse {
		t.Fatalf("Type() = %q, want %q", got, database.TypeClickHouse)
	}
}

func TestBuildQuerySQL(t *testing.T) {
	base := []string{
		"FROM system.query_log",
		"WHERE type = 'QueryFinish'",
		"AND query_duration_ms >= 1000",
		"ORDER BY query_start_time, query_id",
		"LIMIT 500",
	}
	for _, col := range []string{
		"toString(query_start_time)", "query", "toString(query_duration_ms)",
		"toString(read_rows)", "toString(result_rows)", "user",
		"client_hostname", "toString(databases[1])", "query_id", "exception",
	} {
		if !strings.Contains(buildQuerySQL(time.Time{}, 1000, 500), col) {
			t.Errorf("SQL missing column %q", col)
		}
	}

	// 首次采集（无游标）：不追加时间下界与分区裁剪
	sqlText := buildQuerySQL(time.Time{}, 1000, 500)
	for _, want := range base {
		if !strings.Contains(sqlText, want) {
			t.Errorf("SQL missing %q:\n%s", want, sqlText)
		}
	}
	if strings.Contains(sqlText, "toDateTime(") || strings.Contains(sqlText, "toDate(") {
		t.Errorf("first fetch should have no time bound:\n%s", sqlText)
	}

	// 带游标：闭区间下界 + event_date 分区裁剪（游标可回溯：任意历史游标
	// 均可通过 WHERE 下界表达）
	curTS := time.Date(2024, 6, 1, 12, 30, 45, 0, time.Local)
	sqlText = buildQuerySQL(curTS, 1000, 500)
	for _, want := range []string{
		"AND query_start_time >= toDateTime('2024-06-01 12:30:45')",
		"AND event_date >= toDate('2024-06-01')",
	} {
		if !strings.Contains(sqlText, want) {
			t.Errorf("SQL missing %q:\n%s", want, sqlText)
		}
	}

	// 自定义阈值与条数透传
	sqlText = buildQuerySQL(time.Time{}, 3000, 100)
	for _, want := range []string{"AND query_duration_ms >= 3000", "LIMIT 100"} {
		if !strings.Contains(sqlText, want) {
			t.Errorf("SQL missing %q:\n%s", want, sqlText)
		}
	}
}

func TestCursorRoundTrip(t *testing.T) {
	// 空串 = 首次采集
	ts, err := parseCursor("")
	if err != nil || !ts.IsZero() {
		t.Fatalf("parseCursor(\"\") = %v, %v; want zero, nil", ts, err)
	}

	// 编码 → 解码往返（秒精度截断）
	origin := time.Date(2024, 6, 1, 12, 30, 45, 500_000_000, time.Local)
	ts, err = parseCursor(formatCursor(origin))
	if err != nil {
		t.Fatalf("parseCursor: %v", err)
	}
	if got, want := ts.Format(cursorLayout), "2024-06-01 12:30:45"; got != want {
		t.Fatalf("round trip = %q, want %q", got, want)
	}

	// 游标损坏：报错而非静默重置（避免大面积漏采）
	if _, err := parseCursor("2024-06-01T12:30:45Z"); err == nil {
		t.Fatal("parseCursor(invalid) should return error")
	}
}

func TestMapRow(t *testing.T) {
	const instanceID = 42
	startTS := time.Date(2024, 6, 1, 12, 30, 45, 0, time.Local)
	full := []sql.NullString{
		{String: "2024-06-01 12:30:45", Valid: true},
		{String: "SELECT count() FROM db1.tbl1", Valid: true},
		{String: "2500", Valid: true},
		{String: "100000", Valid: true},
		{String: "42", Valid: true},
		{String: "analyst", Valid: true},
		{String: "app-server-1", Valid: true}, // client_hostname
		{String: "db1", Valid: true},
		{String: "8f14e45f-query", Valid: true},
		{String: "", Valid: false}, // exception：QueryFinish 行正常为 NULL/空
	}

	raw, ok := mapRow(instanceID, full)
	if !ok {
		t.Fatal("mapRow(full) should be ok")
	}
	if raw.DBType != string(database.TypeClickHouse) {
		t.Errorf("DBType = %q", raw.DBType)
	}
	if raw.InstanceID != instanceID {
		t.Errorf("InstanceID = %d, want %d（幂等键组成部分，不得为 0）", raw.InstanceID, instanceID)
	}
	if raw.DBName != "db1" || raw.SQLText != "SELECT count() FROM db1.tbl1" {
		t.Errorf("unexpected fields: %+v", raw)
	}
	if raw.UserHost != "analyst@app-server-1" {
		t.Errorf("UserHost = %q, want analyst@app-server-1", raw.UserHost)
	}
	if raw.DurationUS != 2_500_000 { // query_duration_ms 2500ms → 2,500,000us
		t.Errorf("DurationUS = %d, want 2500000", raw.DurationUS)
	}
	if raw.ScanRows != 100_000 || raw.ReturnRows != 42 {
		t.Errorf("ScanRows/ReturnRows = %d/%d", raw.ScanRows, raw.ReturnRows)
	}
	if raw.Source != sourceName || raw.SourceID != "8f14e45f-query" {
		t.Errorf("Source/SourceID = %q/%q", raw.Source, raw.SourceID)
	}
	if !raw.QueryStart.Equal(startTS) {
		t.Errorf("QueryStart = %v, want %v", raw.QueryStart, startTS)
	}

	// Normalize 集成：FirstSeenTS 为秒级 Unix 时间戳
	ev := collect.Normalize(raw)
	if ev.InstanceID != instanceID || ev.FirstSeenTS != startTS.Unix() {
		t.Errorf("Normalize: InstanceID=%d FirstSeenTS=%d, want %d/%d",
			ev.InstanceID, ev.FirstSeenTS, instanceID, startTS.Unix())
	}
	if ev.Fingerprint == "" {
		t.Error("Fingerprint should be computed")
	}

	// start_time 缺失/非法 → 跳过（注意复制底层数组，避免污染 full）
	noTime := append([]sql.NullString(nil), full...)
	noTime[0] = sql.NullString{}
	if _, ok := mapRow(instanceID, noTime); ok {
		t.Error("row without start_time should be skipped")
	}
	badTime := append([]sql.NullString(nil), full...)
	badTime[0] = sql.NullString{String: "not-a-time", Valid: true}
	if _, ok := mapRow(instanceID, badTime); ok {
		t.Error("row with unparseable start_time should be skipped")
	}

	// 数值列 NULL/非法 → ParseUint64 ok=false → 保留 0（缺失语义）
	zeroNums := append([]sql.NullString(nil), full...)
	zeroNums[2] = sql.NullString{}
	zeroNums[3] = sql.NullString{String: "abc", Valid: true}
	raw, ok = mapRow(instanceID, zeroNums)
	if !ok {
		t.Fatal("mapRow should still be ok with bad numerics")
	}
	if raw.DurationUS != 0 || raw.ScanRows != 0 || raw.ReturnRows != 42 {
		t.Errorf("unexpected zero semantics: %+v", raw)
	}
}

// fakeRows 伪行集（实现 driver.Rows），供 Fetch 离线测试注入。
type fakeRows struct {
	rows   [][]sql.NullString
	pos    int
	onNext func() // 每次调用的钩子（供 ctx 取消测试在迭代中途触发）
}

func (f *fakeRows) Next() bool {
	if f.onNext != nil {
		f.onNext()
	}
	if f.pos >= len(f.rows) {
		return false
	}
	f.pos++
	return true
}

func (f *fakeRows) Scan(dest ...any) error {
	row := f.rows[f.pos-1]
	for i, d := range dest {
		p, ok := d.(*sql.NullString)
		if !ok {
			return fmt.Errorf("dest[%d] not *sql.NullString", i)
		}
		*p = row[i]
	}
	return nil
}

func (f *fakeRows) ScanStruct(dest any) error        { return errors.New("not implemented") }
func (f *fakeRows) ColumnTypes() []driver.ColumnType { return nil }
func (f *fakeRows) Totals(dest ...any) error         { return nil }
func (f *fakeRows) Columns() []string                { return nil }
func (f *fakeRows) Close() error                     { return nil }
func (f *fakeRows) Err() error                       { return nil }

// fakeConn 伪连接（实现 driver.Conn），经 openConn seam 注入。
type fakeConn struct {
	rows     driver.Rows
	queryErr error
	pingErr  error
	closed   bool
	gotQuery string
}

func (f *fakeConn) Contributors() []string { return nil }
func (f *fakeConn) ServerVersion() (*driver.ServerVersion, error) {
	return &driver.ServerVersion{}, nil
}
func (f *fakeConn) Select(ctx context.Context, dest any, query string, args ...any) error {
	return errors.New("not implemented")
}
func (f *fakeConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	f.gotQuery = query
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	return f.rows, nil
}
func (f *fakeConn) QueryRow(ctx context.Context, query string, args ...any) driver.Row {
	return nil
}
func (f *fakeConn) PrepareBatch(ctx context.Context, query string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeConn) Exec(ctx context.Context, query string, args ...any) error {
	return errors.New("not implemented")
}
func (f *fakeConn) AsyncInsert(ctx context.Context, query string, wait bool, args ...any) error {
	return errors.New("not implemented")
}
func (f *fakeConn) Ping(ctx context.Context) error { return f.pingErr }
func (f *fakeConn) Stats() driver.Stats            { return driver.Stats{} }
func (f *fakeConn) Close() error                   { f.closed = true; return nil }

// withFakeConn 用伪连接替换 openConn seam，返回伪连接供断言。
func withFakeConn(t *testing.T, fake *fakeConn) *fakeConn {
	t.Helper()
	orig := openConn
	t.Cleanup(func() { openConn = orig })
	openConn = func(*clickhouse.Options) (driver.Conn, error) {
		return fake, nil
	}
	return fake
}

// fakeEvents 构造仅含 QueryStartTS 的事件列表（nextCursor 只消费该字段）。
func fakeEvents(ts time.Time) []models.SlowQuery {
	return []models.SlowQuery{{QueryStartTS: ts}}
}

func TestNextCursorMonotonic(t *testing.T) {
	curTS := time.Date(2024, 6, 1, 0, 0, 0, 0, time.Local)
	older := time.Date(2024, 5, 31, 23, 0, 0, 0, time.Local)
	newer := time.Date(2024, 6, 1, 8, 0, 0, 0, time.Local)

	// 空批：游标原样保持
	if got := nextCursor("2024-06-01 00:00:00", curTS, nil); got != "2024-06-01 00:00:00" {
		t.Errorf("empty batch cursor = %q", got)
	}
	// 本批最大时间不晚于游标：不回退（单调）
	if got := nextCursor("2024-06-01 00:00:00", curTS, fakeEvents(older)); got != "2024-06-01 00:00:00" {
		t.Errorf("cursor must not regress, got %q", got)
	}
	// 本批最大时间晚于游标：推进
	if got := nextCursor("", time.Time{}, fakeEvents(newer)); got != "2024-06-01 08:00:00" {
		t.Errorf("cursor should advance, got %q", got)
	}
}

func TestEffectiveBatchLimit(t *testing.T) {
	if got := effectiveBatchLimit(0); got != defaultBatchLimit {
		t.Errorf("effectiveBatchLimit(0) = %d, want %d", got, defaultBatchLimit)
	}
	if got := effectiveBatchLimit(-3); got != defaultBatchLimit {
		t.Errorf("effectiveBatchLimit(-3) = %d, want %d", got, defaultBatchLimit)
	}
	if got := effectiveBatchLimit(42); got != 42 {
		t.Errorf("effectiveBatchLimit(42) = %d, want 42", got)
	}
}

func TestBuildSettings(t *testing.T) {
	if got := buildSettings(nil); got != nil {
		t.Errorf("buildSettings(nil) = %v, want nil", got)
	}
	if got := buildSettings(map[string]string{}); got != nil {
		t.Errorf("buildSettings(empty) = %v, want nil", got)
	}
	got := buildSettings(map[string]string{"max_execution_time": "10"})
	if got["max_execution_time"] != "10" || len(got) != 1 {
		t.Errorf("buildSettings passthrough = %v", got)
	}
}

// TestFetchOffline Fetch 主循环离线覆盖（openConn seam 注入伪行集）。
func TestFetchOffline(t *testing.T) {
	cfg := database.ConnectionConfig{InstanceID: 7, Host: "fake", Port: 9000}

	mkRow := func(start, query, queryID string) []sql.NullString {
		return []sql.NullString{
			{String: start, Valid: start != ""},
			{String: query, Valid: true},
			{String: "2500", Valid: true},
			{String: "1000", Valid: true},
			{String: "1", Valid: true},
			{String: "analyst", Valid: true},
			{String: "app-server-1", Valid: true},
			{String: "db1", Valid: true},
			{String: queryID, Valid: true},
			{String: "", Valid: false},
		}
	}

	t.Run("正常行_事件标准化且游标推进_实例ID回填", func(t *testing.T) {
		fake := withFakeConn(t, &fakeConn{rows: &fakeRows{rows: [][]sql.NullString{
			mkRow("2024-06-01 08:00:00", "SELECT 1", "q-1"),
			mkRow("2024-06-01 12:30:45", "SELECT 2", "q-2"),
		}}})

		events, next, err := New().Fetch(context.Background(), cfg, "", 100)
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if len(events) != 2 {
			t.Fatalf("期望 2 条事件，得到 %d 条", len(events))
		}
		if events[0].InstanceID != 7 || events[1].InstanceID != 7 {
			t.Errorf("InstanceID 未回填: %d/%d，期望 7/7（幂等键组成部分）",
				events[0].InstanceID, events[1].InstanceID)
		}
		if events[0].SQLText != "SELECT 1" || events[0].SourceID != "q-1" {
			t.Errorf("事件标准化不符: %+v", events[0])
		}
		if next != "2024-06-01 12:30:45" {
			t.Errorf("nextCursor = %q, 期望本批最大时间", next)
		}
		if !strings.Contains(fake.gotQuery, "FROM system.query_log") {
			t.Errorf("下发 SQL 不符: %q", fake.gotQuery)
		}
	})

	t.Run("QueryStartTS全缺失_空批且游标保持", func(t *testing.T) {
		withFakeConn(t, &fakeConn{rows: &fakeRows{rows: [][]sql.NullString{
			mkRow("", "SELECT 1", "q-1"),
			mkRow("not-a-time", "SELECT 2", "q-2"),
		}}})

		events, next, err := New().Fetch(context.Background(), cfg, "2024-01-01 00:00:00", 100)
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if len(events) != 0 {
			t.Fatalf("期望 0 条事件，得到 %d 条", len(events))
		}
		if next != "2024-01-01 00:00:00" {
			t.Errorf("游标应保持原值，得到 %q", next)
		}
	})

	t.Run("ctx取消中途终止_报错", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		withFakeConn(t, &fakeConn{rows: &fakeRows{rows: [][]sql.NullString{
			mkRow("2024-06-01 08:00:00", "SELECT 1", "q-1"),
			mkRow("2024-06-01 12:30:45", "SELECT 2", "q-2"),
		}, onNext: cancel}}) // 首次 Next 即取消，主循环 ctx.Err() 应中断

		events, _, err := New().Fetch(ctx, cfg, "", 100)
		if err == nil {
			t.Fatal("ctx 取消后 Fetch 应报错")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("错误应 wrap context.Canceled: %v", err)
		}
		if len(events) != 0 {
			t.Errorf("中断时不应返回事件，得到 %d 条", len(events))
		}
	})

	t.Run("查询失败_报错且游标不返回", func(t *testing.T) {
		withFakeConn(t, &fakeConn{queryErr: errors.New("boom")})

		_, next, err := New().Fetch(context.Background(), cfg, "", 100)
		if err == nil || !strings.Contains(err.Error(), "clickhouse collector query") {
			t.Fatalf("查询失败应 wrap 报错: %v", err)
		}
		if next != "" {
			t.Errorf("失败时游标应为空串，得到 %q", next)
		}
	})

	t.Run("用后即关", func(t *testing.T) {
		fake := withFakeConn(t, &fakeConn{rows: &fakeRows{rows: [][]sql.NullString{
			mkRow("2024-06-01 08:00:00", "SELECT 1", "q-1"),
		}}})

		if _, _, err := New().Fetch(context.Background(), cfg, "", 100); err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if !fake.closed {
			t.Fatal("Fetch 结束后连接应被关闭（无状态用后即关约定）")
		}
	})
}

// TestFetchGate 真库门控测试：设置 GORDS_TEST_CLICKHOUSE_DSN（clickhouse-go
// DSN 格式，如 clickhouse://127.0.0.1:9000?username=default&password=&database=default）
// 后运行；未设置时跳过（本机无实例，离线覆盖为主）。
func TestFetchGate(t *testing.T) {
	dsn := os.Getenv("GORDS_TEST_CLICKHOUSE_DSN")
	if dsn == "" {
		t.Skip("GORDS_TEST_CLICKHOUSE_DSN not set")
	}

	opts, err := clickhouse.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("ParseDSN: %v", err)
	}
	host, port, err := net.SplitHostPort(opts.Addr[0]) // IPv6 兼容
	if err != nil {
		t.Fatalf("bad addr %q: %v", opts.Addr[0], err)
	}
	portNum, err := strconv.Atoi(port)
	if err != nil {
		t.Fatalf("bad port %q: %v", port, err)
	}
	cfg := database.ConnectionConfig{
		Host:     host,
		Port:     portNum,
		User:     opts.Auth.Username,
		Password: opts.Auth.Password,
		Schema:   opts.Auth.Database,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	events, cursor, err := New().Fetch(ctx, cfg, "", 10)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(events) == 0 {
		t.Log("no slow queries found; empty result is acceptable")
	}
	if cursor != "" && !strings.Contains(cursor, " ") {
		t.Errorf("cursor %q not in expected format", cursor)
	}
}
