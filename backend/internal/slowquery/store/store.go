// Package store 提供慢查询采集的独立存储访问层。
//
// 存储位于独立 MySQL 库（如 go_rds_slowquery），与业务主库隔离
// （collector 可独立部署，见阶段 D 架构决策）；建表由本包 Open/AutoMigrate
// 负责，不归 bootstrap 管理。
package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-sql-driver/mysql"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/keepsty/go_rds/internal/slowquery/models"
)

// DefaultInsertChunk 事务内分片插入的片大小：避免超大批次单条 INSERT 超过
// MySQL max_allowed_packet；调用方仍应通过 batchLimit 控制批次规模，
// 本值仅为存储层兜底。
const DefaultInsertChunk = 500

// dbExec 存储执行器 seam：store 全部持久化行为依赖的最小接口。
//
// 设计动机（可注入 seam）：
//   - 生产实现 gormExecutor 适配 *gorm.DB；
//   - 离线单测可注入 mock（不依赖任何数据库）验证分片/截断/幂等记账逻辑；
//   - 离线集成测试可注入基于 SQLite 的 gormExecutor（复用生产代码路径，
//     无需 DSN 门控即可跑通真实 SQL）。
//
// 所有方法非并发安全（gorm.DB 会话本身不保证跨 goroutine 复用），
// store 按"单采集循环内顺序调用"使用。
type dbExec interface {
	// WithContext 返回绑定 ctx 的新执行器；ctx 取消/超时必须传导到底层执行。
	WithContext(ctx context.Context) dbExec
	// Transaction 在事务中执行 fn；fn 返回错误则整体回滚并透传错误。
	Transaction(fn func(tx dbExec) error) error
	// CreateInsertIgnore 幂等批量插入：依赖 slow_queries 的
	// UNIQUE(instance_id, fingerprint, first_seen_ts) 唯一索引，
	// 冲突行静默跳过，返回实际插入行数。
	CreateInsertIgnore(batch []models.SlowQuery) (int64, error)
	// LoadCursor 读取实例游标；不存在返回 ("", nil)（首次采集约定）。
	LoadCursor(instanceID uint) (string, error)
	// SaveCursor 以 instance_id 为唯一键 upsert 游标。
	SaveCursor(instanceID uint, cursor string) error
}

// Store 慢查询存储访问层。
type Store struct {
	exec      dbExec
	maxSQLLen int
}

// DefaultMaxSQLLen 单条 SQL 兜底截断长度默认值（16KB，与采集端一致）。
// 注意：采集端 Normalize 已按 models.DefaultMaxSQLLen 截断并基于截断文本
// 计算指纹，store 的截断仅是兜底——调用方通过 WithMaxSQLLen 配置的值应
// 与采集端一致，否则可能出现"指纹与原文不对应"的脏数据。
const DefaultMaxSQLLen = models.DefaultMaxSQLLen

// Option Store 可选项。
type Option func(*Store)

// WithMaxSQLLen 覆盖单条 SQL 兜底截断长度（<=0 恢复默认值）。
func WithMaxSQLLen(n int) Option {
	return func(s *Store) {
		if n > 0 {
			s.maxSQLLen = n
		}
	}
}

// Open 打开独立 MySQL 库并建表（AutoMigrate slow_queries / collect_cursors）。
// DSN 需携带库名，如 user:pass@tcp(host:port)/go_rds_slowquery?charset=utf8mb4
// （parseTime 由 Open 强制注入，无需调用方携带）。
func Open(dsn string, opts ...Option) (*Store, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("slowquery store: 解析 DSN 失败: %w", err)
	}
	// 幂等记账依赖 affected-rows 语义：必须关闭 CLIENT_FOUND_ROWS，
	// 保证 ON DUPLICATE KEY UPDATE 下"冲突且未变化"的行计 0，
	// skipped 统计才正确（该 DSN 参数为 true 时冲突行会被计为 1）。
	cfg.ClientFoundRows = false
	// 必须开启 parseTime：LoadCursor 回读 collect_cursors.updated_at、
	// 后续检索回读 slow_queries.created_at / query_start_ts 等 DATETIME 列，
	// 驱动默认扫描为 []uint8，无 parseTime 会报
	// "unsupported Scan []uint8 into *time.Time"（与 bootstrap/db.go:65、
	// cluster/dao/mysql 的 DSN 构造约定一致：parseTime=True&loc=Local）。
	// 强制注入而非依赖调用方 DSN 携带，规避配置遗漏导致的运行期崩溃。
	cfg.ParseTime = true
	if _, ok := cfg.Params["loc"]; !ok {
		if cfg.Params == nil {
			cfg.Params = map[string]string{}
		}
		cfg.Params["loc"] = "Local"
	}

	db, err := gorm.Open(gormmysql.Open(cfg.FormatDSN()), &gorm.Config{})
	if err != nil {
		return nil, fmt.Errorf("slowquery store: 打开数据库失败: %w", err)
	}

	s := newStore(gormExecutor{db: db}, opts...)
	if err := db.AutoMigrate(&models.SlowQuery{}, &models.CollectCursor{}); err != nil {
		return nil, fmt.Errorf("slowquery store: 建表失败: %w", err)
	}
	return s, nil
}

// NewWithDB 注入构造：接受任意 *gorm.DB（生产 MySQL；测试 SQLite），
// 同样执行 AutoMigrate。离线集成测试走本构造复用生产代码路径。
func NewWithDB(db *gorm.DB, opts ...Option) (*Store, error) {
	if db == nil {
		return nil, errors.New("slowquery store: gorm.DB 不能为 nil")
	}
	s := newStore(gormExecutor{db: db}, opts...)
	if err := db.AutoMigrate(&models.SlowQuery{}, &models.CollectCursor{}); err != nil {
		return nil, fmt.Errorf("slowquery store: 建表失败: %w", err)
	}
	return s, nil
}

func newStore(exec dbExec, opts ...Option) *Store {
	s := &Store{exec: exec, maxSQLLen: DefaultMaxSQLLen}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Close 关闭底层连接。
func (s *Store) Close() error {
	g, ok := s.exec.(gormExecutor)
	if !ok {
		return nil
	}
	sqlDB, err := g.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// InsertBatch 幂等批量写入。
//
// 幂等方案论证（INSERT IGNORE vs 先查后插）：
//  1. 先查后插：N 条事件需 N 次查询，且"查无→插入"存在竞态——并发批次
//     撞唯一键仍需捕获 MySQL 1062 错误并重试，逻辑复杂且慢，拒绝；
//  2. INSERT IGNORE：会把所有执行错误降级为警告（如严格模式下的类型
//     收敛），可能静默丢行，拒绝；
//  3. gorm clause.OnConflict{DoNothing: true}（选定）：单语句原子完成
//     "冲突跳过"，且不吞掉非冲突类错误。方言行为已核对 gorm 源码：
//     MySQL 方言生成 ON DUPLICATE KEY UPDATE id=id（冲突行更新主键为
//     自身、值不变，affected-rows 计 0，binlog 不记录无变化行）；
//     SQLite 方言生成 ON CONFLICT DO NOTHING。同一代码路径跨方言可测。
//     副作用：MySQL 下冲突行会推进 auto_increment 计数，ID 仅内部自增
//     无外部依赖，可接受。
//
// 记账：inserted = 冲突跳过后实际插入行数（= 受影响行数），skipped =
// 批次总数 - inserted。整批一个事务：任一分片失败整体回滚、零入库。
// 调用方负责单批上限（batchLimit），store 仅做 SQL 长度兜底截断与
// 分片（DefaultInsertChunk）防超过 max_allowed_packet。
func (s *Store) InsertBatch(ctx context.Context, batch []models.SlowQuery) (inserted int, skipped int, err error) {
	if len(batch) == 0 {
		return 0, 0, nil
	}

	rows := make([]models.SlowQuery, len(batch))
	copy(rows, batch) // 值拷贝：兜底截断不污染调用方数据
	for i := range rows {
		s.clampRow(&rows[i])
	}

	tx := s.exec.WithContext(ctx)
	err = tx.Transaction(func(t dbExec) error {
		for start := 0; start < len(rows); start += DefaultInsertChunk {
			end := start + DefaultInsertChunk
			if end > len(rows) {
				end = len(rows)
			}
			n, e := t.CreateInsertIgnore(rows[start:end])
			if e != nil {
				return e
			}
			inserted += int(n)
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	skipped = len(rows) - inserted
	return inserted, skipped, nil
}

// clampRow 写入前兜底收敛：SQL 原文按 maxSQLLen 截断，定长字符串列按
// 列宽截断，避免严格模式下因超长报错导致整批失败。
func (s *Store) clampRow(r *models.SlowQuery) {
	r.SQLText = models.TruncateUTF8(r.SQLText, s.maxSQLLen)
	r.Fingerprint = models.TruncateUTF8(r.Fingerprint, 255)
	r.DBType = models.TruncateUTF8(r.DBType, 16)
	r.DBName = models.TruncateUTF8(r.DBName, 64)
	r.UserHost = models.TruncateUTF8(r.UserHost, 128)
	r.ErrMsg = models.TruncateUTF8(r.ErrMsg, 255)
	r.Source = models.TruncateUTF8(r.Source, 32)
	r.SourceID = models.TruncateUTF8(r.SourceID, 64)
	r.CollectBatch = models.TruncateUTF8(r.CollectBatch, 32)
}

// GetCursor 读取实例游标；实例尚无游标时返回 ("", nil)（首次采集约定）。
func (s *Store) GetCursor(ctx context.Context, instanceID uint) (string, error) {
	if instanceID == 0 {
		return "", errors.New("slowquery store: instanceID 不能为空")
	}
	return s.exec.WithContext(ctx).LoadCursor(instanceID)
}

// UpsertCursor 以 instance_id 为唯一键写入/覆盖游标。
// cursor 语义由各采集器自定义（时间戳/慢日志序号/文件偏移等），
// store 不解释内容；覆盖旧值——游标只保留"最新推进位置"。
func (s *Store) UpsertCursor(ctx context.Context, instanceID uint, cursor string) error {
	if instanceID == 0 {
		return errors.New("slowquery store: instanceID 不能为空")
	}
	return s.exec.WithContext(ctx).SaveCursor(instanceID, cursor)
}

// gormExecutor dbExec 的生产实现，适配 *gorm.DB。
type gormExecutor struct {
	db *gorm.DB
}

// WithContext 绑定 ctx：gorm 将 ctx 透传到 database/sql，
// 取消/超时在下一次查询执行时生效。
func (g gormExecutor) WithContext(ctx context.Context) dbExec {
	return gormExecutor{db: g.db.WithContext(ctx)}
}

// Transaction 委托 gorm 事务；fn 返回错误时 gorm 自动回滚。
func (g gormExecutor) Transaction(fn func(tx dbExec) error) error {
	return g.db.Transaction(func(tx *gorm.DB) error {
		return fn(gormExecutor{db: tx})
	})
}

// CreateInsertIgnore 见 Store.InsertBatch 的方案论证：
// OnConflict{DoNothing: true} 在 MySQL 方言生成
// ON DUPLICATE KEY UPDATE id=id（冲突行 affected-rows 计 0），
// SQLite 方言生成 ON CONFLICT DO NOTHING，冲突行被跳过，
// RowsAffected 即实际插入行数。
func (g gormExecutor) CreateInsertIgnore(batch []models.SlowQuery) (int64, error) {
	tx := g.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&batch)
	return tx.RowsAffected, tx.Error
}

// LoadCursor 读取游标；实例尚无游标（首采）是常规路径而非错误，
// 故用 Find+Limit(1) 而非 First——First 会把 gorm.ErrRecordNotFound
// 交给错误回调打日志（"record not found" 噪音），Find 无此副作用。
func (g gormExecutor) LoadCursor(instanceID uint) (string, error) {
	var rows []models.CollectCursor
	err := g.db.Limit(1).Find(&rows, "instance_id = ?", instanceID).Error
	if err != nil {
		return "", fmt.Errorf("slowquery store: 读取游标失败: %w", err)
	}
	if len(rows) == 0 {
		return "", nil
	}
	return rows[0].Cursor, nil
}

// SaveCursor upsert 游标。方言行为已核对 gorm 源码：
//   - MySQL：ON DUPLICATE KEY UPDATE cursor=VALUES(cursor),
//     updated_at=VALUES(updated_at)；
//   - SQLite：ON CONFLICT (instance_id) DO UPDATE SET cursor=excluded.cursor...
//
// 单语句原子完成，无先查后插的竞态，也不依赖方言错误翻译
// （gorm sqlite 驱动 v1.4.3 未实现 ErrorTranslator）。
func (g gormExecutor) SaveCursor(instanceID uint, cursor string) error {
	cur := models.CollectCursor{InstanceID: instanceID, Cursor: cursor}
	return g.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "instance_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"cursor", "updated_at"}),
	}).Create(&cur).Error
}
