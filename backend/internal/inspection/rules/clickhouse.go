// 本文件（clickhouse.go）提供 ClickHouse 巡检规则（GORDS 阶段 E Wave 3 /
// E3b）：磁盘剩余、只读副本、mutations 积压三条，全部为只读 system 表
// 查询，经 database.SQLAdapter 执行（CH-DISK-001 为多行结果，直接
// SQLAdapter.Query 自行解析；其余单值指标经 ruleutil.QueryOne）。
//
// 口径与失败关闭约定与 mysql.go（E3a）/redis.go 一致：阈值代码内常量；
// 任何"拿不到可信指标"的路径（断言失败/查询错误/空结果/NULL/解析失败）
// 一律返回 error，由 engine 收敛为 unknown；FindingKey 为实例级指标名；
// Fingerprint 由 engine 派生；单规则超时由 engine 以 ctx 透传施加。
package rules

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/models"
	"github.com/keepsty/go_rds/internal/inspection/registry"
	"github.com/keepsty/go_rds/internal/inspection/ruleutil"
)

// NewClickHouseRules 返回 ClickHouse 巡检规则集（构造函数签名供 E3a 的
// rules.go 统一注册聚合；本文件不自行建 Registry）。
func NewClickHouseRules() []registry.Rule {
	return []registry.Rule{
		&chDiskUsageRule{},
		&chReadonlyReplicasRule{},
		&chMutationsBacklogRule{},
	}
}

// ---------- ClickHouse 规则共用辅助 ----------

// chCellString 单元格取字符串。适配层约定列值统一字符串化返回（见
// database.QueryResult 注释）；NULL 由调用方按失败关闭语义处理。
func chCellString(v any) (string, error) {
	if v == nil {
		return "", fmt.Errorf("rules: 单元格值为 NULL")
	}
	if s, ok := v.(string); ok {
		return s, nil
	}
	// 防御分支：适配层字符串化约定之外的类型（如 int64）仍可读，
	// 不因类型做无谓 unknown。
	return fmt.Sprintf("%v", v), nil
}

// chCellFloat 单元格解析为浮点（容量/空间数值；适配层字符串化后仍可能
// 超出 int64 表达精度，统一走 ParseFloat）。
func chCellFloat(v any, name string) (float64, error) {
	if v == nil {
		return 0, fmt.Errorf("rules: 指标 %s 值为 NULL", name)
	}
	s := ""
	if str, ok := v.(string); ok {
		s = str
	} else {
		s = fmt.Sprintf("%v", v)
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0, fmt.Errorf("rules: 指标 %s 值 %q 不是合法数值", name, s)
	}
	return f, nil
}

// chCount 严格解析 QueryOne 返回的计数值（count() 恒为非负整数）。
func chCount(s string, sql string) (int64, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("rules: count() 值 %q 不是合法非负整数 (sql=%s)", s, sql)
	}
	return n, nil
}

// ---------- CH-DISK-001 磁盘剩余 ----------

// chDiskUsageSQL 逐盘容量查询。列名（database/disk_name/total_space/
// free_space）为 system.disks 长期稳定列；total_space=0 的行（无容量
// 概念的存储，如部分 object storage 挂载）跳过判定并在 Detail 注明。
const chDiskUsageSQL = "SELECT database, disk_name, total_space, free_space FROM system.disks"

// ClickHouse 磁盘剩余比例阈值（free/total，百分比）。逐盘判定取最严重。
const (
	chDiskWarnPct = 20.0 // 预警阈值：剩余 <20% warning
	chDiskCritPct = 10.0 // 严重阈值：剩余 <10% critical
)

// chDiskUsageRule 磁盘剩余空间巡检规则。
//
// 口径：system.disks 逐盘计算 free_space/total_space，取剩余比例最小
// （最紧张）的盘定级；结果 Detail 列出逐盘比例，保证多盘场景可定位。
// 实例级指标：FindingKey 固定 "disk_usage"。
type chDiskUsageRule struct{}

func (chDiskUsageRule) ID() string { return "CH-DISK-001" }

func (chDiskUsageRule) ApplyTo() []database.DatabaseType {
	return []database.DatabaseType{database.TypeClickHouse}
}

// chDiskStat 单盘判定结果。
type chDiskStat struct {
	name    string
	freePct float64 // 剩余百分比（free/total*100）
	free    int64
	total   int64
}

func (chDiskUsageRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	sqlA, ok := ruleutil.AsSQLAdapter(adapter)
	if !ok {
		return models.ItemResult{}, fmt.Errorf("rules: CH-DISK-001 adapter 未实现 SQLAdapter")
	}
	res, err := sqlA.Query(ctx, cfg, database.QueryRequest{SQL: chDiskUsageSQL})
	if err != nil {
		return models.ItemResult{}, fmt.Errorf("rules: CH-DISK-001 查询 system.disks 失败: %w", err)
	}

	// 按列名定位下标，容忍列序变化。
	idx := make(map[string]int, len(res.Columns))
	for i, c := range res.Columns {
		idx[strings.TrimSpace(c)] = i
	}
	for _, col := range []string{"disk_name", "total_space", "free_space"} {
		if _, ok := idx[col]; !ok {
			return models.ItemResult{}, fmt.Errorf("rules: CH-DISK-001 system.disks 结果缺少列 %s", col)
		}
	}

	stats := make([]chDiskStat, 0, len(res.Rows))
	skipped := make([]string, 0)
	for _, row := range res.Rows {
		name, err := chCellString(row[idx["disk_name"]])
		if err != nil {
			return models.ItemResult{}, fmt.Errorf("rules: CH-DISK-001 disk_name 为 NULL，不可信")
		}
		total, err := chCellFloat(row[idx["total_space"]], "total_space")
		if err != nil {
			return models.ItemResult{}, fmt.Errorf("rules: CH-DISK-001 磁盘 %s: %w", name, err)
		}
		free, err := chCellFloat(row[idx["free_space"]], "free_space")
		if err != nil {
			return models.ItemResult{}, fmt.Errorf("rules: CH-DISK-001 磁盘 %s: %w", name, err)
		}
		if total <= 0 {
			// total_space=0：无容量概念的存储，无法计算剩余比例，跳过判定。
			skipped = append(skipped, name)
			continue
		}
		if free < 0 {
			return models.ItemResult{}, fmt.Errorf("rules: CH-DISK-001 磁盘 %s free_space=%v 为负值，不可信", name, row[idx["free_space"]])
		}
		stats = append(stats, chDiskStat{
			name:    name,
			freePct: free / total * 100,
			free:    int64(free),
			total:   int64(total),
		})
	}
	if len(stats) == 0 {
		return models.ItemResult{}, fmt.Errorf("rules: CH-DISK-001 system.disks 无可判定行（结果为空或全部 total_space<=0）")
	}

	// 最紧张 = 剩余比例最小；比例相同（如均为 0）按名字字典序稳定取值，
	// 保证 Value 跨轮次稳定（FindingKey 指纹不涉及盘名，仅影响展示）。
	worst := stats[0]
	for _, s := range stats[1:] {
		if s.freePct < worst.freePct || (s.freePct == worst.freePct && s.name < worst.name) {
			worst = s
		}
	}

	item := models.ItemResult{
		RuleID:     "CH-DISK-001",
		Category:   "disk",
		FindingKey: "disk_usage",
		Value:      fmt.Sprintf("最紧张磁盘 %s 剩余 %.1f%%（free %s / total %s）", worst.name, worst.freePct, fmtBinaryBytes(worst.free), fmtBinaryBytes(worst.total)),
		Threshold:  "<20% 预警 / <10% 严重",
	}
	// Detail 逐盘列出，多盘场景可定位。
	parts := make([]string, 0, len(stats))
	for _, s := range stats {
		parts = append(parts, fmt.Sprintf("%s 剩余 %.1f%%", s.name, s.freePct))
	}
	detail := "逐盘剩余比例：" + strings.Join(parts, "；")
	if len(skipped) > 0 {
		sorted := append([]string(nil), skipped...)
		sort.Strings(sorted)
		detail += fmt.Sprintf("（total_space<=0 跳过判定：%s）", strings.Join(sorted, "、"))
	}

	switch {
	case worst.freePct < chDiskCritPct:
		item.Severity = models.SeverityCritical
		item.Detail = detail + fmt.Sprintf("。最紧张磁盘 %s 剩余 %.1f%%，低于 10%% 严重水位，写满将导致 merge/insert 失败", worst.name, worst.freePct)
		item.Advice = "立即清理过期数据（TTL/partition drop）、下线闲置副本或扩容磁盘，防止磁盘写满导致集群写入与 merge 中断"
	case worst.freePct < chDiskWarnPct:
		item.Severity = models.SeverityWarning
		item.Detail = detail + fmt.Sprintf("。最紧张磁盘 %s 剩余 %.1f%%，低于 20%% 预警水位", worst.name, worst.freePct)
		item.Advice = "评估磁盘水位增长趋势，规划 TTL 归档/冷热分层或扩容"
	default:
		item.Severity = models.SeverityOK
		item.Detail = detail + "。全部磁盘剩余比例处于健康水位"
		item.Advice = "磁盘空间健康，无需处理"
	}
	return item, nil
}

// ---------- CH-RO-002 只读副本 ----------

// chReadonlyReplicasSQL 只读副本计数。is_readonly=1 为副本表不可写的
// 主判定；is_session_expired=1（会话过期，表现为副本停滞）一并纳入
// 计数（该状态下的副本同样无法同步，任务清单"或 is_session_expired"）。
const chReadonlyReplicasSQL = "SELECT count() FROM system.replicas WHERE is_readonly = 1 OR is_session_expired = 1"

// chReadonlyReplicasRule 只读副本巡检规则。
//
// 口径：system.replicas 中 is_readonly=1 或 is_session_expired=1 的
// 副本表计数，≥1 即 critical（副本不可写/停滞是明确的故障信号）。
// 实例级指标：FindingKey 固定 "readonly_replicas"。
type chReadonlyReplicasRule struct{}

func (chReadonlyReplicasRule) ID() string { return "CH-RO-002" }

func (chReadonlyReplicasRule) ApplyTo() []database.DatabaseType {
	return []database.DatabaseType{database.TypeClickHouse}
}

func (chReadonlyReplicasRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	n, err := ruleutil.QueryOne(ctx, cfg, adapter, chReadonlyReplicasSQL)
	if err != nil {
		return models.ItemResult{}, fmt.Errorf("rules: CH-RO-002 查询 system.replicas 失败: %w", err)
	}
	count, err := chCount(n, chReadonlyReplicasSQL)
	if err != nil {
		return models.ItemResult{}, err
	}

	res := models.ItemResult{
		RuleID:     "CH-RO-002",
		Category:   "replication",
		FindingKey: "readonly_replicas",
		Value:      fmt.Sprintf("只读/会话过期副本表数=%d", count),
		Threshold:  "≥1 严重",
	}
	if count >= 1 {
		res.Severity = models.SeverityCritical
		res.Detail = fmt.Sprintf("system.replicas 中 is_readonly=1 或 is_session_expired=1 的副本表共 %d 张——副本无法同步写入，常见于 Keeper 会话过期、ZooKeeper/Keeper 连接异常或人为 readonly", count)
		res.Advice = "排查 system.replicas 的 total_replicas/active_replicas 与 ZooKeeper/Keeper 连接状态（system.zookeeper），确认会话过期原因并恢复副本可写"
		return res, nil
	}
	res.Severity = models.SeverityOK
	res.Detail = "system.replicas 中不存在只读或会话过期的副本表"
	res.Advice = "副本状态健康，无需处理"
	return res, nil
}

// ---------- CH-MUT-003 mutations 积压 ----------

// chMutationsBacklogSQL 未完成 mutations 计数。
const chMutationsBacklogSQL = "SELECT count() FROM system.mutations WHERE NOT is_done"

// ClickHouse mutations 积压阈值（条）。
const (
	chMutWarnCount = 10 // 预警阈值：≥10 warning
	chMutCritCount = 50 // 严重阈值：≥50 critical
)

// chMutationsBacklogRule mutations 积压巡检规则。
//
// 口径：system.mutations 中 NOT is_done 的行数（全库累计）——大量
// mutation 积压会拖慢后台 merge-mutation 线程并占用写放大预算。
// 实例级指标：FindingKey 固定 "mutations_backlog"。
type chMutationsBacklogRule struct{}

func (chMutationsBacklogRule) ID() string { return "CH-MUT-003" }

func (chMutationsBacklogRule) ApplyTo() []database.DatabaseType {
	return []database.DatabaseType{database.TypeClickHouse}
}

func (chMutationsBacklogRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	n, err := ruleutil.QueryOne(ctx, cfg, adapter, chMutationsBacklogSQL)
	if err != nil {
		return models.ItemResult{}, fmt.Errorf("rules: CH-MUT-003 查询 system.mutations 失败: %w", err)
	}
	count, err := chCount(n, chMutationsBacklogSQL)
	if err != nil {
		return models.ItemResult{}, err
	}

	res := models.ItemResult{
		RuleID:     "CH-MUT-003",
		Category:   "mutations",
		FindingKey: "mutations_backlog",
		Value:      fmt.Sprintf("未完成 mutations=%d", count),
		Threshold:  "≥10 预警 / ≥50 严重",
	}
	switch {
	case count >= chMutCritCount:
		res.Severity = models.SeverityCritical
		res.Detail = fmt.Sprintf("未完成 mutations 共 %d 条（≥%d 严重水位）——mutation 积压会拖慢后台线程并放大磁盘压力", count, chMutCritCount)
		res.Advice = "排查 system.mutations 最新/卡住条目（轻量删除、ALTER 类），评估对阻塞项执行 KILL MUTATION 并回归上游删除/变更频率"
	case count >= chMutWarnCount:
		res.Severity = models.SeverityWarning
		res.Detail = fmt.Sprintf("未完成 mutations 共 %d 条（≥%d 预警水位）", count, chMutWarnCount)
		res.Advice = "关注 system.mutations 中 is_done=0 条目的 command 与创建时间，确认是否为集中 ALTER/删除高峰，必要时限流"
	default:
		res.Severity = models.SeverityOK
		res.Detail = "未完成 mutations 数量处于健康水位"
		res.Advice = "mutations 积压正常，无需处理"
	}
	return res, nil
}
