package collect

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/keepsty/go_rds/internal/slowquery/models"
	"github.com/stretchr/testify/assert"
)

// recorder flush 回调记录器，可注入失败。
type recorder struct {
	flushes [][]models.SlowQuery
	failN   int // 前 failN 次 flush 失败
	err     error
}

func (r *recorder) flush(_ context.Context, events []models.SlowQuery) error {
	if r.failN > 0 {
		r.failN--
		return r.err
	}
	cp := make([]models.SlowQuery, len(events))
	copy(cp, events)
	r.flushes = append(r.flushes, cp)
	return nil
}

func newTestBatch(t *testing.T, cfg BatchConfig, rec *recorder) *Batch {
	t.Helper()
	b, err := NewBatch(cfg, rec.flush)
	assert.NoError(t, err)
	return b
}

func mkEvent(id int) models.SlowQuery {
	return models.SlowQuery{
		DBType:      "MySQL",
		InstanceID:  7,
		Fingerprint: "select ?",
		FirstSeenTS: int64(1766100000 + id),
	}
}

func TestNewBatchRejectsEmptyInstanceID(t *testing.T) {
	rec := &recorder{}
	_, err := NewBatch(BatchConfig{InstanceID: 0, Size: 10}, rec.flush)
	assert.Error(t, err, "拒绝空 instanceID")

	_, err = NewBatch(BatchConfig{InstanceID: 1, Size: 10}, nil)
	assert.Error(t, err, "拒绝空 flush 回调")
}

func TestBatchFlushOnSize(t *testing.T) {
	// Limit > Size：达到阈值不自动 flush，由 orchestrator 依 ShouldFlush 信号
	// 调用 MaybeFlush（Limit==Size 时 Add 会在阈值处自动 flush，见上限用例）。
	rec := &recorder{}
	b := newTestBatch(t, BatchConfig{InstanceID: 7, Size: 3, Limit: 10, Interval: 0}, rec)

	for i := 0; i < 2; i++ {
		assert.NoError(t, b.Add(context.Background(), mkEvent(i)))
	}
	assert.Equal(t, 2, b.Len())
	assert.False(t, b.ShouldFlush(), "未达阈值不触发")

	assert.NoError(t, b.Add(context.Background(), mkEvent(2)))
	assert.True(t, b.ShouldFlush(), "达到阈值 N=3")

	assert.NoError(t, b.MaybeFlush(context.Background()))
	assert.Equal(t, 0, b.Len())
	requireFlushes(t, rec, 1)
	assert.Len(t, rec.flushes[0], 3)

	// flush 后计时重置，间隔再次计时从 0 开始。
	assert.False(t, b.ShouldFlush())
}

func TestBatchFlushOnInterval(t *testing.T) {
	rec := &recorder{}
	b := newTestBatch(t, BatchConfig{InstanceID: 7, Size: 100, Interval: time.Minute}, rec)

	// 注入固定时钟，并把 lastFlush 对齐到该时钟（NewBatch 用真实时钟初始化）。
	now := time.Unix(1766100000, 0)
	b.now = func() time.Time { return now }
	b.lastFlush = now

	assert.NoError(t, b.Add(context.Background(), mkEvent(1)))
	assert.False(t, b.ShouldFlush(), "间隔未到不触发")

	now = now.Add(59 * time.Second)
	assert.False(t, b.ShouldFlush())

	now = now.Add(time.Second)
	assert.True(t, b.ShouldFlush(), "间隔到达即应 flush")

	assert.NoError(t, b.MaybeFlush(context.Background()))
	requireFlushes(t, rec, 1)
	assert.Len(t, rec.flushes[0], 1)

	// 空缓冲时即使间隔到达也不触发。
	assert.NoError(t, b.MaybeFlush(context.Background()))
	requireFlushes(t, rec, 1)
}

func TestBatchLimitProtection(t *testing.T) {
	rec := &recorder{}
	b := newTestBatch(t, BatchConfig{InstanceID: 7, Size: 5, Limit: 10}, rec)

	// 单次 Add 23 条：超过硬上限 10，应自动分块 flush（10+10），
	// 缓冲保留剩余 3 条且永不超限。
	events := make([]models.SlowQuery, 23)
	for i := range events {
		events[i] = mkEvent(i)
	}
	assert.NoError(t, b.Add(context.Background(), events...))

	requireFlushes(t, rec, 2)
	assert.Len(t, rec.flushes[0], 10)
	assert.Len(t, rec.flushes[1], 10)
	assert.Equal(t, 3, b.Len(), "剩余 3 条仍在缓冲")

	// 结束时 flush 余量。
	assert.NoError(t, b.Flush(context.Background()))
	requireFlushes(t, rec, 3)
	assert.Len(t, rec.flushes[2], 3)
}

func TestBatchStampsCollectBatchAndOwnership(t *testing.T) {
	rec := &recorder{}
	b := newTestBatch(t, BatchConfig{InstanceID: 7, DBType: "TiDB", Size: 2}, rec)

	// 事件缺归属信息时由 Batch 兜底补齐；已填则以事件为准。
	assert.NoError(t, b.Add(context.Background(),
		models.SlowQuery{Fingerprint: "select ?"},
		models.SlowQuery{Fingerprint: "select ?", InstanceID: 9, DBType: "MySQL"},
	))
	assert.NoError(t, b.Flush(context.Background()))

	requireFlushes(t, rec, 1)
	flushed := rec.flushes[0]
	assert.Len(t, flushed, 2)
	assert.Equal(t, uint(7), flushed[0].InstanceID)
	assert.Equal(t, "TiDB", flushed[0].DBType)
	assert.Equal(t, uint(9), flushed[1].InstanceID, "已填 InstanceID 不被覆盖")
	assert.Equal(t, "MySQL", flushed[1].DBType, "已填 DBType 不被覆盖")

	// 同一批次共享 CollectBatch 标识，且非空、长度不超列宽 32。
	assert.NotEmpty(t, flushed[0].CollectBatch)
	assert.Equal(t, flushed[0].CollectBatch, flushed[1].CollectBatch)
	assert.LessOrEqual(t, len(flushed[0].CollectBatch), 32)
}

func TestBatchFlushFailureKeepsEvents(t *testing.T) {
	boom := errors.New("store unavailable")
	rec := &recorder{failN: 1, err: boom}
	b := newTestBatch(t, BatchConfig{InstanceID: 7, Size: 2}, rec)

	// Size=2 时 Limit 兜底取 Size：第二条 Add 使缓冲达上限自动 flush 并失败，
	// 失败的 2 条事件还原回缓冲，不丢失。
	assert.NoError(t, b.Add(context.Background(), mkEvent(1)))
	err := b.Add(context.Background(), mkEvent(2))
	assert.ErrorIs(t, err, boom)
	assert.Equal(t, 2, b.Len())

	// 重试成功。
	rec.failN = 0
	assert.NoError(t, b.Flush(context.Background()))
	assert.Equal(t, 0, b.Len())
	requireFlushes(t, rec, 1)
}

func TestBatchFlushChunkFailureRestoresOrder(t *testing.T) {
	boom := errors.New("db down")
	rec := &recorder{failN: 1, err: boom}
	b := newTestBatch(t, BatchConfig{InstanceID: 7, Size: 5, Limit: 4}, rec)

	events := make([]models.SlowQuery, 6) // 超上限 4，第一次 flush 失败
	for i := range events {
		events[i] = mkEvent(i)
	}
	err := b.Add(context.Background(), events...)
	assert.ErrorIs(t, err, boom)
	assert.Equal(t, 6, b.Len(), "flush 失败事件还原，不丢失")

	// FirstSeenTS 由 mkEvent 单调递增，还原后顺序必须保持。
	rec.failN = 0
	assert.NoError(t, b.Flush(context.Background()))
	requireFlushes(t, rec, 1)
	flushed := rec.flushes[0]
	assert.Len(t, flushed, 6)
	for i := range flushed {
		assert.EqualValues(t, 1766100000+i, flushed[i].FirstSeenTS, "顺序保持")
	}
}

func TestBatchCloseFlushesRemainder(t *testing.T) {
	rec := &recorder{}
	b := newTestBatch(t, BatchConfig{InstanceID: 7, Size: 100}, rec)
	assert.NoError(t, b.Add(context.Background(), mkEvent(1)))
	assert.NoError(t, b.Flush(context.Background()))
	requireFlushes(t, rec, 1)
	assert.Len(t, rec.flushes[0], 1)
}

func requireFlushes(t *testing.T, rec *recorder, n int) {
	t.Helper()
	assert.Len(t, rec.flushes, n)
}
