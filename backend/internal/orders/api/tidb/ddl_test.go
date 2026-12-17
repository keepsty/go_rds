package tidb

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"

	"github.com/keepsty/go_rds/internal/global"
	"github.com/keepsty/go_rds/internal/orders/api/base"
)

// ---------- DDL Job 状态解析矩阵（C4） ----------

// TestParseDDLJobState 验证 information_schema.ddl_jobs 的 STATE 值映射：
// RUNNING/PENDING 类→执行中、COMPLETED 类→成功、FAILED/CANCELLED/ROLLBACK 类→失败、
// 其余/空值→未知。
func TestParseDDLJobState(t *testing.T) {
	cases := []struct {
		state string
		want  string
	}{
		// 执行中
		{"running", ddlJobStateRunning},
		{"pending", ddlJobStateRunning},
		{"queueing", ddlJobStateRunning},
		// 成功（TiDB 完成 DDL Job 的历史状态为 synced）
		{"synced", ddlJobStateSuccess},
		{"done", ddlJobStateSuccess},
		{"completed", ddlJobStateSuccess},
		// 失败/取消/回滚
		{"failed", ddlJobStateFailed},
		{"cancelled", ddlJobStateFailed},
		{"cancelling", ddlJobStateFailed},
		{"rollback done", ddlJobStateFailed},
		{"rollingback", ddlJobStateFailed},
		{"rollingbacked", ddlJobStateFailed},
		// 大小写与首尾空白
		{"RUNNING", ddlJobStateRunning},
		{" Synced ", ddlJobStateSuccess},
		{"FAILED", ddlJobStateFailed},
		// 未知/空/无法识别
		{"", ddlJobStateUnknown},
		{"   ", ddlJobStateUnknown},
		{"none", ddlJobStateUnknown},
		{"paused", ddlJobStateUnknown},
		{"weird-state", ddlJobStateUnknown},
		// 顺序敏感：rollback done 含 done，必须优先判失败
		{"Rollback Done", ddlJobStateFailed},
	}

	for _, c := range cases {
		if got := parseDDLJobState(c.state); got != c.want {
			t.Errorf("parseDDLJobState(%q) = %q, want %q", c.state, got, c.want)
		}
	}
}

// ---------- 客户端超时/连接中断错误分类 ----------

// TestIsClientTimeoutError 验证客户端超时/取消/连接中断类错误识别：
// 该类错误发生时 DB 端 DDL 可能仍在执行，禁止直接判 FAILED。
func TestIsClientTimeoutError(t *testing.T) {
	trueErrs := []error{
		driver.ErrBadConn,                // driver: bad connection
		mysql.ErrInvalidConn,             // invalid connection
		errors.New("invalid connection"), // 连接被服务端/代理断开
		errors.New("unexpected EOF"),     // 网络中断
		errors.New("read tcp 1.2.3.4:5->6.7.8.9:3306: use of closed network connection"),
		errors.New("Error 1317: Query execution was interrupted"), // 连接被 kill
		errors.New("Error 1317: Query execution was killed"),
		errors.New("Error 2013: Lost connection to MySQL server during query"), // 服务端/代理断连
		errors.New("Error 2006: MySQL server has gone away"),                   // 服务端/代理断连
		context.DeadlineExceeded,
		context.Canceled,
		errors.New("context deadline exceeded"),
		errors.New("Get \"http://x\": i/o timeout"),
		wrapErr(mysql.ErrInvalidConn),
	}
	for _, err := range trueErrs {
		if !isClientTimeoutError(err) {
			t.Errorf("isClientTimeoutError(%v) = false, want true", err)
		}
	}

	falseErrs := []error{
		nil,
		errors.New("Duplicate column name 'c1'"),
		errors.New("Error 1060: Duplicate column name 'c1'"),
		errors.New("Unknown column 'x' in 't'"),
		errors.New("Table 't' doesn't exist"),
		errors.New(" Incorrect table definition; there can be only one auto column"),
	}
	for _, err := range falseErrs {
		if isClientTimeoutError(err) {
			t.Errorf("isClientTimeoutError(%v) = true, want false", err)
		}
	}
}

func wrapErr(err error) error {
	return errors.New("retried: " + err.Error())
}

// ---------- DDL Job 查询 SQL 构造（离线可测） ----------

// TestBuildDDLJobsQuery 验证真实 DDL Job 查询 SQL 的构造与转义。
func TestBuildDDLJobsQuery(t *testing.T) {
	// 带表名
	q, ok := buildDDLJobsQuery("app_db", "t_order")
	if !ok {
		t.Fatalf("buildDDLJobsQuery(app_db, t_order) ok = false, want true")
	}
	for _, part := range []string{
		"information_schema.ddl_jobs",
		"db_name = 'app_db'",
		"table_name = 't_order'",
		"ORDER BY job_id DESC",
	} {
		if !strings.Contains(q, part) {
			t.Errorf("query missing %q:\n%s", part, q)
		}
	}

	// 无表名（如 CREATE DATABASE）：退化为仅按 db_name 过滤
	q, ok = buildDDLJobsQuery("app_db", "")
	if !ok {
		t.Fatalf("buildDDLJobsQuery(app_db, \"\") ok = false, want true")
	}
	if strings.Contains(q, "AND table_name") {
		t.Errorf("query should omit table_name filter:\n%s", q)
	}
	if !strings.Contains(q, "db_name = 'app_db'") {
		t.Errorf("query missing db_name filter:\n%s", q)
	}

	// 标识符转义：单引号与反斜杠
	q, _ = buildDDLJobsQuery("we'ird\\db", "t`x")
	if !strings.Contains(q, "db_name = 'we\\'ird\\\\db'") {
		t.Errorf("db_name escaping failed:\n%s", q)
	}
	if !strings.Contains(q, "table_name = 't`x'") {
		t.Errorf("table_name escaping failed:\n%s", q)
	}

	// db_name 为空：不可构造，返回 false
	if _, ok = buildDDLJobsQuery("", "t"); ok {
		t.Errorf("buildDDLJobsQuery(\"\", t) ok = true, want false")
	}
	if _, ok = buildDDLJobsQuery("  ", ""); ok {
		t.Errorf("buildDDLJobsQuery(blank, blank) ok = true, want false")
	}
}

// ---------- 超时后依据 Job 状态定性（UNKNOWN 路径核心判定） ----------

// TestClassifyDDLJobOutcome 验证客户端超时/取消后先查 DB 端 job state 再定性：
// COMPLETED→成功、FAILED 类→失败、RUNNING/PENDING→状态待确认（UNKNOWN）、查无→状态待确认。
func TestClassifyDDLJobOutcome(t *testing.T) {
	cases := []struct {
		found bool
		state string
		want  ddlOutcome
	}{
		{true, "synced", ddlOutcomeSuccess},
		{true, "done", ddlOutcomeSuccess},
		{true, "COMPLETED", ddlOutcomeSuccess},
		{true, "failed", ddlOutcomeFailed},
		{true, "rollback done", ddlOutcomeFailed},
		{true, "cancelled", ddlOutcomeFailed},
		{true, "running", ddlOutcomePendingConfirm},
		{true, "pending", ddlOutcomePendingConfirm},
		{true, "queueing", ddlOutcomePendingConfirm},
		{true, "paused", ddlOutcomePendingConfirm},
		{true, "", ddlOutcomePendingConfirm},
		{false, "synced", ddlOutcomePendingConfirm}, // 查无 job 一律状态待确认
		{false, "", ddlOutcomePendingConfirm},
	}
	for _, c := range cases {
		if got := classifyDDLJobOutcome(c.found, c.state); got != c.want {
			t.Errorf("classifyDDLJobOutcome(%v, %q) = %v, want %v", c.found, c.state, got, c.want)
		}
	}
}

// ---------- DDL 语句表名提取 ----------

// TestExtractDDLTableName 验证各 DDL 类型的表名提取（用于 ddl_jobs 查询定位）。
func TestExtractDDLTableName(t *testing.T) {
	cases := []struct {
		sql  string
		want string
	}{
		{"ALTER TABLE t_user ADD COLUMN c1 INT", "t_user"},
		{"ALTER TABLE db1.`t_user` MODIFY c1 VARCHAR(64)", "t_user"},
		{"CREATE TABLE t_new (id INT PRIMARY KEY)", "t_new"},
		{"DROP TABLE t_old", "t_old"},
		{"TRUNCATE TABLE t_log", "t_log"},
		{"CREATE INDEX idx_name ON t_user (name)", "t_user"},
		{"DROP INDEX idx_name ON t_user", "t_user"},
		{"RENAME TABLE t_a TO t_b", "t_a"},
		{"CREATE VIEW v1 AS SELECT 1", "v1"},
		{"CREATE DATABASE db_x", ""}, // 库级 DDL 无法定位表
		{"SELECT 1", ""},             // 非 DDL
	}
	for _, c := range cases {
		got := extractDDLTableName(c.sql)
		if got != c.want {
			t.Errorf("extractDDLTableName(%q) = %q, want %q", c.sql, got, c.want)
		}
	}
}

// ---------- DDL Job 行匹配 ----------

// TestMatchDDLJobRow 验证以 QUERY 精确匹配定位相关 Job，防止误取同表历史 Job。
func TestMatchDDLJobRow(t *testing.T) {
	sqlText := "ALTER TABLE t_user ADD COLUMN c1 INT"
	rows := []ddlJobRow{
		{JobID: 101, State: "synced", Query: "ALTER TABLE t_old ADD COLUMN c0 INT"},
		{JobID: 102, State: "running", Query: sqlText},
	}

	job := matchDDLJobRow(rows, sqlText)
	if job == nil || job.JobID != 102 {
		t.Fatalf("matchDDLJobRow should match job 102, got %+v", job)
	}

	// 执行语句不在结果中：必须返回 nil（查无 → UNKNOWN），不得误取历史 Job
	if job := matchDDLJobRow(rows, "ALTER TABLE t_user DROP COLUMN c1"); job != nil {
		t.Errorf("unmatched sql should return nil, got %+v", job)
	}
	// 首尾空白差异容忍
	if job := matchDDLJobRow(rows, "  "+sqlText+"  "); job == nil {
		t.Errorf("trimmed sql should match")
	}
	// 空结果
	if job := matchDDLJobRow(nil, sqlText); job != nil {
		t.Errorf("empty rows should return nil, got %+v", job)
	}
}

// ---------- C4 质量审查#4：ddlJobCol / convertDDLJobRows 单测 ----------

// TestDDLJobColCaseFallback 验证列名大小写回退与 NULL/缺失处理
// （information_schema.ddl_jobs 与 ADMIN SHOW DDL JOBS 返回列名大小写不同）。
func TestDDLJobColCaseFallback(t *testing.T) {
	// 大写列名 → 小写 key 回退命中
	row := map[string]interface{}{"JOB_ID": "7", "STATE": nil}
	if v, ok := ddlJobCol(row, "job_id"); !ok || v != "7" {
		t.Errorf("ddlJobCol(JOB_ID via job_id) = (%q, %v)", v, ok)
	}
	// NULL 值 → 空串且命中
	if v, ok := ddlJobCol(row, "state"); !ok || v != "" {
		t.Errorf("ddlJobCol(NULL state) = (%q, %v), want (\"\", true)", v, ok)
	}
	// 缺失列
	if _, ok := ddlJobCol(map[string]interface{}{}, "job_id"); ok {
		t.Errorf("missing column should return ok=false")
	}
}

// TestConvertDDLJobRows 验证 DaoTiDBQuery 行 → ddlJobRow 转换（含非法数字容错）。
func TestConvertDDLJobRows(t *testing.T) {
	rows := []map[string]interface{}{
		{
			"JOB_ID":     "102", // 大写列名
			"DB_NAME":    "app_db",
			"TABLE_NAME": "t_user",
			"STATE":      "running",
			"ROW_COUNT":  "0",
			"QUERY":      "ALTER TABLE t_user ADD COLUMN c1 INT",
		},
		{
			"job_id":    "abc", // 非法数字 → JobID 0
			"row_count": nil,
			"state":     "synced",
		},
	}
	list := convertDDLJobRows(rows)
	if len(list) != 2 {
		t.Fatalf("len = %d, want 2", len(list))
	}
	if list[0].JobID != 102 || list[0].State != "running" || list[0].DBName != "app_db" ||
		list[0].Table != "t_user" || list[0].Query != "ALTER TABLE t_user ADD COLUMN c1 INT" {
		t.Errorf("row0 = %+v", list[0])
	}
	if list[1].JobID != 0 || list[1].RowCount != 0 || list[1].State != "synced" {
		t.Errorf("row1 = %+v", list[1])
	}
}

// ---------- 失败路径 ExecuteLog 快照时序（C4 质量审查#1）端到端测试 ----------
//
// 借助最小 MySQL 协议假服务端覆盖 ExecuteOnlineDDL 真实失败路径：
// 普通失败/超时 UNKNOWN/Job 定性（成功、失败、执行中）各分支断言
// execute_log 含错误行与定性轨迹（先 log 后快照）。

// initGlobalForTest 初始化测试所需 global.App 最小依赖：
// log 闭包推送失败时需可用的 Log（RedisPublisher.Publish 失败会写 Log）；
// Redis 指向不可达端口使 Publish 快速失败（无重试）。
func initGlobalForTest(t *testing.T) {
	t.Helper()
	if global.App.Log == nil {
		log := logrus.New()
		log.SetOutput(io.Discard)
		global.App.Log = log
	}
	if global.App.Redis == nil {
		global.App.Redis = redis.NewClient(&redis.Options{
			Addr:        "127.0.0.1:1", // connection refused，快速失败
			DialTimeout: 100 * time.Millisecond,
			MaxRetries:  -1,
		})
	}
}

// fakeTiDBServer 最小 MySQL 协议假服务端（仅覆盖本包测试所需交互）：
// 握手（mysql_native_password、无 CLIENT_DEPRECATE_EOF）→ OK；
// 对 CONNECTION_ID 查询返回结果集；SET 语句回 OK；
// 含 ddl_jobs 的查询返回预置 Job 行（或 ERR）；其余查询返回预置 exec 错误。
type fakeTiDBServer struct {
	ln      net.Listener
	port    uint16
	execErr string
	// ddlJobsRows 非空时，ddl_jobs 查询返回该结果集
	//（列固定 JOB_ID/DB_NAME/TABLE_NAME/STATE/ROW_COUNT/QUERY，
	// 用大写列名顺带覆盖 ddlJobCol 大小写回退的真实链路）。
	ddlJobsRows [][]string
}

func newFakeTiDBServer(t *testing.T, execErr string, ddlJobsRows [][]string) *fakeTiDBServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &fakeTiDBServer{ln: ln, execErr: execErr, ddlJobsRows: ddlJobsRows}
	s.port = uint16(ln.Addr().(*net.TCPAddr).Port)
	go s.serve()
	t.Cleanup(func() { ln.Close() })
	return s
}

func (s *fakeTiDBServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

// readPacket 读取一个 MySQL 协议包（4 字节头 + 载荷），返回载荷与序号。
// 序号是双方连续计数的全局序（客户端/服务端交替递增），服务端响应必须
// 从"客户端包序号+1"开始，否则驱动报 "commands out of sync"。
func readPacket(conn net.Conn) ([]byte, byte, error) {
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(conn, hdr); err != nil {
		return nil, 0, err
	}
	n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	payload := make([]byte, n)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return nil, hdr[3], err
	}
	return payload, hdr[3], nil
}

func lenencStr(s string) []byte {
	return append([]byte{byte(len(s))}, []byte(s)...)
}

// greeting 构造服务端握手包（protocol 41 + mysql_native_password）
func greeting() []byte {
	p := []byte{}
	p = append(p, 0x0a)
	p = append(p, []byte("5.7.25-TiDB-v5.0.0-fake")...)
	p = append(p, 0x00)
	p = append(p, 0x01, 0x00, 0x00, 0x00)     // connection id
	p = append(p, []byte("12345678")...)      // auth-plugin-data-part-1
	p = append(p, 0x00)                       // filler
	p = append(p, 0x00, 0x82)                 // 能力低位：PROTOCOL_41|SECURE_CONNECTION
	p = append(p, 0x21)                       // charset
	p = append(p, 0x02, 0x00)                 // status: AUTOCOMMIT
	p = append(p, 0x08, 0x00)                 // 能力高位：PLUGIN_AUTH
	p = append(p, 21)                         // auth plugin data len
	p = append(p, make([]byte, 10)...)        // reserved
	p = append(p, []byte("ab$cdefghij12")...) // auth-plugin-data-part-2
	p = append(p, 0x00)
	p = append(p, []byte("mysql_native_password")...)
	p = append(p, 0x00)
	return p
}

func okPacket() []byte {
	return []byte{0x00, 0x00, 0x00, 0x02, 0x00, 0x00} // OK + autocommit + 0 warnings
}

func errPacket(msg string) []byte {
	// 0xff + errno(1146 LE) + '#' + sqlstate + message
	return append([]byte{0xff, 0x7a, 0x04, '#', '4', '2', 'S', '0', '2'}, []byte(msg)...)
}

// resultsetPackets 构造文本协议结果集（列定义均声明 LONGLONG，
// 行值原样字节传输，与 DaoTiDBQuery 的 RawBytes 扫描兼容）。
func resultsetPackets(names []string, rows [][]string) [][]byte {
	pkts := make([][]byte, 0, len(names)+len(rows)+3)
	pkts = append(pkts, []byte{byte(len(names))})
	for _, name := range names {
		p := bytes.Buffer{}
		p.Write(lenencStr("def"))
		p.Write(lenencStr("test"))
		p.Write(lenencStr("t"))
		p.Write(lenencStr("t"))
		p.Write(lenencStr(name))
		p.Write(lenencStr(name))
		p.Write([]byte{0x0c, 0x21, 0x00, 0x40, 0x00, 0x00, 0x00, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00})
		pkts = append(pkts, p.Bytes())
	}
	eof := []byte{0xfe, 0x00, 0x00, 0x02, 0x00}
	pkts = append(pkts, eof)
	for _, row := range rows {
		p := bytes.Buffer{}
		for _, v := range row {
			p.Write(lenencStr(v))
		}
		pkts = append(pkts, p.Bytes())
	}
	pkts = append(pkts, eof)
	return pkts
}

func (s *fakeTiDBServer) handle(conn net.Conn) {
	defer conn.Close()
	seq := byte(0)
	write := func(payload []byte) error {
		hdr := []byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), seq}
		seq++
		_, err := conn.Write(append(hdr, payload...))
		return err
	}
	writeAll := func(pkts [][]byte) error {
		for _, p := range pkts {
			if err := write(p); err != nil {
				return err
			}
		}
		return nil
	}

	if err := write(greeting()); err != nil { // 服务端握手 seq=0
		return
	}
	pkt, cliSeq, err := readPacket(conn) // 客户端握手响应（跳过校验）
	if err != nil {
		return
	}
	seq = cliSeq + 1
	if err := write(okPacket()); err != nil {
		return
	}
	_ = pkt
	for {
		pkt, cliSeq, err := readPacket(conn)
		if err != nil {
			return
		}
		seq = cliSeq + 1
		if len(pkt) == 0 || pkt[0] != 0x03 { // 非 COM_QUERY：结束
			return
		}
		q := string(pkt[1:])
		upper := strings.ToUpper(q)
		switch {
		case strings.Contains(upper, "CONNECTION_ID"):
			if err := writeAll(resultsetPackets([]string{"CONNECTION_ID"}, [][]string{{"123"}})); err != nil {
				return
			}
		case strings.HasPrefix(upper, "SET"): // DSN 系统变量（sql_mode 等）
			if err := write(okPacket()); err != nil {
				return
			}
		case strings.Contains(upper, "DDL_JOBS"):
			if len(s.ddlJobsRows) > 0 {
				names := []string{"JOB_ID", "DB_NAME", "TABLE_NAME", "STATE", "ROW_COUNT", "QUERY"}
				if err := writeAll(resultsetPackets(names, s.ddlJobsRows)); err != nil {
					return
				}
			} else {
				if err := write(errPacket("Table 'information_schema.ddl_jobs' doesn't exist")); err != nil {
					return
				}
			}
		case strings.Contains(upper, "MAX_ALLOWED_PACKET"): // 驱动建连后的探测查询
			if err := writeAll(resultsetPackets([]string{"@@max_allowed_packet"}, [][]string{{"67108864"}})); err != nil {
				return
			}
		default: // 业务执行语句 / PROCESSLIST：返回预置错误
			if err := write(errPacket(s.execErr)); err != nil {
				return
			}
		}
	}
}

// newTestExecutor 构造指向假服务端的 ExecuteTiDBDDL
func newTestExecutor(s *fakeTiDBServer, sqlText string) *ExecuteTiDBDDL {
	return &ExecuteTiDBDDL{DBConfig: &base.DBConfig{
		Hostname: "127.0.0.1",
		Port:     s.port,
		UserName: "u",
		Password: "p",
		Schema:   "app_db",
		SQL:      sqlText,
		OrderID:  "order-1",
		TaskID:   "task-1",
	}}
}

// TestExecuteOnlineDDLNormalFailureLogSnapshot 普通失败路径：先 log 后快照，
// execute_log 必须含"SQL执行失败"错误行（C4 审查#1 时序回归守护）。
func TestExecuteOnlineDDLNormalFailureLogSnapshot(t *testing.T) {
	initGlobalForTest(t)
	s := newFakeTiDBServer(t, "Duplicate column name 'c1'", nil)
	e := newTestExecutor(s, "ALTER TABLE t_user ADD COLUMN c1 INT")

	data, err := e.ExecuteOnlineDDL()
	se, ok := err.(base.SQLExecuteError)
	if !ok {
		t.Fatalf("err type = %T, want base.SQLExecuteError", err)
	}
	if !strings.Contains(se.Err.Error(), "Duplicate column name") {
		t.Errorf("err = %v, want contains 'Duplicate column name'", se.Err)
	}
	for _, want := range []string{"访问数据库", "SQL执行失败", "Duplicate column name"} {
		if !strings.Contains(data.ExecuteLog, want) {
			t.Errorf("execute_log missing %q:\n%s", want, data.ExecuteLog)
		}
	}
}

// TestExecuteOnlineDDLTimeoutUnknownPath 超时且 ddl_jobs 查询失败 → UNKNOWN，
// execute_log 必须含连接异常轨迹与"禁止盲目重试"文案。
func TestExecuteOnlineDDLTimeoutUnknownPath(t *testing.T) {
	initGlobalForTest(t)
	s := newFakeTiDBServer(t, "Error 1317 (HY000): Query execution was interrupted", nil)
	e := newTestExecutor(s, "ALTER TABLE t_user ADD COLUMN c1 INT")

	data, err := e.ExecuteOnlineDDL()
	if _, ok := err.(DDLStatePendingConfirmError); !ok {
		t.Fatalf("err type = %T (%v), want DDLStatePendingConfirmError", err, err)
	}
	for _, want := range []string{"禁止盲目重试", "DDL Job 查询失败", "Query execution was interrupted"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err missing %q: %v", want, err)
		}
	}
	// 超时分支不记"SQL执行失败"（错误定性行由 classifyAfterClientError 记录）
	for _, want := range []string{"客户端连接异常", "查询 DDL Job 失败"} {
		if !strings.Contains(data.ExecuteLog, want) {
			t.Errorf("execute_log missing %q:\n%s", want, data.ExecuteLog)
		}
	}
}

// TestExecuteOnlineDDLTimeoutJobRunning 超时且 Job 仍在执行（running）→ UNKNOWN，
// 错误信息与 execute_log 均带 job_id/state。
func TestExecuteOnlineDDLTimeoutJobRunning(t *testing.T) {
	initGlobalForTest(t)
	sqlText := "ALTER TABLE t_user ADD COLUMN c1 INT"
	s := newFakeTiDBServer(t, "Error 1317 (HY000): Query execution was interrupted",
		[][]string{{"102", "app_db", "t_user", "running", "0", sqlText}})
	e := newTestExecutor(s, sqlText)

	data, err := e.ExecuteOnlineDDL()
	if _, ok := err.(DDLStatePendingConfirmError); !ok {
		t.Fatalf("err type = %T (%v), want DDLStatePendingConfirmError", err, err)
	}
	for _, want := range []string{"禁止盲目重试", "job_id=102", "state=running"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err missing %q: %v", want, err)
		}
	}
	// 轨迹行含 job_id/state；"禁止盲目重试"仅进错误信息
	for _, want := range []string{"客户端连接异常", "job_id=102", "state=running"} {
		if !strings.Contains(data.ExecuteLog, want) {
			t.Errorf("execute_log missing %q:\n%s", want, data.ExecuteLog)
		}
	}
}

// TestExecuteOnlineDDLTimeoutJobSyncedSuccess 超时但 Job 已完成（synced）→ 按成功处理，
// AffectedRows 取 job.row_count。
func TestExecuteOnlineDDLTimeoutJobSyncedSuccess(t *testing.T) {
	initGlobalForTest(t)
	sqlText := "ALTER TABLE t_user ADD COLUMN c1 INT"
	s := newFakeTiDBServer(t, "Error 1317 (HY000): Query execution was interrupted",
		[][]string{{"103", "app_db", "t_user", "synced", "5", sqlText}})
	e := newTestExecutor(s, sqlText)

	data, err := e.ExecuteOnlineDDL()
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if data.AffectedRows != 5 {
		t.Errorf("AffectedRows = %d, want 5", data.AffectedRows)
	}
	if !strings.Contains(data.ExecuteLog, "已完成") || !strings.Contains(data.ExecuteLog, "job_id=103") {
		t.Errorf("execute_log missing job-done trace:\n%s", data.ExecuteLog)
	}
}

// TestExecuteOnlineDDLTimeoutJobRollbackFailed 超时且 Job 已回滚（rollback done）→ 失败。
func TestExecuteOnlineDDLTimeoutJobRollbackFailed(t *testing.T) {
	initGlobalForTest(t)
	sqlText := "ALTER TABLE t_user DROP COLUMN c1"
	s := newFakeTiDBServer(t, "Error 1317 (HY000): Query execution was interrupted",
		[][]string{{"104", "app_db", "t_user", "rollback done", "0", sqlText}})
	e := newTestExecutor(s, sqlText)

	data, err := e.ExecuteOnlineDDL()
	se, ok := err.(base.SQLExecuteError)
	if !ok {
		t.Fatalf("err type = %T (%v), want base.SQLExecuteError", err, err)
	}
	if !strings.Contains(se.Err.Error(), "已失败/回滚") || !strings.Contains(se.Err.Error(), "job_id=104") {
		t.Errorf("err = %v, want 已失败/回滚 + job_id=104", se.Err)
	}
	if !strings.Contains(data.ExecuteLog, "已失败/回滚") {
		t.Errorf("execute_log missing rollback trace:\n%s", data.ExecuteLog)
	}
}
