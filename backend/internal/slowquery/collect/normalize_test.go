package collect

import (
	"strings"
	"testing"
	"time"

	"github.com/keepsty/go_rds/internal/slowquery/models"
	"github.com/keepsty/go_rds/pkg/query"
	"github.com/stretchr/testify/assert"
)

func TestNormalizeFingerprintAlignsWithPkgQuery(t *testing.T) {
	sql := "SELECT * FROM orders WHERE user_id = 123 AND status = 'paid' AND created_at > '2026-01-01'"
	got := Normalize(RawEvent{
		DBType:     "MySQL",
		InstanceID: 1,
		SQLText:    sql,
		QueryStart: time.Unix(1766100000, 0),
		Source:     "performance_schema",
	})

	want := query.Fingerprint(sql)
	assert.Equal(t, want, got.Fingerprint, "指纹必须与直接调用 pkg/query.Fingerprint 一致")

	// 参数化后的同构 SQL 指纹相同（去重能力的基础）。
	same := Normalize(RawEvent{
		InstanceID: 1,
		SQLText:    "SELECT * FROM orders WHERE user_id = 456 AND status = 'failed' AND created_at > '2026-02-01'",
	})
	assert.Equal(t, got.Fingerprint, same.Fingerprint)
}

func TestNormalizeTruncatesSQLBeforeFingerprint(t *testing.T) {
	long := "SELECT * FROM t WHERE id IN (" + strings.Repeat("1,", 9000) + "1)"
	got := Normalize(RawEvent{InstanceID: 1, SQLText: long})

	assert.Len(t, got.SQLText, models.DefaultMaxSQLLen)
	assert.True(t, len(got.SQLText) < len(long))

	// 指纹基于截断后的文本：与对截断文本直接取指纹一致（幂等键稳定性）。
	assert.Equal(t, query.Fingerprint(got.SQLText), got.Fingerprint)
}

func TestNormalizeFirstSeenTSTakesQueryStartSeconds(t *testing.T) {
	ts := time.Unix(1766100000, 500*time.Millisecond.Nanoseconds())
	got := Normalize(RawEvent{InstanceID: 2, SQLText: "SELECT 1", QueryStart: ts})

	assert.Equal(t, int64(1766100000), got.FirstSeenTS, "FirstSeenTS 取 QueryStart 秒级")
	assert.Equal(t, ts, got.QueryStartTS)
}

func TestNormalizePassthroughFields(t *testing.T) {
	got := Normalize(RawEvent{
		DBType:     "Redis",
		InstanceID: 3,
		UserHost:   "app@10.0.0.1",
		DurationUS: 250000,
		ScanRows:   0, // Redis 无 scan 概念，缺失为 0 属合法语义
		ReturnRows: 1,
		ErrMsg:     "OOM command not allowed",
		Source:     "SLOWLOG_GET",
		SourceID:   "42",
	})

	assert.Equal(t, "Redis", got.DBType)
	assert.Equal(t, "app@10.0.0.1", got.UserHost)
	assert.EqualValues(t, 250000, got.DurationUS)
	assert.EqualValues(t, 1, got.ReturnRows)
	assert.Equal(t, "SLOWLOG_GET", got.Source)
	assert.Equal(t, "42", got.SourceID)
}

func TestParseUint64(t *testing.T) {
	cases := []struct {
		in  string
		out uint64
		ok  bool
	}{
		{"", 0, false},   // 缺失（NULL 字符串化）
		{"  ", 0, false}, // 仅空白
		{"1234", 1234, true},
		{" 1234 ", 1234, true},
		{"0", 0, true},    // 真实 0 与缺失可区分：ok=true 且值为 0
		{"0.75", 0, true}, // 小数向下取整（耗时类场景）
		{"-3", 0, false},  // 负数非非法计数语义
		{"12a", 0, false},
		{"1,234", 0, false},
	}
	for _, c := range cases {
		got, ok := ParseUint64(c.in)
		assert.Equal(t, c.ok, ok, "input %q ok", c.in)
		assert.Equal(t, c.out, got, "input %q value", c.in)
	}
}

func TestDurationToUS(t *testing.T) {
	assert.EqualValues(t, 1000, DurationToUS(1e9, "ps"))     // performance_schema TIMER_WAIT
	assert.EqualValues(t, 1500, DurationToUS(1500000, "ns")) // 慢日志微秒前的通用转换
	assert.EqualValues(t, 250, DurationToUS(250, "us"))
	assert.EqualValues(t, 250000, DurationToUS(250, "ms"))
	assert.EqualValues(t, 250000000, DurationToUS(250, "s"))
	assert.EqualValues(t, 500, DurationToUS(500000, "unknown")) // 未知单位按 ns 兜底
}
