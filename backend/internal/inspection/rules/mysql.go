// Package rules 实现 GORDS 阶段 E Wave 3 首批巡检规则（E3a）：
// MySQL/TiDB 连接数、慢查询、长事务、锁等待四条共用规则 + TiDB
// running DDL 专属规则（清单见 DefaultRegistry）。
//
// 实现约定（与 E1/E2a 契约对齐）：
//   - 阈值均为代码内常量（可配置化属后续演进，见各常量注释）；
//   - 失败关闭（plan 9.2 红线）：任何"拿不到可信指标"的路径（断言
//     失败/查询错误/空结果/NULL/解析失败）一律返回 error，由 engine
//     收敛为 unknown——规则内部不得吞错误返回 ok；
//   - FindingKey 均为实例级指标名（非实体级）：同一实例跨轮取值稳定，
//     每实例每规则至多一个 finding，不产生同实例多行轮换；
//   - Fingerprint 由 engine 按 FindingKey 派生，规则实现不填写；
//   - 单规则超时由 engine 以 ctx 透传施加，规则内不再自设超时；
//     规则内的纯计算循环必须检查 ctx.Err()。
package rules

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/models"
	"github.com/keepsty/go_rds/internal/inspection/ruleutil"
)

// mysqlTypes MySQL 系规则（CONN-001/SLOW-002/TXN-003/LOCK-004）的共用
// 适用范围：MySQL 与 TiDB。TiDB 兼容 MySQL 生态的 SHOW STATUS 类指标；
// 兼容视图（innodb_trx 等）不可用时按失败关闭收敛为 unknown，不假装健康。
func mysqlTypes() []database.DatabaseType {
	return []database.DatabaseType{database.TypeMySQL, database.TypeTiDB}
}

// parseUint64 严格解析非负整数指标值（SHOW STATUS/VARIABLES 返回统一
// 字符串化；含空白/非法字符一律视为不可信指标，走 error → unknown）。
func parseUint64(v, name string) (uint64, error) {
	n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("rules: 指标 %s 值 %q 不是合法非负整数: %w", name, v, err)
	}
	return n, nil
}

// isUnsupportedErr 识别"当前服务端不存在目标表/列"类错误，用于
// try-list 表/列回退（参照 slowquery collect/tidb 的防御列集写法）：
//   - MySQL errno 1054 Unknown column；
//   - MySQL errno 1146 Unknown table / doesn't exist（5.7 缺
//     performance_schema.data_lock_waits 时即此错误）。
//
// TiDB 兼容 MySQL 错误码与文案，以文案匹配覆盖；匹配不到的差异最终
// 表现为明确错误向上返回（unknown），不做静默兜底。
func isUnsupportedErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Unknown column") ||
		strings.Contains(msg, "Unknown table") ||
		strings.Contains(msg, "doesn't exist")
}

// queryStatusValue 执行 SHOW GLOBAL STATUS/VARIABLES 类查询并取 Value 列
// 的值。不使用 ruleutil.QueryOne：其约定为"首行首列"，而 SHOW 类结果
// 首列是变量名、指标值在 Value 列；此处按实际返回列名（大小写不敏感）
// 定位 Value 列，列缺失/空结果/NULL 一律 error（失败关闭）。
func queryStatusValue(ctx context.Context, cfg database.ConnectionConfig, a database.SQLAdapter, sql string) (string, error) {
	res, err := a.Query(ctx, cfg, database.QueryRequest{SQL: sql, MaxRows: 1})
	if err != nil {
		return "", fmt.Errorf("rules: 查询失败 (sql=%s): %w", sql, err)
	}
	if len(res.Rows) == 0 {
		return "", fmt.Errorf("rules: 查询无结果 (sql=%s)", sql)
	}
	idx := -1
	for i, c := range res.Columns {
		if strings.EqualFold(strings.TrimSpace(c), "value") {
			idx = i
			break
		}
	}
	if idx < 0 {
		return "", fmt.Errorf("rules: 查询结果未包含 Value 列 (sql=%s, columns=%v)", sql, res.Columns)
	}
	if idx >= len(res.Rows[0]) {
		return "", fmt.Errorf("rules: 查询结果列数不足 (sql=%s)", sql)
	}
	if res.Rows[0][idx] == nil {
		return "", fmt.Errorf("rules: 指标值为 NULL (sql=%s)", sql)
	}
	return cellString(res.Rows[0][idx]), nil
}

// ---------- MYSQL-CONN-001 连接数使用率 ----------

// 连接数使用率阈值（百分比）。阈值暂为代码常量，按实例/环境差异化
// 配置属后续演进（E4+ 接入实例级参数覆盖）。
const (
	connWarnPct = 80.0 // 预警阈值：使用率 ≥80% warning
	connCritPct = 90.0 // 严重阈值：使用率 ≥90% critical
)

// connectionsUsageRule 连接数使用率巡检规则。
//
// 口径：Threads_connected（当前连接数）与 max_connections（上限）之比。
// 实例级指标：FindingKey 固定 "connections_usage"，每实例每轮至多一个
// finding，不存在实体轮换。
type connectionsUsageRule struct{}

func (connectionsUsageRule) ID() string { return "MYSQL-CONN-001" }

func (connectionsUsageRule) ApplyTo() []database.DatabaseType { return mysqlTypes() }

func (connectionsUsageRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	a, ok := ruleutil.AsSQLAdapter(adapter)
	if !ok {
		return models.ItemResult{}, fmt.Errorf("rules: adapter 未实现 SQLAdapter，连接数规则无法执行")
	}
	usedStr, err := queryStatusValue(ctx, cfg, a, "SHOW GLOBAL STATUS LIKE 'Threads_connected'")
	if err != nil {
		return models.ItemResult{}, err
	}
	maxStr, err := queryStatusValue(ctx, cfg, a, "SHOW GLOBAL VARIABLES LIKE 'max_connections'")
	if err != nil {
		return models.ItemResult{}, err
	}
	used, err := parseUint64(usedStr, "Threads_connected")
	if err != nil {
		return models.ItemResult{}, err
	}
	maxConn, err := parseUint64(maxStr, "max_connections")
	if err != nil {
		return models.ItemResult{}, err
	}
	if maxConn == 0 {
		return models.ItemResult{}, fmt.Errorf("rules: max_connections 为 0，无法计算连接数使用率")
	}

	pct := float64(used) / float64(maxConn) * 100
	res := models.ItemResult{
		RuleID:     "MYSQL-CONN-001",
		Category:   "connections",
		FindingKey: "connections_usage",
		Value:      fmt.Sprintf("%d/%d (%.1f%%)", used, maxConn, pct),
	}
	switch {
	case pct >= connCritPct:
		res.Severity = models.SeverityCritical
		res.Threshold = fmt.Sprintf("%.0f%%", connCritPct)
		res.Detail = fmt.Sprintf("连接数使用率 %.1f%%（%d/%d），已达严重水位", pct, used, maxConn)
		res.Advice = "连接数接近上限，立即排查连接泄漏（sleep 积压、未释放会话），必要时临时上调 max_connections 或收缩应用连接池"
	case pct >= connWarnPct:
		res.Severity = models.SeverityWarning
		res.Threshold = fmt.Sprintf("%.0f%%", connWarnPct)
		res.Detail = fmt.Sprintf("连接数使用率 %.1f%%（%d/%d），超过预警水位", pct, used, maxConn)
		res.Advice = "检查应用连接池配置与空闲连接回收（wait_timeout），评估是否需要上调 max_connections"
	default:
		res.Severity = models.SeverityOK
		res.Threshold = fmt.Sprintf("%.0f%%", connWarnPct)
		res.Detail = fmt.Sprintf("连接数使用率 %.1f%%（%d/%d），处于健康水位", pct, used, maxConn)
		res.Advice = "连接数健康，无需处理"
	}
	return res, nil
}

// ---------- MYSQL-SLOW-002 慢查询累计 ----------

// 慢查询阈值（条）。Slow_queries 为累计计数器，阈值按"最近一次启动
// 以来"口径设定；可配置化属后续演进。
const (
	slowWarnCount = 100 // 预警阈值：累计 ≥100 条 warning
	slowCritCount = 500 // 严重阈值：累计 ≥500 条 critical
)

// slowQueriesRule 慢查询累计巡检规则。
//
// 口径：Slow_queries 为实例自最近一次启动以来的累计计数器——本轮仅
// 报告绝对值并以 Uptime 说明统计窗口；与上一轮巡检的环比增速对比
// （真正反映"增速异常"）依赖历史结果存取，属 E4 接线后的演进项。
// 实例级指标：FindingKey 固定 "slow_queries_total"。
type slowQueriesRule struct{}

func (slowQueriesRule) ID() string { return "MYSQL-SLOW-002" }

func (slowQueriesRule) ApplyTo() []database.DatabaseType { return mysqlTypes() }

func (slowQueriesRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	a, ok := ruleutil.AsSQLAdapter(adapter)
	if !ok {
		return models.ItemResult{}, fmt.Errorf("rules: adapter 未实现 SQLAdapter，慢查询规则无法执行")
	}
	countStr, err := queryStatusValue(ctx, cfg, a, "SHOW GLOBAL STATUS LIKE 'Slow_queries'")
	if err != nil {
		return models.ItemResult{}, err
	}
	uptimeStr, err := queryStatusValue(ctx, cfg, a, "SHOW GLOBAL STATUS LIKE 'Uptime'")
	if err != nil {
		return models.ItemResult{}, err
	}
	count, err := parseUint64(countStr, "Slow_queries")
	if err != nil {
		return models.ItemResult{}, err
	}
	uptime, err := parseUint64(uptimeStr, "Uptime")
	if err != nil {
		return models.ItemResult{}, err
	}

	res := models.ItemResult{
		RuleID:     "MYSQL-SLOW-002",
		Category:   "slow_queries",
		FindingKey: "slow_queries_total",
		Value:      strconv.FormatUint(count, 10),
	}
	switch {
	case count >= slowCritCount:
		res.Severity = models.SeverityCritical
		res.Threshold = strconv.Itoa(slowCritCount)
		res.Detail = fmt.Sprintf("实例启动以来（Uptime=%d 秒）Slow_queries 累计 %d 条，已达严重水位；本值为自启动累计口径，非单位时间增速", uptime, count)
		res.Advice = "慢查询大量堆积，结合慢日志（long_query_time）定位 top SQL，检查缺失索引与大表全表扫描，必要时限流"
	case count >= slowWarnCount:
		res.Severity = models.SeverityWarning
		res.Threshold = strconv.Itoa(slowWarnCount)
		res.Detail = fmt.Sprintf("实例启动以来（Uptime=%d 秒）Slow_queries 累计 %d 条，超过预警水位；本值为自启动累计口径，非单位时间增速", uptime, count)
		res.Advice = "分析慢日志归类慢 SQL 来源，优先处理高频慢查询的索引与执行计划问题"
	default:
		res.Severity = models.SeverityOK
		res.Threshold = strconv.Itoa(slowWarnCount)
		res.Detail = fmt.Sprintf("实例启动以来（Uptime=%d 秒）Slow_queries 累计 %d 条，处于健康水位", uptime, count)
		res.Advice = "慢查询水位健康，无需处理"
	}
	return res, nil
}

// ---------- MYSQL-TXN-003 长事务 ----------

// 长事务阈值。持续超过 longTxnMinSeconds 秒的事务视为长事务；条数
// 达 longTxnWarnCount 条 warning、longTxnCritCount 条 critical。
// 阈值可配置化属后续演进。
const (
	longTxnMinSeconds = 60 // 长事务判定：持续秒数下限
	longTxnWarnCount  = 1  // 预警阈值：长事务 ≥1 条 warning
	longTxnCritCount  = 5  // 严重阈值：长事务 ≥5 条 critical
)

// longTxnQuery 统计超阈值长事务条数与最老事务持续秒数：
//   - 最老事务 = 最早 trx_started = 最大 TIMESTAMPDIFF，故取 MAX；
//   - 无满足条件的行时 COUNT=0、MAX 为 NULL，COALESCE 兜底为 0，
//     保证单行两列结果均可直接解析（不走 QueryOne 的 NULL 语义）；
//   - INTERVAL 窗口由 longTxnMinSeconds 拼入，避免与判定阈值漂移。
var longTxnQuery = fmt.Sprintf(
	"SELECT COUNT(*), COALESCE(MAX(TIMESTAMPDIFF(SECOND, trx_started, NOW())), 0) "+
		"FROM information_schema.innodb_trx "+
		"WHERE trx_started < NOW() - INTERVAL %d SECOND", longTxnMinSeconds)

// longTxnRule 长事务巡检规则。
//
// 口径：information_schema.innodb_trx 中 trx_started 早于 NOW()-60s 的
// 事务条数。需要 COUNT 与最老事务时长两列，直接使用 SQLAdapter.Query
// 解析（QueryOne 只返回首行首列，不适用）。实例级指标：FindingKey
// 固定 "long_transactions"。
type longTxnRule struct{}

func (longTxnRule) ID() string { return "MYSQL-TXN-003" }

func (longTxnRule) ApplyTo() []database.DatabaseType { return mysqlTypes() }

func (longTxnRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	a, ok := ruleutil.AsSQLAdapter(adapter)
	if !ok {
		return models.ItemResult{}, fmt.Errorf("rules: adapter 未实现 SQLAdapter，长事务规则无法执行")
	}
	res, err := a.Query(ctx, cfg, database.QueryRequest{SQL: longTxnQuery, MaxRows: 1})
	if err != nil {
		return models.ItemResult{}, fmt.Errorf("rules: 长事务查询失败: %w", err)
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) < 2 {
		return models.ItemResult{}, fmt.Errorf("rules: 长事务查询无结果或列数不足")
	}
	count, err := parseUint64(cellString(res.Rows[0][0]), "long_txns_count")
	if err != nil {
		return models.ItemResult{}, err
	}
	oldest, err := parseUint64(cellString(res.Rows[0][1]), "long_txns_oldest_seconds")
	if err != nil {
		return models.ItemResult{}, err
	}

	item := models.ItemResult{
		RuleID:     "MYSQL-TXN-003",
		Category:   "transactions",
		FindingKey: "long_transactions",
		Value:      strconv.FormatUint(count, 10),
	}
	switch {
	case count >= longTxnCritCount:
		item.Severity = models.SeverityCritical
		item.Threshold = strconv.Itoa(longTxnCritCount)
		item.Detail = fmt.Sprintf("检测到 %d 个持续超过 %d 秒的长事务，最老事务已持续 %d 秒", count, longTxnMinSeconds, oldest)
		item.Advice = "长事务严重堆积：定位 trx_mysql_thread_id 对应会话（SELECT * FROM information_schema.innodb_trx），评估后 kill；排查业务侧未提交事务"
	case count >= longTxnWarnCount:
		item.Severity = models.SeverityWarning
		item.Threshold = strconv.Itoa(longTxnWarnCount)
		item.Detail = fmt.Sprintf("检测到 %d 个持续超过 %d 秒的长事务，最老事务已持续 %d 秒", count, longTxnMinSeconds, oldest)
		item.Advice = "通知业务方尽快提交或回滚长事务；长事务会阻碍 purge 与 DDL，关注 undo 膨胀"
	default:
		item.Severity = models.SeverityOK
		item.Threshold = strconv.Itoa(longTxnWarnCount)
		item.Detail = fmt.Sprintf("无持续超过 %d 秒的长事务", longTxnMinSeconds)
		item.Advice = "长事务健康，无需处理"
	}
	return item, nil
}

// ---------- MYSQL-LOCK-004 锁等待 ----------

// 锁等待阈值：当前锁等待数 ≥1 条即 warning（锁等待本身就是异常信号，
// 不设 ok 之外更低的档位）。可配置化属后续演进。
const lockWaitWarnCount = 1

// 锁等待查询：8.0 使用 performance_schema.data_lock_waits；
// 5.7 无该表（errno 1146），回退 information_schema.innodb_lock_waits。
const (
	lockWaitsQuery80 = "SELECT COUNT(*) FROM performance_schema.data_lock_waits"
	lockWaitsQuery57 = "SELECT COUNT(*) FROM information_schema.innodb_lock_waits"
)

// lockWaitsRule 锁等待巡检规则。
//
// 口径：当前存续的锁等待条数（实时视图，非累计计数）。8.0 优先查
// performance_schema.data_lock_waits，捕获"表/列不存在"类错误后回退
// 5.7 的 information_schema.innodb_lock_waits（try-list 回退模式，
// 见 isUnsupportedErr）；其余错误原样上抛。实例级指标：FindingKey
// 固定 "lock_waits"。
type lockWaitsRule struct{}

func (lockWaitsRule) ID() string { return "MYSQL-LOCK-004" }

func (lockWaitsRule) ApplyTo() []database.DatabaseType { return mysqlTypes() }

func (lockWaitsRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}

	// 优先 8.0 视图；不支持的表/列错误回退 5.7 视图（1054/1146 回退
	// 模式）；其余错误（连接失败等）不回退，原样返回 error。回退路径
	// 用 %w 包裹首个 8.0 错误保留诊断链（errors.Is/As 可追溯）。
	source := lockWaitsQuery80
	countStr, err := ruleutil.QueryOne(ctx, cfg, adapter, lockWaitsQuery80)
	if err != nil {
		if !isUnsupportedErr(err) {
			return models.ItemResult{}, err
		}
		firstErr := err
		source = lockWaitsQuery57
		countStr, err = ruleutil.QueryOne(ctx, cfg, adapter, lockWaitsQuery57)
		if err != nil {
			return models.ItemResult{}, fmt.Errorf(
				"rules: 锁等待查询失败：8.0 视图 (%s) 报错: %w；5.7 回退视图 (%s) 也报错: %v",
				lockWaitsQuery80, firstErr, lockWaitsQuery57, err)
		}
	}
	count, err := parseUint64(countStr, "lock_waits_count")
	if err != nil {
		return models.ItemResult{}, err
	}

	item := models.ItemResult{
		RuleID:     "MYSQL-LOCK-004",
		Category:   "locks",
		FindingKey: "lock_waits",
		Value:      strconv.FormatUint(count, 10),
	}
	switch {
	case count >= lockWaitWarnCount:
		item.Severity = models.SeverityWarning
		item.Threshold = strconv.Itoa(lockWaitWarnCount)
		item.Detail = fmt.Sprintf("当前存在 %d 个锁等待（数据来源：%s）", count, source)
		item.Advice = "结合 data_locks/innodb_locks 视图定位阻塞链条（被阻塞会话与持锁会话），评估 kill 持锁会话或优化事务粒度"
	default:
		item.Severity = models.SeverityOK
		item.Threshold = strconv.Itoa(lockWaitWarnCount)
		item.Detail = fmt.Sprintf("当前无锁等待（数据来源：%s）", source)
		item.Advice = "锁等待健康，无需处理"
	}
	return item, nil
}

// cellString 查询结果单元格字符串化（适配层约定统一字符串返回，
// nil 已由 COALESCE 等兜底，此处纯防御按空串处理——空串经
// parseUint64 报错走 unknown，不会伪装成 0）。
func cellString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}
