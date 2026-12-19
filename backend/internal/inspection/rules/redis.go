// 本文件（redis.go）提供 Redis 巡检规则（GORDS 阶段 E Wave 3 / E3b）：
// 内存使用率、命中率、连接数、持久化状态四条，全部经 database.KVAdapter
// 的 ExecuteCommand 执行只读 INFO 命令，不做任何写操作。
//
// 口径与失败关闭约定与 mysql.go（E3a）一致：阈值代码内常量；任何
// "拿不到可信指标"的路径（断言失败/命令错误/空结果/字段缺失/解析失败）
// 一律返回 error，由 engine 收敛为 unknown；FindingKey 为实例级指标名
// （每实例每轮至多一个 finding）；Fingerprint 由 engine 派生，本文件
// 不填写；单规则超时由 engine 以 ctx 透传施加。
//
// 能力门控说明：engine.Run 以 RequireCapability(dbType, CapMetadata) 做
// 统一能力门控；database/redis/adapter.go 的 Capabilities() 已声明
// CapMetadata（INFO 属只读元数据读取），Redis 实例可正常进入规则执行，
// 本文件规则直接断言 KVAdapter（不经 ruleutil.AsSQLAdapter）。
package rules

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/models"
	"github.com/keepsty/go_rds/internal/inspection/registry"
)

// NewRedisRules 返回 Redis 巡检规则集（构造函数签名供 E3a 的 rules.go
// 统一注册聚合；本文件不自行建 Registry）。
func NewRedisRules() []registry.Rule {
	return []registry.Rule{
		&redisMemoryUsageRule{},
		&redisHitRateRule{},
		&redisClientsRule{},
		&redisPersistenceRule{},
	}
}

// ---------- Redis 规则共用辅助 ----------

// kvAdapterFrom 断言 adapter 为 KVAdapter（含 nil / 类型化 nil 拦截，
// 与 ruleutil.AsSQLAdapter 同型防御）。失败由规则返回 error → unknown。
//
// 说明：Redis 规则不经 ruleutil.AsSQLAdapter——Redis 适配器只实现
// KVAdapter（能力门控见文件头注释）。
func kvAdapterFrom(a database.Adapter) (database.KVAdapter, bool) {
	if a == nil {
		return nil, false
	}
	kv, ok := a.(database.KVAdapter)
	if !ok {
		return nil, false
	}
	// 类型化 nil 拦截：nil 指针实现 KVAdapter 时断言会成功，
	// 调用其方法将 panic。
	v := reflect.ValueOf(kv)
	switch v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func:
		if v.IsNil() {
			return nil, false
		}
	}
	return kv, true
}

// redisINFOSection 执行只读命令 "INFO <section>" 并解析为 key:value map。
//
// INFO 响应为 bulk string（经 redis adapter 的 ExecuteCommand 映射为
// 单行单列的整段文本，见 kvResultToRows 的标量分支），包含 "# 段落
// 注释"行与 "key:value" 行——本函数按行解析：跳过空行/注释行，
// 首个 ':' 之前为 key、之后原样为 value（值本身可能含 ':'，如
// master_replid 类字段），两侧空白 trim。解析永不报错：字段缺失由
// 各规则按失败关闭语义自行判定。
func redisINFOSection(ctx context.Context, cfg database.ConnectionConfig, kv database.KVAdapter, section string) (map[string]string, error) {
	res, err := kv.ExecuteCommand(ctx, cfg, []string{"INFO", section}, database.KVOptions{})
	if err != nil {
		return nil, fmt.Errorf("rules: redis INFO %s 执行失败: %w", section, err)
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return nil, fmt.Errorf("rules: redis INFO %s 返回空结果", section)
	}
	raw := res.Rows[0][0]
	if raw == nil {
		return nil, fmt.Errorf("rules: redis INFO %s 返回 NULL", section)
	}
	text, ok := raw.(string)
	if !ok {
		return nil, fmt.Errorf("rules: redis INFO %s 返回非字符串结果 (%T)", section, raw)
	}
	return parseRedisINFO(text), nil
}

// parseRedisINFO 按行解析 INFO bulk string 文本（兼容 \r\n 与 \n）。
func parseRedisINFO(text string) map[string]string {
	info := make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		info[k] = v
	}
	return info
}

// parseRedisInt 严格解析 INFO 整数指标（缺失/含空白外非法字符均视为
// 不可信指标，ok=false 由调用方走 error → unknown，不伪装成 0）。
func parseRedisInt(info map[string]string, key string) (int64, bool) {
	raw, ok := info[key]
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// fmtBinaryBytes 以 1024 进制输出人类可读字节数（如 1.5GiB）；
// 负数原样输出（防御分支，正常指标不为负）。
//
// 本包共享辅助：定义于本文件（redis.go），clickhouse.go 的
// CH-DISK-001 磁盘容量展示同样使用——勿在共享层（ruleutil）重复实现。
func fmtBinaryBytes(n int64) string {
	if n < 0 {
		return strconv.FormatInt(n, 10)
	}
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	f := float64(n)
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if i == 0 {
		return strconv.FormatInt(n, 10) + "B"
	}
	return fmt.Sprintf("%.1f%s", f, units[i])
}

// ---------- REDIS-MEM-001 内存使用率 ----------

// Redis 内存使用率阈值（百分比）。maxmemory=0（未设上限）按参考方案
// "Redis 内存 >90% 告警"口径降级为 warning 并在 Detail 说明。
const (
	redisMemWarnPct = 80.0 // 预警阈值：使用率 ≥80% warning
	redisMemCritPct = 90.0 // 严重阈值：使用率 ≥90% critical
)

// redisMemoryUsageRule 内存使用率巡检规则。
//
// 口径：INFO memory 的 used_memory / maxmemory；maxmemory=0（未设置）
// 时直接 warning（无上限意味着依赖宿主 OOM 兜底，本身即是风险），
// Detail/Threshold 注明"未设置 maxmemory"。
// 实例级指标：FindingKey 固定 "memory_usage"。
type redisMemoryUsageRule struct{}

func (redisMemoryUsageRule) ID() string { return "REDIS-MEM-001" }

func (redisMemoryUsageRule) ApplyTo() []database.DatabaseType {
	return []database.DatabaseType{database.TypeRedis}
}

func (redisMemoryUsageRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	kv, ok := kvAdapterFrom(adapter)
	if !ok {
		return models.ItemResult{}, fmt.Errorf("rules: REDIS-MEM-001 adapter 未实现 KVAdapter")
	}
	info, err := redisINFOSection(ctx, cfg, kv, "memory")
	if err != nil {
		return models.ItemResult{}, err
	}
	used, ok := parseRedisInt(info, "used_memory")
	if !ok {
		return models.ItemResult{}, fmt.Errorf("rules: REDIS-MEM-001 INFO memory 缺少合法 used_memory")
	}
	if used < 0 {
		return models.ItemResult{}, fmt.Errorf("rules: REDIS-MEM-001 used_memory=%d 为负值，不可信", used)
	}

	// maxmemory 缺失或为 0 均按"未设置上限"处理（Redis 以 0 表示无上限）；
	// 存在但解析失败则不可信，走 unknown。
	maxRaw, hasMax := info["maxmemory"]
	if !hasMax || strings.TrimSpace(maxRaw) == "0" {
		return models.ItemResult{
			RuleID:     "REDIS-MEM-001",
			Severity:   models.SeverityWarning,
			Detail:     fmt.Sprintf("maxmemory 未设置（0），实例内存可无上限增长（当前 used_memory=%s），依赖宿主内存与 OOM 兜底", fmtBinaryBytes(used)),
			Value:      fmt.Sprintf("used_memory=%s", fmtBinaryBytes(used)),
			Threshold:  "maxmemory 未设置",
			Advice:     "设置 maxmemory 上限并配置 maxmemory-policy 淘汰策略，避免内存无界增长触发 OOM",
			Category:   "memory",
			FindingKey: "memory_usage",
		}, nil
	}
	max, err := strconv.ParseInt(strings.TrimSpace(maxRaw), 10, 64)
	if err != nil || max < 0 {
		return models.ItemResult{}, fmt.Errorf("rules: REDIS-MEM-001 maxmemory 值 %q 不是合法非负整数", maxRaw)
	}
	if max == 0 {
		// "0"（含空白变体）已在上一个分支拦截，此处纯防御。
		return models.ItemResult{
			RuleID:     "REDIS-MEM-001",
			Severity:   models.SeverityWarning,
			Detail:     fmt.Sprintf("maxmemory 为 0，实例内存可无上限增长（当前 used_memory=%s）", fmtBinaryBytes(used)),
			Value:      fmt.Sprintf("used_memory=%s", fmtBinaryBytes(used)),
			Threshold:  "maxmemory 未设置",
			Advice:     "设置 maxmemory 上限并配置 maxmemory-policy 淘汰策略，避免内存无界增长触发 OOM",
			Category:   "memory",
			FindingKey: "memory_usage",
		}, nil
	}

	pct := float64(used) / float64(max) * 100
	res := models.ItemResult{
		RuleID:     "REDIS-MEM-001",
		Category:   "memory",
		FindingKey: "memory_usage",
		Value:      fmt.Sprintf("%s/%s (%.1f%%)", fmtBinaryBytes(used), fmtBinaryBytes(max), pct),
	}
	switch {
	case pct >= redisMemCritPct:
		res.Severity = models.SeverityCritical
		res.Threshold = fmt.Sprintf("%.0f%%", redisMemCritPct)
		res.Detail = fmt.Sprintf("内存使用率 %.1f%%（used %s / maxmemory %s），已达严重水位，接近写入拒绝/OOM 边界", pct, fmtBinaryBytes(used), fmtBinaryBytes(max))
		res.Advice = "内存已接近 maxmemory 上限，立即清理大 key/过期数据或扩容内存，确认 maxmemory-policy 与业务可容忍的淘汰行为"
	case pct >= redisMemWarnPct:
		res.Severity = models.SeverityWarning
		res.Threshold = fmt.Sprintf("%.0f%%", redisMemWarnPct)
		res.Detail = fmt.Sprintf("内存使用率 %.1f%%（used %s / maxmemory %s），超过预警水位", pct, fmtBinaryBytes(used), fmtBinaryBytes(max))
		res.Advice = "关注内存增长趋势（INFO memory 的 used_memory_peak），评估扩容、大 key 治理或淘汰策略"
	default:
		res.Severity = models.SeverityOK
		res.Threshold = fmt.Sprintf("%.0f%%", redisMemWarnPct)
		res.Detail = fmt.Sprintf("内存使用率 %.1f%%（used %s / maxmemory %s），处于健康水位", pct, fmtBinaryBytes(used), fmtBinaryBytes(max))
		res.Advice = "内存使用健康，无需处理"
	}
	return res, nil
}

// ---------- REDIS-HIT-002 命中率 ----------

// Redis 命中率阈值（百分比）。无流量（hits+misses=0）时按 ok 放行。
const (
	redisHitCritPct = 50.0 // 严重阈值：命中率 <50% critical
	redisHitWarnPct = 80.0 // 预警阈值：命中率 <80% warning
)

// redisHitRateRule 缓存命中率巡检规则。
//
// 口径：INFO stats 的 keyspace_hits / keyspace_misses 之比
// （hits/(hits+misses)）；两者之和为 0 时视为无流量，按 ok 放行并在
// Value 注明，不按 0% 误报。
// 实例级指标：FindingKey 固定 "hit_rate"。
type redisHitRateRule struct{}

func (redisHitRateRule) ID() string { return "REDIS-HIT-002" }

func (redisHitRateRule) ApplyTo() []database.DatabaseType {
	return []database.DatabaseType{database.TypeRedis}
}

func (redisHitRateRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	kv, ok := kvAdapterFrom(adapter)
	if !ok {
		return models.ItemResult{}, fmt.Errorf("rules: REDIS-HIT-002 adapter 未实现 KVAdapter")
	}
	info, err := redisINFOSection(ctx, cfg, kv, "stats")
	if err != nil {
		return models.ItemResult{}, err
	}
	hits, okH := parseRedisInt(info, "keyspace_hits")
	misses, okM := parseRedisInt(info, "keyspace_misses")
	if !okH || !okM {
		return models.ItemResult{}, fmt.Errorf("rules: REDIS-HIT-002 INFO stats 缺少合法 keyspace_hits/keyspace_misses")
	}
	if hits < 0 || misses < 0 {
		return models.ItemResult{}, fmt.Errorf("rules: REDIS-HIT-002 hits=%d misses=%d 存在负值，不可信", hits, misses)
	}

	total := hits + misses
	if total == 0 {
		return models.ItemResult{
			RuleID:     "REDIS-HIT-002",
			Severity:   models.SeverityOK,
			Detail:     "统计窗口内 keyspace_hits 与 keyspace_misses 均为 0，无流量、命中率无统计意义，按无流量放行",
			Value:      "hits=0 misses=0（无流量）",
			Threshold:  "<80% 预警 / <50% 严重",
			Advice:     "实例无访问流量，命中率判定在产生流量后自动恢复",
			Category:   "performance",
			FindingKey: "hit_rate",
		}, nil
	}

	rate := float64(hits) / float64(total) * 100
	res := models.ItemResult{
		RuleID:     "REDIS-HIT-002",
		Category:   "performance",
		FindingKey: "hit_rate",
		Value:      fmt.Sprintf("%.1f%% (hits=%d misses=%d)", rate, hits, misses),
		Threshold:  "<80% 预警 / <50% 严重",
	}
	switch {
	case rate < redisHitCritPct:
		res.Severity = models.SeverityCritical
		res.Detail = fmt.Sprintf("缓存命中率 %.1f%%（hits=%d misses=%d），低于 50%% 严重水位，大量请求穿透到后端存储", rate, hits, misses)
		res.Advice = "排查 key 设计与过期策略（大量 miss 可能是 key 过期/未预热/不存在请求泛滥），评估缓存预热与 TTL 调整"
	case rate < redisHitWarnPct:
		res.Severity = models.SeverityWarning
		res.Detail = fmt.Sprintf("缓存命中率 %.1f%%（hits=%d misses=%d），低于 80%% 预警水位", rate, hits, misses)
		res.Advice = "关注 miss 来源（MONITOR/慢日志抽样），优化热点 key 覆盖与 TTL 设置"
	default:
		res.Severity = models.SeverityOK
		res.Detail = fmt.Sprintf("缓存命中率 %.1f%%（hits=%d misses=%d），处于健康水位", rate, hits, misses)
		res.Advice = "命中率健康，无需处理"
	}
	return res, nil
}

// ---------- REDIS-CONN-003 连接数 ----------

// Redis 连接数阈值（百分比）。maxclients 未设置（缺失或 0）时跳过
// 占比判定，按 ok 放行。
const (
	redisConnWarnPct = 80.0 // 预警阈值：使用率 ≥80% warning
	redisConnCritPct = 90.0 // 严重阈值：使用率 ≥90% critical
)

// redisClientsRule 连接数使用率巡检规则。
//
// 口径：INFO clients 段的 connected_clients 与 maxclients 之比
// （maxclients 自 Redis 6.2 起随 connected_clients 同在 # Clients 段
// 输出，单次 ExecuteCommand 即可取齐）；maxclients 缺失（如 Redis
// 6.0.x 等老版本无该字段）或为 0 时跳过占比判定按 ok 放行，Detail 注明。
// 实例级指标：FindingKey 固定 "clients_usage"。
type redisClientsRule struct{}

func (redisClientsRule) ID() string { return "REDIS-CONN-003" }

func (redisClientsRule) ApplyTo() []database.DatabaseType {
	return []database.DatabaseType{database.TypeRedis}
}

func (redisClientsRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	kv, ok := kvAdapterFrom(adapter)
	if !ok {
		return models.ItemResult{}, fmt.Errorf("rules: REDIS-CONN-003 adapter 未实现 KVAdapter")
	}
	clientsInfo, err := redisINFOSection(ctx, cfg, kv, "clients")
	if err != nil {
		return models.ItemResult{}, err
	}
	connected, ok := parseRedisInt(clientsInfo, "connected_clients")
	if !ok {
		return models.ItemResult{}, fmt.Errorf("rules: REDIS-CONN-003 INFO clients 缺少合法 connected_clients")
	}
	if connected < 0 {
		return models.ItemResult{}, fmt.Errorf("rules: REDIS-CONN-003 connected_clients=%d 为负值，不可信", connected)
	}

	// maxclients 与 connected_clients 同在 INFO clients 段（Redis ≥6.2）；
	// 缺失（老版本无该字段）或 0 = 未设上限，跳过占比判定。
	// 注意：maxclients 只从 clients 段取——不回退其他段，避免跨段误取。
	maxRaw, hasMax := clientsInfo["maxclients"]
	if !hasMax || strings.TrimSpace(maxRaw) == "0" {
		return models.ItemResult{
			RuleID:     "REDIS-CONN-003",
			Severity:   models.SeverityOK,
			Detail:     fmt.Sprintf("maxclients 未设置（当前 connected_clients=%d），跳过连接占比判定", connected),
			Value:      fmt.Sprintf("connected_clients=%d", connected),
			Threshold:  "maxclients 未设置",
			Advice:     "建议在配置中显式设置 maxclients，便于连接数容量监控与提前预警",
			Category:   "connections",
			FindingKey: "clients_usage",
		}, nil
	}
	max, err := strconv.ParseInt(strings.TrimSpace(maxRaw), 10, 64)
	if err != nil || max <= 0 {
		return models.ItemResult{}, fmt.Errorf("rules: REDIS-CONN-003 maxclients 值 %q 不是合法正整数", maxRaw)
	}

	pct := float64(connected) / float64(max) * 100
	res := models.ItemResult{
		RuleID:     "REDIS-CONN-003",
		Category:   "connections",
		FindingKey: "clients_usage",
		Value:      fmt.Sprintf("%d/%d (%.1f%%)", connected, max, pct),
	}
	switch {
	case pct >= redisConnCritPct:
		res.Severity = models.SeverityCritical
		res.Threshold = fmt.Sprintf("%.0f%%", redisConnCritPct)
		res.Detail = fmt.Sprintf("连接数使用率 %.1f%%（%d/%d），已达严重水位，新连接即将被拒绝", pct, connected, max)
		res.Advice = "连接数接近 maxclients，立即排查连接泄漏（sleep 积压、未释放会话、timeout 未设置），必要时上调 maxclients 或收缩应用连接池"
	case pct >= redisConnWarnPct:
		res.Severity = models.SeverityWarning
		res.Threshold = fmt.Sprintf("%.0f%%", redisConnWarnPct)
		res.Detail = fmt.Sprintf("连接数使用率 %.1f%%（%d/%d），超过预警水位", pct, connected, max)
		res.Advice = "检查应用连接池配置与空闲连接回收（timeout 配置），评估是否需要上调 maxclients"
	default:
		res.Severity = models.SeverityOK
		res.Threshold = fmt.Sprintf("%.0f%%", redisConnWarnPct)
		res.Detail = fmt.Sprintf("连接数使用率 %.1f%%（%d/%d），处于健康水位", pct, connected, max)
		res.Advice = "连接数健康，无需处理"
	}
	return res, nil
}

// ---------- REDIS-PERSIST-004 持久化状态 ----------

// redisPersistenceRule 持久化状态巡检规则。
//
// 口径：INFO persistence 的 rdb_last_bgsave_status ≠ ok → critical；
// aof_enabled=1 且 aof_last_bgrewrite_status ≠ ok → warning（RDB 失败
// 优先取更严重的 critical）。rdb_last_bgsave_status 缺失属采集不完整，
// 按失败关闭收敛 unknown；aof 字段缺失按 AOF 未开启处理（极老版本）。
// 实例级指标：FindingKey 固定 "persistence"。
type redisPersistenceRule struct{}

func (redisPersistenceRule) ID() string { return "REDIS-PERSIST-004" }

func (redisPersistenceRule) ApplyTo() []database.DatabaseType {
	return []database.DatabaseType{database.TypeRedis}
}

func (redisPersistenceRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	kv, ok := kvAdapterFrom(adapter)
	if !ok {
		return models.ItemResult{}, fmt.Errorf("rules: REDIS-PERSIST-004 adapter 未实现 KVAdapter")
	}
	info, err := redisINFOSection(ctx, cfg, kv, "persistence")
	if err != nil {
		return models.ItemResult{}, err
	}

	rdbStatus, hasRDB := info["rdb_last_bgsave_status"]
	if !hasRDB {
		return models.ItemResult{}, fmt.Errorf("rules: REDIS-PERSIST-004 INFO persistence 缺少 rdb_last_bgsave_status")
	}
	rdbStatus = strings.ToLower(strings.TrimSpace(rdbStatus))

	// aof_enabled 缺失/非 1 均按 AOF 未开启处理；aof_last_bgrewrite_status
	// 缺失时仅在 aof_enabled=1 下有意义，按未开启处理不误报。
	aofEnabled := strings.TrimSpace(info["aof_enabled"]) == "1"
	aofStatus := strings.ToLower(strings.TrimSpace(info["aof_last_bgrewrite_status"]))

	res := models.ItemResult{
		RuleID:     "REDIS-PERSIST-004",
		Category:   "persistence",
		FindingKey: "persistence",
		Threshold:  "rdb_last_bgsave_status=ok；aof_enabled=1 时 aof_last_bgrewrite_status=ok",
		Value: fmt.Sprintf("rdb_last_bgsave_status=%s aof_enabled=%s aof_last_bgrewrite_status=%s",
			rdbStatus, boolOnOff(aofEnabled), aofStatusDisplay(info, aofEnabled)),
	}
	switch {
	case rdbStatus != "ok":
		res.Severity = models.SeverityCritical
		res.Detail = fmt.Sprintf("RDB 最近一次 BGSAVE 状态异常（rdb_last_bgsave_status=%s）——快照不可用，宕机将丢失上次快照以来的全部数据", rdbStatus)
		res.Advice = "排查 bgsave 失败原因：磁盘空间/fork 失败（见 INFO persistence 的 rdb_last_save_time 与服务端日志），修复前宕机存在数据丢失风险"
	case aofEnabled && aofStatus != "ok":
		res.Severity = models.SeverityWarning
		res.Detail = fmt.Sprintf("AOF 已开启但最近一次 BGREWRITEAOF 状态异常（aof_last_bgrewrite_status=%s）——AOF 重写受阻，可能伴随 AOF 体积膨胀或磁盘压力", aofStatus)
		res.Advice = "排查 aof_rewrite_in_progress 与磁盘空间/写入压力，必要时手动触发 BGREWRITEAOF 或调整 auto-aof-rewrite 参数"
	default:
		res.Severity = models.SeverityOK
		res.Detail = "RDB 最近一次 BGSAVE 正常；AOF 未开启或最近一次 BGREWRITEAOF 正常"
		res.Advice = "持久化状态健康，无需处理"
	}
	return res, nil
}

// boolOnOff 布尔转 "1"/"0"（Value 字段展示用）。
func boolOnOff(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// aofStatusDisplay AOF 重写状态展示：未开启时以 "-" 表示（字段缺失
// 或未启用均不误报）。
func aofStatusDisplay(info map[string]string, aofEnabled bool) string {
	if !aofEnabled {
		return "-"
	}
	return strings.TrimSpace(info["aof_last_bgrewrite_status"])
}
