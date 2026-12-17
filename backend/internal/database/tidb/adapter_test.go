package tidb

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
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keepsty/go_rds/internal/database"
	dbtesting "github.com/keepsty/go_rds/internal/database/testing"
)

// ---------- 契约测试 ----------

// TestAdapterContract 基线契约：Type/Capabilities/Ping 失败返回错误/Close 安全。
func TestAdapterContract(t *testing.T) {
	dbtesting.RunAdapterContract(t, New())
	dbtesting.RunAdapterContract(t, NewMySQL())
}

// ---------- 能力与类型声明 ----------

// TestTypeAndCapabilities 能力声明断言：Type 用包常量，能力集合与任务规格一致。
func TestTypeAndCapabilities(t *testing.T) {
	assert.Equal(t, database.TypeTiDB, New().Type())
	assert.Equal(t, database.TypeMySQL, NewMySQL().Type())

	wantCaps := []database.Capability{
		database.CapSQLQuery,
		database.CapExplain,
		database.CapSQLAudit,
		database.CapDDL,
		database.CapMetadata,
		database.CapSlowLog,
	}
	assert.ElementsMatch(t, wantCaps, New().Capabilities())
	assert.ElementsMatch(t, wantCaps, NewMySQL().Capabilities())
	assert.NoError(t, New().Close())
}

// ---------- DSN 构造 ----------

// TestBuildDSN DSN 参数构造：与 das/dao/db.go 的 Open 保持一致
// （tcp、AllowNativePasswords、Params 原样透传、拨号超时）。
func TestBuildDSN(t *testing.T) {
	params := map[string]string{"sql_mode": `""`, "group_concat_max_len": "1073741824"}
	dsn := buildDSN("127.0.0.1", 4000, "das_rw", "das@1234.Com", "das", dialTimeout, params)

	cfg, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	assert.Equal(t, "das_rw", cfg.User)
	assert.Equal(t, "das@1234.Com", cfg.Passwd)
	assert.Equal(t, "127.0.0.1:4000", cfg.Addr)
	assert.Equal(t, "tcp", cfg.Net)
	assert.Equal(t, "das", cfg.DBName)
	assert.Equal(t, dialTimeout, cfg.Timeout)
	assert.True(t, cfg.AllowNativePasswords)
	assert.Equal(t, `""`, cfg.Params["sql_mode"])
	assert.Equal(t, "1073741824", cfg.Params["group_concat_max_len"])
}

// TestBuildDSNDefaults 默认值：timeout <= 0 回退默认拨号超时；
// params 为 nil 时不注入任何额外参数（与 dao/db.go 一致，默认不带 sql_mode）。
func TestBuildDSNDefaults(t *testing.T) {
	dsn := buildDSN("tidb.example.internal", 4000, "u", "", "", 0, nil)

	cfg, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	assert.Equal(t, dialTimeout, cfg.Timeout)
	assert.Equal(t, "tidb.example.internal:4000", cfg.Addr)
	assert.Empty(t, cfg.Params)
}

// TestSessionParamsInDSN openConn 将 cfg.SessionParams 透传为 DSN Params：
// 业务层（das 执行链）以 SessionParams 承载原 dao.DB.Params 的会话变量。
func TestSessionParamsInDSN(t *testing.T) {
	withFakeDriver(t)
	a := New()

	cfg := fakeCfg()
	cfg.SessionParams = map[string]string{
		"group_concat_max_len": "1073741824",
		"sql_mode":             `""`,
	}
	_, err := a.Query(context.Background(), cfg, database.QueryRequest{SQL: "SELECT 1"})
	require.NoError(t, err)

	parsed, err := mysql.ParseDSN(lastOpenDSN)
	require.NoError(t, err)
	assert.Equal(t, "1073741824", parsed.Params["group_concat_max_len"])
	assert.Equal(t, `""`, parsed.Params["sql_mode"])

	// nil SessionParams：不注入任何参数（与原 dao 行为一致）
	cfg.SessionParams = nil
	_, err = a.Query(context.Background(), cfg, database.QueryRequest{SQL: "SELECT 1"})
	require.NoError(t, err)
	parsed, err = mysql.ParseDSN(lastOpenDSN)
	require.NoError(t, err)
	assert.Empty(t, parsed.Params)
}

// ---------- 伪驱动：离线验证路由分派/AffectedRows/截断/错误分支 ----------

// lastPreparedQuery / lastOpenDSN 记录伪驱动最近收到的语句与 DSN，
// 供断言 Explain 改写与 Schema 覆盖（测试串行执行，无需并发保护）。
var (
	lastPreparedQuery string
	lastOpenDSN       string
)

// fakeDriver 是注入 database/sql 的最小伪驱动，按语句标记返回预置数据。
type fakeDriver struct{}

func (fakeDriver) Open(name string) (driver.Conn, error) {
	lastOpenDSN = name
	return &fakeConn{}, nil
}

type fakeConn struct{}

func (*fakeConn) Prepare(query string) (driver.Stmt, error) {
	lastPreparedQuery = query
	return &fakeStmt{query: query}, nil
}
func (*fakeConn) Close() error              { return nil }
func (*fakeConn) Begin() (driver.Tx, error) { return nil, errors.New("not implemented") }

type fakeStmt struct{ query string }

func (*fakeStmt) Close() error  { return nil }
func (*fakeStmt) NumInput() int { return -1 }

func (s *fakeStmt) Exec([]driver.Value) (driver.Result, error) {
	if strings.Contains(s.query, "FORCE_EXEC_ERROR") {
		return nil, errors.New("boom exec")
	}
	if strings.Contains(s.query, "FORCE_ROWS_ERROR") {
		return driverResult{rowsAffectedErr: errors.New("boom rows affected")}, nil
	}
	// 统一约定：影响行数 = 7，供 Exec 路径断言
	return driverResult{affected: 7}, nil
}

func (s *fakeStmt) Query([]driver.Value) (driver.Rows, error) {
	if strings.Contains(s.query, "FORCE_QUERY_ERROR") {
		return nil, errors.New("boom query")
	}
	if strings.Contains(s.query, "FORCE_SCAN_ERROR") {
		// 非 driver.Value 域内的自定义类型无法转 *sql.RawBytes，必然 Scan 失败
		// （Go 1.23 中 int64/float64/bool/string/time.Time/[]byte/nil 均可转换）
		return &fakeRows{columns: []string{"v"}, data: [][]driver.Value{{unsupportedValue{1}}}}, nil
	}
	if strings.Contains(s.query, "FORCE_NEXT_ERROR") {
		// Go 1.23 中 Next 返回非 EOF 错误时 Rows 会自动关闭并记录 lasterr，
		// 显式 Close 恒返回 nil，错误经 Rows.Err 暴露
		return &fakeRows{
			columns: []string{"v"},
			data:    [][]driver.Value{{"1"}},
			nextErr: errors.New("boom next"),
		}, nil
	}
	return &fakeRows{
		columns: []string{"id", "name"},
		data: [][]driver.Value{
			{"1", "alice"},
			{nil, "bob"}, // id 为 NULL
			{"3", "carol"},
			{"4", "dave"},
			{"5", "eve"},
		},
	}, nil
}

type fakeRows struct {
	columns []string
	data    [][]driver.Value
	cursor  int
	nextErr error // 数据耗尽后 Next 返回的错误（非 io.EOF 即迭代中途出错），nil 表示 io.EOF
}

// unsupportedValue 非 driver.Value 合法域内的类型（合法域为 int64/float64/
// bool/[]byte/string/time.Time/nil），用于触发 Scan 失败分支。
type unsupportedValue struct{ N int }

func (r *fakeRows) Columns() []string { return r.columns }
func (*fakeRows) Close() error        { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.cursor >= len(r.data) {
		if r.nextErr != nil {
			return r.nextErr
		}
		return io.EOF
	}
	copy(dest, r.data[r.cursor])
	r.cursor++
	return nil
}

type driverResult struct {
	affected        int64
	rowsAffectedErr error
}

func (r driverResult) LastInsertId() (int64, error) { return 0, errors.New("not implemented") }
func (r driverResult) RowsAffected() (int64, error) { return r.affected, r.rowsAffectedErr }

const fakeDriverName = "tidb-faketest"

func init() {
	sql.Register(fakeDriverName, fakeDriver{})
}

// withFakeDriver 将适配器切换到伪驱动，返回后由 t.Cleanup 还原。
func withFakeDriver(t *testing.T) {
	t.Helper()
	lastPreparedQuery = ""
	lastOpenDSN = ""
	orig := driverName
	driverName = fakeDriverName
	t.Cleanup(func() { driverName = orig })
}

func fakeCfg() database.ConnectionConfig {
	return database.ConnectionConfig{
		InstanceID: 1,
		Host:       "fake",
		Port:       1,
		User:       "u",
		Password:   "p",
		Schema:     "db",
		Timeout:    time.Second,
	}
}

// TestQueryRowsAndTruncation 查询路径：字符串化、NULL→nil、MaxRows 截断语义。
func TestQueryRowsAndTruncation(t *testing.T) {
	withFakeDriver(t)
	a := New()

	// 不限制行数：全部 5 行返回，Truncated=false
	res, err := a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL: "SELECT id, name FROM t",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"id", "name"}, res.Columns)
	assert.Len(t, res.Rows, 5)
	assert.False(t, res.Truncated)
	assert.GreaterOrEqual(t, res.DurationMS, int64(0))
	// 字符串化 + NULL→nil
	assert.Equal(t, "1", res.Rows[0][0])
	assert.Nil(t, res.Rows[1][0])
	assert.Equal(t, "bob", res.Rows[1][1])

	// MaxRows=3：截断为 3 行，Truncated=true
	res, err = a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL:     "SELECT id, name FROM t",
		MaxRows: 3,
	})
	require.NoError(t, err)
	assert.Len(t, res.Rows, 3)
	assert.True(t, res.Truncated)

	// MaxRows 恰好等于总行数：确认无下一行后才退出，不误报截断
	res, err = a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL:     "SELECT id, name FROM t",
		MaxRows: 5,
	})
	require.NoError(t, err)
	assert.Len(t, res.Rows, 5)
	assert.False(t, res.Truncated)

	// MaxRows 大于总行数：不置 Truncated
	res, err = a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL:     "SELECT id, name FROM t",
		MaxRows: 10,
	})
	require.NoError(t, err)
	assert.Len(t, res.Rows, 5)
	assert.False(t, res.Truncated)
}

// TestQueryRoutingDispatch 路由分派：SELECT 走查询路径返回行，
// 非 SELECT 走执行路径填充 AffectedRows。
func TestQueryRoutingDispatch(t *testing.T) {
	withFakeDriver(t)
	a := New()

	res, err := a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL: "SELECT id FROM t",
	})
	require.NoError(t, err)
	assert.NotEmpty(t, res.Rows, "SELECT 应走查询路径返回行")
	assert.Equal(t, "SELECT id FROM t", lastPreparedQuery)

	res, err = a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL: "INSERT INTO t VALUES (1)",
	})
	require.NoError(t, err)
	assert.Equal(t, "INSERT INTO t VALUES (1)", lastPreparedQuery)
	assert.Empty(t, res.Columns, "INSERT 应走执行路径，无行集")
	assert.Empty(t, res.Rows)
	assert.Equal(t, int64(7), res.AffectedRows)
}

// TestQueryErrorWrapped 错误分支：驱动错误按类型前缀原样 wrap。
func TestQueryErrorWrapped(t *testing.T) {
	withFakeDriver(t)
	a := New()

	// Query 阶段错误
	_, err := a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL: "SELECT FORCE_QUERY_ERROR",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tidb query:")

	// Scan 阶段错误（非法 driver.Value 类型无法转 *sql.RawBytes）
	_, err = a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL: "SELECT FORCE_SCAN_ERROR",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tidb query scan:")

	// Exec 阶段错误
	_, err = a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL: "UPDATE t SET a = FORCE_EXEC_ERROR",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tidb exec:")

	// RowsAffected 阶段错误
	_, err = a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL: "UPDATE t SET a = FORCE_ROWS_ERROR",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tidb exec rows affected:")
}

// TestQueryIterateErrors 迭代错误分支：Go 1.23 中 Next 返回非 EOF 错误时
// Rows 已自动关闭（驱动 Close 错误被丢弃），错误经显式 rows.Err 检查暴露；
// 显式 rows.Close 错误分支在正常排空路径下不可达（见 adapter.go 注释）。
func TestQueryIterateErrors(t *testing.T) {
	withFakeDriver(t)
	a := New()

	// 迭代中途出错：返回 Rows.Err 的错误
	_, err := a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL: "SELECT FORCE_NEXT_ERROR",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tidb query rows:")
}

// ---------- QueryID 填充与 Schema 覆盖 ----------

// TestQueryIDFromRequestID QueryID 取自 req.RequestID，未传时为空。
func TestQueryIDFromRequestID(t *testing.T) {
	withFakeDriver(t)
	a := New()

	res, err := a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL:       "SELECT 1",
		RequestID: "req-123",
	})
	require.NoError(t, err)
	assert.Equal(t, "req-123", res.QueryID)

	res, err = a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL: "UPDATE t SET a = 1",
	})
	require.NoError(t, err)
	assert.Empty(t, res.QueryID, "未传 RequestID 时 QueryID 为空")
}

// TestSchemaOverride req.Schema 非空时覆盖 cfg.Schema，为空时沿用 cfg.Schema。
func TestSchemaOverride(t *testing.T) {
	withFakeDriver(t)
	a := New()

	cfg := fakeCfg()
	cfg.Schema = "cfg_db"

	// req.Schema 为空：沿用 cfg.Schema
	_, err := a.Query(context.Background(), cfg, database.QueryRequest{SQL: "SELECT 1"})
	require.NoError(t, err)
	parsed, err := mysql.ParseDSN(lastOpenDSN)
	require.NoError(t, err)
	assert.Equal(t, "cfg_db", parsed.DBName)

	// req.Schema 非空：覆盖 cfg.Schema
	_, err = a.Query(context.Background(), cfg, database.QueryRequest{
		SQL:    "SELECT 1",
		Schema: "req_db",
	})
	require.NoError(t, err)
	parsed, err = mysql.ParseDSN(lastOpenDSN)
	require.NoError(t, err)
	assert.Equal(t, "req_db", parsed.DBName)
}

// ---------- Explain 语句改写 ----------

// TestExplainRewritesSQL 借助伪驱动记录的 Prepared 语句断言 EXPLAIN 前缀拼接。
func TestExplainRewritesSQL(t *testing.T) {
	withFakeDriver(t)
	a := New()

	res, err := a.Explain(context.Background(), fakeCfg(), database.QueryRequest{
		SQL: "SELECT 1",
	})
	require.NoError(t, err)
	assert.Equal(t, "EXPLAIN SELECT 1", lastPreparedQuery, "应拼接 EXPLAIN 前缀")
	assert.NotEmpty(t, res.Columns, "EXPLAIN 走行集路径")
	assert.NotEmpty(t, res.Rows)
}

// ---------- isResultlessStatement 判定 ----------

// TestIsResultlessStatement 语句分类：SELECT/SHOW/DESC/EXPLAIN/WITH/前导注释
// 走查询路径；常见 DML/DDL/管理语句走执行路径。
func TestIsResultlessStatement(t *testing.T) {
	queryStmts := []string{
		"select 1",
		"SELECT * FROM t LIMIT 1",
		"  SHOW DATABASES",
		"desc t",
		"DESCRIBE t",
		"explain select 1",
		"WITH cte AS (SELECT 1) SELECT * FROM cte",
		"/*+ read_from_storage(tiflash[t]) */ select * from t",
		"/* comment */ SELECT 1",
		"-- comment\nSELECT 1",
		"--comment 按 MySQL 语义非注释（-- 后无空白），首词无法提取，回退查询路径\nSELECT 1",
		"# comment\nSELECT 1",
		"/* !40101 SELECT 1 */ SELECT 2",
		"(SELECT 1) UNION (SELECT 2)", // 括号开头首词无法提取，回退查询路径
		"",
		"/* 未闭合注释默认按查询路径处理 select 1",
		"123 不以字母开头的语句",
	}
	for _, q := range queryStmts {
		assert.False(t, isResultlessStatement(q), "should be query path: %q", q)
	}

	execStmts := []string{
		"insert into t values(1)",
		"UPDATE t SET a=1",
		"delete from t",
		"replace into t values(1)",
		"create table t(a int)",
		"ALTER TABLE t ADD COLUMN a int",
		"drop table t",
		"truncate table t",
		"rename table a to b",
		"grant select on *.* to u",
		"revoke select on *.* from u",
		"set @@sql_mode=''",
		"use db1",
		"kill 123",
		"flush privileges",
		"lock tables t write",
		"unlock tables",
		"optimize table t",
		"load data infile 'x' into table t",
		"begin",
		"commit",
		"rollback",
		"/*!40101 SET @OLD_SQL_MODE=@@SQL_MODE */",
		"/* admin */ insert into t values (1)",
		"-- comment\nUPDATE t SET a=1",
		"# comment\nDELETE FROM t",
		"\n\t  insert into t values(1)",
	}
	for _, q := range execStmts {
		assert.True(t, isResultlessStatement(q), "should be exec path: %q", q)
	}
}

// ---------- 不可达实例 ----------

// TestQueryUnreachable 不可达地址：Query/Explain 返回错误而非 panic，
// 错误按类型前缀原样 wrap（保留驱动错误供上层 errors.Is 判断）。
func TestQueryUnreachable(t *testing.T) {
	cfg := database.ConnectionConfig{
		InstanceID: 1,
		Host:       "127.0.0.1",
		Port:       1, // 保留端口，必然无监听
		User:       "u",
		Timeout:    300 * time.Millisecond,
	}

	res, err := New().Query(context.Background(), cfg,
		database.QueryRequest{SQL: "select 1", Timeout: 500 * time.Millisecond})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "tidb query:")
	assert.Empty(t, res.Rows)

	_, err = New().Explain(context.Background(), cfg,
		database.QueryRequest{SQL: "select 1", Timeout: 500 * time.Millisecond})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "tidb query:")

	_, err = NewMySQL().Query(context.Background(), cfg,
		database.QueryRequest{SQL: "select 1", Timeout: 500 * time.Millisecond})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "mysql query:")
}

// ---------- 环境变量门控的真实连通测试 ----------

// TestRealConnection 环境变量门控的真实连通性测试，与 das/dao/db_test.go
// 复用同一 GORDS_TEST_MYSQL_DSN 约定；未设置时跳过。
func TestRealConnection(t *testing.T) {
	dsn := os.Getenv("GORDS_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("SKIP: 环境变量 GORDS_TEST_MYSQL_DSN 未设置，跳过真实连通性测试")
	}

	parsed, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	require.Equal(t, "tcp", parsed.Net)
	host, portStr, err := net.SplitHostPort(parsed.Addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	connCfg := database.ConnectionConfig{
		Host:     host,
		Port:     port,
		User:     parsed.User,
		Password: parsed.Passwd,
		Schema:   parsed.DBName,
		Timeout:  dialTimeout,
	}

	// Ping
	assert.NoError(t, New().Ping(context.Background(), connCfg))
	assert.NoError(t, NewMySQL().Ping(context.Background(), connCfg))

	// SELECT：行值字符串化，NULL 为 nil
	res, err := New().Query(context.Background(), connCfg, database.QueryRequest{
		SQL:       "select 1 as one, null as n, 'x' as s",
		Timeout:   5 * time.Second,
		RequestID: "req-1",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"one", "n", "s"}, res.Columns)
	require.Len(t, res.Rows, 1)
	assert.Equal(t, "1", res.Rows[0][0])
	assert.Nil(t, res.Rows[0][1])
	assert.Equal(t, "x", res.Rows[0][2])
	assert.Equal(t, "req-1", res.QueryID)
	assert.False(t, res.Truncated)
	assert.GreaterOrEqual(t, res.DurationMS, int64(0))

	// MaxRows 截断
	res, err = New().Query(context.Background(), connCfg, database.QueryRequest{
		SQL:     "select 1 union all select 2 union all select 3 union all select 4",
		Timeout: 5 * time.Second,
		MaxRows: 2,
	})
	require.NoError(t, err)
	assert.Len(t, res.Rows, 2)
	assert.True(t, res.Truncated)

	// 非 SELECT：走执行路径，填充 AffectedRows，Columns/Rows 为空
	tbl := "gords_adapter_test_tbl"
	defer func() {
		_, _ = New().Query(context.Background(), connCfg,
			database.QueryRequest{SQL: "DROP TABLE IF EXISTS " + tbl, Timeout: 5 * time.Second})
	}()
	res, err = New().Query(context.Background(), connCfg,
		database.QueryRequest{SQL: "DROP TABLE IF EXISTS " + tbl, Timeout: 5 * time.Second})
	require.NoError(t, err)
	assert.Empty(t, res.Columns)
	assert.Empty(t, res.Rows)

	res, err = New().Query(context.Background(), connCfg,
		database.QueryRequest{SQL: "CREATE TABLE " + tbl + " (id int)", Timeout: 5 * time.Second})
	require.NoError(t, err)

	res, err = New().Query(context.Background(), connCfg,
		database.QueryRequest{SQL: "INSERT INTO " + tbl + " VALUES (1),(2)", Timeout: 5 * time.Second})
	require.NoError(t, err)
	assert.EqualValues(t, 2, res.AffectedRows)
	assert.Empty(t, res.Columns)
	assert.Empty(t, res.Rows)

	// Explain：返回执行计划行
	res, err = New().Explain(context.Background(), connCfg, database.QueryRequest{
		SQL:     "select 1",
		Timeout: 5 * time.Second,
	})
	require.NoError(t, err)
	assert.NotEmpty(t, res.Columns)
	assert.NotEmpty(t, res.Rows)
}
