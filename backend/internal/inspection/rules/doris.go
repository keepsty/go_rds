// Doris 首批巡检规则（GORDS 阶段 E / E3c）。
//
// 本文件只实现 Doris 规则子集与 NewDorisRules 构造函数；规则集聚合
// （rules.go / NewRules）由 E3a 负责，聚合时调用 NewDorisRules() 即可。
// 本文件不定义其他规则族共享的辅助符号，所有 helper 均以 doris 前缀
// 命名，避免与同目录并行在制的 mysql.go/tidb.go 声明冲突。
//
// 三条规则全部经 SQLAdapter.Query 执行 SHOW / SHOW PROC 类语句
// （Doris 兼容 MySQL 协议，SHOW 属适配器只读关键字，返回结构化
// 结果集，见 internal/database/doris/adapter.go 的 readKeywords）。
//
// 防御性设计（Doris 各版本 SHOW 输出列名无法离线核实，目标版本
// Doris 2.x，待真实环境验证后收紧）：
//   - 列名统一大小写不敏感匹配，取值走 try 列名清单（首个命中列生效）；
//   - 单行缺列/值不可解析 → 该行降级为不可信并在 Detail 说明，不影响
//     其余行；结果集整体缺关键列 / 0 行 / 全部行不可解析 → 规则整体
//     unknown（失败关闭：拿不到的指标绝不判 ok，plan 9.2 红线）；
//   - 数值字段兼容 "12.34 %"，容量字段兼容 "809.600 GB" / "1024"
//     （纯数字按字节）等带单位字符串。
//
// 与兄弟规则（mysql/tidb）的有意偏离：本文件的采集失败路径（非
// SQLAdapter / 缺列 / 解析失败等）直接返回 unknown ItemResult + nil
// error（保留规则自身的 Category 与降级原因 Detail），而非返回 error
// 交由 engine 收敛——两条路径最终都收敛为 unknown（失败关闭语义一致），
// 属有意设计，非遗漏；只有查询执行错误 / ctx 取消仍返回 error 不吞。

package rules

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/models"
	"github.com/keepsty/go_rds/internal/inspection/registry"
	"github.com/keepsty/go_rds/internal/inspection/ruleutil"
)

// dorisMaxShowRows SHOW FRONTENDS/BACKENDS 结果行数上限（FE/BE 节点数
// 远小于该值，防御异常膨胀的结果集；Truncated 时在 Detail 说明）。
const dorisMaxShowRows = 200

// dorisMaxProcRows SHOW PROC '/statistic' 结果行数上限（一行一个 DB）。
const dorisMaxProcRows = 5000

// dorisDetailMaxEntries Detail 中逐节点明细的最大条数（超出部分只报计数），
// 防止大规模集群把 Detail 撑爆（Detail 无列宽限制，但落库为 JSON 字段）。
const dorisDetailMaxEntries = 10

// dorisProcStatisticSQL tablet 健康度数据源语句（Doris 2.x 支持 SHOW PROC
// 经 MySQL 协议返回结构化结果集；部分小版本可能只回文本树，见
// dorisTabletHealthRule 的文本兜底解析）。
const dorisProcStatisticSQL = "SHOW PROC '/statistic'"

// 阈值常量（口径见各规则注释）。
const (
	dorisDiskWarnPct = 80.0 // BE 磁盘使用率预警阈值（%）
	dorisDiskCritPct = 90.0 // BE 磁盘使用率严重阈值（%）
	dorisTabletWarn  = 100  // UnhealthyTabletNum 总和预警阈值
	dorisTabletCrit  = 1000 // UnhealthyTabletNum 总和严重阈值
)

// NewDorisRules 返回 Doris 巡检规则集（E3c 首批 3 条）。
//
// 构造函数签名（供 E3a 聚合接线）：func() []registry.Rule。
// 返回元素均实现 registry.Rule，ID 唯一，ApplyTo 仅含 database.TypeDoris。
func NewDorisRules() []registry.Rule {
	return []registry.Rule{
		dorisFEBEAliveRule{},
		dorisStorageUsageRule{},
		dorisTabletHealthRule{},
	}
}

// ---- 公共小工具（doris 前缀，避免与并行规则族声明冲突） ----

// dorisUnknownItem 构造 unknown 巡检项（Category 保留规则自身分类，
// 便于治理统计；FindingKey 留空——不可信结果不参与治理统计）。
func dorisUnknownItem(ruleID, category, detail string) models.ItemResult {
	return models.ItemResult{
		RuleID:   ruleID,
		Severity: models.SeverityUnknown,
		Category: category,
		Detail:   detail,
	}
}

// dorisRowMap 将一行结果按列名建索引（列名统一小写去空白，防御 Doris
// 2.x 各小版本列名大小写差异；NULL 单元格映射为空串）。
func dorisRowMap(columns []string, row []any) map[string]string {
	m := make(map[string]string, len(columns))
	for i, c := range columns {
		v := ""
		if i < len(row) && row[i] != nil {
			if s, ok := row[i].(string); ok {
				v = s
			} else {
				v = fmt.Sprintf("%v", row[i])
			}
		}
		m[strings.ToLower(strings.TrimSpace(c))] = v
	}
	return m
}

// dorisLookup 按列名清单（大小写不敏感）取首个非空命中值。
// 空串视为未命中——空值与缺列同属"拿不到可信指标"。
func dorisLookup(m map[string]string, names ...string) (string, bool) {
	for _, n := range names {
		if v, ok := m[strings.ToLower(n)]; ok && v != "" {
			return v, true
		}
	}
	return "", false
}

// dorisHasColumn 判断结果集列名中是否存在 names 之一（大小写不敏感）。
func dorisHasColumn(columns []string, names ...string) bool {
	for _, c := range columns {
		lc := strings.ToLower(strings.TrimSpace(c))
		for _, n := range names {
			if lc == strings.ToLower(n) {
				return true
			}
		}
	}
	return false
}

// dorisParseAlive 解析 Alive 列（Doris 输出 "true"/"false"，兼容 1/0）。
// 第二个返回值为 false 表示值不可解析（不可信）。
func dorisParseAlive(s string) (alive, ok bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1", "yes", "on":
		return true, true
	case "false", "0", "no", "off":
		return false, true
	}
	return false, false
}

// dorisParsePercent 解析百分比字符串："12.34 %"、"12.34%"、"12.34"。
func dorisParsePercent(s string) (float64, bool) {
	s = strings.TrimSpace(strings.ReplaceAll(s, "%", ""))
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// dorisParseCapacity 解析 Doris 容量字符串："809.600 GB"、"2.123 TB"、
// 纯数字（按字节计）。单位大小写不敏感；不支持的单位返回 false。
func dorisParseCapacity(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	// 拆出尾部连续字母作为单位
	i := len(s)
	for i > 0 && unicode.IsLetter(rune(s[i-1])) {
		i--
	}
	numPart, unit := strings.TrimSpace(s[:i]), strings.ToUpper(strings.TrimSpace(s[i:]))
	var mult float64
	switch unit {
	case "", "B":
		mult = 1
	case "KB":
		mult = 1024
	case "MB":
		mult = 1024 * 1024
	case "GB":
		mult = 1024 * 1024 * 1024
	case "TB":
		mult = 1024 * 1024 * 1024 * 1024
	case "PB":
		mult = 1024 * 1024 * 1024 * 1024 * 1024
	default:
		return 0, false
	}
	v, err := strconv.ParseFloat(numPart, 64)
	if err != nil {
		return 0, false
	}
	return v * mult, true
}

// dorisSplitProcLine 切分 PROC 树状文本行：优先按制表符整列切分，
// 无制表符时退化按空白切分（防御 SHOW PROC 以纯文本形式返回）。
func dorisSplitProcLine(line string) []string {
	if strings.Contains(line, "\t") {
		return strings.Split(line, "\t")
	}
	return strings.Fields(line)
}

// ---- DORIS-FE-001 FE/BE 存活 ----

// dorisFEBEAliveRule FE/BE 存活检查。
//
// 口径：SHOW FRONTENDS / SHOW BACKENDS 的 Alive 列（Doris 2.x：FE 输出
// 含 Name/Host/EditLogPort/.../Alive，BE 输出含 Alive/HeartbeatPort/
// BePort/.../Host）。Alive=false 计数 ≥1 即 critical；两类合并为一条
// 规则产出（FindingKey="fe_be_alive"，Category="availability"）。
//
// 防御列集：Host 列 try ["Host","IP"]（旧版 BE 可能报 IP）；Alive 值
// 兼容 true/false/1/0；值不可解析的节点按不可信处理（规则整体 unknown）。
type dorisFEBEAliveRule struct{}

func (dorisFEBEAliveRule) ID() string { return "DORIS-FE-001" }

func (dorisFEBEAliveRule) ApplyTo() []database.DatabaseType {
	return []database.DatabaseType{database.TypeDoris}
}

func (dorisFEBEAliveRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	sqlA, ok := ruleutil.AsSQLAdapter(adapter)
	if !ok {
		return dorisUnknownItem(dorisFEBEAliveRule{}.ID(), "availability",
			"adapter 未实现 SQLAdapter，无法执行 SHOW 查询"), nil
	}

	feRes, err := sqlA.Query(ctx, cfg, database.QueryRequest{SQL: "SHOW FRONTENDS", MaxRows: dorisMaxShowRows})
	if err != nil {
		return models.ItemResult{}, fmt.Errorf("DORIS-FE-001: SHOW FRONTENDS 执行失败: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	beRes, err := sqlA.Query(ctx, cfg, database.QueryRequest{SQL: "SHOW BACKENDS", MaxRows: dorisMaxShowRows})
	if err != nil {
		return models.ItemResult{}, fmt.Errorf("DORIS-FE-001: SHOW BACKENDS 执行失败: %w", err)
	}

	feDead, feUnparsed, feDegraded := dorisCollectDeadNodes(feRes, "FE")
	beDead, beUnparsed, beDegraded := dorisCollectDeadNodes(beRes, "BE")

	// 整体降级：任一结果集缺关键列 / 0 行 → unknown（失败关闭）。
	var degraded []string
	if feDegraded != "" {
		degraded = append(degraded, "FE: "+feDegraded)
	}
	if beDegraded != "" {
		degraded = append(degraded, "BE: "+beDegraded)
	}
	if len(degraded) > 0 {
		return dorisUnknownItem(dorisFEBEAliveRule{}.ID(), "availability",
			strings.Join(degraded, "; ")), nil
	}

	// 部分行 Alive 不可解析：该行状态不可信，规则整体 unknown（不把
	// 解析失败默认当作存活）。
	unparsed := append(append([]string{}, feUnparsed...), beUnparsed...)
	if len(unparsed) > 0 {
		return dorisUnknownItem(dorisFEBEAliveRule{}.ID(), "availability",
			"部分节点 Alive 状态不可解析（按不可信处理）: "+strings.Join(unparsed, ", ")), nil
	}

	dead := append(append([]string{}, feDead...), beDead...)
	value := fmt.Sprintf("非存活 FE=%d, BE=%d", len(feDead), len(beDead))
	if len(dead) > 0 {
		detail := "非存活节点: " + strings.Join(dead, ", ")
		if feRes.Truncated || beRes.Truncated {
			detail += "（结果集被截断，非存活计数为下界）"
		}
		return models.ItemResult{
			RuleID:     dorisFEBEAliveRule{}.ID(),
			Severity:   models.SeverityCritical,
			Category:   "availability",
			FindingKey: "fe_be_alive",
			Detail:     detail,
			Value:      value,
			Threshold:  "非存活 FE=0, BE=0",
			Advice:     "排查非存活节点：检查 FE/BE 进程状态与心跳端口连通性，必要时重启或替换节点",
		}, nil
	}

	detail := fmt.Sprintf("全部节点存活（FE=%d 台, BE=%d 台）",
		len(feRes.Rows), len(beRes.Rows))
	if feRes.Truncated || beRes.Truncated {
		detail += "（结果集被截断，节点计数为下界）"
	}

	return models.ItemResult{
		RuleID:     dorisFEBEAliveRule{}.ID(),
		Severity:   models.SeverityOK,
		Category:   "availability",
		FindingKey: "fe_be_alive",
		Detail:     detail,
		Value:      value,
		Threshold:  "非存活 FE=0, BE=0",
		Advice:     "无需处理",
	}, nil
}

// dorisCollectDeadNodes 从 SHOW FRONTENDS/BACKENDS 结果中收集 Alive=false
// 的节点与 Alive 值不可解析的节点。
//
// 返回 degraded 非空表示结果集整体不可判定（0 行 / 缺 Alive 或 Host 列），
// 调用方应整体 unknown（Detail 记录原因与实际列集）。
func dorisCollectDeadNodes(res database.QueryResult, role string) (dead, unparsed []string, degraded string) {
	if len(res.Rows) == 0 {
		return nil, nil, role + " 节点列表为空（SHOW 无结果）"
	}
	if !dorisHasColumn(res.Columns, "Alive") {
		return nil, nil, fmt.Sprintf("%s 结果缺少 Alive 列（实际列: %s）", role, strings.Join(res.Columns, ", "))
	}
	if !dorisHasColumn(res.Columns, "Host", "IP") {
		return nil, nil, fmt.Sprintf("%s 结果缺少 Host/IP 列（实际列: %s）", role, strings.Join(res.Columns, ", "))
	}

	for _, row := range res.Rows {
		m := dorisRowMap(res.Columns, row)
		host, _ := dorisLookup(m, "Host", "IP")
		if host == "" {
			host = "unknown-host"
		}
		aliveV, ok := dorisLookup(m, "Alive")
		if !ok {
			unparsed = append(unparsed, role+" "+host+"(Alive 为空)")
			continue
		}
		alive, pok := dorisParseAlive(aliveV)
		if !pok {
			unparsed = append(unparsed, role+" "+host+"(Alive 值不可解析: "+aliveV+")")
			continue
		}
		if !alive {
			dead = append(dead, role+" "+host)
		}
	}
	return dead, unparsed, ""
}

// ---- DORIS-DISK-002 存储使用率 ----

// dorisStorageUsageRule BE 磁盘使用率检查。
//
// 口径：SHOW BACKENDS 逐 BE 计算磁盘使用率，取最大值定级：
// ≥90% critical / ≥80% warning（FindingKey="storage_usage"，Category="disk"）。
//
// 防御列集（Doris 2.x 列名跨版本不稳定，按命中顺序取首个可用来源）：
//  1. 直接百分比列：MaxDiskUsedPct（值形如 "12.34 %"）、UsedPct；
//  2. 字节列对：MaxDiskUsedBytes / TotalDiskUsedBytes（used/total）；
//  3. 容量列对：AvailCapacity / TotalCapacity（(total-avail)/total）。
//
// 单行全部来源不可用 → 该行降级不可信；所有行均不可解析 → 规则 unknown。
type dorisStorageUsageRule struct{}

func (dorisStorageUsageRule) ID() string { return "DORIS-DISK-002" }

func (dorisStorageUsageRule) ApplyTo() []database.DatabaseType {
	return []database.DatabaseType{database.TypeDoris}
}

// dorisDiskStat 单个 BE 的使用率解析结果。
type dorisDiskStat struct {
	host string
	pct  float64
	src  string // 命中的列名来源（写入 Detail 便于真实环境核对列集）
}

func (dorisStorageUsageRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	sqlA, ok := ruleutil.AsSQLAdapter(adapter)
	if !ok {
		return dorisUnknownItem(dorisStorageUsageRule{}.ID(), "disk",
			"adapter 未实现 SQLAdapter，无法执行 SHOW 查询"), nil
	}

	res, err := sqlA.Query(ctx, cfg, database.QueryRequest{SQL: "SHOW BACKENDS", MaxRows: dorisMaxShowRows})
	if err != nil {
		return models.ItemResult{}, fmt.Errorf("DORIS-DISK-002: SHOW BACKENDS 执行失败: %w", err)
	}
	if len(res.Rows) == 0 {
		return dorisUnknownItem(dorisStorageUsageRule{}.ID(), "disk",
			"SHOW BACKENDS 无结果"), nil
	}

	stats := make([]dorisDiskStat, 0, len(res.Rows))
	var bad []string
	for i, row := range res.Rows {
		m := dorisRowMap(res.Columns, row)
		host, _ := dorisLookup(m, "Host", "IP")
		if host == "" {
			host = fmt.Sprintf("row#%d", i)
		}
		pct, src, ok := dorisBackendUsagePct(m)
		if !ok {
			bad = append(bad, host)
			continue
		}
		stats = append(stats, dorisDiskStat{host: host, pct: pct, src: src})
	}

	if len(stats) == 0 {
		detail := "全部 BE 行均无法解析磁盘使用率（列名不匹配或值不可解析；实际列: " +
			strings.Join(res.Columns, ", ") + "）"
		if len(bad) > 0 {
			detail += "，不可解析节点: " + strings.Join(bad, ", ")
		}
		return dorisUnknownItem(dorisStorageUsageRule{}.ID(), "disk", detail), nil
	}

	maxStat := stats[0]
	for _, s := range stats[1:] {
		if s.pct > maxStat.pct {
			maxStat = s
		}
	}

	severity := models.SeverityOK
	advice := "无需处理"
	switch {
	case maxStat.pct >= dorisDiskCritPct:
		severity = models.SeverityCritical
		advice = "清理或扩容磁盘：关注 Trash 回收、tablet 副本均衡与冷数据分层，必要时扩容 BE 节点"
	case maxStat.pct >= dorisDiskWarnPct:
		severity = models.SeverityWarning
		advice = "磁盘使用率接近阈值：检查 Trash 与副本分布，规划扩容"
	}

	detail := make([]string, 0, len(stats)+2)
	for i, s := range stats {
		if i >= dorisDetailMaxEntries {
			detail = append(detail, fmt.Sprintf("...等共 %d 个节点", len(stats)))
			break
		}
		detail = append(detail, fmt.Sprintf("%s: %.1f%% (via %s)", s.host, s.pct, s.src))
	}
	if len(bad) > 0 {
		detail = append(detail, "使用率不可解析节点（未计入，max 为下界）: "+strings.Join(bad, ", "))
	}
	if res.Truncated {
		detail = append(detail, "（结果集被截断，统计可能不完整）")
	}

	return models.ItemResult{
		RuleID:     dorisStorageUsageRule{}.ID(),
		Severity:   severity,
		Category:   "disk",
		FindingKey: "storage_usage",
		Detail:     strings.Join(detail, "; "),
		Value:      fmt.Sprintf("max=%.1f%% (%s)", maxStat.pct, maxStat.host),
		Threshold:  "warning>=80%, critical>=90%",
		Advice:     advice,
	}, nil
}

// dorisBackendUsagePct 计算单个 BE 的磁盘使用率（%），见规则注释的
// try 列名清单。src 为实际命中的列名清单项（百分比路径逐列尝试，命中
// 哪列返回哪列，便于真实环境核对列集）；false 表示全部来源不可用。
func dorisBackendUsagePct(m map[string]string) (pct float64, src string, ok bool) {
	for _, col := range []string{"MaxDiskUsedPct", "UsedPct"} {
		if v, hit := dorisLookup(m, col); hit {
			if p, pok := dorisParsePercent(v); pok {
				return p, col, true
			}
		}
	}
	if usedS, hit := dorisLookup(m, "MaxDiskUsedBytes"); hit {
		if totalS, hit2 := dorisLookup(m, "TotalDiskUsedBytes"); hit2 {
			used, ok1 := dorisParseCapacity(usedS)
			total, ok2 := dorisParseCapacity(totalS)
			if ok1 && ok2 && total > 0 {
				return used / total * 100, "MaxDiskUsedBytes/TotalDiskUsedBytes", true
			}
		}
	}
	if availS, hit := dorisLookup(m, "AvailCapacity"); hit {
		if totalS, hit2 := dorisLookup(m, "TotalCapacity"); hit2 {
			avail, ok1 := dorisParseCapacity(availS)
			total, ok2 := dorisParseCapacity(totalS)
			if ok1 && ok2 && total > 0 {
				return (total - avail) / total * 100, "AvailCapacity/TotalCapacity", true
			}
		}
	}
	return 0, "", false
}

// ---- DORIS-TABLET-003 Tablet 健康度 ----

// dorisTabletHealthRule Tablet 健康度检查。
//
// 口径：SHOW PROC '/statistic' 多行输出（一行一个 DB，Doris 2.x 列含
// DbId/UnhealthyTabletNum/InconsistentTabletNum/NumNormalTablet 等），
// UnhealthyTabletNum 总和 ≥1000 critical / ≥100 warning
// （FindingKey="unhealthy_tablets"，Category="tablets"）。
//
// 防御解析（PROC 树状输出的文本格式复杂）：优先走结构化结果集按列名
// 取值；结果集无列名（文本形式返回）时按行 split 列做兜底解析，失败
// 行降级不可信，全部行解析失败 → 规则 unknown。
type dorisTabletHealthRule struct{}

func (dorisTabletHealthRule) ID() string { return "DORIS-TABLET-003" }

func (dorisTabletHealthRule) ApplyTo() []database.DatabaseType {
	return []database.DatabaseType{database.TypeDoris}
}

func (dorisTabletHealthRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	sqlA, ok := ruleutil.AsSQLAdapter(adapter)
	if !ok {
		return dorisUnknownItem(dorisTabletHealthRule{}.ID(), "tablets",
			"adapter 未实现 SQLAdapter，无法执行 SHOW PROC 查询"), nil
	}

	res, err := sqlA.Query(ctx, cfg, database.QueryRequest{SQL: dorisProcStatisticSQL, MaxRows: dorisMaxProcRows})
	if err != nil {
		return models.ItemResult{}, fmt.Errorf("DORIS-TABLET-003: %s 执行失败: %w", dorisProcStatisticSQL, err)
	}
	if len(res.Rows) == 0 {
		return dorisUnknownItem(dorisTabletHealthRule{}.ID(), "tablets",
			dorisProcStatisticSQL+" 无结果"), nil
	}

	var (
		sum        int
		parsed     int
		unparsed   []string
		hotEntries []string // UnhealthyTabletNum > 0 的 DB 明细
	)

	if len(res.Columns) > 0 {
		// 结构化结果集：按列名取值（大小写不敏感）。缺 UnhealthyTabletNum
		// 列 → 整体 unknown 并列出实际列集。
		if !dorisHasColumn(res.Columns, "UnhealthyTabletNum") {
			return dorisUnknownItem(dorisTabletHealthRule{}.ID(), "tablets",
				fmt.Sprintf("%s 结果缺少 UnhealthyTabletNum 列（实际列: %s）",
					dorisProcStatisticSQL, strings.Join(res.Columns, ", "))), nil
		}
		for i, row := range res.Rows {
			m := dorisRowMap(res.Columns, row)
			dbLabel := "row#" + strconv.Itoa(i)
			if dbid, hit := dorisLookup(m, "DbId"); hit {
				dbLabel = "DbId=" + dbid
			}
			vS, hit := dorisLookup(m, "UnhealthyTabletNum")
			if !hit {
				unparsed = append(unparsed, dbLabel+"(UnhealthyTabletNum 为空/NULL)")
				continue
			}
			v, err := strconv.Atoi(strings.TrimSpace(vS))
			if err != nil {
				unparsed = append(unparsed, dbLabel+"(UnhealthyTabletNum 不可解析: "+vS+")")
				continue
			}
			if v < 0 {
				// 负值与兄弟规则的计数口径不一致（计数不可为负），按
				// 不可信降级，防止负值冲抵拉低总和造成 fail-open。
				unparsed = append(unparsed, dbLabel+"(UnhealthyTabletNum 为负值: "+vS+")")
				continue
			}
			sum += v
			parsed++
			if v > 0 {
				hotEntries = append(hotEntries, fmt.Sprintf("%s: %d", dbLabel, v))
			}
		}
	} else {
		// 文本兜底：SHOW PROC 以单列文本行返回（首个非空行为表头）。
		// 解析失败 → unknown（Detail 说明），不猜列。空切片行 / 空串行
		// 跳过继续（ruleutil 已把"首行为空"列为现实输入，防御 index
		// out of range panic），全部行无效 → unknown。
		unhealthyIdx, dbidIdx := -1, -1
		headerFound := false
		for _, row := range res.Rows {
			if len(row) == 0 {
				continue
			}
			line := strings.TrimSpace(dorisCellString(row[0]))
			if line == "" {
				continue
			}
			fields := dorisSplitProcLine(line)
			if !headerFound {
				// 首个非空行作为表头解析；找不到 UnhealthyTabletNum 列
				// → 整体 unknown（失败关闭，不猜列）。
				for i, h := range fields {
					switch strings.ToLower(strings.TrimSpace(h)) {
					case "unhealthytabletnum":
						unhealthyIdx = i
					case "dbid":
						dbidIdx = i
					}
				}
				if unhealthyIdx < 0 {
					return dorisUnknownItem(dorisTabletHealthRule{}.ID(), "tablets",
						"PROC 文本输出解析失败：表头未找到 UnhealthyTabletNum 列（表头: "+
							strings.Join(fields, ", ")+"）"), nil
				}
				headerFound = true
				continue
			}
			if len(fields) <= unhealthyIdx {
				unparsed = append(unparsed, "行字段数不足: "+line)
				continue
			}
			dbLabel := "row"
			if dbidIdx >= 0 && dbidIdx < len(fields) {
				dbLabel = "DbId=" + fields[dbidIdx]
			}
			v, err := strconv.Atoi(strings.TrimSpace(fields[unhealthyIdx]))
			if err != nil {
				unparsed = append(unparsed, dbLabel+"(UnhealthyTabletNum 不可解析: "+fields[unhealthyIdx]+")")
				continue
			}
			if v < 0 {
				unparsed = append(unparsed, dbLabel+"(UnhealthyTabletNum 为负值: "+fields[unhealthyIdx]+")")
				continue
			}
			sum += v
			parsed++
			if v > 0 {
				hotEntries = append(hotEntries, fmt.Sprintf("%s: %d", dbLabel, v))
			}
		}
		if !headerFound {
			return dorisUnknownItem(dorisTabletHealthRule{}.ID(), "tablets",
				"PROC 文本输出解析失败：无有效表头行（UnhealthyTabletNum 列未找到）"), nil
		}
	}

	if parsed == 0 {
		detail := "全部行均无法解析 UnhealthyTabletNum（按不可信处理）"
		if len(unparsed) > 0 {
			detail += ": " + strings.Join(unparsed, ", ")
		}
		return dorisUnknownItem(dorisTabletHealthRule{}.ID(), "tablets", detail), nil
	}

	severity := models.SeverityOK
	advice := "无需处理"
	switch {
	case sum >= dorisTabletCrit:
		severity = models.SeverityCritical
		advice = "不健康 tablet 数量严重超标：检查副本修复进度（SHOW PROC '/cluster_health'），排查宕机 BE 与磁盘故障"
	case sum >= dorisTabletWarn:
		severity = models.SeverityWarning
		advice = "存在不健康 tablet：观察副本修复任务，排查 BE 存活与副本均衡配置"
	}

	detail := fmt.Sprintf("扫描 DB 行=%d, UnhealthyTabletNum 总和=%d", parsed, sum)
	if len(hotEntries) > 0 {
		shown := hotEntries
		if len(shown) > dorisDetailMaxEntries {
			shown = shown[:dorisDetailMaxEntries]
			detail += fmt.Sprintf("; 不健康 DB（前 %d/%d）: ", dorisDetailMaxEntries, len(hotEntries)) + strings.Join(shown, ", ")
		} else {
			detail += "; 不健康 DB: " + strings.Join(shown, ", ")
		}
	}
	if len(unparsed) > 0 {
		detail += "; 不可解析行（未计入，总和为下界）: " + strings.Join(unparsed, ", ")
	}
	if res.Truncated {
		detail += "（结果集被截断，总和为下界）"
	}

	return models.ItemResult{
		RuleID:     dorisTabletHealthRule{}.ID(),
		Severity:   severity,
		Category:   "tablets",
		FindingKey: "unhealthy_tablets",
		Detail:     detail,
		Value:      fmt.Sprintf("unhealthy_tablets=%d", sum),
		Threshold:  "warning>=100, critical>=1000",
		Advice:     advice,
	}, nil
}

// dorisCellString 取文本行首格字符串（nil/非 string 防御格式化）。
func dorisCellString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}
