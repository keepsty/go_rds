package api

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/keepsty/go_rds/internal/config"
	"github.com/keepsty/go_rds/internal/slowquery/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// newTestDB 每个用例独立的共享内存库，AutoMigrate 后清空保证用例隔离。
func newTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.SlowQuery{}))
	require.NoError(t, db.Exec("DELETE FROM slow_queries").Error)
	return db
}

var seedBase = time.Date(2026, 12, 10, 0, 0, 0, 0, time.Local)

// seedRow 写入一条记录，seq 保证唯一键 (instance_id, fingerprint, first_seen_ts)。
func seedRow(t *testing.T, db *gorm.DB, seq int, mut func(r *models.SlowQuery)) models.SlowQuery {
	t.Helper()
	r := models.SlowQuery{
		InstanceID:   1,
		DBType:       "MySQL",
		DBName:       "order_db",
		Fingerprint:  fmt.Sprintf("SELECT * FROM t%d WHERE id = ?", seq),
		SQLText:      fmt.Sprintf("SELECT * FROM t%d WHERE id = 42", seq),
		UserHost:     "app[10.0.0.1]",
		DurationUS:   1000,
		ScanRows:     100,
		ReturnRows:   10,
		QueryStartTS: seedBase,
		FirstSeenTS:  int64(seedBase.Unix()) + int64(seq),
		Source:       "performance_schema",
		SourceID:     fmt.Sprintf("ev-%d", seq),
		CollectBatch: "batch-test",
	}
	if mut != nil {
		mut(&r)
	}
	require.NoError(t, db.Create(&r).Error)
	return r
}

func TestListRecordsNoFilter(t *testing.T) {
	db := newTestDB(t)
	for i := 1; i <= 5; i++ {
		seedRow(t, db, i, nil)
	}
	list, total, err := ListRecords(db, &GetRecordsForm{})
	require.NoError(t, err)
	assert.Equal(t, int64(5), total)
	assert.Len(t, list, 5)
	assert.NotEmpty(t, list[0].Fingerprint)
	assert.Equal(t, "order_db", list[0].DBName)
}

func TestListRecordsFilterDimensions(t *testing.T) {
	db := newTestDB(t)
	seedRow(t, db, 1, nil) // instance=1 MySQL order_db
	seedRow(t, db, 2, func(r *models.SlowQuery) {
		r.InstanceID = 2
	})
	seedRow(t, db, 3, func(r *models.SlowQuery) {
		r.DBType = "TiDB"
	})
	seedRow(t, db, 4, func(r *models.SlowQuery) {
		r.DBName = "user_db"
	})
	seedRow(t, db, 5, func(r *models.SlowQuery) {
		r.DurationUS = 500000
	})

	cases := []struct {
		name  string
		mut   func(f *GetRecordsForm)
		total int64
	}{
		{"按实例", func(f *GetRecordsForm) { f.InstanceID = 2 }, 1},
		{"按库类型", func(f *GetRecordsForm) { f.DBType = "TiDB" }, 1},
		{"按库名", func(f *GetRecordsForm) { f.DBName = "user_db" }, 1},
		{"按指纹精确匹配", func(f *GetRecordsForm) {
			f.Fingerprint = "SELECT * FROM t1 WHERE id = ?"
		}, 1},
		{"指纹子串不命中", func(f *GetRecordsForm) {
			f.Fingerprint = "SELECT * FROM t"
		}, 0},
		{"最小耗时阈值", func(f *GetRecordsForm) { f.MinDurationUS = 100000 }, 1},
		{"无匹配", func(f *GetRecordsForm) { f.InstanceID = 99 }, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			form := &GetRecordsForm{}
			tc.mut(form)
			_, total, err := ListRecords(db, form)
			require.NoError(t, err)
			assert.Equal(t, tc.total, total)
		})
	}
}

func TestListRecordsTimeWindowBoundary(t *testing.T) {
	db := newTestDB(t)
	// 三条：窗口前 / 窗口内（含端点）/ 窗口后
	seedRow(t, db, 1, func(r *models.SlowQuery) {
		r.QueryStartTS = seedBase.Add(-time.Hour)
	})
	seedRow(t, db, 2, func(r *models.SlowQuery) {
		r.QueryStartTS = seedBase
	})
	inWindow := seedRow(t, db, 3, func(r *models.SlowQuery) {
		r.QueryStartTS = seedBase.Add(time.Hour)
	})
	seedRow(t, db, 4, func(r *models.SlowQuery) {
		r.QueryStartTS = seedBase.Add(24 * time.Hour)
	})

	start := seedBase.Format("2006-01-02 15:04:05")
	end := seedBase.Add(time.Hour).Format("2006-01-02 15:04:05")
	form := &GetRecordsForm{Start: start, End: end}
	list, total, err := ListRecords(db, form)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	// 闭区间边界：两端点时刻的记录都必须命中。
	ids := map[uint64]bool{}
	for _, r := range list {
		ids[r.ID] = true
	}
	assert.True(t, ids[inWindow.ID], "窗口右端点记录必须包含")
}

func TestListRecordsPagination(t *testing.T) {
	db := newTestDB(t)
	for i := 1; i <= 7; i++ {
		// 递增的查询时间保证倒序可断言。
		seedRow(t, db, i, func(r *models.SlowQuery) {
			r.QueryStartTS = seedBase.Add(time.Duration(i) * time.Minute)
		})
	}

	form := &GetRecordsForm{Page: 2, PageSize: 3}
	list, total, err := ListRecords(db, form)
	require.NoError(t, err)
	assert.Equal(t, int64(7), total)
	require.Len(t, list, 3)
	// 按 query_start_ts 倒序：第 2 页首条是全局第 4 新（t4）。
	assert.Equal(t, "SELECT * FROM t4 WHERE id = ?", list[0].Fingerprint)
	for i := 1; i < len(list); i++ {
		assert.Greater(t, list[i-1].QueryStartTS.Unix(), list[i].QueryStartTS.Unix()-1)
	}
}

func TestSummarizeAggregation(t *testing.T) {
	db := newTestDB(t)
	day1 := time.Date(2026, 12, 10, 8, 0, 0, 0, time.Local)
	day2 := time.Date(2026, 12, 11, 9, 30, 0, 0, time.Local)

	// 指纹 A：3 条（day1 两条 3000/1000，day2 一条 5000）
	seedRow(t, db, 1, func(r *models.SlowQuery) {
		r.Fingerprint = "SELECT A"
		r.SQLText = "SELECT A 3000"
		r.DurationUS = 3000
		r.QueryStartTS = day1
	})
	seedRow(t, db, 2, func(r *models.SlowQuery) {
		r.Fingerprint = "SELECT A"
		r.SQLText = "SELECT A 1000"
		r.DurationUS = 1000
		r.QueryStartTS = day1.Add(time.Hour)
	})
	seedRow(t, db, 3, func(r *models.SlowQuery) {
		r.Fingerprint = "SELECT A"
		r.SQLText = "SELECT A 5000"
		r.DurationUS = 5000
		r.QueryStartTS = day2
	})
	// 指纹 B：2 条（day2）
	seedRow(t, db, 4, func(r *models.SlowQuery) {
		r.Fingerprint = "SELECT B"
		r.SQLText = "SELECT B 2000"
		r.DurationUS = 2000
		r.QueryStartTS = day2
	})
	seedRow(t, db, 5, func(r *models.SlowQuery) {
		r.Fingerprint = "SELECT B"
		r.SQLText = "SELECT B 2000"
		r.DurationUS = 2000
		r.QueryStartTS = day2.Add(time.Minute)
	})

	result, err := Summarize(db, &GetSummaryForm{})
	require.NoError(t, err)

	assert.Equal(t, int64(5), result.TotalCount)
	assert.Equal(t, uint64(13000), result.TotalDurationUS)

	require.Len(t, result.Trend, 2)
	byDay := map[string]DayTrend{}
	for _, d := range result.Trend {
		byDay[d.Day] = d
	}
	d1 := byDay["2026-12-10"]
	require.NotZero(t, d1.Count, "day1 聚合缺失")
	assert.Equal(t, int64(2), d1.Count)
	assert.InDelta(t, 2000, d1.AvgDurationUS, 0.001)
	assert.Equal(t, uint64(3000), d1.MaxDurationUS)
	d2 := byDay["2026-12-11"]
	assert.Equal(t, int64(3), d2.Count)
	assert.Equal(t, uint64(5000), d2.MaxDurationUS)

	require.Len(t, result.TopFingerprints, 2)
	// TopN 按出现次数倒序：A(3) 在前。
	assert.Equal(t, "SELECT A", result.TopFingerprints[0].Fingerprint)
	assert.Equal(t, int64(3), result.TopFingerprints[0].Count)
	assert.Equal(t, uint64(5000), result.TopFingerprints[0].MaxDurationUS)
	assert.Equal(t, "SELECT A 5000", result.TopFingerprints[0].SampleSQLText,
		"样例应取组内耗时最高一条原文")
	assert.Equal(t, "SELECT B", result.TopFingerprints[1].Fingerprint)
}

func TestSummarizeTopNLimit(t *testing.T) {
	db := newTestDB(t)
	for i := 1; i <= 15; i++ {
		seedRow(t, db, i, func(r *models.SlowQuery) {
			r.Fingerprint = fmt.Sprintf("FP-%02d", i)
		})
	}
	form := &GetSummaryForm{TopN: 5}
	result, err := Summarize(db, form)
	require.NoError(t, err)
	assert.Len(t, result.TopFingerprints, 5)
}

func TestSummarizeEmptyDataset(t *testing.T) {
	db := newTestDB(t)
	result, err := Summarize(db, &GetSummaryForm{})
	require.NoError(t, err)
	assert.Equal(t, int64(0), result.TotalCount)
	assert.Empty(t, result.Trend)
	assert.Empty(t, result.TopFingerprints)
}

// ---------------------------------------------------------------------------
// getDB 连接缓存：失败带 TTL（防日志风暴），TTL 过后重试可自愈
// ---------------------------------------------------------------------------

// fakeOpenState 记录 openFunc 注入实现的调用次数与返回值。
type fakeOpenState struct {
	calls int      // openFunc 实际调用次数
	failN int      // 前 failN 次返回错误，之后返回成功
	err   error    // 失败时返回的错误
	db    *gorm.DB // 成功时返回的连接
}

func (s *fakeOpenState) open(*config.Configuration) (*gorm.DB, error) {
	s.calls++
	if s.calls <= s.failN {
		return nil, s.err
	}
	return s.db, nil
}

func TestGetDBFailureCachedWithinTTL(t *testing.T) {
	resetDBCache()
	t.Cleanup(func() {
		resetDBCache()
		openFunc = openSlowQueryDB
	})

	fake := &fakeOpenState{
		failN: 1,
		err:   errors.New("dial refused"),
	}
	openFunc = fake.open

	// 第 1 次：真实尝试，失败并缓存。
	_, err := getDB()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dial refused")
	require.Equal(t, 1, fake.calls)

	// TTL 内再查：复用缓存错误，不再触发真实连接尝试。
	_, err = getDB()
	require.Error(t, err)
	assert.Equal(t, 1, fake.calls, "TTL 内不得重复重连")
}

func TestGetDBRetriesAfterTTL(t *testing.T) {
	resetDBCache()
	t.Cleanup(func() {
		resetDBCache()
		openFunc = openSlowQueryDB
	})

	db, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)

	// 缩短重试间隔，模拟 TTL 过期（手动推进时钟等价效果）。
	origInterval := dbRetryInterval
	dbRetryInterval = time.Millisecond
	t.Cleanup(func() { dbRetryInterval = origInterval })

	fake := &fakeOpenState{
		failN: 1,
		err:   errors.New("dial refused"),
		db:    db,
	}
	openFunc = fake.open

	// 第 1 次：失败并缓存。
	_, err = getDB()
	require.Error(t, err)
	require.Equal(t, 1, fake.calls)

	// 等待超过 TTL：过期后允许重试。
	time.Sleep(2 * time.Millisecond)

	// 重试成功：返回连接且缓存，后续复用不再触发 openFunc。
	got, err := getDB()
	require.NoError(t, err)
	require.Same(t, db, got)
	require.Equal(t, 2, fake.calls, "TTL 过期后应重试一次")

	got, err = getDB()
	require.NoError(t, err)
	require.Same(t, db, got)
	assert.Equal(t, 2, fake.calls, "成功后长期缓存连接")
}
