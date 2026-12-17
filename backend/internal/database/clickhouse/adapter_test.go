package clickhouse

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/database/testing" //nolint:revive // 包名与标准库重名，按目录命名引入
)

// TestAdapterContract 基线契约：Type/Capabilities/Ping 失败配置/Close。
func TestAdapterContract(t *testing.T) {
	dbtesting.RunAdapterContract(t, New())
}

// TestCapabilities 只读能力声明：必须包含只读四项，且不得包含写/审核能力
// （审核失败关闭原则，ClickHouse 工单写路径另行实现）。
func TestCapabilities(t *testing.T) {
	a := New()

	assert.Equal(t, database.TypeClickHouse, a.Type())
	assert.ElementsMatch(t, []database.Capability{
		database.CapSQLQuery,
		database.CapExplain,
		database.CapMetadata,
		database.CapSlowLog,
	}, a.Capabilities())

	caps := a.Capabilities()
	assert.NotContains(t, caps, database.CapDDL, "ClickHouse 只读适配器不得声明 DDL 能力")
	assert.NotContains(t, caps, database.CapSQLAudit, "ClickHouse 只读适配器不得声明 SQL 审核能力")
	assert.NotContains(t, caps, database.CapKVWrite)
	assert.NotContains(t, caps, database.CapKVRead)
	assert.NotContains(t, caps, database.CapBackup)
}

// TestCloseStateless 无状态实现 Close 恒为 nil，且可重复调用。
func TestCloseStateless(t *testing.T) {
	a := New()
	assert.NoError(t, a.Close())
	assert.NoError(t, a.Close())
}

// TestBuildSettings SessionParams → Options.Settings 转换：
// 键值原样映射；空参返回 nil（对齐原 dao 未传 Settings 时的行为）。
func TestBuildSettings(t *testing.T) {
	assert.Nil(t, buildSettings(nil))
	assert.Nil(t, buildSettings(map[string]string{}))

	settings := buildSettings(map[string]string{
		"max_execution_time":   "30",
		"group_concat_max_len": "1073741824",
	})
	assert.Len(t, settings, 2)
	assert.Equal(t, "30", settings["max_execution_time"])
	assert.Equal(t, "1073741824", settings["group_concat_max_len"])
}

// TestWithSchemaOverride req.Schema 非空时覆盖 cfg.Schema，为空时沿用
// cfg.Schema（与 tidb/doris 适配器同语义）。
func TestWithSchemaOverride(t *testing.T) {
	cfg := database.ConnectionConfig{Schema: "cfg_db"}

	assert.Equal(t, "cfg_db", withSchemaOverride(cfg, database.QueryRequest{SQL: "SELECT 1"}).Schema)
	assert.Equal(t, "req_db", withSchemaOverride(cfg, database.QueryRequest{SQL: "SELECT 1", Schema: "req_db"}).Schema)
}

// TestQueryUnreachableHost 不可达地址 Query 报错不 panic。
func TestQueryUnreachableHost(t *testing.T) {
	a := New()
	cfg := database.ConnectionConfig{
		InstanceID: 1,
		Host:       "127.0.0.1",
		Port:       1, // 保留端口，必然无监听
		User:       "test",
		Schema:     "default",
		Timeout:    300 * time.Millisecond,
	}
	req := database.QueryRequest{SQL: "SELECT 1"}

	_, err := a.Query(context.Background(), cfg, req)
	assert.Error(t, err, "unreachable host must return error")
	assert.NotContains(t, err.Error(), "panic")

	// Explain 走同一建连路径，同样报错不 panic
	_, err = a.Explain(context.Background(), cfg, req)
	assert.Error(t, err)
}

// TestQueryTimeoutContext req.Timeout <= 0 且 cfg.Timeout <= 0 时不设置超时，正常走通错误路径。
func TestQueryNoTimeoutConfigured(t *testing.T) {
	a := New()
	cfg := database.ConnectionConfig{Host: "127.0.0.1", Port: 1, User: "test"}
	_, err := a.Query(context.Background(), cfg, database.QueryRequest{SQL: "SELECT 1"})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "clickhouse query")

	_, err = a.Explain(context.Background(), cfg, database.QueryRequest{SQL: "SELECT 1"})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "clickhouse explain")
}

// TestStringifyValue 值字符串化：NULL→nil、string/time 原生处理、其余 cast.ToString。
// 输入模拟驱动按 ScanType Scan 进的指针（可空列为指针链，如 **string）。
func TestStringifyValue(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 20, 30, 0, time.Local)

	tests := []struct {
		name  string
		input interface{}
		want  interface{}
	}{
		{"nil input", nil, nil},
		{"string pointer", strPtr("hello"), "hello"},
		{"empty string", strPtr(""), ""},
		{"nullable string NULL", nullableStringNil(), nil},
		{"nullable string non-NULL", nullableString("ck"), "ck"},
		{"time pointer", &now, "2026-12-17 10:20:30"},
		{"nullable time NULL", nullableTimeNil(), nil},
		{"uint64", uint64Val(12345), "12345"},
		{"int32", int32Val(-7), "-7"},
		{"float64", float64Val(1.5), "1.5"},
		{"bool true", boolVal(true), "true"},
		{"bool false", boolVal(false), "false"},
		{"byte slice", []byte("raw"), "raw"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, stringifyValue(tt.input))
		})
	}
}

// TestStringifyRowDuplicateColumns 重复列名自动加别名（对齐 das/dao/clickhouse.go 行为）。
func TestStringifyRowDuplicateColumns(t *testing.T) {
	columns := []string{"id", "id", "name"}
	row := stringifyRow(columns, []interface{}{strPtr("1"), strPtr("2"), strPtr("n")})

	assert.Equal(t, "1", row[0])
	assert.Equal(t, "2", row[1])
	assert.Equal(t, "n", row[2])
	// 首个 "id" 保留原生列名，重复列追加别名后缀
	assert.Equal(t, "id", columns[0])
	assert.Contains(t, columns[1], "id_")
	assert.Contains(t, columns[1], "[别名]")
	assert.NotEqual(t, columns[0], columns[1])
}

// TestBuildExplainSQL Explain SQL 拼装：仅加 EXPLAIN 前缀，format 剥离属 das 层。
func TestBuildExplainSQL(t *testing.T) {
	assert.Equal(t, "EXPLAIN SELECT 1", buildExplainSQL("SELECT 1"))
	assert.Equal(t, "EXPLAIN SELECT c1 FROM t", buildExplainSQL("SELECT c1 FROM t"))
}

// TestPingUnreachable Ping 对不可达地址返回错误而非 panic。
func TestPingUnreachable(t *testing.T) {
	a := New()
	cfg := database.ConnectionConfig{
		Host:    "127.0.0.1",
		Port:    1,
		User:    "test",
		Timeout: 300 * time.Millisecond,
	}
	err := a.Ping(context.Background(), cfg)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "clickhouse ping")
}

// TestQueryRealServer 真实连通测试：
// 设置 GORDS_TEST_CLICKHOUSE_DSN（host:port）及可选的
// GORDS_TEST_CLICKHOUSE_USER/PASSWORD/DATABASE 后运行真实 Query/Explain，
// 未设置时跳过。
func TestQueryRealServer(t *testing.T) {
	addr := os.Getenv("GORDS_TEST_CLICKHOUSE_DSN")
	if addr == "" {
		t.Skip("GORDS_TEST_CLICKHOUSE_DSN not set, skip real ClickHouse connectivity test")
	}

	cfg := database.ConnectionConfig{
		InstanceID: 9999,
		Host:       addr,
		Port:       9000,
		User:       getenvDefault("GORDS_TEST_CLICKHOUSE_USER", "default"),
		Password:   os.Getenv("GORDS_TEST_CLICKHOUSE_PASSWORD"),
		Schema:     getenvDefault("GORDS_TEST_CLICKHOUSE_DATABASE", "default"),
		Timeout:    10 * time.Second,
	}
	req := database.QueryRequest{
		SQL:     "SELECT number, toString(number) AS s FROM system.numbers LIMIT 3",
		Timeout: 10 * time.Second,
		MaxRows: 2,
	}

	a := New()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := a.Query(ctx, cfg, req)
	require.NoError(t, err)
	assert.Equal(t, []string{"number", "s"}, res.Columns)
	assert.Len(t, res.Rows, 2, "MaxRows=2 must truncate result to 2 rows")
	assert.True(t, res.Truncated, "result must be marked truncated")

	explainRes, err := a.Explain(ctx, cfg, database.QueryRequest{
		SQL:     "SELECT 1",
		Timeout: 10 * time.Second,
	})
	require.NoError(t, err)
	assert.NotEmpty(t, explainRes.Columns)
	assert.NotEmpty(t, explainRes.Rows)
}

// TestConnectErrorReturnsWrapped 不可路由地址配合短超时：建连失败错误路径
// 正常返回（Ping 错误路径会主动 Close，不泄漏连接），不依赖真实服务。
func TestConnectErrorReturnsWrapped(t *testing.T) {
	a := New()
	cfg := database.ConnectionConfig{
		Host:    "10.255.255.1", // 不可路由地址，配合短超时必然失败
		Port:    9000,
		User:    "test",
		Timeout: 500 * time.Millisecond,
	}
	start := time.Now()
	_, err := a.Query(context.Background(), cfg, database.QueryRequest{SQL: "SELECT 1"})
	assert.Error(t, err)
	assert.Less(t, time.Since(start), 10*time.Second, "dial timeout must not hang the call")
}

// TestQueryTimeoutBoundsCall 请求超时覆盖整个执行体（建连+查询）：
// 不可达地址 + 短 Timeout 的 Query 应在超时量级内返回错误，不会长时间挂起；
// Explain 走同一执行体，同样受限；req.Timeout 未设置时回退 cfg.Timeout。
func TestQueryTimeoutBoundsCall(t *testing.T) {
	a := New()
	cfg := database.ConnectionConfig{
		InstanceID: 1,
		Host:       "127.0.0.1",
		Port:       1, // 保留端口，必然无监听
		User:       "test",
		Schema:     "default",
		Timeout:    1 * time.Second,
	}

	start := time.Now()
	_, err := a.Query(context.Background(), cfg, database.QueryRequest{
		SQL:     "SELECT 1",
		Timeout: 1 * time.Second,
	})
	assert.Error(t, err, "unreachable host must return error")
	assert.Less(t, time.Since(start), 5*time.Second, "query with 1s timeout must fail within timeout magnitude")

	start = time.Now()
	_, err = a.Explain(context.Background(), cfg, database.QueryRequest{
		SQL:     "SELECT 1",
		Timeout: 1 * time.Second,
	})
	assert.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second, "explain with 1s timeout must fail within timeout magnitude")

	// req.Timeout 未设置时回退 cfg.Timeout，同样约束调用时长
	start = time.Now()
	_, err = a.Query(context.Background(), cfg, database.QueryRequest{SQL: "SELECT 1"})
	assert.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second, "cfg.Timeout fallback must also bound the call")
}

// TestConnectMergesExtraSettings connect 的 Settings 传递路径：
// SessionParams 与 extra（如 mutations_sync=0）合并后的结果必须真正作为
// Options.Settings 下发（经 openConn seam 捕获断言），同名键以 extra 为准。
func TestConnectMergesExtraSettings(t *testing.T) {
	var captured *clickhouse.Options
	orig := openConn
	openConn = func(opts *clickhouse.Options) (driver.Conn, error) {
		captured = opts
		return nil, errors.New("open stub") // 捕获后立即失败，无需真实 Conn
	}
	t.Cleanup(func() { openConn = orig })

	a := &Adapter{}
	ctx := context.Background()

	// SessionParams + extra 合并
	_, _ = a.connect(ctx, database.ConnectionConfig{
		SessionParams: map[string]string{"max_execution_time": "30"},
	}, clickhouse.Settings{"mutations_sync": "0"})
	require.NotNil(t, captured, "openConn 未被调用，Settings 传递路径断裂")
	assert.Equal(t, "30", captured.Settings["max_execution_time"])
	assert.Equal(t, "0", captured.Settings["mutations_sync"])

	// 同名键 extra 覆盖 SessionParams
	captured = nil
	_, _ = a.connect(ctx, database.ConnectionConfig{
		SessionParams: map[string]string{"mutations_sync": "2"},
	}, clickhouse.Settings{"mutations_sync": "0"})
	require.NotNil(t, captured)
	assert.Equal(t, "0", captured.Settings["mutations_sync"], "extra 必须覆盖 SessionParams")

	// 仅 SessionParams（extra 为 nil）：行为不变
	captured = nil
	_, _ = a.connect(ctx, database.ConnectionConfig{
		SessionParams: map[string]string{"max_execution_time": "30"},
	}, nil)
	require.NotNil(t, captured)
	assert.Equal(t, "30", captured.Settings["max_execution_time"])

	// 均未设置：Settings 为 nil
	captured = nil
	_, _ = a.connect(ctx, database.ConnectionConfig{}, nil)
	require.NotNil(t, captured)
	assert.Nil(t, captured.Settings)
}

// --- 测试辅助 ---

func strPtr(s string) interface{} { return &s }

// nullableString 模拟 Nullable(String) 非 NULL：ScanType 为 *string，Scan 进 **string。
func nullableString(s string) interface{} {
	inner := s
	return &inner
}

// nullableStringNil 模拟 Nullable(String) 为 NULL：内层指针为 nil。
func nullableStringNil() interface{} {
	var inner *string
	return &inner
}

// nullableTimeNil 模拟 Nullable(DateTime) 为 NULL。
func nullableTimeNil() interface{} {
	var inner *time.Time
	return &inner
}

func uint64Val(v uint64) *uint64 { return &v }

func int32Val(v int32) *int32 { return &v }

func float64Val(v float64) *float64 { return &v }

func boolVal(v bool) *bool { return &v }

func getenvDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
