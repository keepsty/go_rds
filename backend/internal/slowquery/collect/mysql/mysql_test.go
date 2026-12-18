package mysql

import (
	"context"
	"database/sql"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/slowquery/collect"
	"github.com/keepsty/go_rds/internal/slowquery/models"
)

// ---------- 时间基准换算纯函数 ----------

func TestParseDecimalToUS(t *testing.T) {
	cases := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"1797618482.785130", 1797618482785130, false},
		{"1797618482", 1797618482000000, false},
		{"1797618482.5", 1797618482500000, false},
		{"0.000001", 1, false},
		{" 100.2 ", 100200000, false},
		{"", 0, true},
		{"abc", 0, true},
		{"1.2.3", 0, true},
	}
	for _, c := range cases {
		got, err := parseDecimalToUS(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseDecimalToUS(%q) 应返回错误", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseDecimalToUS(%q) 意外错误: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseDecimalToUS(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestServerStartWallUS(t *testing.T) {
	now := int64(1797618482785130)
	uptime := uint64(68959)
	// now - uptime 秒
	want := now - int64(uptime)*1_000_000
	if got := serverStartWallUS(now, uptime); got != want {
		t.Errorf("serverStartWallUS = %d, want %d", got, want)
	}
}

func TestPicoToWallUS(t *testing.T) {
	// 实测样本：uptime≈68890.62s 时 SLEEP 语句的 TIMER_START
	serverStart := int64(100_000_000)
	pico := uint64(68_890_619_637_590_000)
	// 68890619637590000 / 1e6 = 68890619637（向下取整，微秒）
	want := serverStart + 68_890_619_637
	if got := picoToWallUS(serverStart, pico); got != want {
		t.Errorf("picoToWallUS = %d, want %d", got, want)
	}
}

// ---------- 游标编解码 ----------

func TestCursorRoundtrip(t *testing.T) {
	cases := []struct {
		startUS  int64
		pico     uint64
		threadID uint64
		eventID  uint64
	}{
		{1797619192744185, 68890619637000000, 61, 42},
		{0, 0, 1, 1},
		// 非微秒对齐的原始皮秒值（桶取整已移除，必须原样往返）
		{1797619192744185, 68890619637590123, 61, 42},
		{math.MaxInt64, math.MaxUint64, math.MaxUint64, math.MaxUint64},
	}
	for _, c := range cases {
		cur := formatCursor(c.startUS, c.pico, c.threadID, c.eventID)
		s, pico, tid, id, err := parseCursor(cur)
		if err != nil {
			t.Fatalf("parseCursor(%q) 意外错误: %v", cur, err)
		}
		if s != c.startUS || pico != c.pico || tid != c.threadID || id != c.eventID {
			t.Errorf("游标往返不一致: %q -> (%d,%d,%d,%d), want (%d,%d,%d,%d)",
				cur, s, pico, tid, id, c.startUS, c.pico, c.threadID, c.eventID)
		}
	}
}

func TestParseCursorInvalid(t *testing.T) {
	for _, cur := range []string{
		"", "abc", "1", "1:2", "1:2:3", // 段数不足/非数字
		"1:2:3:", ":2:3:4", "a:2:3:4", "-1:2:3:4", // 启动微秒非法
		"100:abc:3:4", "100:2:x:4", "100:2:3:x", // 皮秒桶/THREAD_ID/EVENT_ID 非法
	} {
		if _, _, _, _, err := parseCursor(cur); err == nil {
			t.Errorf("parseCursor(%q) 应返回错误", cur)
		}
	}
}

func TestDecodeCursor(t *testing.T) {
	// 采集时的启动时刻估算（含量化噪声基准）
	startUS := int64(1_797_600_000_000_000)
	uptimeSec := uint64(70_000)

	// 同一运行期：估算值偏差在噪声容忍内，皮秒桶在可达范围内
	cur := formatCursor(startUS+500_000, 68_890_619_637_000_000, 7, 42)
	cutoff, lastThreadID, lastID, strict, err := decodeCursor(cur, startUS+800_000, uptimeSec+1)
	if err != nil {
		t.Fatalf("decodeCursor 意外错误: %v", err)
	}
	if !strict || cutoff != 68_890_619_637_000_000 || lastThreadID != 7 || lastID != 42 {
		t.Errorf("同运行期应为严格增量: (%d,%d,%d,%v)", cutoff, lastThreadID, lastID, strict)
	}

	// 服务器重启：启动时刻估算偏差远超容忍
	_, _, _, strict, err = decodeCursor(cur, startUS+100*1_000_000, 10)
	if err != nil || strict {
		t.Errorf("重启场景应退化为按回看窗口重采（strict=false）: (%v,%v)", strict, err)
	}

	// 防御：皮秒桶超出本次运行可达范围（uptime 只有 10s）→ 视为重启
	_, _, _, strict, err = decodeCursor(cur, startUS, 10)
	if err != nil || strict {
		t.Errorf("皮秒桶超范围应视为重启: (%v,%v)", strict, err)
	}

	// 非法格式
	if _, _, _, _, err := decodeCursor("bad", startUS, uptimeSec); err == nil {
		t.Error("非法游标应返回错误")
	}
}

func TestLookbackCutoffPico(t *testing.T) {
	// uptime > 回看窗口：窗口起点秒数 → 皮秒
	if got := lookbackCutoffPico(700, 600); got != 100*1_000_000_000_000 {
		t.Errorf("lookbackCutoffPico(700,600) = %d, want 1e14", got)
	}
	// uptime < 窗口（刚重启）：全采
	if got := lookbackCutoffPico(100, 600); got != 0 {
		t.Errorf("lookbackCutoffPico(100,600) = %d, want 0", got)
	}
	// 溢出饱和（连续运行超 213 天的源端固有缺陷）
	if got := lookbackCutoffPico(math.MaxUint64, 0); got != math.MaxUint64 {
		t.Errorf("溢出路径应饱和为 MaxUint64, got %d", got)
	}
}

// ---------- SQL 构造 ----------

func TestBuildFetchSQL(t *testing.T) {
	strict := buildFetchSQL(true)
	for _, want := range []string{
		"performance_schema.events_statements_history_long",
		"TIMER_WAIT >= ?",
		"TIMER_START > ?",
		"TIMER_START = ?",
		"THREAD_ID > ?",
		"EVENT_ID > ?",
		"ORDER BY TIMER_START, THREAD_ID, EVENT_ID",
		"LIMIT ?",
	} {
		if !strings.Contains(strict, want) {
			t.Errorf("增量 SQL 缺少 %q:\n%s", want, strict)
		}
	}
	// 过滤键必须与 ORDER BY 键同构（原始 TIMER_START），不得做微秒桶取整
	//（桶过滤在批次边界恰落同桶两行之间时会漏掉桶内 THREAD_ID 更小但
	// 启动更晚的行）。
	if strings.Contains(strict, "DIV") {
		t.Errorf("增量 SQL 不应包含微秒桶取整（DIV）:\n%s", strict)
	}

	first := buildFetchSQL(false)
	if strings.Contains(first, "DIV") || strings.Contains(first, "THREAD_ID >") {
		t.Errorf("首采 SQL 不应包含游标复合条件:\n%s", first)
	}
	for _, want := range []string{
		"TIMER_WAIT >= ?",
		"TIMER_START >= ?",
		"ORDER BY TIMER_START, THREAD_ID, EVENT_ID",
		"LIMIT ?",
	} {
		if !strings.Contains(first, want) {
			t.Errorf("首采 SQL 缺少 %q:\n%s", want, first)
		}
	}
}

// TestStrictFilterSameBucketCrossThread 验证严格增量过滤与 ORDER BY 同构：
// 同一 1µs 桶内跨线程启动顺序与 THREAD_ID 序相反时（E1 启动更早但线程号
// 更大，E2 启动更晚但线程号更小），以 E1 为游标位置继续分页，E2 仍应命中
// 过滤条件——若按微秒桶过滤（历史实现），E2 的桶 == 游标桶且 THREAD_ID
// 更小会被永久漏掉。
func TestStrictFilterSameBucketCrossThread(t *testing.T) {
	startUS := int64(1_797_600_000_000_000)
	uptimeSec := uint64(70_000)

	const bucketPico = uint64(68_890_619_637_000_000) // 1µs 桶基准
	// E1：同桶内启动更早（桶起点 +100 皮秒），线程号更大
	e1Pico, e1Thread, e1Event := bucketPico+100, uint64(200), uint64(4)
	// E2：同桶内启动更晚（桶起点 +900 皮秒），线程号更小
	e2Pico, e2Thread, e2Event := bucketPico+900, uint64(100), uint64(4)

	// 游标取自 E1（批次边界落在 E1 与 E2 之间）
	cur := formatCursor(startUS, e1Pico, e1Thread, e1Event)
	cutoff, lastThreadID, lastEventID, strict, err := decodeCursor(cur, startUS, uptimeSec)
	if err != nil || !strict {
		t.Fatalf("decodeCursor 意外: strict=%v err=%v", strict, err)
	}
	if cutoff != e1Pico {
		t.Fatalf("游标应保存原始皮秒值: got %d, want %d（桶取整为 %d）", cutoff, e1Pico, bucketPico)
	}

	// Go 侧镜像 SQL 复合过滤条件，逐字段对应 buildFetchSQL(true) 的
	// (TIMER_START > ? OR (TIMER_START = ? AND (THREAD_ID > ? OR
	// (THREAD_ID = ? AND EVENT_ID > ?))))
	passes := func(pico, threadID, eventID uint64) bool {
		return pico > cutoff ||
			(pico == cutoff && (threadID > lastThreadID ||
				(threadID == lastThreadID && eventID > lastEventID)))
	}
	if !passes(e2Pico, e2Thread, e2Event) {
		t.Error("同桶跨线程逆序场景：启动更晚的 E2 必须仍被过滤条件命中（原始皮秒语义）")
	}
	// 游标位置本身（已采集的 E1）不应再次命中（严格递增，无重复）
	if passes(e1Pico, e1Thread, e1Event) {
		t.Error("已采集的游标行不应再次命中过滤条件")
	}
}

// ---------- 行映射 ----------

func nullStr(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }

func TestRowToEvent(t *testing.T) {
	serverStart := int64(100_000_000) // 墙钟微秒
	raw, evID, picoStart, ok := rowToEvent(serverStart, 7, 61,
		nullStr("SELECT SLEEP(0.4)"),
		nullStr("68890619637590000"),
		nullStr("122964671000"),
		nullStr("10"),
		nullStr("1"),
		nullStr("db1"),
		nullStr("42"),
		nullStr("0"),
		sql.NullString{},
	)
	if !ok {
		t.Fatal("合法行不应跳过")
	}
	if evID != 42 || picoStart != 68_890_619_637_590_000 {
		t.Errorf("eventID/picoStart = (%d,%d), want (42,68890619637590000)", evID, picoStart)
	}
	// TIMER_WAIT 皮秒 → 微秒：122964671000/1e6 = 122964
	if raw.DurationUS != 122964 {
		t.Errorf("DurationUS = %d, want 122964", raw.DurationUS)
	}
	if raw.ScanRows != 10 || raw.ReturnRows != 1 {
		t.Errorf("ScanRows/ReturnRows = (%d,%d), want (10,1)", raw.ScanRows, raw.ReturnRows)
	}
	if raw.DBName != "db1" || raw.SQLText != "SELECT SLEEP(0.4)" {
		t.Errorf("DBName/SQLText = (%q,%q)", raw.DBName, raw.SQLText)
	}
	if raw.UserHost != "" {
		t.Errorf("UserHost 应留空（源表无该列）, got %q", raw.UserHost)
	}
	if raw.ErrMsg != "" {
		t.Errorf("ErrMsg 应为空, got %q", raw.ErrMsg)
	}
	if raw.Source != source || raw.SourceID != "61:42" {
		t.Errorf("Source/SourceID = (%q,%q)", raw.Source, raw.SourceID)
	}
	if raw.DBType != string(database.TypeMySQL) || raw.InstanceID != 7 {
		t.Errorf("DBType/InstanceID = (%q,%d)", raw.DBType, raw.InstanceID)
	}
	// QueryStartTS = 服务器启动时刻 + TIMER_START/1e6（微秒向下取整）
	wantStart := time.UnixMicro(serverStart + 68_890_619_637)
	if !raw.QueryStart.Equal(wantStart) {
		t.Errorf("QueryStart = %v, want %v", raw.QueryStart, wantStart)
	}
	// Normalize 后 FirstSeenTS 与 QueryStart 一致
	ev := collect.Normalize(raw)
	if ev.FirstSeenTS != wantStart.Unix() {
		t.Errorf("FirstSeenTS = %d, want %d", ev.FirstSeenTS, wantStart.Unix())
	}
}

func TestRowToEventErrorMapping(t *testing.T) {
	raw, _, _, ok := rowToEvent(1, 1, 5,
		nullStr("SELECT * FROM missing"),
		nullStr("1000000"),
		nullStr("500000000"),
		nullStr("0"),
		nullStr("0"),
		sql.NullString{},
		nullStr("99"),
		nullStr("1146"),
		nullStr("Table 'db.t' doesn't exist"),
	)
	if !ok {
		t.Fatal("带错误信息的行不应跳过")
	}
	if raw.ErrMsg != "Table 'db.t' doesn't exist" {
		t.Errorf("ErrMsg = %q", raw.ErrMsg)
	}
	if raw.SourceID != "5:99" {
		t.Errorf("SourceID = %q, want 5:99（THREAD_ID:EVENT_ID）", raw.SourceID)
	}
}

func TestRowToEventSkipRules(t *testing.T) {
	// 各缺失关键信息场景：SQL_TEXT 空 / TIMER_START 缺失或 0 / EVENT_ID 缺失
	skipCases := []struct {
		name string
		row  func() (collect.RawEvent, uint64, uint64, bool)
	}{
		{"SQL_TEXT 为空", func() (collect.RawEvent, uint64, uint64, bool) {
			return rowToEvent(1, 1, 5, sql.NullString{}, nullStr("1000"), nullStr("1"),
				nullStr("0"), nullStr("0"), sql.NullString{}, nullStr("1"), nullStr("0"), sql.NullString{})
		}},
		{"TIMER_START 为 0", func() (collect.RawEvent, uint64, uint64, bool) {
			return rowToEvent(1, 1, 5, nullStr("SELECT 1"), nullStr("0"), nullStr("1"),
				nullStr("0"), nullStr("0"), sql.NullString{}, nullStr("1"), nullStr("0"), sql.NullString{})
		}},
		{"TIMER_START 缺失", func() (collect.RawEvent, uint64, uint64, bool) {
			return rowToEvent(1, 1, 5, nullStr("SELECT 1"), sql.NullString{}, nullStr("1"),
				nullStr("0"), nullStr("0"), sql.NullString{}, nullStr("1"), nullStr("0"), sql.NullString{})
		}},
		{"EVENT_ID 缺失", func() (collect.RawEvent, uint64, uint64, bool) {
			return rowToEvent(1, 1, 5, nullStr("SELECT 1"), nullStr("1000"), nullStr("1"),
				nullStr("0"), nullStr("0"), sql.NullString{}, sql.NullString{}, nullStr("0"), sql.NullString{})
		}},
	}
	for _, c := range skipCases {
		_, _, _, ok := c.row()
		if ok {
			t.Errorf("%s: 该行应跳过", c.name)
		}
	}
}

// ---------- DSN / 建连 ----------

func TestBuildDSN(t *testing.T) {
	dsn := buildDSN("127.0.0.1", 3306, "root", "pass", "", 0, nil)
	for _, want := range []string{
		"root:pass@tcp(127.0.0.1:3306)",
		"timeout=3s", // 默认拨号超时
	} {
		if !strings.Contains(dsn, want) {
			t.Errorf("DSN 缺少 %q: %s", want, dsn)
		}
	}
	dsn = buildDSN("h", 1, "u", "p", "db", 2*time.Second, map[string]string{"charset": "utf8mb4"})
	if !strings.Contains(dsn, "timeout=2s") || !strings.Contains(dsn, "charset=utf8mb4") {
		t.Errorf("DSN 覆盖参数未生效: %s", dsn)
	}
}

// ---------- Fetch 参数校验（无需真实数据库） ----------

func TestFetchParamValidation(t *testing.T) {
	c := New()
	if _, _, err := c.Fetch(context.Background(), database.ConnectionConfig{}, "", 0); err == nil {
		t.Error("batchLimit<=0 应返回错误")
	}
	if _, _, err := c.Fetch(context.Background(), database.ConnectionConfig{}, "bad-cursor", 10); err == nil {
		t.Error("非法游标应返回错误")
	}
	if c.Type() != database.TypeMySQL {
		t.Errorf("Type() = %q, want MySQL", c.Type())
	}
}

// ---------- 环境变量门控的真实采集测试 ----------

// TestFetchRealMySQL 与 das/dao/db_test.go、tidb adapter_test.go 复用同一
// GORDS_TEST_MYSQL_DSN 约定；未设置时跳过。
//
// 前置说明：events_statements_history_long 的 consumer 在 MySQL 8.0 默认
// 关闭（本机 8.0.46 实测），表恒为空。测试作为夹具临时开启该 consumer
// 并在结束后恢复原值；若 performance_schema 未启用或无 UPDATE 权限则跳过。
func TestFetchRealMySQL(t *testing.T) {
	dsn := os.Getenv("GORDS_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("SKIP: 环境变量 GORDS_TEST_MYSQL_DSN 未设置，跳过真实采集测试")
	}
	parsed, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("解析 GORDS_TEST_MYSQL_DSN 失败: %v", err)
	}
	if parsed.Net != "tcp" {
		t.Fatalf("GORDS_TEST_MYSQL_DSN 仅支持 tcp 网络，当前: %s", parsed.Net)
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
		Timeout:  3 * time.Second,
	}

	adminDB, err := sql.Open(driverName, dsn)
	if err != nil {
		t.Fatalf("打开管理连接失败: %v", err)
	}
	defer adminDB.Close()

	var pfsEnabled string
	if err := adminDB.QueryRow("SELECT @@performance_schema").Scan(&pfsEnabled); err != nil {
		t.Skipf("无法读取 @@performance_schema: %v", err)
	}
	if pfsEnabled != "1" {
		t.Skipf("performance_schema 未启用（@@performance_schema=%s），跳过真实采集测试", pfsEnabled)
	}

	var orig string
	if err := adminDB.QueryRow(
		"SELECT ENABLED FROM performance_schema.setup_consumers WHERE NAME='events_statements_history_long'").Scan(&orig); err != nil {
		t.Skipf("无法读取 events_statements_history_long consumer 状态: %v", err)
	}
	if _, err := adminDB.Exec(
		"UPDATE performance_schema.setup_consumers SET ENABLED='YES' WHERE NAME='events_statements_history_long'"); err != nil {
		t.Skipf("无法开启 events_statements_history_long consumer（需要 performance_schema UPDATE 权限）: %v", err)
	}
	defer func() {
		if orig != "YES" {
			_, _ = adminDB.Exec("UPDATE performance_schema.setup_consumers SET ENABLED=? WHERE NAME='events_statements_history_long'", orig)
		}
	}()

	// 本轮执行窗口：起点在造数语句之前（语句依次执行需要时间），终点在
	// 之后留 1s 余量。
	windowStart := time.Now().Add(-time.Second)
	// 造三条超过时长阈值（300ms）的慢语句，用于分页拉取验证
	for _, s := range []string{"SELECT SLEEP(0.4)", "SELECT SLEEP(0.45)", "SELECT SLEEP(0.5)"} {
		if _, err := adminDB.Exec(s); err != nil {
			t.Fatalf("执行 %s 失败: %v", s, err)
		}
	}
	windowEnd := time.Now().Add(time.Second)

	c := New()
	ctx := context.Background()

	seen := map[string]bool{}
	targets := map[string]bool{
		"SELECT SLEEP(0.4)": false, "SELECT SLEEP(0.45)": false, "SELECT SLEEP(0.5)": false,
	}
	matchTarget := func(sqlText string) string {
		for t := range targets {
			if strings.Contains(sqlText, t[len("SELECT SLEEP"):]) {
				return t
			}
		}
		return ""
	}
	// mark 记录一条事件：去重 + 目标语句字段断言。环形缓冲中可能残留此前
	// 测试运行产生的同类语句（10 分钟回看窗口内），因此目标匹配与字段
	// 断言只针对本轮执行窗口内的事件。
	mark := func(ev *models.SlowQuery) {
		if seen[ev.SourceID] {
			t.Errorf("重复返回已采集事件 SourceID=%s (%q)", ev.SourceID, ev.SQLText)
		}
		seen[ev.SourceID] = true
		if ev.QueryStartTS.Before(windowStart) || ev.QueryStartTS.After(windowEnd) {
			return // 本轮执行窗口外的残留事件，不做目标断言
		}
		tgt := matchTarget(ev.SQLText)
		if tgt == "" || targets[tgt] {
			return
		}
		targets[tgt] = true
		if ev.DurationUS < 400_000 || ev.DurationUS > 800_000 {
			t.Errorf("%s DurationUS = %d, 期望 [400000, 800000]", tgt, ev.DurationUS)
		}
		if ev.Source != source || ev.SourceID == "" || ev.Fingerprint == "" {
			t.Errorf("%s Source/SourceID/Fingerprint = (%q,%q,%q)", tgt, ev.Source, ev.SourceID, ev.Fingerprint)
		}
		if ev.DBType != string(database.TypeMySQL) {
			t.Errorf("%s DBType = %q", tgt, ev.DBType)
		}
	}

	// 首采（空游标，10 分钟回看窗口），batchLimit=2 强制分页
	events, next, err := c.Fetch(ctx, cfg, "", 2)
	if err != nil {
		t.Fatalf("首采 Fetch 失败: %v", err)
	}
	for i := range events {
		mark(&events[i])
	}
	if next == "" {
		t.Error("首采有事件时游标应推进")
	}

	// 分页继续拉取直到无新事件：游标单调推进、无重复
	for i := 0; i < 500; i++ {
		batch, nextBatch, err := c.Fetch(ctx, cfg, next, 2)
		if err != nil {
			t.Fatalf("分页 Fetch 失败: %v", err)
		}
		for j := range batch {
			mark(&batch[j])
		}
		if nextBatch == next {
			break // 无新事件，游标不再推进
		}
		next = nextBatch
	}
	for tgt, ok := range targets {
		if !ok {
			t.Errorf("分页拉取未覆盖到 %s", tgt)
		}
	}
	// 收尾：无新事件时游标应保持不变（严格单调语义）
	events2, next2, err := c.Fetch(ctx, cfg, next, 100)
	if err != nil {
		t.Fatalf("收尾 Fetch 失败: %v", err)
	}
	for i := range events2 {
		if seen[events2[i].SourceID] {
			t.Errorf("收尾重复返回已采集事件 SourceID=%s", events2[i].SourceID)
		}
	}
	if next2 != next {
		t.Errorf("无新事件时游标应保持不变: got %q, want %q", next2, next)
	}
}
