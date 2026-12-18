package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFilterParseValid(t *testing.T) {
	form := &GetRecordsForm{
		Start: "2026-12-01 00:00:00",
		End:   "2026-12-19 23:59:59",
	}
	f, err := form.Filter()
	require.NoError(t, err)
	require.NotNil(t, f.Start)
	require.NotNil(t, f.End)
	assert.Equal(t, "2026-12-01 00:00:00", f.Start.Format("2006-01-02 15:04:05"))
	assert.Equal(t, "2026-12-19 23:59:59", f.End.Format("2006-01-02 15:04:05"))
}

func TestFilterParseRFC3339(t *testing.T) {
	form := &GetRecordsForm{Start: "2026-12-19T10:00:00+08:00"}
	f, err := form.Filter()
	require.NoError(t, err)
	// RFC3339 带显式时区：保留输入的 +08:00 偏移与本地时刻。
	assert.Equal(t, "10:00:00", f.Start.Format("15:04:05"))
	assert.Equal(t, "+08:00", f.Start.Format("-07:00"))
}

func TestFilterEmptyWindow(t *testing.T) {
	form := &GetRecordsForm{}
	f, err := form.Filter()
	require.NoError(t, err)
	assert.Nil(t, f.Start)
	assert.Nil(t, f.End)
}

func TestFilterInvalidTime(t *testing.T) {
	for _, bad := range []string{"1970-01", "not-a-time", "2026/12/01 00:00:00"} {
		form := &GetRecordsForm{Start: bad}
		_, err := form.Filter()
		assert.Error(t, err, "start=%q 应解析失败", bad)
	}
	form := &GetRecordsForm{End: "not-a-time"}
	_, err := form.Filter()
	assert.Error(t, err)
}

func TestFilterStartAfterEnd(t *testing.T) {
	form := &GetRecordsForm{
		Start: "2026-12-19 00:00:00",
		End:   "2026-12-01 00:00:00",
	}
	_, err := form.Filter()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "开始时间晚于结束时间")
}

func TestTopNOrDefault(t *testing.T) {
	assert.Equal(t, 10, (&GetSummaryForm{}).TopNOrDefault())
	assert.Equal(t, 5, (&GetSummaryForm{TopN: 5}).TopNOrDefault())
	assert.Equal(t, 100, (&GetSummaryForm{TopN: 999}).TopNOrDefault())
	assert.Equal(t, 10, (&GetSummaryForm{TopN: -1}).TopNOrDefault())
}
