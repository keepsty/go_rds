package doris

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/slowquery/collect"
	"github.com/keepsty/go_rds/internal/slowquery/models"
)

// 编译期断言：满足 collect.Collector 契约。
var _ collect.Collector = (*Collector)(nil)

func TestType(t *testing.T) {
	if got := New().Type(); got != database.TypeDoris {
		t.Fatalf("Type() = %q, want %q", got, database.TypeDoris)
	}
}

func TestBuildQuerySQL(t *testing.T) {
	for _, col := range []string{
		"query_id", "time", "client_ip", "user", "db", "state", "error_message",
		"query_time", "scan_rows", "return_rows", "stmt",
	} {
		if !strings.Contains(buildQuerySQL(time.Time{}, 1000, 500), col) {
			t.Errorf("SQL missing column %q", col)
		}
	}
	if strings.Contains(buildQuerySQL(time.Time{}, 1000, 500), "exception") {
		t.Error("audit_log has no exception column (branch-2.1 AUDIT_SCHEMA)")
	}

	base := []string{
		"FROM __internal_schema.audit_log",
		"WHERE query_time >= 1000", // 单位毫秒，与源端列一致
		"ORDER BY time, query_id",
		"LIMIT 500",
	}
	sqlText := buildQuerySQL(time.Time{}, 1000, 500)
	for _, want := range base {
		if !strings.Contains(sqlText, want) {
			t.Errorf("SQL missing %q:\n%s", want, sqlText)
		}
	}
	if strings.Contains(sqlText, " AND time >= ") {
		t.Errorf("first fetch should have no time bound:\n%s", sqlText)
	}

	// 带游标：闭区间下界（游标可回溯：任意历史游标均可通过 WHERE 下界表达）
	curTS := time.Date(2024, 6, 1, 12, 30, 45, 123_000_000, time.Local)
	sqlText = buildQuerySQL(curTS, 1000, 500)
	if !strings.Contains(sqlText, "AND time >= '2024-06-01 12:30:45.123'") {
		t.Errorf("SQL missing cursor bound:\n%s", sqlText)
	}

	// 自定义阈值与条数透传
	sqlText = buildQuerySQL(time.Time{}, 3000, 100)
	for _, want := range []string{"WHERE query_time >= 3000", "LIMIT 100"} {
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

	// 编码 → 解码往返（毫秒精度）
	origin := time.Date(2024, 6, 1, 12, 30, 45, 123_000_000, time.Local)
	ts, err = parseCursor(formatCursor(origin))
	if err != nil {
		t.Fatalf("parseCursor: %v", err)
	}
	if !ts.Equal(origin) {
		t.Fatalf("round trip = %v, want %v", ts, origin)
	}

	// 兼容秒精度旧格式（人工回溯补写游标）
	ts, err = parseCursor("2024-06-01 12:30:45")
	if err != nil {
		t.Fatalf("parseCursor(sec): %v", err)
	}
	if got := formatCursor(ts); got != "2024-06-01 12:30:45.000" {
		t.Fatalf("sec cursor canonicalized to %q", got)
	}

	// 游标损坏：报错而非静默重置（避免大面积漏采）
	if _, err := parseCursor("2024-06-01T12:30:45.123"); err == nil {
		t.Fatal("parseCursor(invalid) should return error")
	}
}

func TestMapRow(t *testing.T) {
	const instanceID = 42
	startTS := time.Date(2024, 6, 1, 12, 30, 45, 123_000_000, time.Local)
	full := []sql.RawBytes{
		[]byte("8f14e45f-query"),                    // query_id
		[]byte("2024-06-01 12:30:45.123"),           // time（DatetimeV2(3)）
		[]byte("10.1.2.3"),                          // client_ip
		[]byte("analyst"),                           // user
		[]byte("db1"),                               // db
		[]byte("ERR"),                               // state
		[]byte("Unexpected exception: backend EOF"), // error_message
		[]byte("2500"),                              // query_time（毫秒）
		[]byte("100000"),                            // scan_rows
		[]byte("42"),                                // return_rows
		[]byte("SELECT count() FROM db1.tbl1"),      // stmt（SQL 原文）
	}

	raw, ok := mapRow(instanceID, full)
	if !ok {
		t.Fatal("mapRow(full) should be ok")
	}
	if raw.DBType != string(database.TypeDoris) {
		t.Errorf("DBType = %q", raw.DBType)
	}
	if raw.InstanceID != instanceID {
		t.Errorf("InstanceID = %d, want %d（幂等键组成部分，不得为 0）", raw.InstanceID, instanceID)
	}
	if raw.DBName != "db1" || raw.SQLText != "SELECT count() FROM db1.tbl1" {
		t.Errorf("unexpected fields: %+v", raw)
	}
	if raw.UserHost != "analyst@10.1.2.3" {
		t.Errorf("UserHost = %q, want analyst@10.1.2.3", raw.UserHost)
	}
	if raw.DurationUS != 2_500_000 { // query_time 2500ms → 2,500,000us
		t.Errorf("DurationUS = %d, want 2500000", raw.DurationUS)
	}
	if raw.ScanRows != 100_000 || raw.ReturnRows != 42 {
		t.Errorf("ScanRows/ReturnRows = %d/%d", raw.ScanRows, raw.ReturnRows)
	}
	if raw.ErrMsg != "Unexpected exception: backend EOF" {
		t.Errorf("ErrMsg = %q", raw.ErrMsg)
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

	// time 缺失/非法 → 跳过（复制底层数组，避免污染 full）
	noTime := append([]sql.RawBytes(nil), full...)
	noTime[1] = []byte("")
	if _, ok := mapRow(instanceID, noTime); ok {
		t.Error("row without time should be skipped")
	}
	badTime := append([]sql.RawBytes(nil), full...)
	badTime[1] = []byte("not-a-time")
	if _, ok := mapRow(instanceID, badTime); ok {
		t.Error("row with unparseable time should be skipped")
	}

	// 数值列 NULL（空串）→ ParseUint64 ok=false → 保留 0（缺失语义）
	zeroNums := append([]sql.RawBytes(nil), full...)
	zeroNums[7] = []byte("")
	zeroNums[8] = []byte("abc")
	zeroNums[5] = []byte("OK") // state
	zeroNums[6] = []byte("")   // error_message
	raw, ok = mapRow(instanceID, zeroNums)
	if !ok {
		t.Fatal("mapRow should still be ok with bad numerics")
	}
	if raw.DurationUS != 0 || raw.ScanRows != 0 || raw.ReturnRows != 42 {
		t.Errorf("unexpected zero semantics: %+v", raw)
	}
	if raw.ErrMsg != "" {
		t.Errorf("ErrMsg of OK row should be empty, got %q", raw.ErrMsg)
	}
}

func TestErrMsg(t *testing.T) {
	cases := []struct {
		state, msg, want string
	}{
		{"OK", "", ""},          // 成功行留空
		{"OK", "boom", "boom"},  // 明细优先
		{"ERR", "", "ERR"},      // state 兜底
		{"ok", "", ""},          // 大小写不敏感
		{"ERR", "boom", "boom"}, // 明细优先于 state
		{"", "", ""},            // 双缺失留空
	}
	for _, c := range cases {
		if got := errMsg(c.state, c.msg); got != c.want {
			t.Errorf("errMsg(%q, %q) = %q, want %q", c.state, c.msg, got, c.want)
		}
	}
}

// fakeEvents 构造仅含 QueryStartTS 的事件列表（nextCursor 只消费该字段）。
func fakeEvents(ts time.Time) []models.SlowQuery {
	return []models.SlowQuery{{QueryStartTS: ts}}
}

func TestNextCursorMonotonic(t *testing.T) {
	curTS := time.Date(2024, 6, 1, 0, 0, 0, 0, time.Local)
	older := time.Date(2024, 5, 31, 23, 0, 0, 0, time.Local)
	newer := time.Date(2024, 6, 1, 8, 0, 0, 123_000_000, time.Local)

	// 空批：游标原样保持
	if got := nextCursor("2024-06-01 00:00:00.000", curTS, nil); got != "2024-06-01 00:00:00.000" {
		t.Errorf("empty batch cursor = %q", got)
	}
	// 本批最大时间不晚于游标：不回退（单调）
	if got := nextCursor("2024-06-01 00:00:00.000", curTS, fakeEvents(older)); got != "2024-06-01 00:00:00.000" {
		t.Errorf("cursor must not regress, got %q", got)
	}
	// 本批最大时间晚于游标：推进
	if got := nextCursor("", time.Time{}, fakeEvents(newer)); got != "2024-06-01 08:00:00.123" {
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

func TestBuildDSN(t *testing.T) {
	cfg := database.ConnectionConfig{
		Host:     "127.0.0.1",
		Port:     9030,
		User:     "root",
		Password: "p@ss:word",
		Schema:   "internal",
		Timeout:  0,
	}
	dsn := buildDSN(cfg)

	parsed, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("ParseDSN(%q): %v", dsn, err)
	}
	if parsed.Net != "tcp" || parsed.Addr != "127.0.0.1:9030" {
		t.Errorf("addr = %s/%s", parsed.Net, parsed.Addr)
	}
	if parsed.User != "root" || parsed.Passwd != "p@ss:word" {
		t.Errorf("credentials mismatch: %q", parsed.User)
	}
	if parsed.DBName != "internal" {
		t.Errorf("DBName = %q", parsed.DBName)
	}
	if !parsed.AllowNativePasswords {
		t.Error("AllowNativePasswords should be true")
	}
	if parsed.Timeout != dialTimeout {
		t.Errorf("Timeout = %v, want %v", parsed.Timeout, dialTimeout)
	}

	// cfg.Timeout > 0 覆盖默认值；SessionParams 透传
	cfg.Timeout = 5 * time.Second
	cfg.SessionParams = map[string]string{"sql_mode": "STRICT"}
	parsed, err = mysql.ParseDSN(buildDSN(cfg))
	if err != nil {
		t.Fatalf("ParseDSN: %v", err)
	}
	if parsed.Timeout != 5*time.Second {
		t.Errorf("Timeout override = %v", parsed.Timeout)
	}
	if parsed.Params["sql_mode"] != "STRICT" {
		t.Errorf("SessionParams passthrough = %v", parsed.Params)
	}
}

// ---- Fetch 离线测试：伪 MySQL 驱动经 driverName seam 注入 ----

// fakeDriverName 伪驱动注册名（database/sql 注册是全局的，init 一次性注册，
// 行集状态通过 fakeState 每用例切换）。
const fakeDriverName = "gords-test-fake-mysql"

var fakeState struct {
	mu       sync.Mutex
	rows     [][]sql.RawBytes
	queryErr error
	gotQuery string
	closed   bool
	onNext   func() // 每次 Next 调用的钩子（供 ctx 取消测试在迭代中途触发）
}

func init() {
	sql.Register(fakeDriverName, &fakeDriver{})
}

type fakeDriver struct{}

func (d *fakeDriver) Open(dsn string) (driver.Conn, error) {
	return &fakeDBConn{}, nil
}

// fakeDBConn 实现连接与查询路径（Fetch 仅走 QueryContext + Close）。
type fakeDBConn struct{}

func (c *fakeDBConn) Prepare(query string) (driver.Stmt, error) {
	return nil, errors.New("not implemented")
}
func (c *fakeDBConn) Close() error {
	fakeState.mu.Lock()
	fakeState.closed = true
	fakeState.mu.Unlock()
	return nil
}
func (c *fakeDBConn) Begin() (driver.Tx, error) { return nil, errors.New("not implemented") }

// QueryContext 返回预置行集，捕获下发 SQL 供断言。
func (c *fakeDBConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	fakeState.mu.Lock()
	fakeState.gotQuery = query
	queryErr := fakeState.queryErr
	fakeState.mu.Unlock()
	if queryErr != nil {
		return nil, queryErr
	}
	return &fakeDriverRows{}, nil
}

// fakeDriverRows 伪结果行集（实现 database/sql/driver.Rows）。
type fakeDriverRows struct {
	pos int
}

// fakeColumns 与查询列序一致：database/sql 依 Columns() 长度分配 Scan 缓冲。
func (r *fakeDriverRows) Columns() []string {
	return []string{
		"query_id", "time", "client_ip", "user", "db", "state", "error_message",
		"query_time", "scan_rows", "return_rows", "stmt",
	}
}
func (r *fakeDriverRows) Close() error { return nil }

func (r *fakeDriverRows) Next(dest []driver.Value) error {
	fakeState.mu.Lock()
	onNext := fakeState.onNext
	rows := fakeState.rows
	fakeState.mu.Unlock()
	if onNext != nil {
		onNext()
	}
	if r.pos >= len(rows) {
		return io.EOF
	}
	row := rows[r.pos]
	r.pos++
	for i := range dest {
		if row[i] == nil {
			dest[i] = nil // NULL
		} else {
			dest[i] = string(row[i]) // 统一字符串化，与真驱动 RawBytes 行为一致
		}
	}
	return nil
}

// withFakeDriver 切换 driverName seam 到伪驱动并重置伪状态。
func withFakeDriver(t *testing.T) {
	t.Helper()
	orig := driverName
	t.Cleanup(func() { driverName = orig })
	driverName = fakeDriverName
	fakeState.mu.Lock()
	fakeState.rows = nil
	fakeState.queryErr = nil
	fakeState.gotQuery = ""
	fakeState.closed = false
	fakeState.onNext = nil
	fakeState.mu.Unlock()
}

// TestFetchOffline Fetch 主循环离线覆盖（driverName seam 注入伪驱动行集）。
func TestFetchOffline(t *testing.T) {
	cfg := database.ConnectionConfig{InstanceID: 7, Host: "fake", Port: 9030}

	mkRow := func(ts, stmt, queryID string) []sql.RawBytes {
		return []sql.RawBytes{
			[]byte(queryID),    // query_id
			[]byte(ts),         // time
			[]byte("10.1.2.3"), // client_ip
			[]byte("analyst"),  // user
			[]byte("db1"),      // db
			[]byte("OK"),       // state
			[]byte(""),         // error_message
			[]byte("2500"),     // query_time（毫秒）
			[]byte("100000"),   // scan_rows
			[]byte("42"),       // return_rows
			[]byte(stmt),       // stmt
		}
	}

	t.Run("正常行_事件标准化且游标推进_实例ID回填", func(t *testing.T) {
		withFakeDriver(t)
		fakeState.rows = [][]sql.RawBytes{
			mkRow("2024-06-01 08:00:00.000", "SELECT 1", "q-1"),
			mkRow("2024-06-01 12:30:45.123", "SELECT 2", "q-2"),
		}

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
		if events[0].UserHost != "analyst@10.1.2.3" {
			t.Errorf("UserHost = %q", events[0].UserHost)
		}
		if next != "2024-06-01 12:30:45.123" {
			t.Errorf("nextCursor = %q, 期望本批最大时间", next)
		}
		if !strings.Contains(fakeState.gotQuery, "FROM __internal_schema.audit_log") {
			t.Errorf("下发 SQL 不符: %q", fakeState.gotQuery)
		}
	})

	t.Run("QueryStartTS全缺失_空批且游标保持", func(t *testing.T) {
		withFakeDriver(t)
		fakeState.rows = [][]sql.RawBytes{
			mkRow("", "SELECT 1", "q-1"),
			mkRow("not-a-time", "SELECT 2", "q-2"),
		}

		events, next, err := New().Fetch(context.Background(), cfg, "2024-01-01 00:00:00.000", 100)
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if len(events) != 0 {
			t.Fatalf("期望 0 条事件，得到 %d 条", len(events))
		}
		if next != "2024-01-01 00:00:00.000" {
			t.Errorf("游标应保持原值，得到 %q", next)
		}
	})

	t.Run("ctx取消中途终止_报错", func(t *testing.T) {
		withFakeDriver(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fakeState.rows = [][]sql.RawBytes{
			mkRow("2024-06-01 08:00:00.000", "SELECT 1", "q-1"),
			mkRow("2024-06-01 12:30:45.123", "SELECT 2", "q-2"),
		}
		fakeState.onNext = cancel // 首次 Next 即取消，主循环 ctx.Err() 应中断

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
		withFakeDriver(t)
		fakeState.queryErr = errors.New("Table '__internal_schema.audit_log' doesn't exist")

		_, next, err := New().Fetch(context.Background(), cfg, "", 100)
		if err == nil || !strings.Contains(err.Error(), "doris collector query") {
			t.Fatalf("查询失败应 wrap 报错: %v", err)
		}
		// 版本提示随错误一起返回（运维在 Doris 2.0 上可直接定位根因）
		if !strings.Contains(err.Error(), "Doris >= 2.1") {
			t.Errorf("错误应带版本提示: %v", err)
		}
		if next != "" {
			t.Errorf("失败时游标应为空串，得到 %q", next)
		}
	})

	t.Run("用后即关", func(t *testing.T) {
		withFakeDriver(t)
		fakeState.rows = [][]sql.RawBytes{
			mkRow("2024-06-01 08:00:00.000", "SELECT 1", "q-1"),
		}

		if _, _, err := New().Fetch(context.Background(), cfg, "", 100); err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		fakeState.mu.Lock()
		closed := fakeState.closed
		fakeState.mu.Unlock()
		if !closed {
			t.Fatal("Fetch 结束后连接应被关闭（无状态用后即关约定）")
		}
	})
}

// TestFetchGate 真库门控测试：设置 GORDS_TEST_DORIS_DSN（MySQL DSN 格式，
// 如 root:pass@tcp(127.0.0.1:9030)/internal）后运行；未设置时跳过
// （本机无实例，离线覆盖为主）。
func TestFetchGate(t *testing.T) {
	dsn := os.Getenv("GORDS_TEST_DORIS_DSN")
	if dsn == "" {
		t.Skip("GORDS_TEST_DORIS_DSN not set")
	}

	parsed, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("ParseDSN: %v", err)
	}
	host, port, err := net.SplitHostPort(parsed.Addr) // IPv6 兼容
	if err != nil {
		t.Fatalf("bad addr %q: %v", parsed.Addr, err)
	}
	portNum, err := strconv.Atoi(port)
	if err != nil {
		t.Fatalf("bad port %q: %v", port, err)
	}
	cfg := database.ConnectionConfig{
		Host:     host,
		Port:     portNum,
		User:     parsed.User,
		Password: parsed.Passwd,
		Schema:   parsed.DBName,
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
	if cursor != "" && !strings.Contains(cursor, ".") {
		t.Errorf("cursor %q not in expected ms-precision format", cursor)
	}
}
