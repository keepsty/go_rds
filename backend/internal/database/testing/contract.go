package dbtesting

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/keepsty/go_rds/internal/database"
)

// RunAdapterContract 对适配器执行基线契约断言：
//
//  1. Type() 非空；
//  2. Capabilities() 非空、无空值、无重复；
//  3. Ping 使用必然失败的配置（不可达端口）时返回错误而非 panic；
//  4. Close() 可安全调用。
//
// 传入的 adapter 应为尚未注册到 Registry 的独立实例（本函数不修改全局状态）。
// 真实驱动的连通性契约由 Wave 2 各适配器测试自行提供可达 DSN 后补充。
//
// 各驱动子包（tidb/clickhouse/doris/redis）在自己的测试中调用本函数，
// 断言适配器满足 Adapter 基线契约。
func RunAdapterContract(t *testing.T, a database.Adapter) {
	t.Helper()
	runAdapterContract(t, a)
}

// contractT 是 runAdapterContract 实际依赖的最小接口，
// 既兼容 *testing.T，也便于测试注入 fake，避免追逐
// 不同 Go 版本下 testing.TB 接口的差异。
type contractT interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
	Errorf(format string, args ...any)
}

// knownTypes 是 DatabaseType 的合法取值集合，用于契约校验，
// 防止实现笔误（如 "TIDB"）导致 Registry 路由不到。
var knownTypes = map[database.DatabaseType]struct{}{
	database.TypeMySQL:      {},
	database.TypeTiDB:       {},
	database.TypeClickHouse: {},
	database.TypeDoris:      {},
	database.TypeRedis:      {},
}

// runAdapterContract 为 RunAdapterContract 的实现体，接受 contractT 以便
// 测试注入可记录失败的 fake T（避免负例污染真实测试结果）。
func runAdapterContract(t contractT, a database.Adapter) {
	t.Helper()

	if isNilAdapterValue(a) {
		t.Fatal("RunAdapterContract: adapter must not be nil")
		return
	}

	// 1. Type() 非空且必须是已知数据库类型
	typ := a.Type()
	assert.NotEmpty(t, string(typ), "Adapter.Type() must not be empty")
	_, known := knownTypes[typ]
	assert.True(t, known, "Adapter.Type() %q must be one of the known database types "+
		"(MySQL/TiDB/ClickHouse/Doris/Redis)", typ)

	// 2. Capabilities() 非空且无重复、无空值
	caps := a.Capabilities()
	assert.NotEmpty(t, caps, "Adapter.Capabilities() must not be empty")

	seen := make(map[database.Capability]struct{}, len(caps))
	for _, c := range caps {
		assert.NotEmpty(t, string(c), "capability must not be empty")
		_, dup := seen[c]
		assert.False(t, dup, "duplicate capability %q", c)
		seen[c] = struct{}{}
	}

	// 3. Ping 对必然失败的配置返回错误（错误分类细节由各驱动测试自行断言）
	badCfg := database.ConnectionConfig{
		InstanceID: 0,
		Host:       "127.0.0.1",
		Port:       1, // 保留端口，必然无监听
		User:       "contract-test",
		Timeout:    300 * time.Millisecond,
	}
	assert.Error(t, a.Ping(context.Background(), badCfg),
		"Ping with unreachable config must return an error, not panic")

	// 4. Close 可安全调用
	assert.NoError(t, a.Close())
}

// isNilAdapterValue 判断接口值为 nil 或持有 nil 指针。
func isNilAdapterValue(a database.Adapter) bool {
	if a == nil {
		return true
	}
	// 指针/函数等类型化 nil 不会通过 == nil 比较，需反射判断
	switch v := reflect.ValueOf(a); v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func:
		return v.IsNil()
	default:
		return false
	}
}
