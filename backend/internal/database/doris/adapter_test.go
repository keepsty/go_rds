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
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keepsty/go_rds/internal/database"
	dbtesting "github.com/keepsty/go_rds/internal/database/testing"
)

// ---------- 契约测试 ----------

func TestAdapterContract(t *testing.T) {
	dbtesting.RunAdapterContract(t, New())
}

// ---------- 能力与类型声明 ----------

func TestType(t *testing.T) {
	assert.Equal(t, database.TypeDoris, New().Type())
}

func TestCapabilities(t *testing.T) {
	caps := New().Capabilities()
	assert.ElementsMatch(t, []database.Capability{
		database.CapSQLQuery,
		database.CapExplain,
		database.CapSQLAudit,
		database.CapDDL,
		database.CapMetadata,
	}, caps)
}

func TestCloseReturnsNil(t *testing.T) {
	assert.NoError(t, New().Close())
}

// ---------- DSN 构造 ----------

func TestBuildDSN(t *testing.T) {
	cfg := database.ConnectionConfig{
		InstanceID: 1,
		Host:       "10.0.0.8",
		Port:       9030,
		User:       "doris_user",
		Password:   "p@ss w:rd", // 含特殊字符，验证 DSN 转义
		Schema:     "analytics",
	}
	dsn := buildDSN(cfg)

	parsed, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	assert.Equal(t, "tcp", parsed.Net)
	assert.Equal(t, "10.0.0.8:9030", parsed.Addr)
	assert.Equal(t, "doris_user", parsed.User)
	assert.Equal(t, "p@ss w:rd", parsed.Passwd)
	assert.Equal(t, "analytics", parsed.DBName)
	assert.True(t, parsed.AllowNativePasswords)
	assert.Equal(t, dialTimeout, parsed.Timeout)
	assert.Equal(t, 3*time.Second, parsed.Timeout, "拨号超时约定为 3s 量级")
}

// TestBuildDSNSessionParamsAndTimeout cfg.SessionParams 透传为 DSN Params；
// cfg.Timeout > 0 时覆盖默认拨号超时，<=0 时回退默认 3s。
func TestBuildDSNSessionParamsAndTimeout(t *testing.T) {
	cfg := database.ConnectionConfig{
		Host:          "10.0.0.8",
		Port:          9030,
		User:          "doris_user",
		Password:      "p",
		Schema:        "analytics",
		Timeout:       5 * time.Second,
		SessionParams: map[string]string{"group_concat_max_len": "1073741824"},
	}
	parsed, err := mysql.ParseDSN(buildDSN(cfg))
	require.NoError(t, err)
	assert.Equal(t, 5*time.Second, parsed.Timeout, "cfg.Timeout > 0 应覆盖默认拨号超时")
	assert.Equal(t, "1073741824", parsed.Params["group_concat_max_len"])

	cfg.Timeout = 0
	cfg.SessionParams = nil
	parsed, err = mysql.ParseDSN(buildDSN(cfg))
	require.NoError(t, err)
	assert.Equal(t, dialTimeout, parsed.Timeout, "cfg.Timeout <= 0 应回退默认拨号超时")
	assert.Empty(t, parsed.Params, "SessionParams 为 nil 时不注入参数")
}

// ---------- 伪驱动：离线验证 Query/Explain/MaxRows/NULL/影响行数 ----------

// lastPreparedQuery / lastOpenDSN 记录伪驱动最近收到的语句与 DSN，
// 供断言 Explain 改写与 Schema 覆盖（测试串行执行，无需并发保护）。
var (
	lastPreparedQuery string
	lastOpenDSN       string
)

// fakeDriver 是注入 database/sql 的最小伪驱动，按语句前缀返回预置数据。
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
	// 统一约定：影响行数 = 7，供 Exec 路径断言
	return driverResult{affected: 7}, nil
}

func (s *fakeStmt) Query([]driver.Value) (driver.Rows, error) {
	if strings.Contains(s.query, "FORCE_QUERY_ERROR") {
		return nil, errors.New("boom query")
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
}

func (r *fakeRows) Columns() []string { return r.columns }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.cursor >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.cursor])
	r.cursor++
	return nil
}

type driverResult struct{ affected int64 }

func (r driverResult) LastInsertId() (int64, error) { return 0, errors.New("not implemented") }
func (r driverResult) RowsAffected() (int64, error) { return r.affected, nil }

const fakeDriverName = "doris-faketest"

func init() {
	sql.Register(fakeDriverName, fakeDriver{})
}

// withFakeDriver 将适配器切换到伪驱动，返回还原函数。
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

	// MaxRows 恰好等于总行数：不置 Truncated
	res, err = a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL:     "SELECT id, name FROM t",
		MaxRows: 5,
	})
	require.NoError(t, err)
	assert.Len(t, res.Rows, 5)
	assert.False(t, res.Truncated)
}

func TestQueryWriteAffectedRows(t *testing.T) {
	withFakeDriver(t)
	a := New()

	res, err := a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL: "INSERT INTO t VALUES (1)",
	})
	require.NoError(t, err)
	assert.Empty(t, res.Columns)
	assert.Empty(t, res.Rows)
	assert.Equal(t, int64(7), res.AffectedRows)
}

func TestQueryErrorWrapped(t *testing.T) {
	withFakeDriver(t)
	a := New()

	_, err := a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL: "SELECT FORCE_QUERY_ERROR",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "doris query")

	_, err = a.Query(context.Background(), fakeCfg(), database.QueryRequest{
		SQL: "UPDATE t SET a = FORCE_EXEC_ERROR",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "doris exec")
}

// ---------- QueryID 填充与 Schema 覆盖 ----------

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

// ---------- withFallbackTimeout ----------

func TestWithFallbackTimeout(t *testing.T) {
	base := context.Background()

	// 皆零：不设 deadline，cancel 为 no-op 且可安全调用
	ctx, cancel := withFallbackTimeout(base, 0, 0)
	_, hasDeadline := ctx.Deadline()
	assert.False(t, hasDeadline)
	assert.NotPanics(t, func() { cancel() })

	// 回退：req 为 0 时取 cfg
	ctx, cancel = withFallbackTimeout(base, 0, 4*time.Second)
	defer cancel()
	deadline, hasDeadline := ctx.Deadline()
	require.True(t, hasDeadline)
	remaining := time.Until(deadline)
	assert.LessOrEqual(t, remaining, 4*time.Second)
	assert.Greater(t, remaining, 3*time.Second, "应回退到 cfg.Timeout≈4s")

	// req 优先：首个大于 0 的生效
	ctx, cancel = withFallbackTimeout(base, 2*time.Second, 4*time.Second)
	defer cancel()
	deadline, hasDeadline = ctx.Deadline()
	require.True(t, hasDeadline)
	remaining = time.Until(deadline)
	assert.LessOrEqual(t, remaining, 2*time.Second)
	assert.Greater(t, remaining, 1*time.Second, "req.Timeout=2s 应优先于 cfg.Timeout")
}

// ---------- isReadStatement 判定 ----------

func TestIsReadStatement(t *testing.T) {
	cases := []struct {
		sql  string
		read bool
	}{
		{"SELECT 1", true},
		{"  select * from t", true},
		{"SELECT*FROM t", true}, // 紧凑写法：按非关键字字符截断首词
		{"SELECT/*+ hint */ id FROM t", true},
		{"-- note\nSELECT 1", true},
		{"\n# leading comment\nSHOW TABLES", true},
		{"SHOW TABLES", true},
		{"DESC t", true},
		{"DESCRIBE t", true},
		{"EXPLAIN SELECT 1", true},
		{"WITH cte AS (SELECT 1) SELECT * FROM cte", true},
		{"/* hint */ SELECT 1", true},
		{"(SELECT 1) UNION (SELECT 2)", true},
		{"INSERT INTO t VALUES (1)", false},
		{"UPDATE t SET a = 1", false},
		{"DELETE FROM t", false},
		{"ALTER TABLE t ADD COLUMN c INT", false},
		{"CREATE TABLE t (a INT)", false},
		{"DROP TABLE t", false},
		{"--1 不构成行注释（双目减号）", false},     // "--1" 是双目减号，首词无法提取
		{"/*!80001 SELECT 1 */", false}, // 可执行注释不剥离，按写语句保守处理（见 adapter.go readKeywords 注释）
		{"/* 未闭合注释 SELECT 1", false},
		{"", false},
		{"   ", false},
		{"-- 只有注释无换行", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.read, isReadStatement(c.sql),
			"isReadStatement(%q) should be %v", c.sql, c.read)
	}
}

// ---------- Explain 语句改写 ----------

func TestExplainRewritesSQL(t *testing.T) {
	withFakeDriver(t)
	a := New()

	// 借助伪驱动记录的 Prepared 语句，断言 "EXPLAIN " 前缀拼接与 TrimSpace
	res, err := a.Explain(context.Background(), fakeCfg(), database.QueryRequest{
		SQL: "  SELECT 1  ",
	})
	require.NoError(t, err)
	assert.Equal(t, "EXPLAIN SELECT 1", lastPreparedQuery, "应拼接 EXPLAIN 前缀并去除首尾空白")
	assert.Equal(t, []string{"id", "name"}, res.Columns, "EXPLAIN 走行集路径")
}

// ---------- 不可达实例 ----------

func TestQueryUnreachable(t *testing.T) {
	a := New()
	cfg := database.ConnectionConfig{
		Host:    "127.0.0.1",
		Port:    1, // 保留端口，必然无监听
		User:    "u",
		Timeout: 300 * time.Millisecond,
	}
	assert.NotPanics(t, func() {
		_, err := a.Query(context.Background(), cfg, database.QueryRequest{
			SQL:     "SELECT 1",
			Timeout: 300 * time.Millisecond,
		})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "doris query")
	})
}

// ---------- 环境变量门控的真实连通测试 ----------

func TestRealConnection(t *testing.T) {
	dsn := envDorisDSN()
	if dsn == "" {
		t.Skip("GORDS_TEST_DORIS_DSN 未设置，跳过 Doris 真实连通测试；" +
			"设置后可跑真实 Query/Explain，例如 GORDS_TEST_DORIS_DSN=" +
			"'user:pass@tcp(127.0.0.1:9030)/db'")
	}

	parsed, err := mysql.ParseDSN(dsn)
	require.NoError(t, err, "GORDS_TEST_DORIS_DSN 必须是合法 MySQL 协议 DSN")

	host, portStr, err := net.SplitHostPort(parsed.Addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	cfg := database.ConnectionConfig{
		Host:     host,
		Port:     port,
		User:     parsed.User,
		Password: parsed.Passwd,
		Schema:   parsed.DBName,
		Timeout:  10 * time.Second,
	}
	a := New()

	// 真实 Query
	res, err := a.Query(context.Background(), cfg, database.QueryRequest{
		SQL:     "SELECT 1",
		Timeout: 10 * time.Second,
	})
	require.NoError(t, err)
	require.Len(t, res.Rows, 1)
	assert.Equal(t, "1", res.Rows[0][0], "SELECT 1 应返回字符串化结果")

	// 真实 Explain（Doris 兼容 MySQL EXPLAIN 语法）
	explainRes, err := a.Explain(context.Background(), cfg, database.QueryRequest{
		SQL:     "SELECT 1",
		Timeout: 10 * time.Second,
	})
	require.NoError(t, err)
	assert.NotEmpty(t, explainRes.Columns)
	assert.NotEmpty(t, explainRes.Rows, "EXPLAIN 应返回执行计划行")
}

// envDorisDSN 读取真实连通测试用 DSN。
func envDorisDSN() string {
	return os.Getenv("GORDS_TEST_DORIS_DSN")
}
