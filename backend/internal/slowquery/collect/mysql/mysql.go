// Package mysql 实现 MySQL 慢查询采集器（collect.Collector）。
//
// 数据源：performance_schema.events_statements_history_long —— 全局语句
// 事件环形缓冲表（默认容量 10000 行），逐语句粒度，无需 FILE 权限读取
// 慢日志文件。
//
// 前置条件（运维侧，采集器自身不修改服务器状态）：performance_schema
// 已启用且 consumer events_statements_history_long 处于开启状态：
//
//	UPDATE performance_schema.setup_consumers SET ENABLED='YES'
//	WHERE NAME='events_statements_history_long';
//
// MySQL 8.0 该 consumer 默认关闭（本机 8.0.46 实测 setup_consumers 中
// ENABLED='NO'，表恒为空）；关闭时 Fetch 返回 0 条事件（不报错），由
// 调用方按空批次处理。
//
// 时间语义与换算（本机 MySQL 8.0.46 实证，见 TestFetchRealMySQL）：
//   - TIMER_START / TIMER_END / TIMER_WAIT 单位均为皮秒（picosecond）；
//   - TIMER_START 的计时基准是"服务器启动时刻"（实测 TIMER_START/1e12 与
//     performance_schema.global_status 的 UPTIME 一致），并非 UNIX epoch；
//   - TIMER_WAIT 是墙钟耗时而非 CPU 耗时（实证：SLEEP(0.12) 的
//     TIMER_WAIT≈123ms，而 CPU 占用近 0），因此 QueryStartTS 直接由
//     TIMER_START 换算墙钟时间，无需 CPU 时间修正；
//   - 换算公式：语句开始墙钟微秒 = now - UPTIME*1e6 + TIMER_START/1e6
//     （向下取整到微秒桶）。now/UPTIME 每次 Fetch 实时读取，重启后基准
//     自动重置，不存在长期运行累积偏差；UPTIME 为整秒粒度，使
//     QueryStartTS 带有 <1s 的量化偏差（慢查询语义下可接受，且游标不经过
//     该换算链路，精确性不受影响）；
//   - 已知源端限制：TIMER_START 为 BIGINT UNSIGNED，服务器连续运行超过
//     约 213 天（2^64 皮秒）后皮秒计数溢出，届时换算与游标将不可靠
//     （源端固有缺陷，作为运维约束记录）。
//
// 字段映射与缺失语义：
//   - SQL_TEXT→SQLText（空则跳过该行：空 SQL 无法生成指纹，写 0 时间会被
//     幂等键错误合并——models.SlowQuery 红线）；TIMER_WAIT/1e6→DurationUS；
//     ROWS_EXAMINED→ScanRows；ROWS_SENT→ReturnRows；CURRENT_SCHEMA→DBName
//     （注：该表实际列名为 CURRENT_SCHEMA 而非任务描述中的 SCHEMA_NAME，
//     8.0.46 实测 SHOW COLUMNS 确认）；"THREAD_ID:EVENT_ID"→SourceID
//     （EVENT_ID 为线程内序号，实测非全局唯一，组合才能定位源端行）；
//     MYSQL_ERRNO>0 时 MESSAGE_TEXT→ErrMsg。
//   - USER/HOST：该表无此列（8.0.46 实测列清单确认，任务描述中的映射
//     不可实现）。经 THREAD_ID 反查 performance_schema.threads 的
//     PROCESSLIST_USER/PROCESSLIST_HOST 仅对"连接仍存活且线程未复用"的
//     事件可靠，历史环形缓冲中的行可能已退出连接或线程 ID 被复用，反查
//     会产生错误归属，因此不做反查，UserHost 恒为空串（缺失留空）。
//   - 数值列解析失败（NULL/异常值）按缺失语义保守保留 0，不阻断整批。
//
// 游标语义："<服务器启动墙钟微秒估算>:<TIMER_START原始皮秒>:<THREAD_ID>:<EVENT_ID>"。
// 过滤条件与 ORDER BY 完全同构：(TIMER_START, THREAD_ID, EVENT_ID) 复合
// 严格递增。TIMER_START 用原始皮秒值而非微秒桶——同一 1µs 桶内跨线程的
// 启动顺序可与 THREAD_ID 序相反，按桶过滤时批次边界恰落两行之间会永久
// 漏掉桶内 THREAD_ID 更小但启动更晚的行，原始皮秒保证零漏零重。
// EVENT_ID 实测为线程内语句事件序号（非服务器全局唯一，不同连接可出现
// 相同 EVENT_ID），与 THREAD_ID 组成 (线程, 序号) tie-break。游标同时
// 携带采集时的服务器启动时刻估算值：与本次 Fetch 的估算值偏差在量化噪声
// 容忍（2s）内视为同一运行期，走严格增量；否则判定服务器重启（皮秒基准
// 已重置），保持首采语义按回看窗口重采（受时长阈值约束），避免重启后
// 长期漏采；另设防御：游标皮秒值超出本次运行可达范围时同样视为重启。
// 首采（游标为空）使用当前时间减 10 分钟回看窗口。
//
// 无状态建连约定与 internal/database/tidb 适配层一致：每次 Fetch 独立
// 建连（拨号超时默认 3s、MaxOpenConns=1、MaxIdleConns=0），用后即关；
// buildDSN/openConn 为包内独立最小实现（不依赖适配层未导出函数），
// 参数语义与适配层的 buildDSN/openConn 保持一致。ctx 取消/超时经
// QueryContext 生效。
package mysql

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
	source = "mysql.events_stmt_history_long"

	// defaultDialTimeout 无状态短连接拨号超时，对齐 internal/database/tidb。
	defaultDialTimeout = 3 * time.Second

	// defaultLookback 首次采集（游标为空）的回看窗口。
	defaultLookback = 10 * time.Minute

	// defaultSlowThresholdUS 默认慢查询时长阈值（微秒），取 300ms，与
	// TiDB tidb_slow_log_threshold 默认值对齐。performance_schema 记录
	// 全部语句（无内置慢阈值），采集侧以 TIMER_WAIT 过滤。
	defaultSlowThresholdUS = 300 * 1000

	// picoPerUS 皮秒/微秒换算系数（TIMER_START/TIMER_WAIT 单位为皮秒）。
	picoPerUS = uint64(1_000_000)

	// picoPerSec 皮秒/秒换算系数（UPTIME 秒 → 皮秒域下界换算）。
	picoPerSec = uint64(1_000_000_000_000)

	// driverName 固定 "mysql"（MySQL 协议），独立成变量便于测试注入。
	driverName = "mysql"
)

// 编译期断言：满足 collect.Collector 契约。
var _ collect.Collector = (*Collector)(nil)

// Collector collect.Collector 的 MySQL 实现（无状态，不持有连接）。
type Collector struct{}

// New 创建 MySQL 慢查询采集器。
func New() collect.Collector { return &Collector{} }

// Type 返回 database.TypeMySQL。
func (c *Collector) Type() database.DatabaseType { return database.TypeMySQL }

// Fetch 拉取自上次游标以来的 MySQL 慢查询事件。
//
// 读取时间基准（now/UPTIME）→ 解码游标为 TIMER_START 皮秒域下界 →
// 按 (时长阈值, 时间下界, 游标桶) 过滤查询 events_statements_history_long
// → 逐行标准化。返回标准化事件与新游标；无事件时游标原样返回（首采
// 无事件时返回空串）。
func (c *Collector) Fetch(ctx context.Context, cfg database.ConnectionConfig, cursor string, batchLimit int) ([]models.SlowQuery, string, error) {
	// batchLimit<=0 直接报错而非静默兜底：与部分兄弟采集器（取默认值）
	// 策略不同。契约要求单次 Fetch 行数受 batchLimit 约束，非法值属于
	// 调用方错误，静默兜底会掩盖调用方缺陷（漏配/传参错位），fail-fast
	// 更利于在接线阶段暴露问题。
	if batchLimit <= 0 {
		return nil, "", fmt.Errorf("collect.mysql: batchLimit 必须为正数，当前 %d", batchLimit)
	}
	// 游标格式校验提前（不依赖连接），避免格式错误打到服务器才失败。
	if cursor != "" {
		if _, _, _, _, err := parseCursor(cursor); err != nil {
			return nil, "", fmt.Errorf("collect.mysql: %w", err)
		}
	}

	db, err := openConn(cfg)
	if err != nil {
		return nil, "", fmt.Errorf("collect.mysql: open: %w", err)
	}
	defer db.Close()

	// 1. 时间基准：当前墙钟微秒 + 服务器已运行秒数。
	nowWallUS, uptimeSec, err := fetchBaseline(ctx, db)
	if err != nil {
		return nil, "", err
	}
	serverStartUS := serverStartWallUS(nowWallUS, uptimeSec)

	// 2. 游标/回看窗口 → TIMER_START 皮秒域下界与增量模式标记。
	thresholdPico := uint64(defaultSlowThresholdUS) * picoPerUS
	strict := false // true：叠加 (TIMER_START, THREAD_ID, EVENT_ID) 复合递增条件（增量模式）
	var lastThreadID, lastEventID uint64
	cutoffPico := lookbackCutoffPico(uptimeSec, uint64(defaultLookback/time.Second))
	if cursor != "" {
		c, threadID, id, sameRun, derr := decodeCursor(cursor, serverStartUS, uptimeSec)
		if derr != nil {
			return nil, "", fmt.Errorf("collect.mysql: %w", derr)
		}
		if sameRun {
			// 服务器重启（皮秒基准重置）或时钟异常时 sameRun=false：保持
			// 首采语义——cutoffPico 维持上方 lookbackCutoffPico 的回看窗口
			// 下界、不叠加复合递增条件（旧线程/事件序号已无 tie-break
			// 意义），按回看窗口重采，避免重启后长期漏采。
			strict = true
			cutoffPico = c
			lastThreadID, lastEventID = threadID, id
		}
	}

	// 3. 拉取（单次查询，行数受 batchLimit 约束）。
	var querySQL string
	var args []any
	if strict {
		querySQL = buildFetchSQL(true)
		args = []any{thresholdPico, cutoffPico, cutoffPico, lastThreadID, lastThreadID, lastEventID, batchLimit}
	} else {
		querySQL = buildFetchSQL(false)
		args = []any{thresholdPico, cutoffPico, batchLimit}
	}

	rows, err := db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, "", fmt.Errorf("collect.mysql: query: %w", err)
	}
	defer rows.Close()

	var events []models.SlowQuery
	next := cursor // 无事件时游标原样返回
	for rows.Next() {
		var threadID string
		var sqlText, timerStart, timerWait, rowsExamined, rowsSent, schema, eventID, errno, message sql.NullString
		if err := rows.Scan(&threadID, &sqlText, &timerStart, &timerWait, &rowsExamined, &rowsSent,
			&schema, &eventID, &errno, &message); err != nil {
			return nil, "", fmt.Errorf("collect.mysql: scan: %w", err)
		}
		threadIDVal, err := strconv.ParseUint(strings.TrimSpace(threadID), 10, 64)
		if err != nil {
			return nil, "", fmt.Errorf("collect.mysql: THREAD_ID=%q 解析失败: %w", threadID, err)
		}
		raw, evID, picoStart, ok := rowToEvent(serverStartUS, cfg.InstanceID, threadIDVal,
			sqlText, timerStart, timerWait, rowsExamined, rowsSent, schema, eventID, errno, message)
		if !ok {
			continue // 缺失关键信息的行跳过（见 rowToEvent 注释）
		}
		events = append(events, collect.Normalize(raw))
		// SQL 按 TIMER_START, THREAD_ID, EVENT_ID 升序，最后一行即最大游标位置。
		next = formatCursor(serverStartUS, picoStart, threadIDVal, evID)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("collect.mysql: rows: %w", err)
	}
	return events, next, nil
}

// ---------- 时间基准换算 ----------

// parseDecimalToUS 解析 UNIX_TIMESTAMP(NOW(6)) 的十进制定点字符串
// （如 "1797618482.785130"）为 Unix 微秒。整数部分必填；小数部分右侧补零
// 到 6 位。不用 ParseFloat：float64 对 1e15 量级微秒值不能精确表示。
func parseDecimalToUS(s string) (int64, error) {
	s = strings.TrimSpace(s)
	secPart, fracPart, _ := strings.Cut(s, ".")
	sec, err := strconv.ParseInt(secPart, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("时间基准 %q 不是合法十进制秒值: %w", s, err)
	}
	if len(fracPart) > 6 {
		fracPart = fracPart[:6]
	}
	for len(fracPart) < 6 {
		fracPart += "0"
	}
	frac, err := strconv.ParseInt(fracPart, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("时间基准 %q 小数部分非法: %w", s, err)
	}
	return sec*1_000_000 + frac, nil
}

// serverStartWallUS 服务器启动时刻的墙钟微秒 = now - UPTIME。
// 基准语义实证见包注释（TIMER_START/1e12 == UPTIME）。
func serverStartWallUS(nowWallUS int64, uptimeSec uint64) int64 {
	return nowWallUS - int64(uptimeSec)*1_000_000
}

// picoToWallUS 将 TIMER_START 皮秒值换算为墙钟微秒（向下取整到微秒桶）。
// 语义 = serverStartWallUS + TIMER_START/1e6（皮秒→微秒整除）。
func picoToWallUS(serverStartUS int64, pico uint64) int64 {
	return serverStartUS + int64(pico/picoPerUS)
}

// lookbackCutoffPico 首采回看窗口的 TIMER_START 皮秒下界：
// 事件开始时间（自服务器启动起算）>= uptime - lookback。
// uptime 不足窗口（刚重启）时为 0（全采）；uptime 皮秒计数超出 uint64
// （连续运行超约 213 天的源端溢出边界）时饱和为 math.MaxUint64，
// 等价于"取不到任何事件"。
func lookbackCutoffPico(uptimeSec uint64, lookbackSec uint64) uint64 {
	if uptimeSec <= lookbackSec {
		return 0
	}
	return secToPico(uptimeSec - lookbackSec)
}

// secToPico 秒 → 皮秒，超出 uint64 表示范围时饱和。
func secToPico(sec uint64) uint64 {
	if sec > math.MaxUint64/picoPerSec {
		return math.MaxUint64
	}
	return sec * picoPerSec
}

// ---------- 游标编解码 ----------

// sameRunToleranceUS 两次 Fetch 间"服务器启动时刻估算值"的偏差容忍。
// serverStartUS = now - UPTIME，UPTIME 为整秒，估算值存在 <1s 的量化噪声
// （且不随运行时长累积），2s 足以覆盖；真实重启的启动时刻偏差必然远大于
// 该值（重启前至少运行过足够产生慢查询事件的时间）。
const sameRunToleranceUS = int64(2_000_000)

// sameRunTolerancePico 同上，皮秒域容忍值（用于游标皮秒值的可达范围防御）。
const sameRunTolerancePico = uint64(2_000_000_000_000)

// formatCursor 编码游标
// "<服务器启动墙钟微秒估算>:<TIMER_START原始皮秒>:<THREAD_ID>:<EVENT_ID>"。
// picoStart 为该事件 TIMER_START 皮秒原值（不做微秒桶取整），与
// buildFetchSQL 增量过滤条件（同构于 ORDER BY）严格对应，往返无损。
func formatCursor(serverStartUS int64, picoStart uint64, threadID, eventID uint64) string {
	return strconv.FormatInt(serverStartUS, 10) + ":" +
		strconv.FormatUint(picoStart, 10) + ":" +
		strconv.FormatUint(threadID, 10) + ":" +
		strconv.FormatUint(eventID, 10)
}

// parseCursor 解析游标四段格式（见 formatCursor）。
func parseCursor(cursor string) (int64, uint64, uint64, uint64, error) {
	startPart, rest, ok := strings.Cut(cursor, ":")
	if !ok {
		return 0, 0, 0, 0, fmt.Errorf("游标格式非法（应为 <启动微秒>:<原始皮秒>:<THREAD_ID>:<EVENT_ID>）: %q", cursor)
	}
	picoPart, rest2, ok := strings.Cut(rest, ":")
	if !ok {
		return 0, 0, 0, 0, fmt.Errorf("游标格式非法（应为 <启动微秒>:<原始皮秒>:<THREAD_ID>:<EVENT_ID>）: %q", cursor)
	}
	threadPart, idPart, ok := strings.Cut(rest2, ":")
	if !ok {
		return 0, 0, 0, 0, fmt.Errorf("游标格式非法（应为 <启动微秒>:<原始皮秒>:<THREAD_ID>:<EVENT_ID>）: %q", cursor)
	}
	startUS, err := strconv.ParseInt(startPart, 10, 64)
	if err != nil || startUS < 0 {
		return 0, 0, 0, 0, fmt.Errorf("游标启动微秒非法: %q", cursor)
	}
	picoStart, err := strconv.ParseUint(picoPart, 10, 64)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("游标皮秒值非法: %q", cursor)
	}
	threadID, err := strconv.ParseUint(threadPart, 10, 64)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("游标 THREAD_ID 非法: %q", cursor)
	}
	id, err := strconv.ParseUint(idPart, 10, 64)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("游标 EVENT_ID 非法: %q", cursor)
	}
	return startUS, picoStart, threadID, id, nil
}

// decodeCursor 将游标解码为本次 Fetch 的过滤参数：
//   - 同一运行期（游标内启动时刻估算与本次偏差在噪声容忍内，且皮秒值未
//     超出本次运行可达范围）：strict=true，cutoffPico 为游标原始皮秒值
//     （精确无损），lastThreadID/lastEventID 作 tie-break；
//   - 否则（服务器重启/时钟异常）：strict=false，cutoffPico 返回 0——
//     调用方不覆盖、沿用 lookbackCutoffPico 的回看窗口下界（等价首采
//     语义，按回看窗口重采，受时长阈值约束）。
func decodeCursor(cursor string, serverStartUS int64, uptimeSec uint64) (cutoffPico uint64, lastThreadID, lastEventID uint64, strict bool, err error) {
	startUS, picoStart, threadID, id, err := parseCursor(cursor)
	if err != nil {
		return 0, 0, 0, false, err
	}
	sameRun := abs64(startUS-serverStartUS) <= sameRunToleranceUS &&
		picoStart <= secToPico(uptimeSec)+sameRunTolerancePico
	if !sameRun {
		return 0, 0, 0, false, nil
	}
	return picoStart, threadID, id, true, nil
}

// abs64 int64 绝对值（游标估算值均为 epoch 量级，不会触及 MinInt64 溢出）。
func abs64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

// ---------- SQL 构造 ----------

// buildFetchSQL 构造采集查询。
//
// 增量模式（strict）过滤与 ORDER BY 完全同构：(TIMER_START, THREAD_ID,
// EVENT_ID) 复合严格递增。TIMER_START 用原始皮秒值而非微秒桶取整——
// 同一 1µs 桶内跨线程的启动顺序可与 THREAD_ID 序相反，按桶过滤时批次
// 边界恰落两行之间会永久漏掉桶内 THREAD_ID 更小但启动更晚的行，原始
// 皮秒保证零漏零重。EVENT_ID 实测为线程内语句事件序号（非全局唯一），
// tie-break 需要 (THREAD_ID, EVENT_ID) 组合键。首采模式仅用皮秒下界
// 过滤（回看窗口，下界对齐整秒皮秒、与游标无重复问题）。
// 两者均按 TIMER_START, THREAD_ID, EVENT_ID 升序 + LIMIT，满足契约
// "行数受 batchLimit 约束"的要求，且升序保证最后一行即游标推进位置。
func buildFetchSQL(strict bool) string {
	const selectPart = `SELECT THREAD_ID, SQL_TEXT, TIMER_START, TIMER_WAIT, ROWS_EXAMINED, ROWS_SENT,
CURRENT_SCHEMA, EVENT_ID, MYSQL_ERRNO, MESSAGE_TEXT
FROM performance_schema.events_statements_history_long
`
	if strict {
		return selectPart + `WHERE TIMER_WAIT >= ?
  AND (TIMER_START > ?
   OR (TIMER_START = ?
       AND (THREAD_ID > ? OR (THREAD_ID = ? AND EVENT_ID > ?))))
ORDER BY TIMER_START, THREAD_ID, EVENT_ID
LIMIT ?`
	}
	return selectPart + `WHERE TIMER_WAIT >= ? AND TIMER_START >= ?
ORDER BY TIMER_START, THREAD_ID, EVENT_ID
LIMIT ?`
}

// fetchBaseline 读取时间基准：UNIX_TIMESTAMP(NOW(6))（当前墙钟微秒）与
// performance_schema.global_status 的 UPTIME（服务器已运行秒数，整数）。
// 单次往返查询；任一缺失或不可解析即报错——无基准无法换算 QueryStartTS，
// 属于 fail-fast 错误。
func fetchBaseline(ctx context.Context, db *sql.DB) (int64, uint64, error) {
	var nowUS, uptime string
	err := db.QueryRowContext(ctx,
		`SELECT UNIX_TIMESTAMP(NOW(6)),
		        (SELECT VARIABLE_VALUE FROM performance_schema.global_status
		          WHERE VARIABLE_NAME = 'UPTIME')`).Scan(&nowUS, &uptime)
	if err != nil {
		return 0, 0, fmt.Errorf("collect.mysql: 读取时间基准失败（需 performance_schema 读权限）: %w", err)
	}
	nowWallUS, err := parseDecimalToUS(nowUS)
	if err != nil {
		return 0, 0, fmt.Errorf("collect.mysql: %w", err)
	}
	uptimeSec, err := strconv.ParseUint(strings.TrimSpace(uptime), 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("collect.mysql: 时间基准 UPTIME=%q 解析失败: %w", uptime, err)
	}
	return nowWallUS, uptimeSec, nil
}

// ---------- 行映射 ----------

// rowToEvent 将源表一行（已 Scan 为字符串化列）转换为 collect.RawEvent。
// threadID 已由调用方解析为数值；返回事件 ID 与 TIMER_START 皮秒原值
// （游标推进需要）。ok=false 表示该行缺失关键信息，应跳过：
//   - SQL_TEXT 为空（空 SQL 无法生成指纹——models.SlowQuery 红线）；
//   - TIMER_START 缺失或为 0（QueryStartTS 红线：不得写 0/服务器启动时刻）；
//   - EVENT_ID 缺失（游标推进必需）。
//
// 数值指标（TIMER_WAIT/ROWS_*）解析失败按缺失语义保守保留 0，不阻断整批。
func rowToEvent(serverStartUS int64, instanceID uint, threadID uint64,
	sqlText, timerStart, timerWait, rowsExamined, rowsSent, schema, eventID, errno, message sql.NullString,
) (collect.RawEvent, uint64, uint64, bool) {
	if !sqlText.Valid || strings.TrimSpace(sqlText.String) == "" {
		return collect.RawEvent{}, 0, 0, false
	}
	picoStart, ok := collect.ParseUint64(timerStart.String)
	if !ok || picoStart == 0 {
		return collect.RawEvent{}, 0, 0, false
	}
	evID, ok := collect.ParseUint64(eventID.String)
	if !ok {
		return collect.RawEvent{}, 0, 0, false
	}

	waitPico, _ := collect.ParseUint64(timerWait.String)
	scanRows, _ := collect.ParseUint64(rowsExamined.String)
	returnRows, _ := collect.ParseUint64(rowsSent.String)

	// USER/HOST 列在源表中不存在（8.0.46 实测），UserHost 恒为空串；
	// 不做 THREAD_ID→threads 反查的原因见包注释（错误归属风险）。
	var errMsg string
	if errnoVal, _ := collect.ParseUint64(errno.String); errnoVal > 0 && message.Valid {
		errMsg = message.String
	}

	return collect.RawEvent{
		DBType:     string(database.TypeMySQL),
		InstanceID: instanceID,
		DBName:     schema.String,
		SQLText:    sqlText.String,
		UserHost:   "",
		DurationUS: collect.DurationToUS(waitPico, "ps"),
		ScanRows:   scanRows,
		ReturnRows: returnRows,
		ErrMsg:     errMsg,
		QueryStart: time.UnixMicro(picoToWallUS(serverStartUS, picoStart)),
		Source:     source,
		// SourceID = "THREAD_ID:EVENT_ID"：EVENT_ID 为线程内语句事件序号
		//（实测非全局唯一），与 THREAD_ID 组合才能唯一定位源端行。
		SourceID: strconv.FormatUint(threadID, 10) + ":" + strconv.FormatUint(evID, 10),
	}, evID, picoStart, true
}

// ---------- 建连（无状态，与 internal/database/tidb 适配层约定一致） ----------

// buildDSN 构造 go-sql-driver DSN。包内独立最小实现，参数语义与
// internal/database/tidb 的 buildDSN 一致：tcp 网络、AllowNativePasswords、
// SessionParams 原样透传、timeout<=0 回退默认拨号超时。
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
