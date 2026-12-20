// Package clickstore 慢查询 v2 链路的 ClickHouse 只读访问层（DV2a）。
//
// 数据来源：clicktail 采集链路写入的 gorods_slowquery.mysql_slow_log
// （MySQL/Doris）与 tidb_slow_query（TiDB）两表。本包仅 SELECT，无任何
// 写路径；连接用 clickhouse-go/v2 native 协议（9000 端口）。
//
// 查询语义约定：
//   - 明细/聚合查询统一带 FINAL（ReplacingMergeTree 去重语义，参考方案 7.2）。
//     本期两表数据量小，排行/趋势也统一 FINAL（近似策略留待数据量上来后再
//     评估），不为省算力引入读不一致。
//   - 时间参数一律以本机时区 "2006-01-02 15:04:05" 墙钟绑定（与采集端 shim、
//     CH 服务器同时区部署约定一致，DV1 教训：时间格式不一致会被 CH 拒收）。
//   - digest/query_hash 表达式：CH 的 MD5() 返回二进制 FixedString(16)，
//     统一 lower(hex(MD5(...))) 取 32 位小写十六进制串；mysql_slow_log 无
//     digest 列，以 normalized_query 的 md5 为 digest（normalized_query 为空
//     视为无指纹）。
//   - 表路由 mysql/doris→mysql_slow_log、tidb→tidb_slow_query 在本包完成；
//     redis 退回现有 MySQL store（go_rds_slowquery）由 api 层路由，本包
//     明确拒绝 redis，防止误查 CH。
package clickstore

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// 表名与时间布局。
const (
	// TableNameMySQL/TableNameTiDB 表名导出（api 层 collect-status 表路由用）。
	TableNameMySQL = "mysql_slow_log"
	TableNameTiDB  = "tidb_slow_query"

	mysqlTable = TableNameMySQL
	tidbTable  = TableNameTiDB

	tsLayout = "2006-01-02 15:04:05"
)

// TopN 与导出上限（契约：top-digests 默认 20 上限 100；导出 ≤10000 行）。
const (
	DefaultTopLimit = 20
	MaxTopLimit     = 100
	MaxExportRows   = 10000
)

// digest/query_hash 列表达式（键名注释：MD5 返回二进制，hex 转小写十六进制串）。
const (
	digestExprMySQL = `if(normalized_query = '', '', lower(hex(MD5(normalized_query))))`
	digestExprTiDB  = `digest`
	queryHashExpr   = `lower(hex(MD5(query)))`
)

// tableForDBType 表路由：mysql/doris → mysql_slow_log，tidb → tidb_slow_query。
// 其他类型（含 redis）返回错误——redis 链路由 api 层退回 MySQL store。
func tableForDBType(dbType string) (string, error) {
	switch strings.ToLower(dbType) {
	case "mysql", "doris":
		return mysqlTable, nil
	case "tidb":
		return tidbTable, nil
	default:
		return "", fmt.Errorf("slowquery v2: db_type %q 不走 ClickHouse 链路（redis 由 MySQL 存储链路承担）", dbType)
	}
}

// digestExpr 按表取 digest 列表达式。
func digestExpr(table string) string {
	if table == tidbTable {
		return digestExprTiDB
	}
	return digestExprMySQL
}

// dbColumn 库名列：mysql_slow_log 为 database，tidb_slow_query 为 db。
func dbColumn(table string) string {
	if table == tidbTable {
		return "db"
	}
	return "database"
}

// Options 连接配置（api 层从 config.SlowQuery.ClickHouse 映射）。
type Options struct {
	Host     string
	Port     int
	Database string
	Username string
	Password string
	Timeout  time.Duration // 建连/查询超时，<=0 取默认 5s
}

func (o Options) timeout() time.Duration {
	if o.Timeout <= 0 {
		return 5 * time.Second
	}
	return o.Timeout
}

// normalizeTimeUS 亚微秒截断：秒（Float32）→ 微秒整型，向下取整不进位。
func timeUS(seconds float64) uint64 {
	if seconds <= 0 {
		return 0
	}
	return uint64(seconds * 1e6)
}

// Record 统一响应记录（契约字段 snake_case，DV2b 前端依赖，字段名不许改）。
type Record struct {
	EventTime   string `json:"event_time"`    // 事件时间（本机时区墙钟）
	InstanceID  uint32 `json:"instance_id"`   // 平台实例 ID
	DBType      string `json:"db_type"`       // mysql/doris/tidb（路由时回填）
	DB          string `json:"db"`            // 库名
	User        string `json:"user"`          // 执行用户
	QueryTimeUS uint64 `json:"query_time_us"` // 耗时（微秒）
	ScanRows    uint64 `json:"scan_rows"`     // 扫描行数（mysql 表取 rows_examined）
	ReturnRows  uint64 `json:"return_rows"`   // 返回行数（mysql 表取 rows_sent）
	Digest      string `json:"digest"`        // 指纹（mysql 表为 normalized_query 的 md5）
	QueryHash   string `json:"query_hash"`    // = md5(query)（DV2b 契约补充：三元组定位用）
	Query       string `json:"query"`         // SQL 原文
	Plan        string `json:"plan"`          // 执行计划（仅 tidb 表有）
	ErrMsg      string `json:"err_msg"`       // 错误信息（采集链路暂无对应列，恒空）
}

// RecordQuery records/export 检索条件。Keyword 仅在时间窗 ≤24h 时允许
// （store 层强制校验，防绕过；api 层不做重复校验）。
type RecordQuery struct {
	Start, End time.Time
	InstanceID uint32
	// InstanceIDs 集群实例集合过滤（v2 集群视图，DV2c 契约）：非空时追加
	// `instance_id IN (...)`。只存 parse 后的 uint 切片（数字白名单化），
	// IN 占位符逐位绑定，禁止把值拼进 SQL 文本。空=不过滤（全局视图）。
	// 与 db_type 不做强校验：同一集群内实例同类型，实例清单由前端从集群
	// 详情 API 取得后传入；若传入 ID 与 db_type 不符（实例不存在或类型不符），
	// 查询结果自然为空。
	InstanceIDs    []uint32
	User           string
	DB             string
	Digest         string
	MinQueryTimeUS uint64
	Keyword        string
	Page           int
	PageSize       int
	// Limit 直接限制行数（导出场景传 MaxExportRows+1 判断截断）；0 时按分页语义
	Limit int
}

// instanceIDCond instance_ids → 参数化 IN 条件（占位符按数量展开，
// 值一律走绑定）。空切片返回空条件（不过滤）。
func instanceIDCond(ids []uint32) (string, []any) {
	if len(ids) == 0 {
		return "", nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return "instance_id IN (" + placeholders + ")", args
}

// andInstanceIDCond 内联进既有 WHERE 文本的变体：非空时自带前导 " AND "，
// 空时返回空串（防占位符与后续列名粘连成非法标识符）。
func andInstanceIDCond(ids []uint32) (string, []any) {
	cond, args := instanceIDCond(ids)
	if cond == "" {
		return "", nil
	}
	return " AND " + cond, args
}

// maxKeywordWindow keyword 过滤允许的最大时间窗（参考方案 5.2：防止全表
// 模糊扫描）。超过则报错，前端在 >24h 时应禁用 keyword 输入。
const maxKeywordWindow = 24 * time.Hour

// buildWhere 公共 WHERE 构造（时间窗必带；其余条件按需追加，全部参数化绑定）。
// 时间比较统一走 toUnixTimestamp(_time) = epoch 绑定：CH 服务器将裸时间
// 字符串按服务器时区解析，与客户端时区不一致时（本地 dev 容器为 UTC）会
// 产生 8 小时漂移；epoch 与时区无关，查询语义稳健（显示侧由驱动按列时区
// 转 time.Time 后回本机时区，两端自洽）。
func buildWhere(table string, q *RecordQuery) (string, []any) {
	conds := []string{"toUnixTimestamp(_time) >= ?", "toUnixTimestamp(_time) <= ?"}
	args := []any{q.Start.Unix(), q.End.Unix()}
	if q.InstanceID > 0 {
		conds = append(conds, "instance_id = ?")
		args = append(args, q.InstanceID)
	}
	// 集群实例集合过滤（见 RecordQuery.InstanceIDs 注释：数字白名单化 +
	// 参数化绑定；与 db_type 不做强校验，类型不符结果自然为空）
	instCond, instArgs := instanceIDCond(q.InstanceIDs)
	if instCond != "" {
		conds = append(conds, instCond)
		args = append(args, instArgs...)
	}
	if q.User != "" {
		conds = append(conds, "user = ?")
		args = append(args, q.User)
	}
	if q.DB != "" {
		conds = append(conds, dbColumn(table)+" = ?")
		args = append(args, q.DB)
	}
	if q.Digest != "" {
		conds = append(conds, digestExpr(table)+" = ?")
		args = append(args, q.Digest)
	}
	if q.MinQueryTimeUS > 0 {
		conds = append(conds, "query_time >= ?")
		args = append(args, float64(q.MinQueryTimeUS)/1e6)
	}
	if q.Keyword != "" {
		conds = append(conds, "query LIKE ?")
		args = append(args, "%"+q.Keyword+"%")
	}
	return strings.Join(conds, " AND "), args
}

// buildListSQL records/export 查询 SQL（FINAL + 参数化）。分页 LIMIT/OFFSET
// 与导出 LIMIT 均走绑定。
func buildListSQL(database, table string, q *RecordQuery) (string, []any) {
	where, args := buildWhere(table, q)
	limit, offset := q.PageSize, 0
	if q.Limit > 0 {
		limit = q.Limit
	} else {
		if limit <= 0 {
			limit = 10
		}
		if q.Page > 1 {
			offset = limit * (q.Page - 1)
		}
	}
	sql := fmt.Sprintf(`SELECT _time, instance_id, %s, user, query_time, %s, %s, %s, %s, query, %s
FROM %s.%s FINAL
WHERE %s
ORDER BY _time DESC
LIMIT ? OFFSET ?`,
		dbColumn(table),
		scanRowsColumn(table), returnRowsColumn(table),
		digestExpr(table), queryHashExpr, planColumn(table),
		database, table, where)
	args = append(args, limit, offset)
	return sql, args
}

// planColumn 执行计划列：tidb_slow_query 有 plan 列；mysql_slow_log 无
// （缺失语义不伪装，SELECT ” 占位保持统一扫描列序）。
func planColumn(table string) string {
	if table == tidbTable {
		return "plan"
	}
	return "''"
}

// scanRowsColumn/returnRowsColumn 行数列映射（mysql: rows_examined/rows_sent，
// tidb: scan_rows/return_rows）。
func scanRowsColumn(table string) string {
	if table == tidbTable {
		return "scan_rows"
	}
	return "rows_examined"
}

func returnRowsColumn(table string) string {
	if table == tidbTable {
		return "return_rows"
	}
	return "rows_sent"
}

// buildCountSQL records 总数（同条件，供分页 total）。
func buildCountSQL(database, table string, q *RecordQuery) (string, []any) {
	where, args := buildWhere(table, q)
	return fmt.Sprintf(`SELECT count() FROM %s.%s FINAL WHERE %s`, database, table, where), args
}

// buildDetailSQL 三元组定位（event_time + digest + query_hash，DV2b 契约）。
// _time 为 DateTime 秒精度，三元组任一不同即区分（同一秒同指纹同 SQL 的
// 真重帧由 FINAL 去重，同秒不同 SQL 由 query_hash 区分）。
func buildDetailSQL(database, table, eventTime, digest, queryHash string) (string, []any) {
	sql := fmt.Sprintf(`SELECT _time, instance_id, %s, user, query_time, %s, %s, %s, %s, query, %s
FROM %s.%s FINAL
WHERE toUnixTimestamp(_time) = ? AND %s = ? AND %s = ?
LIMIT 1`,
		dbColumn(table), scanRowsColumn(table), returnRowsColumn(table),
		digestExpr(table), queryHashExpr, planColumn(table),
		database, table, digestExpr(table), queryHashExpr)
	tm, err := ParseCHTime(eventTime)
	if err != nil {
		return "", nil
	}
	return sql, []any{tm.Unix(), digest, queryHash}
}

// TopQuery top-digests 检索条件。InstanceIDs 集群实例集合过滤（口径同
// RecordQuery.InstanceIDs：内层聚合与占比分母子查询同集合过滤）。
type TopQuery struct {
	Start, End  time.Time
	InstanceIDs []uint32
	Metric      string // total_time/count/avg_time/max_time（NormalizeMetric 校验）
	MinCount    uint64
	Limit       int
}

// orderByExpr metric → 排序口径（外层按内层聚合别名排序，聚合表达式统一
// 在子查询内以 toFloat64 归一，排序别名与响应字段一致）。
func orderByExpr(metric string) (string, error) {
	switch metric {
	case "total_time":
		return "total_time DESC", nil
	case "count":
		return "cnt DESC", nil
	case "avg_time":
		return "avg_time DESC", nil
	case "max_time":
		return "max_time DESC", nil
	default:
		return "", fmt.Errorf("slowquery v2: metric %q 非法（支持 total_time/count/avg_time/max_time）", metric)
	}
}

// NormalizeMetric 校验归一化 metric 取值。
func NormalizeMetric(metric string) (string, error) {
	switch metric {
	case "total_time", "count", "avg_time", "max_time":
		return metric, nil
	default:
		return "", fmt.Errorf("slowquery v2: metric %q 非法（支持 total_time/count/avg_time/max_time）", metric)
	}
}

// ClampLimit TopN 条数归一化：<=0 默认 20，上限 100。
func ClampLimit(limit int) int {
	if limit <= 0 {
		return DefaultTopLimit
	}
	if limit > MaxTopLimit {
		return MaxTopLimit
	}
	return limit
}

// clampShare 占比清洗：NaN/Inf（空窗除零等边界）钳制到 [0,1]。
func clampShare(share float64) float64 {
	if math.IsNaN(share) || math.IsInf(share, 0) {
		return 0
	}
	if share > 1 {
		return 1
	}
	if share < 0 {
		return 0
	}
	return share
}

// TimeShare 耗时占比（单指纹 sum(query_time)/全窗 sum(query_time)），
// total<=0 或占比越界钳制到 [0,1]。
func TimeShare(value, total float64) float64 {
	if total <= 0 {
		return 0
	}
	share := value / total
	if share > 1 {
		return 1
	}
	if share < 0 {
		return 0
	}
	return share
}

// buildTopSQL top-digests 聚合 SQL：指纹分组 + time_share（标量子查询取
// 全窗总耗时作分母，含 digest 空行）；any(query)/md5 取组内样例的
// query_hash（DV2b 契约：排行样例带 query_hash，供前端三元组跳详情）。
func buildTopSQL(database, table string, q *TopQuery) (string, []any) {
	order, err := orderByExpr(q.Metric)
	if err != nil {
		return "", nil
	}
	start, end := q.Start.Unix(), q.End.Unix()
	// instance_ids 集群过滤：内层聚合与占比分母同口径（同一实例集合内归一，
	// time_share 在集群视图内有意义）
	instCond, instArgs := andInstanceIDCond(q.InstanceIDs)
	sql := fmt.Sprintf(`SELECT digest, cnt, total_time, avg_time, max_time, sample_query, query_hash,
       total_time / (SELECT SUM(query_time) FROM %s.%s FINAL WHERE _time >= ? AND _time <= ?%s) AS time_share
FROM (
    SELECT %s AS digest,
           count() AS cnt,
           SUM(toFloat64(query_time)) AS total_time,
           AVG(toFloat64(query_time)) AS avg_time,
           MAX(toFloat64(query_time)) AS max_time,
           any(query) AS sample_query,
           lower(hex(MD5(any(query)))) AS query_hash
    FROM %s.%s FINAL
    WHERE _time >= ? AND _time <= ?%s
    GROUP BY digest
    HAVING count() >= ?)
ORDER BY %s
LIMIT ?`, database, table, instCond, digestExpr(table), database, table, instCond, order)
	args := []any{start, end}
	args = append(args, instArgs...) // 占比分母子查询
	args = append(args, start, end)
	args = append(args, instArgs...) // 内层聚合
	args = append(args, q.MinCount, ClampLimit(q.Limit))
	return sql, args
}

// buildTopTotalsSQL 全窗总量/排除数：excluded_count = digest 为空的行数
// （无法聚合出指纹的行，明细口径不纳入排行）。instance_ids 同口径过滤。
func buildTopTotalsSQL(database, table string, q *TopQuery) (string, []any) {
	instCond, instArgs := andInstanceIDCond(q.InstanceIDs)
	sql := fmt.Sprintf(`SELECT count() AS total_rows,
       countIf(%s = '') AS excluded_count,
       SUM(query_time) AS total_time
FROM %s.%s FINAL
WHERE toUnixTimestamp(_time) >= ? AND toUnixTimestamp(_time) <= ?%s`,
		digestExpr(table), database, table, instCond)
	args := []any{q.Start.Unix(), q.End.Unix()}
	args = append(args, instArgs...)
	return sql, args
}

// DigestStat top-digests 聚合项。
type DigestStat struct {
	Digest      string  `json:"digest"`        // 指纹（mysql 表为 normalized_query md5）
	Count       uint64  `json:"count"`         // 出现次数
	TotalTimeUS uint64  `json:"total_time_us"` // 总耗时（微秒）
	AvgTimeUS   uint64  `json:"avg_time_us"`   // 平均耗时（微秒）
	MaxTimeUS   uint64  `json:"max_time_us"`   // 最大耗时（微秒）
	TimeShare   float64 `json:"time_share"`    // 耗时占比（0-1）
	QueryHash   string  `json:"query_hash"`    // 样例 query 的 md5（DV2b 契约）
	SampleQuery string  `json:"sample_query"`  // 样例 SQL 原文
}

// TopResult top-digests 响应（含 excluded_count：digest 空行数）。
type TopResult struct {
	Items         []DigestStat `json:"items"`
	ExcludedCount uint64       `json:"excluded_count"` // digest 空行数
	TotalTimeUS   uint64       `json:"total_time_us"`  // 全窗总耗时（微秒，占比分母口径）
}

// TrendGranularity 时间窗 → 聚合粒度（秒）：≤6h → 1min，≤7d → 1h，更长 → 1d。
func TrendGranularity(span time.Duration) int {
	switch {
	case span <= 6*time.Hour:
		return 60
	case span <= 7*24*time.Hour:
		return 3600
	default:
		return 86400
	}
}

// buildTrendSQL 趋势聚合 SQL：按粒度分桶 count/avg/p95（quantile(0.95)）。
// instanceIDs 集群实例集合过滤（口径同 RecordQuery.InstanceIDs）。
func buildTrendSQL(database, table string, start, end time.Time, granularitySec int, instanceIDs []uint32) (string, []any) {
	var bucket string
	switch granularitySec {
	case 60:
		bucket = "toStartOfMinute(_time)"
	case 3600:
		bucket = "toStartOfHour(_time)"
	case 86400:
		bucket = "toStartOfDay(_time)"
	default:
		return "", nil
	}
	instCond, instArgs := andInstanceIDCond(instanceIDs)
	sql := fmt.Sprintf(`SELECT %s AS bucket,
       count() AS cnt,
       AVG(toFloat64(query_time)) AS avg_time,
       quantile(0.95)(toFloat64(query_time)) AS p95_time
FROM %s.%s FINAL
WHERE toUnixTimestamp(_time) >= ? AND toUnixTimestamp(_time) <= ?%s
GROUP BY bucket
ORDER BY bucket ASC`, bucket, database, table, instCond)
	args := []any{start.Unix(), end.Unix()}
	args = append(args, instArgs...)
	return sql, args
}

// TrendPoint 趋势序列项。
type TrendPoint struct {
	Bucket    string `json:"bucket"`      // 分桶时间（本机时区墙钟）
	Count     uint64 `json:"count"`       // 慢查询条数
	AvgTimeUS uint64 `json:"avg_time_us"` // 平均耗时（微秒）
	P95TimeUS uint64 `json:"p95_time_us"` // p95 耗时（微秒）
}

// InstanceSnapshot 采集状态快照（单表单实例）。
type InstanceSnapshot struct {
	LastEventTime time.Time // max(_time)：该实例最新慢查询事件时间（低峰期无慢查询属正常，仅参考）
	Rows          uint64    // 该实例入库行数
}

// CollectSnapshot 采集状态快照（全部表）。
type CollectSnapshot struct {
	// Instances 表名 → 实例 ID → 快照
	Instances map[string]map[uint32]InstanceSnapshot
	// LastWrite 表名 → system.parts max(modification_time)（最近写入时间）
	LastWrite map[string]time.Time
	// HasParts 表名 → 是否存在 active parts（空表无 parts 视为从未写入）
	HasParts map[string]bool
}

// buildCollectStatusSQL 按表取 instance_id 分组的事件快照 SQL。
func buildCollectStatusSQL(database, table string) string {
	return fmt.Sprintf(`SELECT instance_id, max(_time) AS last_event_time, count() AS rows
FROM %s.%s
GROUP BY instance_id`, database, table)
}

// buildLastWriteSQL system.parts 最近写入（modification_time 为 part 文件
// 的最后修改时刻，反映 clicktail 写入延迟而非业务事件时间）。
func buildLastWriteSQL() string {
	return `SELECT table, max(modification_time) AS last_write, count() AS parts
FROM system.parts
WHERE database = ? AND table IN (?, ?) AND active
GROUP BY table`
}

// --- 连接管理 ---

// retryInterval 连接失败后的重试间隔：TTL 内复用同一错误（对齐 api 层
// 防日志风暴约定），瞬时故障可自愈。
var retryInterval = 30 * time.Second

// Store ClickHouse 只读存储（进程级单例连接，失败 TTL 重试）。
type Store struct {
	opts Options

	mu     sync.Mutex
	conn   driver.Conn
	failEr error
	failAt time.Time
}

// New 创建 Store（连接惰性建立）。
func New(opts Options) *Store { return &Store{opts: opts} }

// openConn 建连 seam（单测可注入）。
var openConn = clickhouse.Open

// getConn 获取连接（并发安全）：复用已建连接；失败 TTL 内复用错误。
func (s *Store) getConn(ctx context.Context) (driver.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		return s.conn, nil
	}
	if s.failEr != nil && time.Since(s.failAt) < retryInterval {
		return nil, s.failEr
	}
	timeout := s.opts.timeout()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := openConn(&clickhouse.Options{
		Addr: []string{fmt.Sprintf("%s:%d", s.opts.Host, s.opts.Port)},
		Auth: clickhouse.Auth{
			Database: s.opts.Database,
			Username: s.opts.Username,
			Password: s.opts.Password,
		},
		DialTimeout: timeout,
		// 只读检索：LZ4 压缩 + 少量连接（对齐 collect/clickhouse 采集器口径）
		Compression:  &clickhouse.Compression{Method: clickhouse.CompressionLZ4},
		MaxOpenConns: 2,
		MaxIdleConns: 1,
	})
	if err != nil {
		s.failEr, s.failAt = err, time.Now()
		return nil, fmt.Errorf("slowquery clickstore: 建连失败: %w", err)
	}
	if err := conn.Ping(ctx); err != nil {
		_ = conn.Close()
		s.failEr, s.failAt = err, time.Now()
		return nil, fmt.Errorf("slowquery clickstore: ping 失败: %w", err)
	}
	s.conn, s.failEr, s.failAt = conn, nil, time.Time{}
	return s.conn, nil
}

// Close 关闭连接（进程退出/测试收尾调用；幂等）。
func (s *Store) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn = nil
	}
}

// query 执行只读查询（错误统一带包名前缀）。
func (s *Store) query(ctx context.Context, sql string, args ...any) (driver.Rows, error) {
	conn, err := s.getConn(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("slowquery clickstore: %w", err)
	}
	return rows, nil
}

// ParseCHTime 解析 CH 返回/绑定用的时间字符串（本机时区墙钟）。
func ParseCHTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, fmt.Errorf("slowquery clickstore: 事件时间为空")
	}
	tm, err := time.ParseInLocation(tsLayout, s, time.Local)
	if err != nil {
		return time.Time{}, fmt.Errorf("slowquery clickstore: 时间 %q 非法（要求 %s）", s, tsLayout)
	}
	return tm, nil
}

// --- 检索方法 ---

// scanRecord 行扫描 → Record（dbType 由路由回填；plan/err 缺失语义见包注释）。
func scanRecord(rows driver.Rows, table, dbType string) (Record, error) {
	var (
		eventTime time.Time
		instance  uint32
		dbName    string
		user      string
		queryTime float32 // Float32 列驱动只支持 *float32
		scanRows  uint32  // UInt32 列（rows_examined/scan_rows 等）驱动只支持 *uint32
		retRows   uint32
		digest    string
		queryHash string
		query     string
		plan      string
	)
	// UInt32 列扫描进 uint32 后放宽到 uint64（响应契约统一 uint64）
	if err := rows.Scan(&eventTime, &instance, &dbName, &user, &queryTime,
		&scanRows, &retRows, &digest, &queryHash, &query, &plan); err != nil {
		return Record{}, fmt.Errorf("slowquery clickstore: 行扫描失败: %w", err)
	}
	rec := Record{
		EventTime:   eventTime.In(time.Local).Format(tsLayout),
		InstanceID:  instance,
		DBType:      dbType,
		DB:          dbName,
		User:        user,
		QueryTimeUS: timeUS(float64(queryTime)),
		ScanRows:    uint64(scanRows),
		ReturnRows:  uint64(retRows),
		Digest:      digest,
		QueryHash:   queryHash,
		Query:       query,
		Plan:        plan,
	}
	if table != tidbTable {
		rec.Plan = "" // mysql 表无 plan 列，恒空（缺失语义不伪装）
	}
	return rec, nil
}

// ListRecords 分页检索（FINAL + 参数化）。db_type 路由见 tableForDBType。
// keyword 仅允许 ≤24h 窗口（防全表模糊扫描，参考方案 5.2）。
func (s *Store) ListRecords(ctx context.Context, dbType string, q *RecordQuery) (list []Record, total int64, err error) {
	table, err := tableForDBType(dbType)
	if err != nil {
		return nil, 0, err
	}
	if q == nil {
		return nil, 0, fmt.Errorf("slowquery clickstore: 检索条件为空")
	}
	if q.Keyword != "" && q.End.Sub(q.Start) > maxKeywordWindow {
		return nil, 0, fmt.Errorf("slowquery clickstore: keyword 过滤仅支持 ≤24h 时间窗")
	}
	return s.listRecords(ctx, s.opts.Database, table, dbType, q)
}

// listRecords 实际检索（buildCountSQL/buildListSQL 已由 ListRecords 校验路由）。
func (s *Store) listRecords(ctx context.Context, database, table, dbType string, q *RecordQuery) ([]Record, int64, error) {
	var total uint64
	countSQL, countArgs := buildCountSQL(database, table, q)
	rows, err := s.query(ctx, countSQL, countArgs...)
	if err != nil {
		return nil, 0, err
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, 0, err
		}
		_ = rows.Close()
		return nil, 0, fmt.Errorf("slowquery clickstore: 总数查询无结果行")
	}
	if err := rows.Scan(&total); err != nil {
		_ = rows.Close()
		return nil, 0, fmt.Errorf("slowquery clickstore: 总数扫描失败: %w", err)
	}
	_ = rows.Close()
	if total == 0 {
		return []Record{}, 0, nil
	}

	listSQL, listArgs := buildListSQL(database, table, q)
	rows, err = s.query(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	list := make([]Record, 0, int64(q.PageSize))
	for rows.Next() {
		rec, err := scanRecord(rows, table, dbType)
		if err != nil {
			return nil, 0, err
		}
		list = append(list, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return list, int64(total), nil
}

// ListExport 导出专用：按筛选条件取至多 limit+1 行（调用方据 rows > limit
// 判定截断，CSV 文件头注明实际导出条数——DV2b 契约）。limit ≤0 取
// MaxExportRows。
func (s *Store) ListExport(ctx context.Context, dbType string, q *RecordQuery, limit int) (list []Record, truncated bool, err error) {
	table, err := tableForDBType(dbType)
	if err != nil {
		return nil, false, err
	}
	if q == nil {
		return nil, false, fmt.Errorf("slowquery clickstore: 导出条件为空")
	}
	if q.Keyword != "" && q.End.Sub(q.Start) > maxKeywordWindow {
		return nil, false, fmt.Errorf("slowquery clickstore: keyword 过滤仅支持 ≤24h 时间窗")
	}
	if limit <= 0 {
		limit = MaxExportRows
	}
	probe := *q
	probe.Limit = limit + 1 // 多取一行判定截断
	probe.Page, probe.PageSize = 1, 0

	list, _, err = s.listRecords(ctx, s.opts.Database, table, dbType, &probe)
	if err != nil {
		return nil, false, err
	}
	if len(list) > limit {
		return list[:limit], true, nil
	}
	return list, false, nil
}

// GetDetail 三元组定位单条明细（event_time + digest + query_hash）。
// 未命中返回 nil（区别于查询错误）。
func (s *Store) GetDetail(ctx context.Context, dbType, eventTime, digest, queryHash string) (*Record, error) {
	table, err := tableForDBType(dbType)
	if err != nil {
		return nil, err
	}
	if _, err = ParseCHTime(eventTime); err != nil {
		return nil, err
	}
	if digest == "" || queryHash == "" {
		return nil, fmt.Errorf("slowquery clickstore: digest/query_hash 必填（三元组定位）")
	}
	sql, args := buildDetailSQL(s.opts.Database, table, eventTime, digest, queryHash)
	rows, err := s.query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, nil // 未命中
	}
	rec, err := scanRecord(rows, table, dbType)
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// TopDigests 指纹排行（FINAL 聚合；耗时占比 timeShare + excluded_count）。
func (s *Store) TopDigests(ctx context.Context, dbType string, q *TopQuery) (*TopResult, error) {
	table, err := tableForDBType(dbType)
	if err != nil {
		return nil, err
	}
	if q == nil {
		return nil, fmt.Errorf("slowquery clickstore: 排行条件为空")
	}
	if _, err = NormalizeMetric(q.Metric); err != nil {
		return nil, err
	}
	sql, args := buildTopSQL(s.opts.Database, table, q)
	if sql == "" {
		return nil, fmt.Errorf("slowquery clickstore: metric 非法")
	}

	result := &TopResult{Items: []DigestStat{}}
	rows, err := s.query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	var (
		digest, sampleQuery, queryHash string
		cnt                            uint64
		total, avgTime, maxTime        float64
		timeShare                      float64
	)
	for rows.Next() {
		if err := rows.Scan(&digest, &cnt, &total, &avgTime, &maxTime, &sampleQuery, &queryHash, &timeShare); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("slowquery clickstore: 排行扫描失败: %w", err)
		}
		if digest == "" {
			continue // digest 空行组不进排行，由 excluded_count 口径单独计数
		}
		result.Items = append(result.Items, DigestStat{
			Digest:      digest,
			Count:       cnt,
			TotalTimeUS: timeUS(total),
			AvgTimeUS:   timeUS(avgTime),
			MaxTimeUS:   timeUS(maxTime),
			TimeShare:   clampShare(timeShare),
			QueryHash:   queryHash,
			SampleQuery: sampleQuery,
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	totalSQL, totalArgs := buildTopTotalsSQL(s.opts.Database, table, q)
	rows, err = s.query(ctx, totalSQL, totalArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if rows.Next() {
		var totalRows, excluded uint64
		var totalTime float64
		if err := rows.Scan(&totalRows, &excluded, &totalTime); err != nil {
			return nil, fmt.Errorf("slowquery clickstore: 总量扫描失败: %w", err)
		}
		result.ExcludedCount = excluded
		result.TotalTimeUS = timeUS(totalTime)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// Trend 趋势序列。granularity 为 auto/60/3600/86400（api 层解析 auto →
// TrendGranularity(end-start)；显式值校验）。instanceIDs 集群实例集合过滤
// （空=不过滤；口径同 RecordQuery.InstanceIDs）。
func (s *Store) Trend(ctx context.Context, dbType string, start, end time.Time, granularitySec int, instanceIDs []uint32) ([]TrendPoint, error) {
	table, err := tableForDBType(dbType)
	if err != nil {
		return nil, err
	}
	switch granularitySec {
	case 60, 3600, 86400:
	default:
		return nil, fmt.Errorf("slowquery clickstore: granularity %d 非法（支持 60/3600/86400）", granularitySec)
	}
	sql, args := buildTrendSQL(s.opts.Database, table, start, end, granularitySec, instanceIDs)
	if sql == "" {
		return nil, fmt.Errorf("slowquery clickstore: granularity %d 非法", granularitySec)
	}
	rows, err := s.query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	points := []TrendPoint{}
	for rows.Next() {
		var bucket time.Time
		var cnt uint64
		var avgTime, p95 float64
		if err := rows.Scan(&bucket, &cnt, &avgTime, &p95); err != nil {
			return nil, fmt.Errorf("slowquery clickstore: 趋势扫描失败: %w", err)
		}
		points = append(points, TrendPoint{
			Bucket:    bucket.In(time.Local).Format(tsLayout),
			Count:     cnt,
			AvgTimeUS: timeUS(avgTime),
			P95TimeUS: timeUS(p95),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return points, nil
}

// CollectStatus 采集状态快照：两表按实例分组的事件统计 + system.parts
// 最近写入。状态判定（写入滞后阈值）由 api 层结合平台实例清单合并计算，
// 本方法只取数。
func (s *Store) CollectStatus(ctx context.Context) (*CollectSnapshot, error) {
	snap := &CollectSnapshot{
		Instances: map[string]map[uint32]InstanceSnapshot{
			mysqlTable: {},
			tidbTable:  {},
		},
		LastWrite: map[string]time.Time{},
		HasParts:  map[string]bool{},
	}

	// 两表按 instance_id 分组取事件统计（聚合探针查询，不加 FINAL：
	// 状态监控容忍秒级重复行，避免 FINAL 对大分组带来的开销）
	for _, table := range []string{mysqlTable, tidbTable} {
		rows, err := s.query(ctx, buildCollectStatusSQL(s.opts.Database, table))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				instance uint32
				lastEvt  time.Time
				cnt      uint64
			)
			if err := rows.Scan(&instance, &lastEvt, &cnt); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("slowquery clickstore: 状态扫描失败: %w", err)
			}
			snap.Instances[table][instance] = InstanceSnapshot{
				LastEventTime: lastEvt.In(time.Local),
				Rows:          cnt,
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	// system.parts 最近写入（modification_time：part 最后修改时刻）
	rows, err := s.query(ctx, buildLastWriteSQL(), s.opts.Database, mysqlTable, tidbTable)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var table string
		var lastWrite time.Time
		var parts uint64
		if err := rows.Scan(&table, &lastWrite, &parts); err != nil {
			return nil, fmt.Errorf("slowquery clickstore: 写入状态扫描失败: %w", err)
		}
		snap.LastWrite[table] = lastWrite.In(time.Local)
		snap.HasParts[table] = parts > 0
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return snap, nil
}

// 采集状态判定阈值与文案（api 层 CollectStatus 合并平台实例清单后调用）。
const (
	// WriteLagWarn 写入滞后警告阈值：>120s 视为延迟
	WriteLagWarn = 120 * time.Second
	// WriteLagDown 写入滞后中断阈值：>24h 视为中断
	WriteLagDown = 24 * time.Hour
)

// 采集状态常量（snake_case 响应值）。
const (
	StatusNormal      = "normal"
	StatusDelayed     = "delayed"
	StatusInterrupted = "interrupted"
)

// CollectNote 低峰期无慢查询的提示文案（口径：最新慢查询时间仅作参考）。
const CollectNote = "低峰期实例长时间无慢查询属正常现象，last_event_time 仅作参考；采集是否健康以 last_write_time（clicktail 写入）为准"

// StatusOf 单实例采集状态判定。
//   - lastWrite 缺失（无任何 active part）：中断（从未写入）；
//   - lastWrite 超 24h：中断；
//   - lastWrite 滞后 >120s：延迟；
//   - 其余：正常。rows/last_event_time 仅作参考口径保留（低峰期无慢查询
//     属正常，不因 rows==0 降级状态）。
func StatusOf(now, lastWrite time.Time, rows uint64) string {
	_ = rows
	if lastWrite.IsZero() {
		return StatusInterrupted // 无任何 part：从未写入
	}
	lag := now.Sub(lastWrite)
	switch {
	case lag > WriteLagDown:
		return StatusInterrupted
	case lag > WriteLagWarn:
		return StatusDelayed
	default:
		return StatusNormal
	}
}
