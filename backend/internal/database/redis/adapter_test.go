package redis

import (
	"context"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbtesting "github.com/keepsty/go_rds/internal/database/testing"

	"github.com/keepsty/go_rds/internal/database"
)

// TestAdapterContract 基线契约：类型合法、能力声明无重复、不可达 Ping 返回错误、Close 安全。
func TestAdapterContract(t *testing.T) {
	dbtesting.RunAdapterContract(t, New())
}

// TestTypeAndCapabilities 离线单测：类型与能力声明。
func TestTypeAndCapabilities(t *testing.T) {
	a := New()

	assert.Equal(t, database.TypeRedis, a.Type())

	caps := a.Capabilities()
	assert.Len(t, caps, 3)
	assert.Contains(t, caps, database.CapKVRead)
	assert.Contains(t, caps, database.CapKVWrite)
	// 巡检 engine 按 CapMetadata 门控（INFO 属只读元数据），缺声明会导致
	// Redis 实例被判 not_applicable 跳过全部巡检规则。
	assert.Contains(t, caps, database.CapMetadata)
}

// TestCloseNoop 离线单测：Close 幂等且返回 nil。
func TestCloseNoop(t *testing.T) {
	a := New()
	assert.NoError(t, a.Close())
	assert.NoError(t, a.Close())
}

// TestExecuteCommandParamValidation 离线单测：cmd 参数校验路径
// （校验在建连之前，使用不可达地址即可证明未触发网络调用）。
func TestExecuteCommandParamValidation(t *testing.T) {
	a := New()
	cfg := database.ConnectionConfig{Host: "127.0.0.1", Port: 1, Timeout: 100 * time.Millisecond}

	cases := map[string][]string{
		"nil cmd":      nil,
		"empty cmd":    {},
		"blank cmd[0]": {"", "key"},
	}
	for name, cmd := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := a.ExecuteCommand(context.Background(), cfg, cmd, database.KVOptions{})
			assert.Error(t, err)
			assert.Equal(t, database.QueryResult{}, res)
		})
	}
}

// TestScanKeysParamValidation 离线单测：limit 校验路径。
func TestScanKeysParamValidation(t *testing.T) {
	a := New()
	cfg := database.ConnectionConfig{Host: "127.0.0.1", Port: 1, Timeout: 100 * time.Millisecond}

	for _, limit := range []int64{0, -1} {
		keys, err := a.ScanKeys(context.Background(), cfg, "*", limit)
		assert.Error(t, err)
		assert.Nil(t, keys)
	}
}

// TestKVResultToRows 离线单测：结果映射辅助函数（interface/slice/int/nil → QueryResult 行）。
func TestKVResultToRows(t *testing.T) {
	cases := []struct {
		name string
		val  any
		want [][]any
	}{
		{name: "nil", val: nil, want: [][]any{{nil}}},
		{name: "string scalar", val: "OK", want: [][]any{{"OK"}}},
		{name: "int64 scalar", val: int64(5), want: [][]any{{"5"}}},
		{name: "int scalar", val: 7, want: [][]any{{"7"}}},
		{name: "float scalar", val: 1.5, want: [][]any{{"1.5"}}},
		{name: "bool scalar true", val: true, want: [][]any{{"1"}}},
		{name: "bool scalar false", val: false, want: [][]any{{"0"}}},
		{name: "slice with nil item", val: []any{"a", int64(2), nil}, want: [][]any{{"a"}, {"2"}, {nil}}},
		{name: "empty slice", val: []any{}, want: [][]any{}},
		{name: "string slice", val: []string{"k1", "k2"}, want: [][]any{{"k1"}, {"k2"}}},
		{
			name: "map sorted entries",
			val:  map[string]any{"b": int64(2), "a": "1"},
			want: [][]any{{"a=1"}, {"b=2"}},
		},
		{
			name: "string map sorted entries",
			val:  map[string]string{"b": "2", "a": "1"},
			want: [][]any{{"a=1"}, {"b=2"}},
		},
		{
			// RESP3 主可达分支：go-redis 泛型 Do 返回 map[interface{}]interface{}，
			// 全为 string key 时按 key 排序
			name: "any-map all string keys sorted",
			val:  map[any]any{"b": int64(2), "a": "1"},
			want: [][]any{{"a=1"}, {"b=2"}},
		},
		{
			// map 值为 nil（NULL）渲染为 "key="（空串），与标量 NULL 约定对齐
			name: "any-map nil value renders empty",
			val:  map[any]any{"a": nil, "b": "x"},
			want: [][]any{{"a="}, {"b=x"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, kvResultToRows(tc.val))
		})
	}
}

// TestKVResultToRowsAnyMapUnordered 覆盖 map[any]any 含非 string key 时
// 退化为无序迭代的路径（结果不保证顺序，按集合断言）。
func TestKVResultToRowsAnyMapUnordered(t *testing.T) {
	rows := kvResultToRows(map[any]any{int64(1): "one", "a": "1", true: "yes"})

	assert.Len(t, rows, 3)
	assert.ElementsMatch(t, [][]any{{"1=one"}, {"a=1"}, {"1=yes"}}, rows)
}

// TestScalarToString 覆盖 default 分支（未知类型走 fmt.Sprint 兜底）。
func TestScalarToString(t *testing.T) {
	assert.Equal(t, "42", scalarToString(uint8(42)))
	assert.Nil(t, scalarToString(nil))
}

// TestRedisIntegration 环境变量门控的真实连通测试：
// 设置 GORDS_TEST_REDIS_ADDR（如 127.0.0.1:6379）时执行 PING/SET/GET/SCAN
// 序列并清理，未设置时跳过。
func TestRedisIntegration(t *testing.T) {
	addr := os.Getenv("GORDS_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("GORDS_TEST_REDIS_ADDR not set, skip real redis integration test")
	}

	host, portStr, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	a := New()
	cfg := database.ConnectionConfig{Host: host, Port: port, Timeout: 5 * time.Second}
	ctx := context.Background()

	key := "gords:adapter-test:foo"
	dbKey := "gords:adapter-test:dbindex"
	prefix := "gords:adapter-test:scan:"

	// 清理：无论测试中途是否失败都不泄漏测试键（含 db 1）
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, _ = a.ExecuteCommand(cleanCtx, cfg,
			[]string{"DEL", key, prefix + "a", prefix + "b", prefix + "c"}, database.KVOptions{})
		_, _ = a.ExecuteCommand(cleanCtx, cfg, []string{"DEL", dbKey}, database.KVOptions{DBIndex: 1})
	})

	// PING
	require.NoError(t, a.Ping(ctx, cfg))
	res, err := a.ExecuteCommand(ctx, cfg, []string{"SET", key, "bar"}, database.KVOptions{})
	require.NoError(t, err)
	assert.Equal(t, "SET", res.Columns[0])
	assert.Equal(t, [][]any{{"OK"}}, res.Rows)
	assert.Zero(t, res.AffectedRows)

	// GET
	res, err = a.ExecuteCommand(ctx, cfg, []string{"GET", key}, database.KVOptions{})
	require.NoError(t, err)
	assert.Equal(t, [][]any{{"bar"}}, res.Rows)

	// GET 不存在的 key → 单行 NULL（redis.Nil 映射）
	res, err = a.ExecuteCommand(ctx, cfg, []string{"GET", "gords:adapter-test:missing"}, database.KVOptions{})
	require.NoError(t, err)
	assert.Equal(t, [][]any{{nil}}, res.Rows)

	// DBIndex：db 1 写入后 db 0 不可见，db 1 可见
	_, err = a.ExecuteCommand(ctx, cfg, []string{"SET", dbKey, "v1"}, database.KVOptions{DBIndex: 1})
	require.NoError(t, err)

	res, err = a.ExecuteCommand(ctx, cfg, []string{"GET", dbKey}, database.KVOptions{DBIndex: 0})
	require.NoError(t, err)
	assert.Equal(t, [][]any{{nil}}, res.Rows)

	res, err = a.ExecuteCommand(ctx, cfg, []string{"GET", dbKey}, database.KVOptions{DBIndex: 1})
	require.NoError(t, err)
	assert.Equal(t, [][]any{{"v1"}}, res.Rows)

	// SCAN：写入 3 个 key，pattern 扫描与 limit 截断
	for _, k := range []string{prefix + "a", prefix + "b", prefix + "c"} {
		_, err := a.ExecuteCommand(ctx, cfg, []string{"SET", k, "1"}, database.KVOptions{})
		require.NoError(t, err)
	}

	keys, err := a.ScanKeys(ctx, cfg, prefix+"*", 10)
	require.NoError(t, err)
	assert.Len(t, keys, 3)

	keys, err = a.ScanKeys(ctx, cfg, prefix+"*", 2)
	require.NoError(t, err)
	assert.Len(t, keys, 2)
}
