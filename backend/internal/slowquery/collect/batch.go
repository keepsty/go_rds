package collect

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/slowquery/models"
)

// DefaultBatchSize 默认条数阈值：缓冲达到该条数即触发 flush。
const DefaultBatchSize = 500

// BatchConfig 批量收集器配置。
type BatchConfig struct {
	InstanceID uint
	DBType     database.DatabaseType
	// Size 条数阈值：缓冲达到 N 条即应 flush（ShouldFlush 报告 true，
	// Add 达到硬上限时也会自动 flush）。<=0 时取 DefaultBatchSize。
	Size int
	// Limit 缓冲硬上限（batchLimit 上限保护）：Add 使缓冲超过 Limit 时
	// 立即按 Limit 分块 flush，保证缓冲永不超限。<=0 时取 Size。
	Limit int
	// Interval flush 时间间隔：距上次 flush 超过该时长且缓冲非空时
	// ShouldFlush 报告 true。<=0 表示不按时间触发，仅按条数。
	Interval time.Duration
}

// Batch 批量收集缓冲：收集 N 条或到达 flush 间隔时把事件交给 flush 回调
// （通常为 store.InsertBatch）。非并发安全——按单采集循环内使用设计
// （一个实例一个采集 goroutine），多实例各自持有独立 Batch。
type Batch struct {
	cfg       BatchConfig
	flush     func(ctx context.Context, events []models.SlowQuery) error
	buf       []models.SlowQuery
	lastFlush time.Time
	now       func() time.Time // 可注入时钟，便于测试
}

// NewBatch 创建批量收集器。instanceID 为空（0）直接拒绝——无实例归属的
// 慢查询记录无法通过唯一键幂等，属于调用方错误，必须 fail-fast。
func NewBatch(cfg BatchConfig, flush func(ctx context.Context, events []models.SlowQuery) error) (*Batch, error) {
	if cfg.InstanceID == 0 {
		return nil, errors.New("collect: BatchConfig.InstanceID 不能为空")
	}
	if flush == nil {
		return nil, errors.New("collect: BatchConfig flush 回调不能为 nil")
	}
	if cfg.Size <= 0 {
		cfg.Size = DefaultBatchSize
	}
	if cfg.Limit <= 0 || cfg.Limit < cfg.Size {
		// 上限不得小于阈值，否则阈值永远先触发，Limit 失去意义。
		cfg.Limit = cfg.Size
	}

	return &Batch{
		cfg:       cfg,
		flush:     flush,
		lastFlush: time.Now(),
		now:       time.Now,
	}, nil
}

// Add 追加事件。缓冲超过硬上限时自动按 Limit 分块 flush（上限保护）；
// flush 失败时事件保留在缓冲头部并返回错误，调用方可重试，不丢数据。
func (b *Batch) Add(ctx context.Context, events ...models.SlowQuery) error {
	b.buf = append(b.buf, events...)
	for len(b.buf) >= b.cfg.Limit {
		if err := b.flushCount(ctx, b.cfg.Limit); err != nil {
			return err
		}
	}
	return nil
}

// ShouldFlush 报告是否应触发 flush：缓冲达到条数阈值，或到达 flush 间隔
// 且缓冲非空。
func (b *Batch) ShouldFlush() bool {
	if len(b.buf) >= b.cfg.Size {
		return true
	}
	return b.cfg.Interval > 0 && len(b.buf) > 0 &&
		b.now().Sub(b.lastFlush) >= b.cfg.Interval
}

// MaybeFlush 条数阈值或时间间隔到达时触发 flush。
func (b *Batch) MaybeFlush(ctx context.Context) error {
	if !b.ShouldFlush() {
		return nil
	}
	return b.Flush(ctx)
}

// Flush 无论阈值是否到达，立即 flush 全部缓冲；缓冲为空时为空操作。
func (b *Batch) Flush(ctx context.Context) error {
	return b.flushCount(ctx, len(b.buf))
}

// Len 当前缓冲条数。
func (b *Batch) Len() int { return len(b.buf) }

// flushCount flush 缓冲前 n 条；失败时把这 n 条还原到缓冲头部（保持顺序）。
func (b *Batch) flushCount(ctx context.Context, n int) error {
	if n <= 0 || len(b.buf) == 0 {
		return nil
	}
	if n > len(b.buf) {
		n = len(b.buf)
	}

	// 必须拷贝：chunk 与 b.buf 共享底层数组，摘除剩余元素的原地写入
	// 会先污染待 flush 的内容（已用顺序保持用例验证该别名问题）。
	chunk := make([]models.SlowQuery, n)
	copy(chunk, b.buf[:n])
	// 先摘除再提交：flush 回调可能重入 Add（理论上），且失败时便于还原。
	b.buf = append(b.buf[:0], b.buf[n:]...)

	b.stamp(chunk)
	err := b.flush(ctx, chunk)
	if err != nil {
		return b.restoreChunk(err, chunk)
	}

	b.lastFlush = b.now()
	return nil
}

// restoreChunk flush 失败时把未提交的 chunk 放回缓冲头部，保证重试顺序。
func (b *Batch) restoreChunk(err error, chunk []models.SlowQuery) error {
	b.buf = append(chunk, b.buf...)
	return fmt.Errorf("collect: flush 失败（%d 条事件已保留待重试）: %w", len(chunk), err)
}

// stamp 在 flush 前补齐批次归属字段：
//   - CollectBatch 为本次 flush 生成的批次标识（实例ID-纳秒时间戳，<32 字符）；
//   - 事件缺 InstanceID/DBType 时以 Batch 配置补齐（采集器已填则以采集器为准）。
//
// 补齐而非覆盖：Normalize 输出的事件已带源端归属，Batch 只兜底，
// 便于 orchestrator 层面的记录一致性与问题回溯。
func (b *Batch) stamp(events []models.SlowQuery) {
	if len(events) == 0 {
		return
	}
	batchID := fmt.Sprintf("%d-%d", b.cfg.InstanceID, b.now().UnixNano())
	for i := range events {
		if events[i].InstanceID == 0 {
			events[i].InstanceID = b.cfg.InstanceID
		}
		if events[i].DBType == "" {
			events[i].DBType = string(b.cfg.DBType)
		}
		events[i].CollectBatch = batchID
	}
}
