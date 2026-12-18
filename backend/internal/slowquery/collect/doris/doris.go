// Package doris 实现慢查询采集框架的 Doris 采集器。
//
// 数据来源：__internal_schema.audit_log（FE 内置审计表）。列集以目标版本
// 源码为准：内置审计表自 Doris 2.1 起由 FE InternalSchema.AUDIT_SCHEMA 定义
// （已对照 apache/doris branch-2.1 源码确认；2.0.x 分支无内置审计表，其
// audit 表由 auditloader 插件外置建表，不在本采集器范围）。任务简报中
// "query 列/exception 列"与源码不符，按源码实现：
//   - SQL 原文列为 stmt（非 query）；
//   - 错误信息列为 state/error_code/error_message（无 exception 列）；
//   - query_time 为 BIGINT，单位毫秒（AuditEvent "Time(ms)"，
//     AuditLogHelper 以 endTime - startTime 填充）；
//   - time 为 DatetimeV2(3)，取值 ctx.getStartTime()，即查询开始时间。
//
// 连接：MySQL 协议（go-sql-driver/mysql，不引入新依赖），参照
// internal/database/doris 适配器的 buildDSN 约定独立实现；无状态每次
// 建连、用后即关。
//
// 只读边界：仅 SELECT 审计表，无任何写路径。
package doris

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/slowquery/collect"
	"github.com/keepsty/go_rds/internal/slowquery/models"
)

// dialTimeout 与 internal/database/doris 适配器一致的建连超时；
// cfg.Timeout > 0 时覆盖（见 database.ConnectionConfig.Timeout 语义）。
const dialTimeout = 3 * time.Second

// slowThresholdMS 慢查询判定阈值（毫秒），默认 1s；与源端列单位一致。
// Collector 契约的 Fetch 签名不携带阈值参数，此处为采集器级默认值；
// 后续 D5 编排层引入实例级阈值配置时改为透传。
const slowThresholdMS = 1000

// defaultBatchLimit batchLimit 非正数时的兜底值（防止无界拉取）。
const defaultBatchLimit = 500

// sourceName Source 字段：来源表，便于回溯源端原始行解释缺失指标。
const sourceName = "__internal_schema.audit_log"

// stateOK 审计表中执行成功行的 state 取值。
const stateOK = "OK"

// cursorLayout 游标编码格式：毫秒精度（time 列为 DatetimeV2(3)）。
// 兼容解析秒精度旧格式（防御：人工回溯补写游标时省略毫秒）。
const (
	cursorLayoutMS   = "2006-01-02 15:04:05.000"
	cursorLayoutSec  = "2006-01-02 15:04:05"
	cursorFormatHint = "2006-01-02 15:04:05.000"
)

// queryColumns 查询列（列名以 branch-2.1 AUDIT_SCHEMA 为准，全表全可空，
// 经 MySQL 协议以 RawBytes 扫描，NULL → 空串）：
//   - stmt：SQL 原文；
//   - state/error_message：错误兜底（error_code 仅数值，不单独承载语义，
//     ErrMsg 取 error_message 优先、state 兜底）；
//   - 不取 scan_bytes/stmt_id/sql_digest 等无对应目标字段的列。
const queryColumns = `query_id, time, client_ip, user, db, state, error_message,
    query_time, scan_rows, return_rows, stmt`

// columnCount 与查询列数一致，扫描缓冲按此长度构造。
const columnCount = 11

// 编译期断言：满足 collect.Collector 契约。
var _ collect.Collector = (*Collector)(nil)

// Collector Doris 慢查询采集器。无状态：每次 Fetch 独立建连、用后即关。
type Collector struct{}

// New 创建 Doris 采集器实例。
func New() collect.Collector { return &Collector{} }

// Type 返回数据库类型标识。
func (c *Collector) Type() database.DatabaseType { return database.TypeDoris }

// Fetch 拉取自上次游标以来的慢查询事件，返回标准化记录与新游标。
//
// 游标语义：上次已采集的最大 time（DatetimeV2(3) 毫秒精度墙钟，格式化
// 字符串）。
//   - 首次采集 cursor 为空串，不追加时间下界（注意：audit_log 无裁剪
//     条件时为全表扫描，编排层可通过传入初始游标约束回溯起点）；
//   - 过滤条件为 time >= 游标（闭区间，毫秒精度）：游标时刻的边界行会在
//     下一轮重复拉取，同刻重复由 D1 幂等键（instance_id + fingerprint +
//     first_seen_ts 秒级）在 store 层去重兜底；
//   - 单调推进：新游标取本批最大 time，且不早于传入游标；LIMIT 截断落在
//     游标时刻的行下一轮必然重拉，不会丢失（闭区间的代价）；毫秒精度下
//     同刻超过 batchLimit 行极罕见，极端情况下游标停滞重复拉取同一批，
//     由幂等去重保证不产生重复记录，接受该退化；
//   - ORDER BY 追加 query_id 作为第二排序键，保证同刻内分页确定性。
//
// 不按 is_query 过滤：INSERT INTO SELECT 等写语句同样可能超阈值，
// 慢查询视角一视同仁；QueryStartTS 缺失（time 为空或无法解析）的行跳过。
func (c *Collector) Fetch(ctx context.Context, cfg database.ConnectionConfig, cursor string, batchLimit int) ([]models.SlowQuery, string, error) {
	limit := effectiveBatchLimit(batchLimit)

	cursorTS, err := parseCursor(cursor)
	if err != nil {
		return nil, "", fmt.Errorf("doris collector: %w", err)
	}

	query := buildQuerySQL(cursorTS, slowThresholdMS, limit)

	db, err := connect(cfg)
	if err != nil {
		return nil, "", fmt.Errorf("doris collector: %w", err)
	}
	defer db.Close()

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		// 常见根因：目标 Doris < 2.1 没有 __internal_schema.audit_log 内置表
		// （2.0.x 的审计表由 auditloader 插件外置建表），带上版本提示便于运维
		// 直接定位。
		return nil, "", fmt.Errorf("doris collector query: 内置审计表查询失败（要求 Doris >= 2.1，低版本无 __internal_schema.audit_log）: %w", err)
	}
	defer rows.Close()

	raw := make([]sql.RawBytes, columnCount)
	scanDest := make([]any, columnCount)
	for i := range raw {
		scanDest[i] = &raw[i]
	}

	events := make([]models.SlowQuery, 0)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, "", fmt.Errorf("doris collector: %w", err)
		}
		if err := rows.Scan(scanDest...); err != nil {
			return nil, "", fmt.Errorf("doris collector scan: %w", err)
		}
		event, ok := mapRow(cfg.InstanceID, raw)
		if !ok {
			continue // QueryStartTS 缺失的行跳过
		}
		events = append(events, collect.Normalize(event))
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("doris collector rows: %w", err)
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
// 由 Fetch 从 cfg.InstanceID 传入）。time 缺失或无法解析时返回 ok=false，
// 调用方跳过该行；数值列无法可信解析（NULL/非法串/负数）时按 collect 约定
// 保留 0，缺失语义由 Source/SourceID 回溯解释。
func mapRow(instanceID uint, raw []sql.RawBytes) (collect.RawEvent, bool) {
	// RawBytes 仅在下次 Scan 前有效，取值即用即拷（构造 RawEvent 时
	// 各字符串字段均为值拷贝，time 解析后为 time.Time）。
	ts, err := parseTime(string(raw[1]))
	if err != nil || ts.IsZero() {
		return collect.RawEvent{}, false
	}

	queryTimeMS, _ := collect.ParseUint64(string(raw[7]))
	scanRows, _ := collect.ParseUint64(string(raw[8]))
	returnRows, _ := collect.ParseUint64(string(raw[9]))

	return collect.RawEvent{
		DBType:     string(database.TypeDoris),
		InstanceID: instanceID,
		DBName:     string(raw[4]),
		SQLText:    string(raw[10]),
		UserHost:   string(raw[3]) + "@" + string(raw[2]), // user@client_ip
		DurationUS: collect.DurationToUS(queryTimeMS, "ms"),
		ScanRows:   scanRows,
		ReturnRows: returnRows,
		ErrMsg:     errMsg(string(raw[5]), string(raw[6])),
		QueryStart: ts,
		Source:     sourceName,
		SourceID:   string(raw[0]), // query_id
	}, true
}

// errMsg 错误信息兜底：error_message 优先（明细），为空且 state 非 OK
// 时退化为 state（如 "ERR"）；成功行留空。
func errMsg(state, errorMessage string) string {
	state = strings.TrimSpace(state)
	if msg := strings.TrimSpace(errorMessage); msg != "" {
		return msg
	}
	if state != "" && !strings.EqualFold(state, stateOK) {
		return state
	}
	return ""
}

// buildQuerySQL 构造拉取语句（纯函数，供单测断言列集/过滤/排序/条数）。
// cursorTS 为零值时为首次采集，不追加时间下界。
func buildQuerySQL(cursorTS time.Time, thresholdMS uint64, limit int) string {
	var sb strings.Builder
	sb.WriteString("SELECT ")
	sb.WriteString(queryColumns)
	sb.WriteString(" FROM __internal_schema.audit_log")
	sb.WriteString(fmt.Sprintf(" WHERE query_time >= %d", thresholdMS))
	if !cursorTS.IsZero() {
		sb.WriteString(fmt.Sprintf(" AND time >= '%s'", formatCursor(cursorTS)))
	}
	sb.WriteString(fmt.Sprintf(" ORDER BY time, query_id LIMIT %d", limit))
	return sb.String()
}

// parseTime 解析源端 time 列字符串：优先毫秒精度，兼容秒精度
// （DatetimeV2(3) 随驱动返回 "2024-06-01 12:30:45.123"，秒值合法）。
// 解析基于采集器主机时区（Local）：游标往返、单调推进均在同一时区
// 内自洽；FirstSeenTS 与 FE 所在时区可能存在偏差，语义为墙钟秒级
// 时间戳，仅作幂等键与排序用。
func parseTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, fmt.Errorf("empty time")
	}
	for _, layout := range []string{cursorLayoutMS, cursorLayoutSec} {
		if ts, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return ts, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid time %q", s)
}

// formatCursor 游标编码：毫秒精度墙钟格式化字符串。
func formatCursor(ts time.Time) string {
	return ts.Format(cursorLayoutMS)
}

// parseCursor 游标解码。空串为首次采集（零值时间）；非空串必须为
// 毫秒/秒精度格式，否则视为游标损坏返回错误（不静默重置，避免大面积漏采）。
func parseCursor(cursor string) (time.Time, error) {
	if cursor == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{cursorLayoutMS, cursorLayoutSec} {
		if ts, err := time.ParseInLocation(layout, cursor, time.Local); err == nil {
			return ts, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid cursor %q: expect %s", cursor, cursorFormatHint)
}

// effectiveBatchLimit batchLimit 非正数时取兜底默认值。
func effectiveBatchLimit(limit int) int {
	if limit <= 0 {
		return defaultBatchLimit
	}
	return limit
}

// driverName 固定为 "mysql"（Doris FE 兼容 MySQL 协议）。独立成变量仅为
// 测试注入伪驱动预留，生产代码不得修改。
var driverName = "mysql"

// connect 按无状态约定建立单连接：MaxOpenConns=1、MaxIdleConns=0，
// 用后由调用方 Close，杜绝跨请求复用带来的状态残留。
// 语句级超时由 Fetch 的 ctx 经 QueryContext 生效。
func connect(cfg database.ConnectionConfig) (*sql.DB, error) {
	db, err := sql.Open(driverName, buildDSN(cfg))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	return db, nil
}

// buildDSN 由连接配置构造 MySQL 协议 DSN（对齐 internal/database/doris
// 适配器 buildDSN 约定）：拨号超时尊重 cfg.Timeout（>0 时覆盖默认 3s）；
// cfg.SessionParams 作为 DSN Params 原样透传，nil 时行为不变。
func buildDSN(cfg database.ConnectionConfig) string {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = dialTimeout
	}
	config := mysql.Config{
		User:                 cfg.User,
		Passwd:               cfg.Password,
		Net:                  "tcp",
		Addr:                 fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		DBName:               cfg.Schema,
		AllowNativePasswords: true,
		Params:               cfg.SessionParams,
		Timeout:              timeout,
	}
	return config.FormatDSN()
}
