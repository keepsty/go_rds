// Package redis 实现慢查询采集框架的 Redis 采集器（collect.Collector）。
//
// 数据源为 Redis SLOWLOG（SLOWLOG GET），条目带全局递增 ID，游标语义为
// "上次已采集的最大条目 ID"。无状态约定与 database.Adapter 一致：
// 每次 Fetch 独立建连（go-redis 客户端短生命周期）、用后即关。
//
// 指纹说明：Redis 命令不是 SQL，pkg/query.Fingerprint 不适用；
// 本采集器用"命令名 + 参数个数（arity）"归一生成指纹（见 buildFingerprint），
// 并在 Normalize 之后覆盖其 SQL 指纹结果。
package redis

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/slowquery/collect"
	"github.com/keepsty/go_rds/internal/slowquery/models"
)

const (
	// defaultDialTimeout 无状态短连接的拨号超时，对齐 database/redis 适配器。
	defaultDialTimeout = 3 * time.Second

	// defaultCommandTimeout cfg.Timeout 缺省时的命令超时兜底值。
	defaultCommandTimeout = 5 * time.Second

	// defaultBatchLimit batchLimit 非法（<=0）时的防御性兜底。
	defaultBatchLimit = 100

	// maxFetchCount 单次 SLOWLOG GET 拉取条数上限：batchLimit*4 的封顶值，
	// 避免异常大的 batchLimit 直接透传为超大拉取量。
	maxFetchCount = 1024

	// fingerprintMaxLen 对齐 models.SlowQuery.Fingerprint 的 varchar(255)
	// 与 collect.maxFingerprintLen（包内私有，无法直接引用，数值须保持一致）；
	// 超长指纹截断，截断规则全局一致即可保证幂等正确。
	fingerprintMaxLen = 255

	// fingerprintArgPlaceholder 指纹中的单参数占位符。
	fingerprintArgPlaceholder = "?"

	// fingerprintUnknown 防御性兜底：源端条目无命令参数时不可归一，
	// 写入固定标识而非空串（空串指纹会与其他缺失语义混淆）。
	fingerprintUnknown = "UNKNOWN"

	// source 慢查询来源标识：写入 models.SlowQuery.Source，便于回溯源端。
	source = "slowlog"
)

// slowLogClient Fetch 对慢日志客户端的最小依赖面，便于测试注入假实现
// （真实实现为 *goredis.Client）。
type slowLogClient interface {
	SlowLogGet(ctx context.Context, num int64) *goredis.SlowLogCmd
	Close() error
}

// newClient 建连函数变量，测试中可替换注入假客户端。
var newClient = newRedisClient

// Collector collect.Collector 的 Redis 实现（无状态）。
type Collector struct{}

// New 创建 Redis 慢查询采集器。
func New() collect.Collector {
	return &Collector{}
}

// Type 返回数据库类型标识 database.TypeRedis。
func (c *Collector) Type() database.DatabaseType {
	return database.TypeRedis
}

// Fetch 拉取自上次游标以来的 Redis 慢查询事件。
//
// 游标语义：cursor = 上次已采集的最大 SLOWLOG 条目 ID（十进制数字字符串），
// 首次采集 cursor 为空串、从 0 开始全量。SLOWLOG 为内存环形队列，服务端
// slowlog-maxlen（默认 128）限制了留存条目规模，首采全量天然有界；但这也
// 意味着采集间隔过长时早于环形窗口的条目不可恢复（采集侧接受该有界语义）。
//
// 拉取策略：SLOWLOG GET batchLimit*4 条（封顶 maxFetchCount，余量用于客户端
// 按游标过滤后仍能凑满一批），仅保留 ID > 上次游标的条目，按 ID 升序返回
// 至多 batchLimit 条；nextCursor 为本批返回条目的最大 ID，无新条目时保持
// 原游标不变（幂等，不会误推进）。
func (c *Collector) Fetch(ctx context.Context, cfg database.ConnectionConfig, cursor string, batchLimit int) ([]models.SlowQuery, string, error) {
	lastID, err := parseCursor(cursor)
	if err != nil {
		return nil, "", err
	}

	dbIndex, err := dbIndexFromSchema(cfg.Schema)
	if err != nil {
		return nil, "", err
	}

	if batchLimit <= 0 {
		batchLimit = defaultBatchLimit
	}

	client := newClient(cfg, dbIndex)
	defer func() { _ = client.Close() }()

	// ctx 生效：父 ctx 取消/超时立即中断；cfg.Timeout 作为单次拉取的兜底上限。
	cctx, cancel := context.WithTimeout(ctx, effectiveTimeout(cfg))
	defer cancel()

	entries, err := client.SlowLogGet(cctx, fetchCount(batchLimit)).Result()
	if err != nil {
		return nil, "", fmt.Errorf("redis slowlog: %w", err)
	}

	kept := selectEntries(entries, lastID, batchLimit)

	events := make([]models.SlowQuery, 0, len(kept))
	nextID := lastID
	for _, entry := range kept {
		events = append(events, toSlowQuery(cfg, entry))
		if uint64(entry.ID) > nextID {
			nextID = uint64(entry.ID)
		}
	}

	return events, strconv.FormatUint(nextID, 10), nil
}

// parseCursor 游标解析：空串为首次采集（从 0 开始）；非空必须为合法的
// 非负十进制整数（collect.ParseUint64 兼容前后空白）。非法游标 fail-fast
// 返回错误——静默按 0 处理会导致已采集条目被当作新条目重复上报。
func parseCursor(cursor string) (uint64, error) {
	if cursor == "" {
		return 0, nil
	}
	id, ok := collect.ParseUint64(cursor)
	if !ok {
		return 0, fmt.Errorf("redis slowlog: 非法游标 %q", cursor)
	}
	return id, nil
}

// dbIndexFromSchema 从 cfg.Schema 解析 Redis 逻辑库编号。
//
// 承载约定：database.ConnectionConfig 无 Redis 库编号字段（KVOptions.DBIndex
// 仅 KV 命令执行场景可达，Fetch 契约不含该参数），故约定 cfg.Schema 承载
// 数字字符串形式的库编号——平台实例表（B10）的 db_number 由调用方映射到
// cfg.Schema；Redis 无"库名"概念，该字段不存在与 SQL 库名语义的冲突。
// 空串（含缺省）→ 0 号库；非数字或负数 → 配置错误 fail-fast（静默回退 0
// 会读到错误库的慢日志，不可接受）。
func dbIndexFromSchema(schema string) (int, error) {
	s := strings.TrimSpace(schema)
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("redis slowlog: cfg.Schema 应为数字字符串形式的库编号，得到 %q", schema)
	}
	return n, nil
}

// fetchCount 单次 SLOWLOG GET 的拉取条数：batchLimit 的 4 倍余量（客户端
// 按游标过滤后可能丢弃大部分存量条目），封顶 maxFetchCount；Redis 服务端
// slowlog-maxlen（默认 128）本身限制了服务端可返回规模，请求超出部分无害。
func fetchCount(batchLimit int) int64 {
	n := batchLimit * 4
	if n > maxFetchCount {
		n = maxFetchCount
	}
	if n < 1 {
		n = 1
	}
	return int64(n)
}

// selectEntries 游标过滤 + 排序 + 批量截断：
//   - 仅保留 ID > lastID 的条目（游标推进语义）；
//   - 跳过负 ID 条目（防御：源端 ID 理论上恒为非负递增，若协议异常/回绕
//     出现负数，uint64 转换会得到极大值——若不过滤，游标会被推到极大值，
//     此后所有真实条目永远小于游标，静默永久漏采）；
//   - SLOWLOG GET 返回为新→旧顺序且不保证严格有序，按 ID 升序排序，
//     保证返回事件顺序确定、可重现；
//   - 超出 batchLimit 时保留 ID 最小的前 batchLimit 条（较大的留给下一轮，
//     nextCursor 随本批最大 ID 推进，不丢事件）。
func selectEntries(entries []goredis.SlowLog, lastID uint64, batchLimit int) []goredis.SlowLog {
	kept := make([]goredis.SlowLog, 0, len(entries))
	for _, entry := range entries {
		if entry.ID < 0 {
			continue
		}
		if uint64(entry.ID) > lastID {
			kept = append(kept, entry)
		}
	}

	sortSlowLogByID(kept)

	if len(kept) > batchLimit {
		kept = kept[:batchLimit]
	}
	return kept
}

// sortSlowLogByID 按 ID 升序原地排序（插入排序：输入近似有序且规模受
// batchLimit*4 封顶，实际有序时为 O(n)，无需引入 sort 依赖的泛型开销）。
func sortSlowLogByID(entries []goredis.SlowLog) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0 && entries[j].ID < entries[j-1].ID; j-- {
			entries[j], entries[j-1] = entries[j-1], entries[j]
		}
	}
}

// toSlowQuery 单条 SLOWLOG 条目 → 标准化慢查询记录。
//
// 字段映射：
//   - SQLText：完整命令串（Args 原样空格拼装）；
//   - Fingerprint：命令名 + arity 归一（buildFingerprint），覆盖 Normalize
//     的 SQL 指纹结果；
//   - QueryStartTS：SLOWLOG 条目时间戳（秒级精度，源端即如此）；
//   - DurationUS：源端耗时微秒（go-redis 已按微秒还原为 time.Duration）；
//   - ScanRows/ReturnRows：Redis 无 scan/返回行数概念，恒 0（缺失语义由
//     Source="slowlog" + SourceID 回溯源端解释，见 models.SlowQuery 注释）；
//   - DBName：Redis 无库名概念，留空；
//   - SourceID：SLOWLOG 条目全局递增 ID。
func toSlowQuery(cfg database.ConnectionConfig, entry goredis.SlowLog) models.SlowQuery {
	durationUS := uint64(0)
	if entry.Duration > 0 {
		durationUS = collect.DurationToUS(uint64(entry.Duration.Microseconds()), "us")
	}

	event := collect.Normalize(collect.RawEvent{
		DBType:     string(database.TypeRedis),
		InstanceID: cfg.InstanceID,
		SQLText:    strings.Join(entry.Args, " "),
		UserHost:   buildUserHost(entry.ClientAddr, entry.ClientName),
		DurationUS: durationUS,
		QueryStart: entry.Time,
		Source:     source,
		SourceID:   strconv.FormatInt(entry.ID, 10),
	})

	// Normalize 的 Fingerprint 是 SQL 指纹（对 Redis 命令串无意义），
	// 覆盖为命令名 + arity 归一指纹。
	event.Fingerprint = models.TruncateUTF8(buildFingerprint(entry.Args), fingerprintMaxLen)

	return event
}

// buildFingerprint Redis 命令指纹归一：命令名（大写）+ (arity-1) 个参数
// 占位符。例：`SET key value` → "SET ? ?"，`GET key` → "GET ?"，
// `PING` → "PING"。与 SQL 指纹的本质区别：完全不含参数内容——同命令
// 不同参数得到相同指纹（幂等去重按命令形态收敛），不同 arity 得到不同
// 指纹（arity 信息隐含在占位符个数中）。
func buildFingerprint(args []string) string {
	if len(args) == 0 {
		return fingerprintUnknown
	}
	parts := make([]string, 0, len(args))
	parts = append(parts, strings.ToUpper(args[0]))
	for i := 1; i < len(args); i++ {
		parts = append(parts, fingerprintArgPlaceholder)
	}
	return strings.Join(parts, " ")
}

// buildUserHost 组合客户端来源（写入 UserHost）：优先 "addr/name"，
// 缺 name 时仅 addr，缺 addr 时退化为 name，两者皆缺为空串
// （字符串缺失留空，不写占位符，见 models.SlowQuery 约定）。
func buildUserHost(addr, name string) string {
	switch {
	case addr == "":
		return name
	case name == "":
		return addr
	default:
		return addr + "/" + name
	}
}

// effectiveTimeout 提取 cfg.Timeout，缺省（<=0）时回退到 defaultCommandTimeout
// （与 database/redis 适配器行为一致）。
func effectiveTimeout(cfg database.ConnectionConfig) time.Duration {
	if cfg.Timeout <= 0 {
		return defaultCommandTimeout
	}
	return cfg.Timeout
}

// newRedisClient 按单次采集配置创建短生命周期 go-redis 客户端（参照
// internal/database/redis 适配器的 newClient 模式）：禁用自动重试
// （MaxRetries<0，保证单次执行语义），dbIndex>0 时建连阶段 SELECT 切库。
func newRedisClient(cfg database.ConnectionConfig, dbIndex int) slowLogClient {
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
