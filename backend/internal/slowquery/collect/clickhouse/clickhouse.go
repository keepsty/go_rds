// Package clickhouse 实现慢查询采集框架的 ClickHouse 采集器。
//
// 数据来源：system.query_log（type='QueryFinish' 行，按 query_duration_ms
// 过滤慢查询）。列集以 ClickHouse 23.8 为准（与 Wave 2 适配器注释一致，
// 已对照官方文档确认：query_start_time DateTime、query_duration_ms UInt64
// 单位毫秒、databases Array(LowCardinality(String))、exception String 在
// QueryFinish 行恒为空——失败查询记录在 ExceptionWhileProcessing 行，
// 本采集器不采集，ErrMsg 兜底取 exception 以防异常行混入）。
//
// 连接：参照 internal/database/clickhouse 适配器的 connect 参数
// （LZ4 压缩、DialTimeout 3s、单连接）独立实现最小建连，不依赖其
// 未导出函数；无状态每次建连、用后即关。
//
// 只读边界：仅 SELECT system.query_log，无任何写路径。
package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/slowquery/collect"
	"github.com/keepsty/go_rds/internal/slowquery/models"
)

// dialTimeout 与 internal/database/clickhouse 适配器一致的建连超时；
// cfg.Timeout > 0 时覆盖（见 database.ConnectionConfig.Timeout 语义）。
const dialTimeout = 3 * time.Second

// slowThresholdMS 慢查询判定阈值（毫秒），默认 1s。
// Collector 契约的 Fetch 签名不携带阈值参数，此处为采集器级默认值；
// 后续 D5 编排层引入实例级阈值配置时改为透传。
const slowThresholdMS = 1000

// defaultBatchLimit batchLimit 非正数时的兜底值（防止无界拉取）。
const defaultBatchLimit = 500

// sourceName Source 字段：来源表，便于回溯源端原始行解释缺失指标。
const sourceName = "system.query_log"

// cursorLayout query_start_time 为 DateTime（秒精度，服务器时区墙钟），
// 游标即该墙钟时间戳的格式化字符串。
const cursorLayout = "2006-01-02 15:04:05"

// queryColumns 查询列。数值/时间/数组列（query_start_time、query_duration_ms、
// read_rows、result_rows、databases[1]）经 toString() 显式转 String，使驱动侧
// 可统一按列序扫描进 []sql.NullString；其余列（query/user/client_hostname/
// query_id/exception）本就是 String 语义（user 为 LowCardinality(String)，
// 底层索引列），clickhouse-go 的 String 与 LowCardinality 列 ScanRow 均委派
// 到 String 实现，同样支持 sql.NullString；NULL → Valid=false。
//   - databases[1]：数组下标越界时返回元素默认值（空串），故空数组安全；
//     慢查询可能跨多库，取首个库名作为 DBName（空数组留空）；
//   - client_hostname：客户端机器主机名（HTTP 客户端为空），与 user 组成
//     UserHost（user@client_hostname，与 doris 采集器口径一致）；
//   - exception：QueryFinish 行正常为空，兜底取值防异常行混入。
const queryColumns = `toString(query_start_time) AS start_time,
    query AS sql_text,
    toString(query_duration_ms) AS duration_ms,
    toString(read_rows) AS read_rows,
    toString(result_rows) AS result_rows,
    user AS usr,
    client_hostname AS client_hostname,
    if(empty(databases), '', toString(databases[1])) AS db_name,
    query_id AS query_id,
    exception AS exception`

// columnCount 与查询列数一致，扫描缓冲按此长度构造。
const columnCount = 10

// 编译期断言：满足 collect.Collector 契约。
var _ collect.Collector = (*Collector)(nil)

// Collector ClickHouse 慢查询采集器。无状态：每次 Fetch 独立建连、用后即关。
type Collector struct{}

// New 创建 ClickHouse 采集器实例。
func New() collect.Collector { return &Collector{} }

// Type 返回数据库类型标识。
func (c *Collector) Type() database.DatabaseType { return database.TypeClickHouse }

// Fetch 拉取自上次游标以来的慢查询事件，返回标准化记录与新游标。
//
// 游标语义：上次已采集的最大 query_start_time（秒精度墙钟，格式化字符串）。
//   - 首次采集 cursor 为空串，不追加时间下界（注意：query_log 无分区裁剪
//     条件时为全表扫描，编排层可通过传入初始游标约束回溯起点）；
//   - 过滤条件为 query_start_time >= 游标（闭区间）：游标所在秒的边界行会
//     在下一轮重复拉取，同秒重复由 D1 幂等键（instance_id + fingerprint +
//     first_seen_ts 秒级）在 store 层去重兜底；
//   - 单调推进：新游标取本批最大 query_start_time，且不早于传入游标；
//     LIMIT 截断落在同一秒内的行下一轮必然重拉，不会丢失（闭区间的代价），
//     极端情况下同一秒内超过 batchLimit 行会导致游标停滞并重复拉取同一批，
//     由幂等去重保证不产生重复记录（秒级精度 + 慢查询阈值过滤下罕见，
//     接受该退化）；
//   - ORDER BY 追加 query_id 作为第二排序键，保证同秒内分页确定性。
//
// QueryStartTS 缺失（start_time 为空或无法解析）的行跳过——无法放置到
// 时间线上，FirstSeenTS 会失真，宁缺毋滥。
func (c *Collector) Fetch(ctx context.Context, cfg database.ConnectionConfig, cursor string, batchLimit int) ([]models.SlowQuery, string, error) {
	limit := effectiveBatchLimit(batchLimit)

	cursorTS, err := parseCursor(cursor)
	if err != nil {
		return nil, "", fmt.Errorf("clickhouse collector: %w", err)
	}

	query := buildQuerySQL(cursorTS, slowThresholdMS, limit)

	conn, err := connect(ctx, cfg)
	if err != nil {
		return nil, "", fmt.Errorf("clickhouse collector: %w", err)
	}
	defer conn.Close()

	rows, err := conn.Query(ctx, query)
	if err != nil {
		return nil, "", fmt.Errorf("clickhouse collector query: %w", err)
	}
	defer rows.Close()

	dest := make([]sql.NullString, columnCount)
	scanDest := make([]any, columnCount)
	for i := range dest {
		scanDest[i] = &dest[i]
	}

	events := make([]models.SlowQuery, 0)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, "", fmt.Errorf("clickhouse collector: %w", err)
		}
		if err := rows.Scan(scanDest...); err != nil {
			return nil, "", fmt.Errorf("clickhouse collector scan: %w", err)
		}
		raw, ok := mapRow(cfg.InstanceID, dest)
		if !ok {
			continue // QueryStartTS 缺失的行跳过
		}
		events = append(events, collect.Normalize(raw))
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("clickhouse collector rows: %w", err)
	}

	return events, nextCursor(cursor, cursorTS, events), nil
}

// nextCursor 游标单调推进：本批行时间非空且晚于传入游标时取本批最大值，
// 否则原样返回（游标可回溯：任何历史时间点均可作为 cursor 传入重采）。
func nextCursor(cursor string, cursorTS time.Time, events []models.SlowQuery) string {
	var maxTS time.Time
	for _, ev := range events {
		if ev.QueryStartTS.After(maxTS) {
			maxTS = ev.QueryStartTS
		}
	}
	if maxTS.After(cursorTS) {
		return formatCursor(maxTS)
	}
	return cursor
}

// mapRow 扫描行 → RawEvent。instanceID 为平台实例 ID（幂等键组成部分，
// 由 Fetch 从 cfg.InstanceID 传入）。start_time 缺失或无法解析时返回
// ok=false，调用方跳过该行；数值列无法可信解析（NULL/非法串/负数）时按
// collect 约定保留 0，缺失语义由 Source/SourceID 回溯解释。
func mapRow(instanceID uint, vals []sql.NullString) (collect.RawEvent, bool) {
	start := strings.TrimSpace(vals[0].String)
	ts, err := time.ParseInLocation(cursorLayout, start, time.Local)
	if err != nil || ts.IsZero() {
		return collect.RawEvent{}, false
	}

	durationMS, _ := collect.ParseUint64(vals[2].String)
	scanRows, _ := collect.ParseUint64(vals[3].String)
	returnRows, _ := collect.ParseUint64(vals[4].String)

	return collect.RawEvent{
		DBType:     string(database.TypeClickHouse),
		InstanceID: instanceID,
		DBName:     vals[7].String,
		SQLText:    vals[1].String,
		// user@client_hostname，与 doris 采集器口径一致；client_hostname 为
		// 客户端机器主机名，HTTP 客户端为空（此时退化为 "user@"）。
		UserHost:   vals[5].String + "@" + vals[6].String,
		DurationUS: collect.DurationToUS(durationMS, "ms"),
		ScanRows:   scanRows,
		ReturnRows: returnRows,
		ErrMsg:     vals[9].String, // QueryFinish 行正常为空
		QueryStart: ts,
		Source:     sourceName,
		SourceID:   vals[8].String, // query_id
	}, true
}

// buildQuerySQL 构造拉取语句（纯函数，供单测断言列集/过滤/排序/条数）。
// cursorTS 为零值时为首次采集，不追加时间下界。
// event_date 裁剪条件：event_date = toDate(event_time)，而 event_time >=
// query_start_time（同一服务器时区），故 query_start_time >= 游标蕴含
// event_date >= 游标日期，裁剪不会漏行（query_log 按月分区，无该条件
// 每轮全表扫描代价过高）。
func buildQuerySQL(cursorTS time.Time, thresholdMS uint64, limit int) string {
	var sb strings.Builder
	sb.WriteString("SELECT ")
	sb.WriteString(queryColumns)
	sb.WriteString(" FROM system.query_log")
	sb.WriteString(" WHERE type = 'QueryFinish'")
	sb.WriteString(fmt.Sprintf(" AND query_duration_ms >= %d", thresholdMS))
	if !cursorTS.IsZero() {
		sb.WriteString(fmt.Sprintf(" AND query_start_time >= toDateTime('%s')", formatCursor(cursorTS)))
		sb.WriteString(fmt.Sprintf(" AND event_date >= toDate('%s')", cursorTS.Format("2006-01-02")))
	}
	sb.WriteString(fmt.Sprintf(" ORDER BY query_start_time, query_id LIMIT %d", limit))
	return sb.String()
}

// formatCursor 游标编码：秒精度墙钟格式化字符串。
func formatCursor(ts time.Time) string {
	return ts.Format(cursorLayout)
}

// parseCursor 游标解码。空串为首次采集（零值时间）；非空串必须为
// cursorLayout 格式，否则视为游标损坏返回错误（不静默重置，避免大面积漏采）。
//
// 时区取舍（与 doris 采集器一致）：query_start_time 为 CH 服务器时区墙钟，
// 采集器以本机时区（Local）解析。游标往返（parse → format）与单调推进
// 均在同一时区内自洽，WHERE 下界传回服务器比较的仍是同一墙钟字符串，
// 不受影响；仅 FirstSeenTS 在采集器与 CH 服务器时区不一致时有偏差，
// 语义为墙钟秒级时间戳，仅作幂等键与排序用。
func parseCursor(cursor string) (time.Time, error) {
	if cursor == "" {
		return time.Time{}, nil
	}
	ts, err := time.ParseInLocation(cursorLayout, cursor, time.Local)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid cursor %q: expect %s", cursor, cursorLayout)
	}
	return ts, nil
}

// effectiveBatchLimit batchLimit 非正数时取兜底默认值。
func effectiveBatchLimit(limit int) int {
	if limit <= 0 {
		return defaultBatchLimit
	}
	return limit
}

// openConn 建连 seam（默认 clickhouse.Open），供单测注入。
var openConn = clickhouse.Open

// connect 独立建连（对齐 internal/database/clickhouse 适配器 connect：
// LZ4 压缩、DialTimeout 3s 可被 cfg.Timeout 覆盖、单连接），用后由调用方关闭。
// 不依赖适配器包的未导出函数，最小实现；ctx 贯穿 Ping 与后续 Query。
// Schema 映射为 Auth.Database（库概念，与适配器同语义；查询目标表
// system.query_log 为全限定名，Auth.Database 为空不碍事）。
// cfg.SessionParams 作为 Options.Settings 透传（连接级会话设置，与适配器
// buildSettings 同映射，与 doris 采集器的 DSN Params 透传对称），nil 时行为不变。
func connect(ctx context.Context, cfg database.ConnectionConfig) (driver.Conn, error) {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = dialTimeout
	}
	conn, err := openConn(&clickhouse.Options{
		Addr: []string{fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)},
		Auth: clickhouse.Auth{
			Database: cfg.Schema,
			Username: cfg.User,
			Password: cfg.Password,
		},
		Compression: &clickhouse.Compression{
			Method: clickhouse.CompressionLZ4,
		},
		DialTimeout:  timeout,
		MaxOpenConns: 1,
		MaxIdleConns: 1,
		Settings:     buildSettings(cfg.SessionParams),
	})
	if err != nil {
		return nil, err
	}
	if err := conn.Ping(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// buildSettings 将 ConnectionConfig.SessionParams 转换为 clickhouse.Settings
// （对齐 internal/database/clickhouse 适配器的 buildSettings：协议层最终以
// 字符串下发，字符串值经 fmt.Sprint 后线上值一致）。空参返回 nil。
func buildSettings(sessionParams map[string]string) clickhouse.Settings {
	if len(sessionParams) == 0 {
		return nil
	}
	settings := make(clickhouse.Settings, len(sessionParams))
	for k, v := range sessionParams {
		settings[k] = v
	}
	return settings
}
