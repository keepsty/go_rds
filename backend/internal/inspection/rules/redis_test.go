// redis_test.go 为 Redis 巡检规则的离线测试（GORDS 阶段 E / E3b）：
// 全部基于 mock KVAdapter，不依赖真实 Redis 连接。覆盖：
//   - 构造函数契约（NewRedisRules 的 ID/ApplyTo 集合）；
//   - 四条规则的正常/阈值边界（≥ 与 < 的边界值恰好落在阈值上）/
//     特殊口径（maxmemory 未设、无流量、maxclients 未设）/失败关闭
//     （字段缺失、非 KVAdapter、命令错误）路径。
package rules

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/models"
)

// mockRedisKV KVAdapter 离线 mock：按 "INFO <section>" 分发预置响应。
type mockRedisKV struct {
	responses map[string]database.QueryResult // key: strings.Join(cmd, " ")
	err       error                           // 非nil 时所有命令返回该错误
}

func (m *mockRedisKV) Type() database.DatabaseType { return database.TypeRedis }

func (m *mockRedisKV) Capabilities() []database.Capability {
	return []database.Capability{database.CapKVRead, database.CapKVWrite}
}

func (m *mockRedisKV) Ping(context.Context, database.ConnectionConfig) error { return nil }

func (m *mockRedisKV) Close() error { return nil }

func (m *mockRedisKV) ExecuteCommand(_ context.Context, _ database.ConnectionConfig, cmd []string, _ database.KVOptions) (database.QueryResult, error) {
	if m.err != nil {
		return database.QueryResult{}, m.err
	}
	res, ok := m.responses[strings.Join(cmd, " ")]
	if !ok {
		return database.QueryResult{}, errors.New("mockRedisKV: 未配置命令 " + strings.Join(cmd, " "))
	}
	return res, nil
}

func (m *mockRedisKV) ScanKeys(context.Context, database.ConnectionConfig, string, int64) ([]string, error) {
	return nil, errors.New("mockRedisKV: ScanKeys 未实现")
}

// redisPlainAdapter 仅实现 Adapter（未实现 KVAdapter），用于断言失败路径。
type redisPlainAdapter struct{}

func (redisPlainAdapter) Type() database.DatabaseType { return database.TypeRedis }

func (redisPlainAdapter) Capabilities() []database.Capability { return nil }

func (redisPlainAdapter) Ping(context.Context, database.ConnectionConfig) error { return nil }

func (redisPlainAdapter) Close() error { return nil }

// redisInfoText 构造 INFO bulk string 文本（\r\n 行结尾，含段落注释行，
// 与真实 Redis INFO 输出形态一致；map 按 key 排序保证确定性）。
func redisInfoText(section string, kv map[string]string) string {
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	b.WriteString("# " + section + "\r\n")
	for _, k := range keys {
		b.WriteString(k)
		b.WriteString(":")
		b.WriteString(kv[k])
		b.WriteString("\r\n")
	}
	return b.String()
}

func redisInfoResult(text string) database.QueryResult {
	// INFO 为标量响应，经 redis adapter kvResultToRows 映射为单行单列整段文本。
	return database.QueryResult{Columns: []string{"INFO"}, Rows: [][]any{{text}}}
}

func redisTestCfg() database.ConnectionConfig {
	return database.ConnectionConfig{InstanceID: 1, Host: "127.0.0.1", Port: 6379}
}

// assertRedisFilled 断言 ItemResult 契约字段全填充（Value/Threshold/
// Advice/Category/FindingKey），与 E3a 的 assertFilled 同职责、独立实现。
func assertRedisFilled(t *testing.T, item models.ItemResult, wantSeverity string) {
	t.Helper()
	if item.Severity != wantSeverity {
		t.Fatalf("severity = %q, want %q (item=%+v)", item.Severity, wantSeverity, item)
	}
	for name, v := range map[string]string{
		"Value":      item.Value,
		"Threshold":  item.Threshold,
		"Advice":     item.Advice,
		"Category":   item.Category,
		"FindingKey": item.FindingKey,
	} {
		if v == "" {
			t.Fatalf("字段 %s 未填充 (item=%+v)", name, item)
		}
	}
}

// mustRedisCheck 执行规则并断言成功返回。
func mustRedisCheck(t *testing.T, r redisRuleChecker, kv database.Adapter) models.ItemResult {
	t.Helper()
	item, err := r.Check(context.Background(), redisTestCfg(), kv)
	if err != nil {
		t.Fatalf("Check 返回意外错误: %v", err)
	}
	return item
}

// redisRuleChecker 测试内最小接口（四条 Redis 规则同构方法集）。
type redisRuleChecker interface {
	Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error)
}

// TestNewRedisRulesContract 断言构造函数返回的规则集契约：
// 数量、ID 集合、ApplyTo 均为 TypeRedis。
func TestNewRedisRulesContract(t *testing.T) {
	list := NewRedisRules()
	wantIDs := []string{
		"REDIS-MEM-001",
		"REDIS-HIT-002",
		"REDIS-CONN-003",
		"REDIS-PERSIST-004",
	}
	if len(list) != len(wantIDs) {
		t.Fatalf("NewRedisRules 返回 %d 条规则, want %d", len(list), len(wantIDs))
	}
	gotIDs := make([]string, 0, len(list))
	for i, r := range list {
		gotIDs = append(gotIDs, r.ID())
		applyTo := r.ApplyTo()
		if len(applyTo) != 1 || applyTo[0] != database.TypeRedis {
			t.Fatalf("规则 %s ApplyTo = %v, want [TypeRedis]", r.ID(), applyTo)
		}
		if r.ID() != wantIDs[i] {
			t.Fatalf("规则[%d] ID = %q, want %q", i, r.ID(), wantIDs[i])
		}
	}
}

// ---------- REDIS-MEM-001 ----------

func TestRedisMemoryUsage(t *testing.T) {
	r := redisMemoryUsageRule{}

	cases := []struct {
		name       string
		used       string
		max        string // "" 表示不输出 maxmemory 字段
		wantSev    string
		wantSubstr string // Detail 应包含的关键子串
	}{
		{"50%健康", "5242880", "10485760", models.SeverityOK, "健康水位"},
		{"恰好80%预警边界", "8388608", "10485760", models.SeverityWarning, "预警"},
		{"恰好90%严重边界", "9437184", "10485760", models.SeverityCritical, "严重"},
		{"95%严重", "9961472", "10485760", models.SeverityCritical, "严重"},
		{"maxmemory为0未设上限", "1048576", "0", models.SeverityWarning, "maxmemory"},
		{"maxmemory字段缺失", "1048576", "", models.SeverityWarning, "maxmemory"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			kv := map[string]string{"used_memory": c.used}
			if c.max != "" {
				kv["maxmemory"] = c.max
			}
			mock := &mockRedisKV{responses: map[string]database.QueryResult{
				"INFO memory": redisInfoResult(redisInfoText("memory", kv)),
			}}
			item := mustRedisCheck(t, r, mock)
			assertRedisFilled(t, item, c.wantSev)
			if !strings.Contains(item.Detail, c.wantSubstr) {
				t.Fatalf("Detail = %q, want 包含 %q", item.Detail, c.wantSubstr)
			}
			if item.RuleID != "REDIS-MEM-001" || item.Category != "memory" || item.FindingKey != "memory_usage" {
				t.Fatalf("契约字段不符: %+v", item)
			}
		})
	}
}

func TestRedisMemoryUsageErrors(t *testing.T) {
	r := redisMemoryUsageRule{}

	t.Run("缺少used_memory", func(t *testing.T) {
		mock := &mockRedisKV{responses: map[string]database.QueryResult{
			"INFO memory": redisInfoResult(redisInfoText("memory", map[string]string{"maxmemory": "1000"})),
		}}
		if _, err := r.Check(context.Background(), redisTestCfg(), mock); err == nil {
			t.Fatal("缺少 used_memory 应返回 error（失败关闭）")
		}
	})
	t.Run("maxmemory非法值", func(t *testing.T) {
		mock := &mockRedisKV{responses: map[string]database.QueryResult{
			"INFO memory": redisInfoResult(redisInfoText("memory", map[string]string{"used_memory": "10", "maxmemory": "abc"})),
		}}
		if _, err := r.Check(context.Background(), redisTestCfg(), mock); err == nil {
			t.Fatal("maxmemory=abc 应返回 error")
		}
	})
	t.Run("used_memory为负值", func(t *testing.T) {
		mock := &mockRedisKV{responses: map[string]database.QueryResult{
			"INFO memory": redisInfoResult(redisInfoText("memory", map[string]string{"used_memory": "-1", "maxmemory": "1000"})),
		}}
		if _, err := r.Check(context.Background(), redisTestCfg(), mock); err == nil {
			t.Fatal("used_memory=-1 应返回 error（负值不可信）")
		}
	})
	t.Run("INFO响应非字符串", func(t *testing.T) {
		// INFO 标量响应经 adapter 应为字符串；非字符串（如数值）说明
		// 响应形态异常，拒绝解析（redisINFOSection 返回 error）。
		mock := &mockRedisKV{responses: map[string]database.QueryResult{
			"INFO memory": database.QueryResult{Columns: []string{"INFO"}, Rows: [][]any{{int64(42)}}},
		}}
		if _, err := r.Check(context.Background(), redisTestCfg(), mock); err == nil {
			t.Fatal("INFO 响应为非字符串应返回 error")
		}
	})
	t.Run("命令执行错误", func(t *testing.T) {
		mock := &mockRedisKV{err: errors.New("connection refused")}
		if _, err := r.Check(context.Background(), redisTestCfg(), mock); err == nil {
			t.Fatal("命令错误应返回 error")
		}
	})
	t.Run("非KVAdapter", func(t *testing.T) {
		if _, err := r.Check(context.Background(), redisTestCfg(), redisPlainAdapter{}); err == nil {
			t.Fatal("未实现 KVAdapter 应返回 error")
		}
	})
	t.Run("nil adapter", func(t *testing.T) {
		if _, err := r.Check(context.Background(), redisTestCfg(), nil); err == nil {
			t.Fatal("nil adapter 应返回 error")
		}
	})
	t.Run("ctx已取消", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := r.Check(ctx, redisTestCfg(), &mockRedisKV{}); err == nil {
			t.Fatal("ctx 已取消应返回 error")
		}
	})
}

// ---------- REDIS-HIT-002 ----------

func TestRedisHitRate(t *testing.T) {
	r := redisHitRateRule{}

	cases := []struct {
		name     string
		hits     string
		misses   string
		wantSev  string
		wantSubs string
	}{
		{"无流量", "0", "0", models.SeverityOK, "无流量"},
		{"90%健康", "90", "10", models.SeverityOK, "健康"},
		{"恰好80%边界(不算预警)", "80", "20", models.SeverityOK, "健康"},
		{"79%预警", "79", "21", models.SeverityWarning, "预警"},
		{"恰好50%边界(不算严重)", "50", "50", models.SeverityWarning, "预警"},
		{"49%严重", "49", "51", models.SeverityCritical, "严重"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mock := &mockRedisKV{responses: map[string]database.QueryResult{
				"INFO stats": redisInfoResult(redisInfoText("stats", map[string]string{
					"keyspace_hits":   c.hits,
					"keyspace_misses": c.misses,
				})),
			}}
			item := mustRedisCheck(t, r, mock)
			assertRedisFilled(t, item, c.wantSev)
			if !strings.Contains(item.Detail, c.wantSubs) {
				t.Fatalf("Detail = %q, want 包含 %q", item.Detail, c.wantSubs)
			}
			if item.Category != "performance" || item.FindingKey != "hit_rate" {
				t.Fatalf("契约字段不符: %+v", item)
			}
		})
	}
}

func TestRedisHitRateErrors(t *testing.T) {
	r := redisHitRateRule{}

	t.Run("缺少keyspace_hits", func(t *testing.T) {
		mock := &mockRedisKV{responses: map[string]database.QueryResult{
			"INFO stats": redisInfoResult(redisInfoText("stats", map[string]string{"keyspace_misses": "1"})),
		}}
		if _, err := r.Check(context.Background(), redisTestCfg(), mock); err == nil {
			t.Fatal("缺少 keyspace_hits 应返回 error")
		}
	})
	t.Run("keyspace_hits为负值", func(t *testing.T) {
		mock := &mockRedisKV{responses: map[string]database.QueryResult{
			"INFO stats": redisInfoResult(redisInfoText("stats", map[string]string{
				"keyspace_hits": "-5", "keyspace_misses": "10",
			})),
		}}
		if _, err := r.Check(context.Background(), redisTestCfg(), mock); err == nil {
			t.Fatal("keyspace_hits=-5 应返回 error（负值不可信）")
		}
	})
	t.Run("keyspace_misses为负值", func(t *testing.T) {
		mock := &mockRedisKV{responses: map[string]database.QueryResult{
			"INFO stats": redisInfoResult(redisInfoText("stats", map[string]string{
				"keyspace_hits": "10", "keyspace_misses": "-5",
			})),
		}}
		if _, err := r.Check(context.Background(), redisTestCfg(), mock); err == nil {
			t.Fatal("keyspace_misses=-5 应返回 error（负值不可信）")
		}
	})
	t.Run("非KVAdapter", func(t *testing.T) {
		if _, err := r.Check(context.Background(), redisTestCfg(), redisPlainAdapter{}); err == nil {
			t.Fatal("未实现 KVAdapter 应返回 error")
		}
	})
}

// ---------- REDIS-CONN-003 ----------

func redisClientsMock(connected, maxclients string) *mockRedisKV {
	// maxclients 与 connected_clients 同在 INFO clients 段（Redis ≥6.2）。
	clients := map[string]string{"connected_clients": connected}
	if maxclients != "" {
		clients["maxclients"] = maxclients
	}
	return &mockRedisKV{responses: map[string]database.QueryResult{
		"INFO clients": redisInfoResult(redisInfoText("clients", clients)),
	}}
}

func TestRedisClients(t *testing.T) {
	r := redisClientsRule{}

	cases := []struct {
		name       string
		connected  string
		maxclients string // "" 表示 clients 段无该字段
		wantSev    string
		wantSubs   string
	}{
		{"maxclients未设跳过判定", "50", "", models.SeverityOK, "maxclients"},
		{"maxclients为0跳过判定", "50", "0", models.SeverityOK, "maxclients"},
		{"50%健康", "50", "100", models.SeverityOK, "健康"},
		{"恰好80%预警边界", "80", "100", models.SeverityWarning, "预警"},
		{"恰好90%严重边界", "90", "100", models.SeverityCritical, "严重"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			item := mustRedisCheck(t, r, redisClientsMock(c.connected, c.maxclients))
			assertRedisFilled(t, item, c.wantSev)
			if !strings.Contains(item.Detail, c.wantSubs) {
				t.Fatalf("Detail = %q, want 包含 %q", item.Detail, c.wantSubs)
			}
			if item.Category != "connections" || item.FindingKey != "clients_usage" {
				t.Fatalf("契约字段不符: %+v", item)
			}
		})
	}

	// 对照用例：maxclients 仅出现在 memory 段（老版本形态 + 极端场景）
	// 时不得跨段误取——clients 段无该字段必须走"未设置跳过"降级路径，
	// 保证不会因 memory 段存在同名值而误判占比。
	t.Run("memory段存在maxclients不误取", func(t *testing.T) {
		mock := &mockRedisKV{responses: map[string]database.QueryResult{
			"INFO clients": redisInfoResult(redisInfoText("clients", map[string]string{
				"connected_clients": "90",
			})),
			"INFO memory": redisInfoResult(redisInfoText("memory", map[string]string{
				"used_memory": "100", "maxclients": "100",
			})),
		}}
		item := mustRedisCheck(t, r, mock)
		assertRedisFilled(t, item, models.SeverityOK)
		if !strings.Contains(item.Detail, "maxclients") {
			t.Fatalf("Detail = %q, want 注明 maxclients 未设置", item.Detail)
		}
	})
}

func TestRedisClientsErrors(t *testing.T) {
	r := redisClientsRule{}

	t.Run("缺少connected_clients", func(t *testing.T) {
		mock := &mockRedisKV{responses: map[string]database.QueryResult{
			"INFO clients": redisInfoResult(redisInfoText("clients", map[string]string{
				"maxclients": "100",
			})),
		}}
		if _, err := r.Check(context.Background(), redisTestCfg(), mock); err == nil {
			t.Fatal("缺少 connected_clients 应返回 error")
		}
	})
	t.Run("maxclients非法值", func(t *testing.T) {
		mock := redisClientsMock("10", "abc")
		if _, err := r.Check(context.Background(), redisTestCfg(), mock); err == nil {
			t.Fatal("maxclients=abc 应返回 error")
		}
	})
	t.Run("非KVAdapter", func(t *testing.T) {
		if _, err := r.Check(context.Background(), redisTestCfg(), redisPlainAdapter{}); err == nil {
			t.Fatal("未实现 KVAdapter 应返回 error")
		}
	})
}

// ---------- REDIS-PERSIST-004 ----------

func redisPersistMock(kv map[string]string) *mockRedisKV {
	return &mockRedisKV{responses: map[string]database.QueryResult{
		"INFO persistence": redisInfoResult(redisInfoText("persistence", kv)),
	}}
}

func TestRedisPersistence(t *testing.T) {
	r := redisPersistenceRule{}

	cases := []struct {
		name     string
		info     map[string]string
		wantSev  string
		wantSubs string
	}{
		{"全部正常", map[string]string{
			"rdb_last_bgsave_status": "ok", "aof_enabled": "1", "aof_last_bgrewrite_status": "ok",
		}, models.SeverityOK, "BGSAVE 正常"},
		{"rdb失败critical", map[string]string{
			"rdb_last_bgsave_status": "err", "aof_enabled": "1", "aof_last_bgrewrite_status": "ok",
		}, models.SeverityCritical, "BGSAVE"},
		{"aof开启且重写失败warning", map[string]string{
			"rdb_last_bgsave_status": "ok", "aof_enabled": "1", "aof_last_bgrewrite_status": "err",
		}, models.SeverityWarning, "BGREWRITEAOF"},
		{"rdb失败优先critical", map[string]string{
			"rdb_last_bgsave_status": "err", "aof_enabled": "1", "aof_last_bgrewrite_status": "err",
		}, models.SeverityCritical, "BGSAVE"},
		{"aof未开启时bgrewrite失败不误报", map[string]string{
			"rdb_last_bgsave_status": "ok", "aof_enabled": "0", "aof_last_bgrewrite_status": "err",
		}, models.SeverityOK, "BGSAVE 正常"},
		{"aof字段缺失按未开启", map[string]string{
			"rdb_last_bgsave_status": "ok",
		}, models.SeverityOK, "BGSAVE 正常"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			item := mustRedisCheck(t, r, redisPersistMock(c.info))
			assertRedisFilled(t, item, c.wantSev)
			if !strings.Contains(item.Detail, c.wantSubs) {
				t.Fatalf("Detail = %q, want 包含 %q", item.Detail, c.wantSubs)
			}
			if item.Category != "persistence" || item.FindingKey != "persistence" {
				t.Fatalf("契约字段不符: %+v", item)
			}
		})
	}
}

func TestRedisPersistenceErrors(t *testing.T) {
	r := redisPersistenceRule{}

	t.Run("缺少rdb_last_bgsave_status", func(t *testing.T) {
		if _, err := r.Check(context.Background(), redisTestCfg(), redisPersistMock(map[string]string{
			"aof_enabled": "1",
		})); err == nil {
			t.Fatal("缺少 rdb_last_bgsave_status 应返回 error")
		}
	})
	t.Run("命令执行错误", func(t *testing.T) {
		if _, err := r.Check(context.Background(), redisTestCfg(), &mockRedisKV{err: errors.New("timeout")}); err == nil {
			t.Fatal("命令错误应返回 error")
		}
	})
	t.Run("非KVAdapter", func(t *testing.T) {
		if _, err := r.Check(context.Background(), redisTestCfg(), redisPlainAdapter{}); err == nil {
			t.Fatal("未实现 KVAdapter 应返回 error")
		}
	})
}
