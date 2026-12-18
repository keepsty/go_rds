// Package tidb 实现 TiDB 慢查询采集器（collect.Collector）。
//
// 数据源：information_schema.cluster_slow_query —— TiDB 慢日志虚拟表，
// 聚合集群各 TiDB 节点的慢日志文件（逐语句粒度，无需逐节点登录读文件）。
// 列集以 TiDB v7.5 LTS 慢查询文档为基准：
//
//	time, query, Query_time, Total_keys, Process_keys, Result_rows,
//	user, host, db, txn_start_ts
//
// 其中 Result_rows 属于 try-list 风险列（无法离线确认其在目标版本的
// 确切存在性），采用防御式回退：优先全列集查询，命中 "Unknown column"
// （errno 1054）时回退最小列集（time/query/Query_time/Total_keys/
// Process_keys/user/host/db/txn_start_ts，均为 TiDB v4.0+ 稳定列），
// 回退后 ReturnRows 恒为 0（缺失语义，由 Source 回溯说明）；最小列集
// 仍失败则返回明确错误。任务描述中的 Total_docs 列无法离线确认其
// 存在性与语义，按"不猜测列名"原则不纳入。
//
// 过滤说明：cluster_slow_query 中的行已被服务端按 tidb_slow_log_threshold
// （默认 300ms）过滤过，采集器不再叠加时长过滤，仅做游标时间过滤。
//
// 字段映射与缺失语义：
//   - time→QueryStartTS（缺失/不可解析的行跳过——models.SlowQuery 红线，
//     不得写 0）；query→SQLText（空则跳过）；Query_time（秒，定点小数
//     字符串）→DurationUS（见 parseSecondsToUS 的精度取舍）；
//   - Total_keys→ScanRows：total_keys 是 Coprocessor 扫描的 key 数，
//     对齐 MySQL rows_examined（引擎层扫描行数）语义；Process_keys 是
//     下推过滤后实际处理的 key 数，不作为 ScanRows；
//   - Result_rows→ReturnRows（回退列集缺失时保守保留 0）；
//   - user/host→UserHost（"user@host"，单侧缺失时保留另一侧）；
//     db→DBName；txn_start_ts→SourceID（事务开始 ts，天然唯一可回溯）；
//   - 慢日志不携带执行错误信息，ErrMsg 恒为空串。
//
// 游标语义：上次采集到的最大 time 的规范字符串，毫秒精度
// "2006-01-02 15:04:05.000"（会话时区表示），单调推进。过滤条件
// time >= 游标、ORDER BY time LIMIT batchLimit——同一毫秒的边界行会
// 在下轮重取，重复行由 store 唯一键（InstanceID, Fingerprint,
// FirstSeenTS）幂等去重；当整批取满且最大 time 与上次游标同毫秒
// （同一毫秒内行数超过 batchLimit 的极端场景）时游标强制 +1ms 单调
// 推进，避免停滞，代价是该毫秒内超出批次的剩余行被跳过（极端场景
// 下的可接受取舍）。
//
// 时区注意：time 字符串以连接会话时区返回，游标字面量也在同一会话时区
// 下比较，游标闭环自洽；QueryStartTS 按"会话时区 == 采集器本地时区"
// 解析，两端时区不一致时建议通过 ConnectionConfig.SessionParams 注入
// time_zone 会话参数固定。
//
// 无状态建连约定与 internal/database/tidb 适配层一致：每次 Fetch 独立
// 建连（拨号超时默认 3s、MaxOpenConns=1、MaxIdleConns=0），用后即关；
// buildDSN/openConn 为包内独立最小实现（不依赖适配层未导出函数），
// 参数语义与适配层保持一致。ctx 取消/超时经 QueryContext 生效。
package tidb

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/slowquery/collect"
	"github.com/keepsty/go_rds/internal/slowquery/models"
)

const (
	// source 慢查询来源标识（写入 models.SlowQuery.Source，≤32 字符）。
	source = "tidb.cluster_slow_query"

	// defaultDialTimeout 无状态短连接拨号超时，对齐 internal/database/tidb。
	defaultDialTimeout = 3 * time.Second

	// defaultLookback 首次采集（游标为空）的回看窗口。
	defaultLookback = 10 * time.Minute

	// cursorLayout 游标与 time 下界的规范格式（毫秒精度，会话时区）。
	cursorLayout = "2006-01-02 15:04:05.000"

	// driverName TiDB 兼容 MySQL 协议，复用 go-sql-driver/mysql。
	driverName = "mysql"
)

// slowTimeLayouts time 列候选解析格式（按序尝试）：
//   - ".000"：恰好 3 位小数（慢日志默认毫秒精度）；
//   - ".999999"：1-6 位小数（部分版本/场景可能出现微秒精度）；
//   - 无小数兜底。
//
// 注：Go time.Parse 允许输入带未在布局中声明的小数秒，故无小数布局
// 也能解析带毫秒的输入，放在最后仅作显式兜底。
var slowTimeLayouts = []string{
	cursorLayout,
	"2006-01-02 15:04:05.999999",
	"2006-01-02 15:04:05",
}

// fullColumns 全列集（目标版本 TiDB v7.5 LTS；Result_rows 为 try-list
// 风险列，查询失败回退 minColumns）。
var fullColumns = []string{
	"time", "query", "Query_time", "Total_keys", "Process_keys",
	"Result_rows", "user", "host", "db", "txn_start_ts",
}

// minColumns 最小列集（回退路径）：均为 TiDB v4.0+ 稳定列；
// 回退后 ReturnRows 恒为 0（缺失语义，见包注释）。
var minColumns = []string{
	"time", "query", "Query_time", "Total_keys", "Process_keys",
	"user", "host", "db", "txn_start_ts",
}

// 编译期断言：满足 collect.Collector 契约。
var _ collect.Collector = (*Collector)(nil)

// Collector collect.Collector 的 TiDB 实现（无状态，不持有连接）。
type Collector struct{}

// New 创建 TiDB 慢查询采集器。
func New() collect.Collector { return &Collector{} }

// Type 返回 database.TypeTiDB。
func (c *Collector) Type() database.DatabaseType { return database.TypeTiDB }

// Fetch 拉取自上次游标以来的 TiDB 慢查询事件。
//
// time >= 游标（或首采回看窗口下界）、ORDER BY time 升序、LIMIT
// batchLimit（行数约束）；返回标准化事件与新游标；无事件时游标原样
// 返回（首采无事件时返回空串）。
func (c *Collector) Fetch(ctx context.Context, cfg database.ConnectionConfig, cursor string, batchLimit int) ([]models.SlowQuery, string, error) {
	if batchLimit <= 0 {
		return nil, "", fmt.Errorf("collect.tidb: batchLimit 必须为正数，当前 %d", batchLimit)
	}

	// 游标 / 首采回看下界（规范化为毫秒精度字面量，会话时域内自洽比较）
	var timeLower string
	var cursorTime *time.Time
	if cursor != "" {
		t, err := parseSlowTime(cursor)
		if err != nil {
			return nil, "", fmt.Errorf("collect.tidb: 游标无效: %w", err)
		}
		tt := t
		cursorTime = &tt
		timeLower = formatCursor(t)
	} else {
		timeLower = formatCursor(time.Now().Add(-defaultLookback))
	}

	db, err := openConn(cfg)
	if err != nil {
		return nil, "", fmt.Errorf("collect.tidb: open: %w", err)
	}
	defer db.Close()

	// 全列集优先；命中 "Unknown column"（如目标版本不含 Result_rows）时
	// 回退最小列集，回退后 ReturnRows 保守保留 0（缺失语义）。
	events, next, err := fetchWithColumns(ctx, db, cfg.InstanceID, fullColumns, cursor, cursorTime, timeLower, batchLimit)
	if err != nil && isUnknownColumnErr(err) {
		events, next, err = fetchWithColumns(ctx, db, cfg.InstanceID, minColumns, cursor, cursorTime, timeLower, batchLimit)
	}
	if err != nil {
		return nil, "", err
	}
	return events, next, nil
}

// fetchWithColumns 以给定列集执行一次采集查询并标准化。
func fetchWithColumns(ctx context.Context, db *sql.DB, instanceID uint, columns []string,
	cursor string, cursorTime *time.Time, timeLower string, batchLimit int,
) ([]models.SlowQuery, string, error) {
	rows, err := db.QueryContext(ctx, buildFetchSQL(columns), timeLower, batchLimit)
	if err != nil {
		return nil, "", fmt.Errorf("collect.tidb: query: %w", err)
	}
	defer rows.Close()

	colNames, err := rows.Columns()
	if err != nil {
		return nil, "", fmt.Errorf("collect.tidb: columns: %w", err)
	}

	var events []models.SlowQuery
	var lastTime time.Time
	var hasLast bool
	fetched := 0
	for rows.Next() {
		fetched++
		vals := make([]sql.NullString, len(colNames))
		ptrs := make([]any, len(colNames))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, "", fmt.Errorf("collect.tidb: scan: %w", err)
		}
		cols := make(map[string]sql.NullString, len(colNames))
		for i, n := range colNames {
			cols[n] = vals[i]
		}
		raw, queryTime, ok := rowToEvent(instanceID, cols)
		if !ok {
			continue // 缺失关键信息的行跳过（见 rowToEvent 注释）
		}
		events = append(events, collect.Normalize(raw))
		// SQL 按 time 升序，最后一个有效行即最大 time。
		lastTime, hasLast = queryTime, true
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("collect.tidb: rows: %w", err)
	}

	next := cursor // 无有效事件时游标原样返回
	if hasLast {
		next = nextCursor(cursorTime, lastTime, fetched == batchLimit)
	}
	return events, next, nil
}

// ---------- time 解析与游标 ----------

// parseSlowTime 解析 time 字符串（候选格式按序尝试，见 slowTimeLayouts）。
// 会话时区返回的墙钟字符串按采集器本地时区解释（两端时区一致性约束见
// 包注释；游标闭环在同一会话时域内自洽，不受采集器时区影响）。
func parseSlowTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, fmt.Errorf("time 为空")
	}
	for _, layout := range slowTimeLayouts {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("time %q 不是可识别的时间格式", s)
}

// formatCursor 规范化为毫秒精度游标字符串（超出毫秒的小数位截断）。
func formatCursor(t time.Time) string { return t.Format(cursorLayout) }

// nextCursor 计算下次游标：
//   - 默认：本批最大 time 的规范毫秒格式（>= 语义下与游标相同的毫秒会
//     重取，重复行由 store 唯一键幂等去重）；
//   - 整批取满且最大 time 与上次游标同毫秒（同一毫秒内行数超过
//     batchLimit 的极端场景）时 +1ms 强制单调推进，避免游标停滞，
//     代价是该毫秒内超出批次的剩余行被跳过。
func nextCursor(cursorTime *time.Time, lastRowTime time.Time, fullBatch bool) string {
	next := formatCursor(lastRowTime)
	if fullBatch && cursorTime != nil && formatCursor(*cursorTime) == next {
		next = formatCursor(lastRowTime.Add(time.Millisecond))
	}
	return next
}

// ---------- 数值换算 ----------

// parseSecondsToUS 解析 Query_time（秒，定点小数字符串，如 "0.536517"）
// 为微秒。
// 不用 collect.ParseUint64 + collect.DurationToUS 组合：ParseUint64 对
// 小于 1 的浮点会下取整为 0（0.5s → 0µs），丢失全部亚秒精度（TiDB 默认
// 慢阈值 300ms，大量事件落在 0.3-1s 区间）；此处先 ParseFloat 再乘 1e6
// 并四舍五入（Round 消除二进制浮点表示误差，如 0.29*1e6=289999.999...）。
// 负数/非法按缺失语义返回 ok=false。
func parseSecondsToUS(s string) (uint64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || f < 0 {
		return 0, false
	}
	return uint64(math.Round(f * 1_000_000)), true
}

// joinUserHost 拼接 "user@host"：NULL 或空串均视为缺失，单侧缺失时保留
// 另一侧，双侧缺失留空（字符串类缺失字段留空，不写占位符——
// models.SlowQuery 约定）。
func joinUserHost(user, host sql.NullString) string {
	u, h := "", ""
	if user.Valid {
		u = strings.TrimSpace(user.String)
	}
	if host.Valid {
		h = strings.TrimSpace(host.String)
	}
	switch {
	case u != "" && h != "":
		return u + "@" + h
	case u != "":
		return u
	case h != "":
		return h
	default:
		return ""
	}
}

// ---------- SQL 构造 ----------

// buildFetchSQL 构造采集查询。WHERE time >= 游标（>= 语义，边界毫秒的行
// 下轮重取，由 store 唯一键幂等去重）；ORDER BY time 升序 + LIMIT，
// 满足契约"行数受 batchLimit 约束"，且升序保证最后一行即游标推进位置。
func buildFetchSQL(columns []string) string {
	return "SELECT " + strings.Join(columns, ", ") + `
FROM information_schema.cluster_slow_query
WHERE time >= ?
ORDER BY time
LIMIT ?`
}

// isUnknownColumnErr 识别 "Unknown column"（MySQL/TiDB errno 1054）错误，
// 用于 try-list 列集回退。TiDB 兼容 MySQL 错误码与错误文案，以文案匹配
// 即可覆盖；匹配不到的列名差异最终表现为明确错误向上返回。
func isUnknownColumnErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Unknown column")
}

// ---------- 行映射 ----------

// rowToEvent 将 cluster_slow_query 一行（列名→值映射，值已字符串化，
// NULL 为零值 NullString）转换为 collect.RawEvent，返回该行的 time
// 解析结果（游标推进需要）。
// ok=false 表示该行缺失关键信息，应跳过：
//   - time 缺失/不可解析（QueryStartTS 红线：不得写 0）；
//   - query 为空（空 SQL 无法生成指纹——models.SlowQuery 红线）。
//
// 数值列（Query_time/Total_keys/Result_rows）缺失/非法按缺失语义保守
// 保留 0，不阻断整批；列集中不存在的键（如回退列集无 Result_rows）取
// 零值 NullString，解析为 0。
func rowToEvent(instanceID uint, cols map[string]sql.NullString) (collect.RawEvent, time.Time, bool) {
	queryTime, err := parseSlowTime(cols["time"].String)
	if err != nil {
		return collect.RawEvent{}, time.Time{}, false
	}
	if strings.TrimSpace(cols["query"].String) == "" {
		return collect.RawEvent{}, time.Time{}, false
	}

	durationUS, _ := parseSecondsToUS(cols["Query_time"].String)
	scanRows, _ := collect.ParseUint64(cols["Total_keys"].String)
	// 回退列集无 Result_rows 键 → 零值 NullString → 0（缺失语义）
	returnRows, _ := collect.ParseUint64(cols["Result_rows"].String)

	return collect.RawEvent{
		DBType:     string(database.TypeTiDB),
		InstanceID: instanceID,
		DBName:     cols["db"].String,
		SQLText:    cols["query"].String,
		UserHost:   joinUserHost(cols["user"], cols["host"]),
		DurationUS: durationUS,
		ScanRows:   scanRows,
		ReturnRows: returnRows,
		ErrMsg:     "", // 慢日志不携带执行错误信息，恒为空
		QueryStart: queryTime,
		Source:     source,
		SourceID:   cols["txn_start_ts"].String,
	}, queryTime, true
}

// ---------- 建连（无状态，与 internal/database/tidb 适配层约定一致） ----------

// buildDSN 构造 go-sql-driver DSN。包内独立最小实现，参数语义与
// internal/database/tidb 的 buildDSN 一致：tcp 网络、AllowNativePasswords、
// SessionParams 原样透传（TiDB 场景常用于固定 time_zone）、timeout<=0
// 回退默认拨号超时。
func buildDSN(host string, port int, user, password, schema string, timeout time.Duration, params map[string]string) string {
	if timeout <= 0 {
		timeout = defaultDialTimeout
	}
	config := mysql.Config{
		User:                 user,
		Passwd:               password,
		Addr:                 fmt.Sprintf("%s:%d", host, port),
		Net:                  "tcp",
		DBName:               schema,
		AllowNativePasswords: true,
		Params:               params,
		Timeout:              timeout,
	}
	return config.FormatDSN()
}

// openConn 按无状态约定建立单连接：MaxOpenConns=1、MaxIdleConns=0，
// 用后由调用方 Close，与 internal/database/tidb 的 openConn 约定一致。
// sql.Open 惰性建连，真实拨号错误由后续 Query 返回。
func openConn(cfg database.ConnectionConfig) (*sql.DB, error) {
	db, err := sql.Open(driverName, buildDSN(cfg.Host, cfg.Port, cfg.User, cfg.Password, cfg.Schema, cfg.Timeout, cfg.SessionParams))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	return db, nil
}
