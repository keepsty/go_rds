package shim

import (
	"strings"
	"testing"
	"time"

	"github.com/keepsty/go_rds/pkg/query"
)

// mustParse 用 RFC3339 构造基准时刻（测试内统一用本机时区换算期望值，
// 不硬编码时区，保证用例在任何 TZ 下成立）。
func mustParse(t *testing.T, s string) time.Time {
	t.Helper()
	tm, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return tm
}

// localTS 期望的 ts 字段值：UTC/带时区时刻转本机时区并截断到秒。
func localTS(t *testing.T, s string) string {
	t.Helper()
	return mustParse(t, s).In(time.Local).Format("2006-01-02 15:04:05")
}

// --- 转义 ---

func TestEscapeValue(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain", "plain"},
		{`a"b`, `a\"b`},      // 双引号
		{`a\b`, `a\\b`},      // 反斜杠
		{"a\nb", `a\nb`},     // 换行（MySQL 慢日志约定：字面 \n）
		{"a\r\nb", `a\r\nb`}, // 回车
		{"a\tb", `a\tb`},     // 制表符
		{`a\` + "\n" + `"b`, `a\\\n\"b`},
	}
	for _, c := range cases {
		if got := escapeValue(c.in); got != c.want {
			t.Errorf("escapeValue(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// --- MySQL 格式解析 ---

func TestFlattenMySQLSample(t *testing.T) {
	content := `# Time: 2026-12-19T01:39:58.605175Z
# User@Host: root[root] @  [172.17.0.1]  Id:  1298
# Query_time: 0.502470  Lock_time: 0.000000 Rows_sent: 1  Rows_examined: 1
SET timestamp=1797644398;
SELECT SLEEP(0.5);
# Time: 2026-12-19T01:39:58.920827Z
# User@Host: root[root] @  [172.17.0.1]  Id:  1298
# Query_time: 0.301413  Lock_time: 0.000000 Rows_sent: 1  Rows_examined: 1
SET timestamp=1797644398;
SELECT SLEEP(0.3);
`
	lines, skipped := Flatten(content, Options{Format: FormatMySQL, InstanceID: 7})
	if skipped != 0 {
		t.Errorf("skipped = %d, want 0", skipped)
	}
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2", len(lines))
	}
	l := lines[0]
	if !strings.HasPrefix(l, `instance_id=7 ts="`) {
		t.Errorf("line missing instance_id/ts prefix: %s", l)
	}
	for _, frag := range []string{
		`ts="` + localTS(t, "2026-12-19T01:39:58.605175Z") + `"`,
		"query_time=0.502470",
		"lock_time=0.000000",
		"rows_sent=1",
		"rows_examined=1",
		`user="root"`,
		`client="172.17.0.1"`,
		"connection_id=1298",
		`normalized_query="` + query.Fingerprint("SELECT SLEEP(0.5);") + `"`,
		`query="SELECT SLEEP(0.5);"`,
	} {
		if !strings.Contains(l, frag) {
			t.Errorf("line missing %s:\n%s", frag, l)
		}
	}
	// normalized_query 必须与 GoRDS 采集侧指纹同口径（pkg/query.Fingerprint，
	// 保留分号；与 DV1 clicktail mysql parser 的剥离口径略有差异，
	// 不影响分组语义——指纹一致性以同口径为准）
	if !strings.Contains(l, `normalized_query="select sleep(?);"`) {
		t.Errorf("normalized_query fingerprint mismatch:\n%s", l)
	}
	// 时间不含 T/小数秒（DV1 教训：DateTime 列截断秒内部分）
	if strings.Contains(l, "T01") || strings.Contains(l, ".605175") {
		t.Errorf("ts must be truncated to second format: %s", l)
	}
}

func TestFlattenMySQLZeroDefaults(t *testing.T) {
	// 头行缺 Rows_sent/Rows_examined/Id 时数值键补 0 兜底
	// （固定字段顺序正则一次匹配；空值进 UInt32 列会被 libclick 静默丢批）
	content := `# Time: 2026-12-19T01:00:00Z
# User@Host: root[root] @  [10.0.0.1]
# Query_time: 0.9
SELECT 1;
`
	lines, skipped := Flatten(content, Options{Format: FormatMySQL, InstanceID: 3})
	if skipped != 0 || len(lines) != 1 {
		t.Fatalf("lines = %d skipped = %d, want 1/0", len(lines), skipped)
	}
	l := lines[0]
	for _, frag := range []string{
		"lock_time=0", "rows_sent=0", "rows_examined=0",
		"connection_id=0", "query_cache_hit=0",
	} {
		if !strings.Contains(l, frag) {
			t.Errorf("zero default missing %s:\n%s", frag, l)
		}
	}
}

func TestFlattenMySQLMultiLineSQLEscaping(t *testing.T) {
	content := `# Time: 2026-12-19T01:00:00Z
# User@Host: app[app] @ web1 [10.0.0.2]  Id:  42  QC_hit: No
# Query_time: 1.5  Lock_time: 0.1 Rows_sent: 2  Rows_examined: 100
SET timestamp=1797644400;
use orders;
SELECT "a\"b"
  FROM t WHERE x = 'y\nz' AND c LIKE '%\\_%';
`
	lines, skipped := Flatten(content, Options{Format: FormatMySQL, InstanceID: 1})
	if skipped != 0 || len(lines) != 1 {
		t.Fatalf("lines = %d skipped = %d, want 1/0", len(lines), skipped)
	}
	l := lines[0]
	// 多行 SQL 单行化：真实换行必须转成字面 \n（保证输出为单行）
	if strings.Count(l, "\n") != 0 {
		t.Errorf("output must be single line:\n%s", l)
	}
	// use db → schema 列
	if !strings.Contains(l, `schema="orders"`) {
		t.Errorf("missing schema from `use db;`: %s", l)
	}
	// 引号/反斜杠转义：原文 `SELECT "a\"b"` / `'y\nz'` / `'%\\_%'`
	if !strings.Contains(l, `query="SELECT \"a\\\"b\"\n  FROM t WHERE x = 'y\\nz' AND c LIKE '%\\\\_%';"`) {
		t.Errorf("query escaping mismatch:\n%s", l)
	}
	if !strings.Contains(l, "query_cache_hit=0") {
		t.Errorf("QC_hit No → 0: %s", l)
	}
}

func TestFlattenMySQLFallbackSETTimestamp(t *testing.T) {
	// MySQL 8 同秒后续记录省略 # Time，SET timestamp 兜底
	content := `# User@Host: root[root] @  [172.17.0.1]  Id:  9
# Query_time: 0.2  Lock_time: 0 Rows_sent: 0  Rows_examined: 0
SET timestamp=1797644400;
SELECT 2;
`
	lines, skipped := Flatten(content, Options{Format: FormatMySQL, InstanceID: 1})
	if skipped != 0 || len(lines) != 1 {
		t.Fatalf("lines = %d skipped = %d, want 1/0", len(lines), skipped)
	}
	wantTS := time.Unix(1797644400, 0).Format("2006-01-02 15:04:05")
	if !strings.Contains(lines[0], `ts="`+wantTS+`"`) {
		t.Errorf("SET timestamp fallback missing: %s", lines[0])
	}
}

func TestFlattenMySQLSkipWithoutTime(t *testing.T) {
	content := `# Query_time: 0.2  Lock_time: 0 Rows_sent: 0  Rows_examined: 0
SELECT 1;
`
	_, skipped := Flatten(content, Options{Format: FormatMySQL, InstanceID: 1})
	if skipped != 1 {
		t.Errorf("skipped = %d, want 1（无时间可定位的记录必须跳过而非让 CH 拒收）", skipped)
	}
}

func TestFlattenDorisUsesMySQLBranch(t *testing.T) {
	content := `# Time: 2026-12-19T01:00:00Z
# User@Host: root[root] @  [10.0.0.9]  Id:  3
# Query_time: 0.9  Lock_time: 0 Rows_sent: 1  Rows_examined: 10
SELECT 1;
`
	linesM, _ := Flatten(content, Options{Format: FormatMySQL, InstanceID: 2})
	linesD, _ := Flatten(content, Options{Format: FormatDoris, InstanceID: 2})
	if len(linesM) != 1 || len(linesD) != 1 {
		t.Fatalf("lines = %d/%d, want 1/1", len(linesM), len(linesD))
	}
	if linesM[0] != linesD[0] {
		t.Errorf("doris must take mysql branch:\nmysql : %s\ndoris : %s", linesM[0], linesD[0])
	}
}

// --- TiDB 格式解析 ---

func TestFlattenTiDBSample(t *testing.T) {
	content := `# Time: 2026-12-19T09:39:15.506505+08:00
# Query_time: 1.3 Parse_time: 0.01 Compile_time: 0.05 Optimize_time: 0.002
# Process_time: 0.1 Wait_time: 0.02 Backoff_time: 0.03 Request_count: 1 Total_keys: 100 Process_keys: 90
# Cop_time: 0.2
# Mem_max: "512 KiB" Disk_max: 4096
# Txn_start_ts: 422718806510222336
# User@Host: root%10.1.1.1:4000
# Conn_ID: 42
# Digest: 05c1a0bfcb4d6d18b803b8b90f6f8dcb
# Succ: false
# Is_internal: false
use test;
SELECT * FROM t1 WHERE id = 1
  AND name = 'abc';
`
	lines, skipped := Flatten(content, Options{Format: FormatTiDB, InstanceID: 11})
	if skipped != 0 || len(lines) != 1 {
		t.Fatalf("lines = %d skipped = %d, want 1/0", len(lines), skipped)
	}
	l := lines[0]
	for _, frag := range []string{
		`instance_id=11`,
		`ts="` + localTS(t, "2026-12-19T09:39:15.506505+08:00") + `"`,
		"query_time=1.3",
		"parse_time=0.01",
		"compile_time=0.05",
		"optimize_time=0.002",
		"process_time=0.1",
		"backoff_time=0.03",
		// Mem_max 带单位字符串 → 换算字节；Disk_max 纯数字直取
		"mem_max=524288",
		"disk_max=4096",
		"total_keys=100",
		"process_keys=90",
		"cop_time=0.2",
		`digest="05c1a0bfcb4d6d18b803b8b90f6f8dcb"`,
		"conn_id=42",
		`txn_start_ts="422718806510222336"`,
		`user="root"`,
		// % 格式 User@Host：host 剥掉 :port
		`host="10.1.1.1"`,
		`db="test"`,
		"succ=0",
		"is_internal=0",
		`query="SELECT * FROM t1 WHERE id = 1\n  AND name = 'abc';"`,
	} {
		if !strings.Contains(l, frag) {
			t.Errorf("line missing %s:\n%s", frag, l)
		}
	}
	// 无 Plan 头 → plan 为空串占位（保证固定字段顺序的正则可锚定）
	if !strings.Contains(l, `plan="" query="`) {
		t.Errorf("plan placeholder missing:\n%s", l)
	}
}

func TestFlattenTiDBPlanAndMultiLineSQL(t *testing.T) {
	content := `# Time: 2026-12-19T09:00:00+08:00
# Query_time: 2.0
# Plan:
    id          task    estRows
    TableRead   root    10
      Scan      cop     10
# Plan_digest: deadbeef
# Digest: aa11
# Succ: true
SELECT a,
       b FROM t;
`
	lines, skipped := Flatten(content, Options{Format: FormatTiDB, InstanceID: 1})
	if skipped != 0 || len(lines) != 1 {
		t.Fatalf("lines = %d skipped = %d, want 1/0", len(lines), skipped)
	}
	l := lines[0]
	// Plan 体（# Plan: 到下一个 # 头之间的缩进行）整体入 plan，含换行转义；
	// 缩进保留（执行计划树形结构有语义）
	if !strings.Contains(l, `plan="    id          task    estRows\n    TableRead   root    10\n      Scan      cop     10"`) {
		t.Errorf("plan body capture mismatch:\n%s", l)
	}
	// Plan_digest 不入 plan 字段（无对应列，忽略）
	if strings.Contains(l, "deadbeef") {
		t.Errorf("plan_digest must be dropped:\n%s", l)
	}
	if !strings.Contains(l, `query="SELECT a,\n       b FROM t;"`) {
		t.Errorf("query capture mismatch:\n%s", l)
	}
	if !strings.Contains(l, "succ=1") {
		t.Errorf("succ true → 1: %s", l)
	}
}

func TestFlattenTiDBSkipWithoutTime(t *testing.T) {
	content := `# Query_time: 1.0
# Digest: bb22
SELECT 1;
`
	_, skipped := Flatten(content, Options{Format: FormatTiDB, InstanceID: 1})
	if skipped != 1 {
		t.Errorf("skipped = %d, want 1", skipped)
	}
}

func TestFlattenTiDBNoBlankLineBoundary(t *testing.T) {
	// 记录间无空行分隔：SQL 收集后再遇 # Time: 必须收束当前记录
	// （对齐 MySQL 分支边界语义，防止第二条记录的 SQL 并入第一条）
	content := `# Time: 2026-12-19T09:00:00+08:00
# Query_time: 1.0
# Digest: aa11
SELECT 1;
# Time: 2026-12-19T09:05:00+08:00
# Query_time: 2.0
# Digest: bb22
SELECT 2;
`
	lines, skipped := Flatten(content, Options{Format: FormatTiDB, InstanceID: 1})
	if skipped != 0 || len(lines) != 2 {
		t.Fatalf("lines = %d skipped = %d, want 2/0", len(lines), skipped)
	}
	if !strings.Contains(lines[0], `query="SELECT 1;"`) || !strings.Contains(lines[0], `digest="aa11"`) {
		t.Errorf("record 1 mismatch:\n%s", lines[0])
	}
	if !strings.Contains(lines[1], `query="SELECT 2;"`) || !strings.Contains(lines[1], `digest="bb22"`) {
		t.Errorf("record 2 mismatch:\n%s", lines[1])
	}
}

func TestFlattenEmptyInput(t *testing.T) {
	lines, skipped := Flatten("", Options{Format: FormatMySQL, InstanceID: 1})
	if len(lines) != 0 || skipped != 0 {
		t.Errorf("empty input → lines=%d skipped=%d, want 0/0", len(lines), skipped)
	}
}

func TestFlattenUnknownFormat(t *testing.T) {
	_, skipped := Flatten("x", Options{Format: "bogus", InstanceID: 1})
	if skipped != 1 {
		t.Errorf("unknown format must skip all input, skipped = %d, want 1", skipped)
	}
}
