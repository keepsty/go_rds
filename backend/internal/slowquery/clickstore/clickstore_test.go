package clickstore

import (
	"strings"
	"testing"
	"time"
)

// testDB 单测库名（SQL 构造断言与 Options.Database 同源注入）。
const testDB = "gorods_slowquery"

// --- 表路由 ---

func TestTableForDBType(t *testing.T) {
	cases := []struct {
		dbType string
		want   string
	}{
		{"mysql", mysqlTable},
		{"MySQL", mysqlTable},
		{"doris", mysqlTable},
		{"Doris", mysqlTable},
		{"tidb", tidbTable},
		{"TiDB", tidbTable},
	}
	for _, c := range cases {
		got, err := tableForDBType(c.dbType)
		if err != nil || got != c.want {
			t.Errorf("tableForDBType(%q) = %q, %v; want %q, nil", c.dbType, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "redis", "clickhouse", "bogus"} {
		if _, err := tableForDBType(bad); err == nil {
			t.Errorf("tableForDBType(%q) must fail（redis 退回 MySQL store 由 api 层路由）", bad)
		}
	}
}

// --- 查询 SQL 构造（FINAL 语义 + 参数化绑定） ---

func TestBuildListSQL(t *testing.T) {
	start := time.Date(2026, 12, 19, 0, 0, 0, 0, time.Local)
	end := start.Add(2 * time.Hour)
	sql, args := buildListSQL(testDB, mysqlTable, &RecordQuery{
		Start: start, End: end,
		MinQueryTimeUS: 500000,
		Keyword:        "SELECT",
		Page:           2, PageSize: 20,
	})
	if !strings.Contains(sql, "FROM gorods_slowquery.mysql_slow_log FINAL") &&
		!strings.Contains(sql, mysqlTable+" FINAL") {
		t.Errorf("list SQL must use FINAL: %s", sql)
	}
	if !strings.Contains(sql, "ORDER BY _time DESC") {
		t.Errorf("list SQL must order by _time DESC: %s", sql)
	}
	if !strings.Contains(sql, "LIMIT ? OFFSET ?") {
		t.Errorf("list SQL must be parameterized limit/offset: %s", sql)
	}
	// keyword 走 LIKE 参数绑定（24h 强制校验在 api 层，此处只保证不拼原文）
	if !strings.Contains(sql, "query LIKE ?") {
		t.Errorf("keyword must bind as LIKE param: %s", sql)
	}
	if !strings.Contains(sql, "query_time >= ?") {
		t.Errorf("min_query_time_us must bind: %s", sql)
	}
	// 时区无关：时间以 epoch 绑定（CH 服务器时区与客户端不一致时不漂移）
	found := false
	for _, a := range args {
		if n, ok := a.(int64); ok && n == start.Unix() {
			found = true
		}
	}
	if !found {
		t.Errorf("start time bound as epoch: %v", args)
	}
}

func TestBuildDetailSQL(t *testing.T) {
	sql, args := buildDetailSQL(testDB, tidbTable, "2026-12-19 09:00:00",
		"05c1a0bfcb4d6d18b803b8b90f6f8dcb", "abc123")
	if !strings.Contains(sql, tidbTable+" FINAL") {
		t.Errorf("detail SQL must use FINAL: %s", sql)
	}
	if !strings.Contains(sql, "digest = ?") || !strings.Contains(sql, queryHashExpr+" = ?") {
		t.Errorf("detail SQL must locate by digest + query_hash: %s", sql)
	}
	if len(args) != 3 {
		t.Errorf("detail args = %v, want 3 binds", args)
	}
}

func TestBuildTopDigestsSQL(t *testing.T) {
	start := time.Date(2026, 12, 19, 0, 0, 0, 0, time.Local)
	end := start.Add(24 * time.Hour)
	q := &TopQuery{
		Start: start, End: end,
		Metric:   "total_time",
		MinCount: 5,
		Limit:    20,
	}
	sql, args := buildTopSQL(testDB, tidbTable, q)
	if !strings.Contains(sql, tidbTable+" FINAL") {
		t.Errorf("top SQL must use FINAL: %s", sql)
	}
	// 耗时占比 timeShare = sum(query_time) / 全窗总耗时（子查询）
	if !strings.Contains(sql, "time_share") || !strings.Contains(sql, "SUM(query_time)") {
		t.Errorf("top SQL must compute time_share: %s", sql)
	}
	// excluded_count：digest 空行数（无法聚合指纹的行，单独总量查询口径）
	totSQL, totArgs := buildTopTotalsSQL(testDB, tidbTable, q)
	if !strings.Contains(totSQL, "excluded_count") || !strings.Contains(totSQL, "countIf(") {
		t.Errorf("top totals SQL must report excluded_count: %s", totSQL)
	}
	if len(totArgs) == 0 {
		t.Errorf("top totals SQL args empty")
	}
	if !strings.Contains(sql, "HAVING count() >= ?") {
		t.Errorf("top SQL min_count via HAVING bind: %s", sql)
	}
	if !strings.Contains(sql, "LIMIT ?") {
		t.Errorf("top SQL LIMIT bind: %s", sql)
	}
	if len(args) == 0 {
		t.Errorf("top SQL args empty")
	}
}

func TestBuildTrendSQL(t *testing.T) {
	start := time.Date(2026, 12, 19, 0, 0, 0, 0, time.Local)
	end := start.Add(3 * time.Hour)
	sql, args := buildTrendSQL(testDB, mysqlTable, start, end, 60, nil)
	if !strings.Contains(sql, mysqlTable+" FINAL") {
		t.Errorf("trend SQL must use FINAL: %s", sql)
	}
	if !strings.Contains(sql, "toStartOfMinute(_time)") {
		t.Errorf("60s granularity must bucket by minute: %s", sql)
	}
	if !strings.Contains(sql, "quantile(0.95)(toFloat64(query_time))") {
		t.Errorf("trend SQL must include p95 quantile: %s", sql)
	}
	if len(args) != 2 {
		t.Errorf("trend args = %v, want 2 binds", args)
	}

	sql3600, _ := buildTrendSQL(testDB, mysqlTable, start, end, 3600, nil)
	if !strings.Contains(sql3600, "toStartOfHour(_time)") {
		t.Errorf("3600s granularity must bucket by hour: %s", sql3600)
	}
	sqlDay, _ := buildTrendSQL(testDB, mysqlTable, start, end, 86400, nil)
	if !strings.Contains(sqlDay, "toStartOfDay(_time)") {
		t.Errorf("86400s granularity must bucket by day: %s", sqlDay)
	}
}

func TestTrendGranularity(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want int
	}{
		{30 * time.Minute, 60},
		{6 * time.Hour, 60},
		{6*time.Hour + time.Second, 3600},
		{24 * time.Hour, 3600},
		{7 * 24 * time.Hour, 3600},
		{7*24*time.Hour + time.Second, 86400},
		{30 * 24 * time.Hour, 86400},
	}
	for _, c := range cases {
		if got := TrendGranularity(c.d); got != c.want {
			t.Errorf("TrendGranularity(%v) = %d, want %d", c.d, got, c.want)
		}
	}
}

func TestCollectStatusSQL(t *testing.T) {
	sql := buildCollectStatusSQL(testDB, mysqlTable)
	if !strings.Contains(sql, "max(_time)") || !strings.Contains(sql, "instance_id") {
		t.Errorf("collect status must group event stats by instance_id: %s", sql)
	}
	lw := buildLastWriteSQL()
	if !strings.Contains(lw, "system.parts") || !strings.Contains(lw, "max(modification_time)") {
		t.Errorf("collect status must read system.parts modification_time: %s", lw)
	}
}

// --- instance_ids 集群过滤（数字白名单化：parse 后 uint 切片 + 参数化占位符） ---

func TestBuildListSQLInstanceIDs(t *testing.T) {
	start := time.Date(2026, 12, 19, 0, 0, 0, 0, time.Local)
	end := start.Add(2 * time.Hour)

	// 多实例：IN 占位符逐位绑定，值不出现在 SQL 文本里
	sql, args := buildListSQL(testDB, mysqlTable, &RecordQuery{
		Start: start, End: end,
		InstanceIDs: []uint32{1, 3, 7},
		Page:        1, PageSize: 20,
	})
	if !strings.Contains(sql, "instance_id IN (?, ?, ?)") {
		t.Errorf("instance_ids must build parameterized IN placeholders: %s", sql)
	}
	if strings.Contains(sql, "instance_id IN (1, 3, 7)") {
		t.Errorf("instance_ids values must never be concatenated into SQL: %s", sql)
	}
	bound := 0
	for _, a := range args {
		if id, ok := a.(uint32); ok && (id == 1 || id == 3 || id == 7) {
			bound++
		}
	}
	if bound != 3 {
		t.Errorf("instance_ids must bind 3 args, got %d: %v", bound, args)
	}

	// 单实例
	sql1, args1 := buildListSQL(testDB, tidbTable, &RecordQuery{
		Start: start, End: end, InstanceIDs: []uint32{42},
	})
	if !strings.Contains(sql1, "instance_id IN (?)") {
		t.Errorf("single instance_ids must build one placeholder: %s", sql1)
	}
	found42 := false
	for _, a := range args1 {
		if id, ok := a.(uint32); ok && id == 42 {
			found42 = true
		}
	}
	if !found42 {
		t.Errorf("single instance_id must bind 42: %v", args1)
	}

	// 空参不过滤（全局视图）
	sqlEmpty, _ := buildListSQL(testDB, mysqlTable, &RecordQuery{Start: start, End: end})
	if strings.Contains(sqlEmpty, "instance_id IN") {
		t.Errorf("empty instance_ids must not filter: %s", sqlEmpty)
	}
}

func TestBuildTopSQLInstanceIDs(t *testing.T) {
	start := time.Date(2026, 12, 19, 0, 0, 0, 0, time.Local)
	end := start.Add(24 * time.Hour)
	q := &TopQuery{
		Start: start, End: end,
		Metric:      "total_time",
		MinCount:    1,
		Limit:       20,
		InstanceIDs: []uint32{5, 9},
	}
	sql, args := buildTopSQL(testDB, mysqlTable, q)
	// 内层聚合与占比分母子查询两处都要过滤（同一实例集合内归一）
	if got := strings.Count(sql, "instance_id IN (?, ?)"); got != 2 {
		t.Errorf("top SQL must filter instance_ids in both inner query and share denominator, got %d: %s", got, sql)
	}
	bound := 0
	for _, a := range args {
		if id, ok := a.(uint32); ok && (id == 5 || id == 9) {
			bound++
		}
	}
	if bound != 4 {
		t.Errorf("top SQL must bind instance_ids twice (denominator + inner), got %d: %v", bound, args)
	}

	// 总量/排除数同口径过滤
	totSQL, totArgs := buildTopTotalsSQL(testDB, mysqlTable, q)
	if !strings.Contains(totSQL, "instance_id IN (?, ?)") {
		t.Errorf("top totals SQL must filter instance_ids: %s", totSQL)
	}
	bound = 0
	for _, a := range totArgs {
		if id, ok := a.(uint32); ok && (id == 5 || id == 9) {
			bound++
		}
	}
	if bound != 2 {
		t.Errorf("top totals SQL must bind 2 instance_ids: %v", totArgs)
	}
}

func TestBuildTrendSQLInstanceIDs(t *testing.T) {
	start := time.Date(2026, 12, 19, 0, 0, 0, 0, time.Local)
	end := start.Add(3 * time.Hour)

	sql, args := buildTrendSQL(testDB, mysqlTable, start, end, 60, []uint32{11, 22})
	if !strings.Contains(sql, "instance_id IN (?, ?)") {
		t.Errorf("trend SQL must filter instance_ids: %s", sql)
	}
	bound := 0
	for _, a := range args {
		if id, ok := a.(uint32); ok && (id == 11 || id == 22) {
			bound++
		}
	}
	if bound != 2 {
		t.Errorf("trend args must bind 2 instance_ids: %v", args)
	}

	sqlEmpty, argsEmpty := buildTrendSQL(testDB, mysqlTable, start, end, 3600, nil)
	if strings.Contains(sqlEmpty, "instance_id IN") {
		t.Errorf("empty instance_ids must not filter: %s", sqlEmpty)
	}
	if len(argsEmpty) != 2 {
		t.Errorf("empty instance_ids trend must keep 2 time binds: %v", argsEmpty)
	}
}

func TestInstanceIDCond(t *testing.T) {
	cond, args := instanceIDCond(nil)
	if cond != "" || args != nil {
		t.Errorf("nil instance_ids must yield empty cond, got %q %v", cond, args)
	}
	cond, args = instanceIDCond([]uint32{2})
	if cond != "instance_id IN (?)" || len(args) != 1 || args[0].(uint32) != 2 {
		t.Errorf("single instance cond mismatch: %q %v", cond, args)
	}
	cond, args = instanceIDCond([]uint32{2, 4, 6})
	if cond != "instance_id IN (?, ?, ?)" || len(args) != 3 {
		t.Errorf("multi instance cond mismatch: %q %v", cond, args)
	}
}

// --- 占比/响应计算纯函数 ---

func TestTimeShare(t *testing.T) {
	if got := TimeShare(2.5, 10); got != 0.25 {
		t.Errorf("TimeShare(2.5, 10) = %v, want 0.25", got)
	}
	if got := TimeShare(1, 0); got != 0 {
		t.Errorf("TimeShare(total=0) = %v, want 0", got)
	}
	if got := TimeShare(3, 2); got != 1 {
		t.Errorf("TimeShare(超窗占比钳制) = %v, want 1", got)
	}
}

func TestTimeUS(t *testing.T) {
	if got := timeUS(1.5); got != 1500000 {
		t.Errorf("timeUS(1.5) = %d, want 1500000", got)
	}
	if got := timeUS(0.0000004); got != 0 { // 亚微秒截断不进位
		t.Errorf("timeUS(0.4us) = %d, want 0", got)
	}
}

func TestNormalizeMetric(t *testing.T) {
	for _, m := range []string{"total_time", "count", "avg_time", "max_time"} {
		if _, err := NormalizeMetric(m); err != nil {
			t.Errorf("NormalizeMetric(%q) failed: %v", m, err)
		}
	}
	for _, m := range []string{"", "bogus", "MAX_TIME"} {
		if _, err := NormalizeMetric(m); err == nil {
			t.Errorf("NormalizeMetric(%q) must fail", m)
		}
	}
}

func TestOrderByExpr(t *testing.T) {
	// 外层按内层聚合别名排序（聚合在子查询内以 toFloat64 归一）
	cases := map[string]string{
		"total_time": "total_time DESC",
		"count":      "cnt DESC",
		"avg_time":   "avg_time DESC",
		"max_time":   "max_time DESC",
	}
	for metric, want := range cases {
		got, err := orderByExpr(metric)
		if err != nil || got != want {
			t.Errorf("orderByExpr(%q) = %q, %v; want %q", metric, got, err, want)
		}
	}
}

func TestClampLimit(t *testing.T) {
	if ClampLimit(0) != DefaultTopLimit {
		t.Errorf("ClampLimit(0) = %d, want %d", ClampLimit(0), DefaultTopLimit)
	}
	if ClampLimit(500) != MaxTopLimit {
		t.Errorf("ClampLimit(500) = %d, want %d", ClampLimit(500), MaxTopLimit)
	}
	if ClampLimit(50) != 50 {
		t.Errorf("ClampLimit(50) = %d, want 50", ClampLimit(50))
	}
}

func TestParseCHTime(t *testing.T) {
	tm, err := ParseCHTime("2026-12-19 09:00:00")
	if err != nil || tm.Format(tsLayout) != "2026-12-19 09:00:00" {
		t.Errorf("ParseCHTime roundtrip failed: %v %v", tm, err)
	}
	if _, err := ParseCHTime(""); err == nil {
		t.Errorf("ParseCHTime('') must fail")
	}
	if _, err := ParseCHTime("bogus"); err == nil {
		t.Errorf("ParseCHTime('bogus') must fail")
	}
}
