// Package redis 实现数据库适配层的 Redis KVAdapter。
//
// 该适配器面向"数据库实例管理"场景（das 数据查询/ScanKeys 等），
// 与平台自身缓存使用的 Redis（bootstrap.InitializeRedis）完全无关。
//
// 无状态约定：每次方法调用独立建连（go-redis 客户端短生命周期）、
// 用后即关；命令白名单与权限校验在业务服务层（plan 4.3 原则），
// Adapter 内仅做基础参数校验后透传执行。
//
// 版本前提：目标环境 Redis ≥ 6（go-redis v9 默认协商 RESP3）。
// RESP2（Redis < 6）下 map 类回复（如 HGETALL）退化为扁平交替数组，
// 本包的 Map 结果映射约定对其不适用。
package redis

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/keepsty/go_rds/internal/database"
)

const (
	// defaultDialTimeout 无状态短连接的拨号超时（3s 量级）。
	defaultDialTimeout = 3 * time.Second

	// defaultCommandTimeout cfg.Timeout 缺省时的命令超时兜底值。
	defaultCommandTimeout = 5 * time.Second

	// scanBatchSize SCAN 迭代的 COUNT 分批大小。
	scanBatchSize = int64(100)
)

// Adapter database.KVAdapter 的 Redis 实现（无状态）。
type Adapter struct{}

// New 创建 Redis KV 适配器。实例本身不持有连接等资源。
func New() database.KVAdapter {
	return &Adapter{}
}

// Type 返回数据库类型标识 database.TypeRedis。
func (a *Adapter) Type() database.DatabaseType {
	return database.TypeRedis
}

// Capabilities 声明能力：KV 读、KV 写、元数据读。
//
// CapMetadata 的语义依据：INFO 命令（内存/统计/客户端/持久化等段落）
// 属只读元数据读取，自动巡检（inspection rules 的 Redis 规则）依赖
// 该声明通过 engine 的统一能力门控（RequireCapability(CapMetadata)），
// 否则 Redis 实例会被判 not_applicable 跳过全部巡检规则。
func (a *Adapter) Capabilities() []database.Capability {
	return []database.Capability{database.CapKVRead, database.CapKVWrite, database.CapMetadata}
}

// Close 无状态实现无可释放资源，恒返回 nil。
func (a *Adapter) Close() error {
	return nil
}

// Ping 对目标实例执行 PING 探活。
func (a *Adapter) Ping(ctx context.Context, cfg database.ConnectionConfig) error {
	ctx, cancel := commandContext(ctx, cfg)
	defer cancel()

	client := newClient(cfg, 0)
	defer func() { _ = client.Close() }()

	if err := client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("redis ping: %w", err)
	}

	return nil
}

// ExecuteCommand 执行单条 KV 命令（命令白名单/权限校验在业务服务层完成，
// 此处仅透传执行）并按 adapter.go 注释的映射约定包装结果：
// 标量为单行单列；集合类（数组/Map）每项一行；nil 映射为单行 NULL；
// 值统一字符串化；AffectedRows 恒为 0。
//
// DBIndex>0 时通过客户端 Options.DB 在建连阶段发送 SELECT 切换逻辑库
// （每次调用独立建连，库选择与命令执行在同一连接上，无串库风险）。
func (a *Adapter) ExecuteCommand(ctx context.Context, cfg database.ConnectionConfig, cmd []string, opts database.KVOptions) (database.QueryResult, error) {
	if len(cmd) == 0 || cmd[0] == "" {
		return database.QueryResult{}, errors.New("redis command: cmd must not be empty")
	}

	ctx, cancel := commandContext(ctx, cfg)
	defer cancel()

	client := newClient(cfg, opts.DBIndex)
	defer func() { _ = client.Close() }()

	args := make([]any, len(cmd))
	for i, arg := range cmd {
		args[i] = arg
	}

	start := time.Now()
	val, err := client.Do(ctx, args...).Result()
	if err != nil {
		// redis.Nil 表示空结果（如 GET 不存在的 key），不是错误，映射为单行 NULL
		if errors.Is(err, goredis.Nil) {
			val = nil
		} else {
			return database.QueryResult{}, fmt.Errorf("redis command: %w", err)
		}
	}

	return database.QueryResult{
		Columns:    []string{cmd[0]},
		Rows:       kvResultToRows(val),
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// ScanKeys 按模式扫描匹配的 key，使用 SCAN（COUNT 分批）迭代，禁用 KEYS。
// 返回的 key 数量不超过 limit；limit<=0 返回错误。
func (a *Adapter) ScanKeys(ctx context.Context, cfg database.ConnectionConfig, pattern string, limit int64) ([]string, error) {
	if limit <= 0 {
		return nil, errors.New("redis scan: limit must be positive")
	}

	ctx, cancel := commandContext(ctx, cfg)
	defer cancel()

	client := newClient(cfg, 0)
	defer func() { _ = client.Close() }()

	keys := make([]string, 0)
	var cursor uint64
	for {
		batch, next, err := client.Scan(ctx, cursor, pattern, scanBatchSize).Result()
		if err != nil {
			return nil, fmt.Errorf("redis scan: %w", err)
		}

		for _, key := range batch {
			keys = append(keys, key)
			if int64(len(keys)) >= limit {
				return keys, nil
			}
		}

		if next == 0 {
			return keys, nil
		}
		cursor = next
	}
}

// effectiveTimeout 提取 cfg.Timeout，缺省（<=0）时回退到 defaultCommandTimeout。
func effectiveTimeout(cfg database.ConnectionConfig) time.Duration {
	if cfg.Timeout <= 0 {
		return defaultCommandTimeout
	}
	return cfg.Timeout
}

// commandContext 基于 cfg.Timeout（缺省 defaultCommandTimeout）派生命令级超时。
// 若父 ctx 已有更早的 deadline，则以其为准（context 自动取更早触发者）。
func commandContext(ctx context.Context, cfg database.ConnectionConfig) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, effectiveTimeout(cfg))
}

// newClient 按单次调用配置创建短生命周期 go-redis 客户端。
// 禁用自动重试（MaxRetries<0），保证单次执行语义、避免命令被重复下发。
// dbIndex>0 时 go-redis 在建连阶段发送 SELECT 切换逻辑库。
func newClient(cfg database.ConnectionConfig, dbIndex int) *goredis.Client {
	cmdTimeout := effectiveTimeout(cfg)

	return goredis.NewClient(&goredis.Options{
		Addr:         net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		Username:     cfg.User,
		Password:     cfg.Password,
		DB:           dbIndex,
		DialTimeout:  defaultDialTimeout,
		ReadTimeout:  cmdTimeout,
		WriteTimeout: cmdTimeout,
		MaxRetries:   -1,
	})
}

// kvResultToRows 将 go-redis 通用命令结果按适配层映射约定转换为行集合：
//   - nil（含 redis.Nil）：单行单列 NULL；
//   - 标量（string/int64/int/float64/bool 等）：单行单列，字符串化；
//   - 数组类（[]any / []string）：每项一行（项内 nil 保留为 NULL）；
//   - Map 类（HGETALL 等）：按 key 排序后每项一行，格式 "key=value"。
func kvResultToRows(val any) [][]any {
	switch v := val.(type) {
	case nil:
		return [][]any{{nil}}
	case []any:
		rows := make([][]any, 0, len(v))
		for _, item := range v {
			rows = append(rows, []any{scalarToString(item)})
		}
		return rows
	case []string:
		rows := make([][]any, 0, len(v))
		for _, item := range v {
			rows = append(rows, []any{item})
		}
		return rows
	case map[string]any:
		return mapEntriesToRows(len(v), yieldSortedStringMap(v))
	case map[string]string:
		return mapEntriesToRows(len(v), yieldSortedStringMap(v))
	case map[any]any:
		// RESP3 map 类型（go-redis v9 的泛型 Do 对 map 回复返回
		// map[interface{}]interface{}），是 RESP3 下的主可达分支。
		// 全为 string key 时按 key 排序保证确定性；
		// 断言失败（含非 string key）时退化为无序迭代。
		return mapEntriesToRows(len(v), func(yield func(key, value any)) {
			if sortedKeys, ok := sortedAnyMapKeys(v); ok {
				for _, k := range sortedKeys {
					yield(k, v[k])
				}
				return
			}
			for k, item := range v {
				yield(k, item)
			}
		})
	default:
		return [][]any{{scalarToString(val)}}
	}
}

// yieldSortedStringMap 返回按 key 升序遍历 string-key map 的迭代器
// （map[string]any / map[string]string 分支共用，保证结果确定性）。
func yieldSortedStringMap[T any](m map[string]T) func(yield func(key, value any)) {
	return func(yield func(key, value any)) {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			yield(k, m[k])
		}
	}
}

// mapEntriesToRows 将键值对序列逐项映射为单列行（"key=value"）。
// 值为 nil（NULL）时渲染为 "key="（空串）：与标量映射"NULL 保留为 nil、
// 不做文本渲染"的约定对齐，避免 Redis 侧输出 "<nil>" 字面量造成歧义；
// key 为 nil 时无对应键名可表达，走 fmt.Sprint 兜底（理论不可达，防御性处理）。
func mapEntriesToRows(n int, iter func(yield func(key, value any))) [][]any {
	rows := make([][]any, 0, n)
	iter(func(key, value any) {
		if value == nil {
			rows = append(rows, []any{fmt.Sprintf("%v=", scalarToString(key))})
			return
		}
		rows = append(rows, []any{fmt.Sprintf("%v=%v", scalarToString(key), scalarToString(value))})
	})
	return rows
}

// sortedAnyMapKeys 尝试从 map[any]any 提取有序 key 切片：
// 全为 string key 时返回排序结果（ok=true，按 key 升序）；
// 存在非 string key（或 key 为 nil）时放弃排序（ok=false），
// 由调用方退化为无序迭代。
func sortedAnyMapKeys(m map[any]any) ([]any, bool) {
	keys := make([]string, 0, len(m))
	for k := range m {
		s, ok := k.(string)
		if !ok {
			return nil, false
		}
		keys = append(keys, s)
	}

	sort.Strings(keys)

	out := make([]any, len(keys))
	for i, s := range keys {
		out[i] = s
	}

	return out, true
}

// scalarToString 单值字符串化：nil 保留为 nil（NULL），其余转为字符串。
func scalarToString(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case string:
		return t
	case int64:
		return strconv.FormatInt(t, 10)
	case int:
		return strconv.Itoa(t)
	case float64:
		// RESP3 double；-1 精度保留完整数值且去掉多余尾零
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		// Redis 布尔语义对齐整数（1/0）
		if t {
			return "1"
		}
		return "0"
	default:
		return fmt.Sprint(t)
	}
}
