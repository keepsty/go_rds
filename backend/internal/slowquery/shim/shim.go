// Package shim 慢日志单行化工具（GORDS 阶段 D-v2 / DV2a）。
//
// 将多行慢日志（MySQL/Doris 的 # 头格式、TiDB 的 # 头 + key: value 格式）
// 组装为单行 key=value 输出，作为 clicktail regex parser 的输入。输出键名
// 与 ClickHouse 两表（gorods_slowquery.mysql_slow_log / tidb_slow_query）的
// 列名严格一致——clicktail regex parser 的命名捕获组即列名（DV1 验证结论），
// 键名不一致会导致 libclick 以 JSONEachRow 写入时被静默吞错（DV1 教训）。
//
// 关键设计（DV1/D6 教训落地）：
//   - 时间统一输出 "2006-01-02 15:04:05" 本机时区墙钟，不含 T/小数秒：
//     DateTime 列截断秒内部分（_ms 恒为 0）。精度取舍：query_time（Float32，
//     秒）本身是分析主指标，事件时刻秒级精度足够；带小数秒的 timefield
//     会因 clicktail time_format 布局不匹配被 CH 拒收且 libclick 静默吞错，
//     因此宁可截断（D6：绝不让 CH 报时间错误）。
//   - 无法定位时间的记录（无 # Time 且无 SET timestamp 兜底）整条跳过并
//     计数，宁缺毋滥——坏时间会让 libclick 静默丢整批。
//   - 多行 SQL/Plan 压平为单行：换行按 MySQL 慢日志约定转义为字面 \n，
//     引号/反斜杠转义，保证输出恒为单行（regex parser 按行匹配）。
//   - 字段固定顺序输出（缺失字段补默认值占位），保证部署侧 regex 可用
//     固定行正则一次写死、命名捕获组与列名一一对应。
//
// 本包为纯解析逻辑（无 IO），供 cmd/slowlog-shim 入口与单测使用。
package shim

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/keepsty/go_rds/pkg/query"
)

// 支持的输入格式。doris 慢日志为 MySQL 风格，复用 mysql 分支。
const (
	FormatMySQL = "mysql"
	FormatTiDB  = "tidb"
	FormatDoris = "doris"
)

// tsLayout 单行化输出的时间格式（timefield，libclick 按此解析注入
// _time/_date/_ms 三列）。与 deploy/clicktail/README.md 的
// --regex.time_format 保持一致。
const tsLayout = "2006-01-02 15:04:05"

// Options 单行化参数。
type Options struct {
	Format     string // mysql | tidb | doris（doris 走 mysql 分支）
	InstanceID uint32 // 平台实例 ID（insight_instances.id），注入 instance_id 键
}

// Flatten 将慢日志全文单行化，返回输出行与跳过的记录数。
// 跳过（无法定位时间/无 SQL/格式不识别）的记录计入 skipped，由调用方
// 上报到 stderr/摘要，避免静默丢数据。
func Flatten(content string, opts Options) (lines []string, skipped int) {
	switch opts.Format {
	case FormatMySQL, FormatDoris:
		return flattenMySQL(content, opts)
	case FormatTiDB:
		return flattenTiDB(content, opts)
	default:
		// 未知格式：逐行计入跳过（非空行），不产出任何输出
		for _, l := range strings.Split(content, "\n") {
			if strings.TrimSpace(l) != "" {
				skipped++
			}
		}
		return nil, skipped
	}
}

// --- 通用：时间归一化 ---

// timeLayouts 可解析的时间布局（MySQL 8 与 TiDB 均为 RFC3339 变体，
// 兜底裸秒格式）。
var timeLayouts = []string{
	time.RFC3339,          // 2026-12-19T01:39:58Z / 2021-01-07T09:39:15+08:00
	"2006-01-02T15:04:05", // 无时区（按本机时区）
	"2006-01-02 15:04:05",
}

// normalizeTime 解析源端时间并转本机时区墙钟、截断到秒。
// 带时区（Z/offset）的时刻转本机时区（部署约定：go_rds 与 CH 同机/同时区，
// 与 api 层 parseFilterTime 的 time.Local 口径一致）；解析失败返回 false，
// 调用方跳过该记录（不让 CH 报时间错误）。
func normalizeTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range timeLayouts {
		if tm, err := time.ParseInLocation(layout, raw, time.Local); err == nil {
			return tm, true
		}
	}
	return time.Time{}, false
}

// epochTime 秒级时间戳兜底（MySQL SET timestamp）。
func epochTime(epoch string) (time.Time, bool) {
	epoch = strings.TrimSpace(epoch)
	if epoch == "" {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(epoch, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(sec, 0), true
}

// --- 通用：值转义与数值清洗 ---

// escapeValue 引号包裹并转义特殊字符（MySQL 慢日志转义约定）：
// 反斜杠/双引号前加反斜杠，换行/回车/制表符转字面 \n \r \t，保证单行。
func escapeValue(s string) string {
	var sb strings.Builder
	sb.Grow(len(s) + 8)
	for _, r := range s {
		switch r {
		case '\\':
			sb.WriteString(`\\`)
		case '"':
			sb.WriteString(`\"`)
		case '\n':
			sb.WriteString(`\n`)
		case '\r':
			sb.WriteString(`\r`)
		case '\t':
			sb.WriteString(`\t`)
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// quoteValue 转义后加双引号。
func quoteValue(s string) string { return `"` + escapeValue(s) + `"` }

// stripQuotes 去掉首尾成对引号（TiDB 部分字段值带引号，如 Mem_max: "512 KiB"）。
func stripQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

var (
	unitMultipliers = map[string]float64{
		"b": 1, "k": 1 << 10, "kb": 1 << 10, "kib": 1 << 10,
		"m": 1 << 20, "mb": 1 << 20, "mib": 1 << 20,
		"g": 1 << 30, "gb": 1 << 30, "gib": 1 << 30,
		"t": 1 << 40, "tb": 1 << 40, "tib": 1 << 40,
	}
	unitRe = regexp.MustCompile(`(?i)^\s*([0-9.]+)\s*([kKmMgGtT]?[iI]?[bB]?)\s*$`)
)

// normalizeBytes 数值清洗：纯数字直取；带单位（"512 KiB"）换算为字节；
// 无法解析返回 false（调用方按 0 占位，保证固定字段顺序）。
func normalizeBytes(raw string) (uint64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	if n, err := strconv.ParseUint(raw, 10, 64); err == nil {
		return n, true
	}
	m := unitRe.FindStringSubmatch(raw)
	if m == nil {
		return 0, false
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	mult, ok := unitMultipliers[strings.ToLower(m[2])]
	if !ok {
		return 0, false
	}
	v := f * mult
	if v < 0 {
		return 0, false
	}
	return uint64(v), true
}

// --- MySQL/Doris 分支 ---

// mysqlUserHostRe 解析 # User@Host: user[user] @ host [ip] 变体
// （Doris 与 MySQL/Percona 同风格；host 段可能为空）。
var mysqlUserHostRe = regexp.MustCompile(`^#\s*User@Host:\s*(\S+?)\[(\S*?)\]\s*@\s*(\S*)\s*\[(\S*)\]`)

// mysqlTokenKVRe 从 # 头行提取 token 化 key: value 对
// （Query_time: 0.5 Lock_time: 0.0 Rows_sent: 1 Rows_examined: 1 ...）。
var mysqlTokenKVRe = regexp.MustCompile(`([A-Za-z_]\w*):\s*([^#\s]+)`)

var (
	setTimestampRe = regexp.MustCompile(`(?i)^SET\s+timestamp=(\d+)\s*;`)
	useDBRe        = regexp.MustCompile(`(?i)^use\s+`)
	idRe           = regexp.MustCompile(`(?:Id|thread_id):\s*(\d+)`)
	qcHitRe        = regexp.MustCompile(`QC_hit:\s*(\w+)`)
)

// mysqlRecord MySQL/Doris 格式的记录中间态。
type mysqlRecord struct {
	timeRaw      string // # Time: 原值
	epoch        string // SET timestamp= 兜底
	user         string
	client       string
	connID       string
	qcHit        string // "0"/"1"
	queryTime    string
	lockTime     string
	rowsSent     string
	rowsExamined string
	schema       string
	sqlLines     []string
}

// flattenMySQL MySQL/Doris 格式单行化主流程。
//
// 记录边界：# Time: / # User@Host: / # Query_time: 起新记录（MySQL 8 同秒
// 省略 # Time）；空行收尾（SQL 可能含真实换行，用空行界定记录结束）；
// 任意其他 # 头行（如 administrator command）在无记录时也开新记录。
func flattenMySQL(content string, opts Options) ([]string, int) {
	var lines []string
	skipped := 0
	var rec *mysqlRecord

	flush := func() {
		if rec == nil {
			return
		}
		line, ok := buildMySQLLine(rec, opts)
		if !ok {
			skipped++
		} else {
			lines = append(lines, line)
		}
		rec = nil
	}

	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimSpace(line)

		switch {
		case trimmed == "":
			flush() // 记录结束（空行收尾，SQL 内不会有空行——慢日志写入已转义）
		case strings.HasPrefix(trimmed, "# Time:"):
			flush()
			rec = &mysqlRecord{timeRaw: strings.TrimPrefix(trimmed, "# Time:")}
		case strings.HasPrefix(trimmed, "# User@Host:"):
			// 已收集过 SQL 后再遇 User@Host：无空行分隔的记录边界，起新记录；
			// 否则属于当前记录的头部字段（Time 与 Query_time 之间的常规顺序）。
			if rec == nil || len(rec.sqlLines) > 0 {
				flush()
				rec = &mysqlRecord{}
			}
			applyMySQLUserHost(rec, trimmed)
		case strings.HasPrefix(trimmed, "# Query_time:"):
			if rec != nil && len(rec.sqlLines) > 0 {
				flush()
				rec = &mysqlRecord{}
			} else if rec == nil {
				rec = &mysqlRecord{}
			}
			applyMySQLKV(rec, trimmed)
		case strings.HasPrefix(trimmed, "#"):
			// 其他 # 头（administrator command / Percona 扩展）：
			// 无记录时开新记录占位，避免其后的 Query_time 孤儿化
			if rec == nil {
				rec = &mysqlRecord{}
			}
		case setTimestampRe.MatchString(trimmed):
			if rec == nil {
				rec = &mysqlRecord{}
			}
			rec.epoch = setTimestampRe.FindStringSubmatch(trimmed)[1]
		case useDBRe.MatchString(trimmed):
			if rec == nil {
				rec = &mysqlRecord{}
			}
			rec.schema = trimUseDB(trimmed)
		default:
			if rec == nil {
				continue // 记录外的游离行（如文件头 Tcp port: ...）
			}
			rec.sqlLines = append(rec.sqlLines, line)
		}
	}
	flush() // EOF 收尾
	return lines, skipped
}

// trimUseDB 提取 use db; / USE `db`; 中的库名。
func trimUseDB(line string) string {
	s := useDBRe.ReplaceAllString(line, "")
	s = strings.TrimSuffix(s, ";")
	s = strings.Trim(s, " '`\"")
	return s
}

// applyMySQLUserHost 解析 user/client/connection_id/QC_hit。
func applyMySQLUserHost(rec *mysqlRecord, line string) {
	if m := mysqlUserHostRe.FindStringSubmatch(line); m != nil {
		rec.user = m[1]
		if m[4] != "" {
			rec.client = m[4] // 优先取 [ip]
		} else {
			rec.client = m[3]
		}
	}
	if m := idRe.FindStringSubmatch(line); m != nil {
		rec.connID = m[1]
	}
	if m := qcHitRe.FindStringSubmatch(line); m != nil {
		if strings.EqualFold(m[1], "Yes") {
			rec.qcHit = "1"
		} else {
			rec.qcHit = "0"
		}
	}
}

// applyMySQLKV 解析 # Query_time: 行的 token 化 key: value。
func applyMySQLKV(rec *mysqlRecord, line string) {
	for _, m := range mysqlTokenKVRe.FindAllStringSubmatch(line, -1) {
		switch strings.ToLower(m[1]) {
		case "query_time":
			rec.queryTime = m[2]
		case "lock_time":
			rec.lockTime = m[2]
		case "rows_sent":
			rec.rowsSent = m[2]
		case "rows_examined":
			rec.rowsExamined = m[2]
		}
	}
}

// buildMySQLLine 组装单行输出（字段固定顺序，键名 = mysql_slow_log 列名）。
// normalized_query 由 GoRDS 既有 pkg/query.Fingerprint 现算（与 D 链路
// Redis/采集侧指纹同口径），digest 无需 shim 产出——clickstore 检索层以
// lower(hex(MD5(normalized_query))) 计算列口径统一。
// 无法定位时间或缺 SQL 返回 ok=false（调用方跳过计数）。
func buildMySQLLine(rec *mysqlRecord, opts Options) (string, bool) {
	tm, ok := normalizeTime(rec.timeRaw)
	if !ok {
		tm, ok = epochTime(rec.epoch)
	}
	sqlText := strings.Join(rec.sqlLines, "\n")
	if !ok || sqlText == "" {
		return "", false
	}
	if rec.queryTime == "" {
		return "", false // 无耗时头（如裸 administrator command 行）不落库
	}
	qc := rec.qcHit
	if qc == "" {
		qc = "0"
	}
	// 空数值字段补 "0" 占位（对齐 TiDB 分支，保证固定字段顺序的正则一次
	// 匹配；缺失值进 UInt32 列会被 libclick 以 JSONEachRow 静默丢整批）
	var sb strings.Builder
	fmt.Fprintf(&sb, "instance_id=%d ts=%s query_time=%s lock_time=%s rows_sent=%s rows_examined=%s user=%s client=%s connection_id=%s schema=%s query_cache_hit=%s normalized_query=%s query=%s",
		opts.InstanceID,
		quoteValue(tm.In(time.Local).Format(tsLayout)),
		rec.queryTime, zeroDefault(rec.lockTime), zeroDefault(rec.rowsSent),
		zeroDefault(rec.rowsExamined),
		quoteValue(rec.user), quoteValue(rec.client),
		zeroDefault(rec.connID), quoteValue(rec.schema), qc,
		quoteValue(query.Fingerprint(sqlText)),
		quoteValue(sqlText))
	return sb.String(), true
}

// zeroDefault 空数值字段兜底 "0"。
func zeroDefault(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

// --- TiDB 分支 ---

// tidbHeaderRe 解析 # 首个 key: 头（识别行类型用）。key 允许 @（User@Host）。
var tidbHeaderRe = regexp.MustCompile(`^#\s*([\w@]+):\s*(.*)$`)

// tidbTokenKVRe 提取 # 头行内的 token 化 key: value 对。value 支持：
// 带引号的含空格值（"512 KiB"）、数字/小数/负号、裸词；引号值优先匹配。
var tidbTokenKVRe = regexp.MustCompile(`([A-Za-z_]\w*):\s*(?:"([^"]*)"|([^\s#]+))`)

// tidbKeys 允许输出的键（键名 = tidb_slow_query 列名；其余头字段无对应列，
// 忽略并注释于此：Wait_time/Request_count/Total_rows/Stats/Index_names/
// Plan_digest/Num_cop_tasks/Cop_*/Rocksdb_*/Wait_TS/Prewrite_time/
// Exec_retry_* 等暂不落库）。
var tidbKeys = map[string]bool{
	"query_time": true, "cop_time": true, "parse_time": true, "compile_time": true,
	"optimize_time": true, "process_time": true, "backoff_time": true,
	"mem_max": true, "disk_max": true, "total_keys": true, "process_keys": true,
	"return_rows": true, "scan_rows": true, "digest": true, "conn_id": true,
	"txn_start_ts": true, "succ": true, "is_internal": true,
}

// tidbRecord TiDB 格式的记录中间态。
type tidbRecord struct {
	timeRaw  string
	fields   map[string]string // 归一化键 → 原值
	user     string
	host     string
	db       string
	plan     []string // # Plan: 体
	inPlan   bool
	sqlOn    bool // SQL 收集已开始（头行结束）
	sqlLines []string
}

// flattenTiDB TiDB 格式单行化主流程。
//
// 记录边界：# Time: / # Query_time: 起新记录；头行区结束后的第一个非 use
// 行为 SQL 开始；# Plan: 体为到下一个 # 头之间的缩进行。
func flattenTiDB(content string, opts Options) ([]string, int) {
	var lines []string
	skipped := 0
	var rec *tidbRecord

	newRec := func() *tidbRecord {
		return &tidbRecord{fields: make(map[string]string)}
	}

	flush := func() {
		if rec == nil {
			return
		}
		line, ok := buildTiDBLine(rec, opts)
		if !ok {
			skipped++
		} else {
			lines = append(lines, line)
		}
		rec = nil
	}

	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimSpace(line)

		switch {
		case trimmed == "":
			flush() // TiDB 每条记录后有空行
		case strings.HasPrefix(trimmed, "#"):
			// 记录边界：SQL 收集已开始后再遇 # 头（无空行分隔的记录边界），
			// 收束当前记录起新记录（对齐 MySQL 分支的边界语义）；
			// 否则属于当前记录头（Time/Query_time 等的常规顺序）
			if rec != nil && rec.sqlOn {
				flush()
				rec = newRec()
			} else if rec == nil {
				rec = newRec()
			}
			rec.inPlan = false
			applyTiDBHeader(rec, trimmed)
		case rec != nil && rec.inPlan:
			rec.plan = append(rec.plan, line) // Plan 体保留缩进
		case useDBRe.MatchString(trimmed):
			if rec == nil {
				continue
			}
			rec.db = trimUseDB(trimmed)
		default:
			if rec == nil {
				continue
			}
			rec.sqlOn = true
			rec.inPlan = false
			rec.sqlLines = append(rec.sqlLines, line)
		}
	}
	flush()
	return lines, skipped
}

// applyTiDBHeader 解析 TiDB # 头行。TiDB 会在一行内打包多个 key: value 对
// （如 "# Process_time: 0.1 Wait_time: 0.02 Total_keys: 100"），且部分值
// 带引号（Mem_max: "512 KiB"）：按 token 化 key: value 对逐个提取；Plan/
// Plan_digest/User@Host 特判。
func applyTiDBHeader(rec *tidbRecord, line string) {
	m := tidbHeaderRe.FindStringSubmatch(line)
	if m == nil {
		return
	}
	first, rest := strings.ToLower(m[1]), m[2]
	switch first {
	case "time":
		rec.timeRaw = strings.TrimSpace(rest) // 记录时间源（头行常规顺序）
		return
	case "plan":
		rec.inPlan = true // 体行由主循环收集
		return
	case "plan_digest":
		return // 无对应列
	case "user@host":
		rec.user, rec.host = parseTiDBUserHost(rest)
		return
	}
	for _, kv := range tidbTokenKVRe.FindAllStringSubmatch(line, -1) {
		k := strings.ToLower(kv[1])
		if !tidbKeys[k] {
			continue
		}
		// 带引号值取组 2，裸 token 取组 3
		v := kv[2]
		if v == "" {
			v = kv[3]
		}
		rec.fields[k] = v
	}
}

// parseTiDBUserHost 解析 TiDB User@Host 值。v4+ 格式为 user%host:port；
// 兼容 MySQL 风格 user[user] @ host [ip]（跨版本容错）。
func parseTiDBUserHost(val string) (user, host string) {
	val = strings.TrimSpace(val)
	if strings.Contains(val, "%") {
		parts := strings.SplitN(val, "%", 2)
		user = parts[0]
		host = parts[1]
		// 剥掉 :port（host 后跟端口数字）
		if i := strings.LastIndex(host, ":"); i > 0 && isDigits(host[i+1:]) {
			host = host[:i]
		}
		return user, host
	}
	if m := mysqlUserHostRe.FindStringSubmatch("# User@Host: " + val); m != nil {
		user = m[1]
		if m[4] != "" {
			host = m[4]
		} else {
			host = m[3]
		}
	}
	return user, host
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// buildTiDBLine 组装单行输出（字段固定顺序，键名 = tidb_slow_query 列名）。
func buildTiDBLine(rec *tidbRecord, opts Options) (string, bool) {
	tm, ok := normalizeTime(rec.timeRaw)
	query := strings.Join(rec.sqlLines, "\n")
	if !ok || query == "" {
		return "", false
	}
	if rec.fields["query_time"] == "" {
		return "", false
	}
	f := func(k string) string {
		if v := rec.fields[k]; v != "" {
			return v
		}
		return "0"
	}
	// mem_max/disk_max 可能带单位（"512 KiB"），统一换算字节；失败按 0 占位
	memMax := "0"
	if v, ok := normalizeBytes(rec.fields["mem_max"]); ok {
		memMax = strconv.FormatUint(v, 10)
	}
	diskMax := "0"
	if v, ok := normalizeBytes(rec.fields["disk_max"]); ok {
		diskMax = strconv.FormatUint(v, 10)
	}
	succ := rec.fields["succ"]
	switch succ {
	case "true", "1":
		succ = "1"
	case "false", "0":
		succ = "0"
	default:
		succ = "1" // 列 DEFAULT 1：缺失按成功记录处理
	}
	isInternal := rec.fields["is_internal"]
	switch isInternal {
	case "true", "1":
		isInternal = "1"
	default:
		isInternal = "0"
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "instance_id=%d ts=%s query_time=%s cop_time=%s parse_time=%s compile_time=%s optimize_time=%s process_time=%s backoff_time=%s mem_max=%s disk_max=%s total_keys=%s process_keys=%s return_rows=%s scan_rows=%s digest=%s conn_id=%s txn_start_ts=%s user=%s host=%s db=%s succ=%s is_internal=%s plan=%s query=%s",
		opts.InstanceID,
		quoteValue(tm.In(time.Local).Format(tsLayout)),
		f("query_time"), f("cop_time"), f("parse_time"), f("compile_time"),
		f("optimize_time"), f("process_time"), f("backoff_time"),
		memMax, diskMax,
		f("total_keys"), f("process_keys"), f("return_rows"), f("scan_rows"),
		quoteValue(rec.fields["digest"]),
		f("conn_id"),
		quoteValue(rec.fields["txn_start_ts"]),
		quoteValue(rec.user), quoteValue(rec.host), quoteValue(rec.db),
		succ, isInternal,
		quoteValue(strings.Join(rec.plan, "\n")),
		quoteValue(query))
	return sb.String(), true
}
