package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/keepsty/go_rds/internal/slowquery/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// ---------------------------------------------------------------------------
// 1) seam mock 测试：不依赖任何数据库，验证 InsertBatch 的记账/截断/分片/ctx 逻辑
// ---------------------------------------------------------------------------

// fakeExec dbExec 最小 mock：按 (instance_id, fingerprint, first_seen_ts)
// 模拟唯一键冲突跳过，验证 InsertBatch 的幂等记账逻辑。
// 状态放 fakeState 以指针共享——模拟 gorm 会话语义：WithContext 换 ctx
// 但共享底层状态。
type fakeExec struct {
	st  *fakeState
	ctx context.Context
}

type fakeState struct {
	txCalls int
	lastCtx context.Context
	// 冲突模拟：key = instanceID|fingerprint|firstSeenTS
	known     map[string]bool
	batches   [][]models.SlowQuery
	insertErr error
}

func newFakeExec() *fakeExec {
	return &fakeExec{st: &fakeState{known: map[string]bool{}}, ctx: context.Background()}
}

func (f fakeExec) WithContext(ctx context.Context) dbExec {
	return fakeExec{st: f.st, ctx: ctx}
}

func (f fakeExec) Transaction(fn func(tx dbExec) error) error {
	f.st.txCalls++
	f.st.lastCtx = f.ctx
	return fn(f)
}

func (f fakeExec) CreateInsertIgnore(batch []models.SlowQuery) (int64, error) {
	if f.st.insertErr != nil {
		return 0, f.st.insertErr
	}
	cp := make([]models.SlowQuery, len(batch))
	copy(cp, batch)
	f.st.batches = append(f.st.batches, cp)

	var inserted int64
	for _, r := range batch {
		key := fmt.Sprintf("%d|%s|%d", r.InstanceID, r.Fingerprint, r.FirstSeenTS)
		if f.st.known[key] {
			continue
		}
		f.st.known[key] = true
		inserted++
	}
	return inserted, nil
}

func (f fakeExec) LoadCursor(uint) (string, error) { return "", nil }
func (f fakeExec) SaveCursor(uint, string) error   { return nil }

func TestInsertBatchMockEmptyBatch(t *testing.T) {
	f := newFakeExec()
	s := newStore(f)

	inserted, skipped, err := s.InsertBatch(context.Background(), nil)
	assert.NoError(t, err)
	assert.Zero(t, inserted)
	assert.Zero(t, skipped)
	assert.Zero(t, f.st.txCalls, "空批次不应开启事务")
}

func TestInsertBatchMockAccounting(t *testing.T) {
	f := newFakeExec()
	s := newStore(f)

	batch := []models.SlowQuery{
		{InstanceID: 1, Fingerprint: "select ?", FirstSeenTS: 100},
		{InstanceID: 1, Fingerprint: "update ?", FirstSeenTS: 101},
	}
	inserted, skipped, err := s.InsertBatch(context.Background(), batch)
	assert.NoError(t, err)
	assert.Equal(t, 2, inserted)
	assert.Equal(t, 0, skipped)

	// 重复批次全部跳过。
	inserted, skipped, err = s.InsertBatch(context.Background(), batch)
	assert.NoError(t, err)
	assert.Equal(t, 0, inserted)
	assert.Equal(t, 2, skipped)

	// 部分重叠：只计入新键（first_seen_ts 不同即视为不同事件）。
	inserted, skipped, err = s.InsertBatch(context.Background(), []models.SlowQuery{
		{InstanceID: 1, Fingerprint: "select ?", FirstSeenTS: 100}, // 重复
		{InstanceID: 1, Fingerprint: "select ?", FirstSeenTS: 200}, // 新事件
	})
	assert.NoError(t, err)
	assert.Equal(t, 1, inserted)
	assert.Equal(t, 1, skipped)

	// 幂等键包含 instance_id：不同实例互不影响。
	inserted, _, err = s.InsertBatch(context.Background(), []models.SlowQuery{
		{InstanceID: 2, Fingerprint: "select ?", FirstSeenTS: 100},
	})
	assert.NoError(t, err)
	assert.Equal(t, 1, inserted)
}

func TestInsertBatchMockTruncationFallback(t *testing.T) {
	f := newFakeExec()
	s := newStore(f, WithMaxSQLLen(64))

	long := strings.Repeat("我", 100) // 多字节，验证 UTF-8 安全截断
	batch := []models.SlowQuery{{
		InstanceID:   1,
		SQLText:      long,
		Fingerprint:  strings.Repeat("f", 300),
		DBType:       strings.Repeat("M", 40),
		DBName:       strings.Repeat("d", 100),
		UserHost:     strings.Repeat("u", 200),
		ErrMsg:       strings.Repeat("e", 300),
		Source:       strings.Repeat("s", 40),
		SourceID:     strings.Repeat("i", 100),
		CollectBatch: strings.Repeat("b", 50),
	}}
	_, _, err := s.InsertBatch(context.Background(), batch)
	assert.NoError(t, err)

	got := f.st.batches[0][0]
	require.NotNil(t, got)
	assert.LessOrEqual(t, len(got.SQLText), 64)
	assert.True(t, utf8.ValidString(got.SQLText), "多字节截断后仍为合法 UTF-8")
	assert.Len(t, got.Fingerprint, 255)
	assert.Len(t, got.DBType, 16)
	assert.Len(t, got.DBName, 64)
	assert.Len(t, got.UserHost, 128)
	assert.Len(t, got.ErrMsg, 255)
	assert.Len(t, got.Source, 32)
	assert.Len(t, got.SourceID, 64)
	assert.Len(t, got.CollectBatch, 32)
	assert.Len(t, batch[0].SQLText, 300, "截断不影响调用方原数据")
}

func TestInsertBatchMockChunking(t *testing.T) {
	f := newFakeExec()
	s := newStore(f)

	batch := make([]models.SlowQuery, DefaultInsertChunk+7)
	for i := range batch {
		batch[i] = models.SlowQuery{InstanceID: 1, Fingerprint: fmt.Sprintf("q%d", i), FirstSeenTS: int64(i)}
	}
	_, _, err := s.InsertBatch(context.Background(), batch)
	assert.NoError(t, err)
	assert.Len(t, f.st.batches, 2, "超过 DefaultInsertChunk 分片插入")
	assert.Len(t, f.st.batches[0], DefaultInsertChunk)
	assert.Len(t, f.st.batches[1], 7)
	assert.Equal(t, 1, f.st.txCalls, "整批一个事务")
}

func TestInsertBatchMockTransactionRollback(t *testing.T) {
	f := newFakeExec()
	f.st.insertErr = errors.New("mysql gone away")
	s := newStore(f)

	_, _, err := s.InsertBatch(context.Background(), []models.SlowQuery{
		{InstanceID: 1, Fingerprint: "select ?", FirstSeenTS: 1},
	})
	assert.ErrorContains(t, err, "mysql gone away")
	assert.Zero(t, insertedTotal(f), "失败批次零入库")
}

func TestInsertBatchMockContextPropagation(t *testing.T) {
	f := newFakeExec()
	s := newStore(f)

	ctx, cancel := context.WithCancel(context.Background())
	_, _, err := s.InsertBatch(ctx, []models.SlowQuery{
		{InstanceID: 1, Fingerprint: "select ?", FirstSeenTS: 1},
	})
	assert.NoError(t, err)
	assert.Equal(t, ctx, f.st.lastCtx, "ctx 必须传导到执行层")
	cancel()
}

func insertedTotal(f *fakeExec) int {
	total := 0
	for _, b := range f.st.batches {
		total += len(b)
	}
	return total
}

// ---------------------------------------------------------------------------
// 2) SQLite 离线集成测试：复用生产 gormExecutor 代码路径（无需 DSN）
// ---------------------------------------------------------------------------

func newSQLiteStore(t *testing.T) *Store {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	s, err := NewWithDB(db)
	require.NoError(t, err)
	// 共享内存库，清理历史数据保证用例独立。
	require.NoError(t, db.Exec("DELETE FROM slow_queries").Error)
	require.NoError(t, db.Exec("DELETE FROM collect_cursors").Error)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestSQLiteUniqueIndexCreated(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file::memory:"), &gorm.Config{})
	require.NoError(t, err)
	_, err = NewWithDB(db)
	require.NoError(t, err)

	m := db.Migrator()
	assert.True(t, m.HasTable(&models.SlowQuery{}))
	assert.True(t, m.HasTable(&models.CollectCursor{}))
	assert.True(t, m.HasIndex(&models.SlowQuery{}, "idx_uniq"), "幂等键唯一索引必须存在")
	assert.True(t, m.HasIndex(&models.SlowQuery{}, "idx_fp"))
}

func TestSQLiteInsertBatchIdempotent(t *testing.T) {
	s := newSQLiteStore(t)
	ctx := context.Background()

	ts := time.Unix(1766100000, 0)
	batch := []models.SlowQuery{
		{InstanceID: 1, DBType: "MySQL", Fingerprint: "select ?", SQLText: "SELECT 1", FirstSeenTS: ts.Unix(), QueryStartTS: ts},
		{InstanceID: 1, DBType: "MySQL", Fingerprint: "update ?", SQLText: "UPDATE t SET a=1", FirstSeenTS: ts.Unix(), QueryStartTS: ts},
		{InstanceID: 2, DBType: "TiDB", Fingerprint: "select ?", SQLText: "SELECT 2", FirstSeenTS: ts.Unix(), QueryStartTS: ts},
	}
	inserted, skipped, err := s.InsertBatch(ctx, batch)
	require.NoError(t, err)
	assert.Equal(t, 3, inserted)
	assert.Equal(t, 0, skipped)

	// 完全重复批次：全部跳过（幂等核心行为）。
	inserted, skipped, err = s.InsertBatch(ctx, batch)
	require.NoError(t, err)
	assert.Equal(t, 0, inserted)
	assert.Equal(t, 3, skipped)

	// 部分重叠：同指纹不同 first_seen_ts 是不同事件。
	inserted, skipped, err = s.InsertBatch(ctx, []models.SlowQuery{
		{InstanceID: 1, DBType: "MySQL", Fingerprint: "select ?", FirstSeenTS: ts.Unix()},
		{InstanceID: 1, DBType: "MySQL", Fingerprint: "select ?", FirstSeenTS: ts.Add(time.Second).Unix()},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, inserted)
	assert.Equal(t, 1, skipped)

	// 落库条数核对。
	var count int64
	require.NoError(t, s.exec.(gormExecutor).db.Model(&models.SlowQuery{}).Count(&count).Error)
	assert.Equal(t, int64(4), count)
}

func TestSQLiteInsertBatchContextCanceled(t *testing.T) {
	s := newSQLiteStore(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := s.InsertBatch(ctx, []models.SlowQuery{
		{InstanceID: 1, Fingerprint: "select ?", FirstSeenTS: 1},
	})
	assert.ErrorIs(t, err, context.Canceled, "ctx 取消必须传导到执行层")
}

func TestSQLiteCursorRoundtrip(t *testing.T) {
	s := newSQLiteStore(t)
	ctx := context.Background()

	// 首次采集：无游标返回空串。
	got, err := s.GetCursor(ctx, 1)
	require.NoError(t, err)
	assert.Empty(t, got)

	require.NoError(t, s.UpsertCursor(ctx, 1, "2026-12-19T10:00:00Z"))
	got, err = s.GetCursor(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, "2026-12-19T10:00:00Z", got)

	// 覆盖推进（Redis 慢日志递增序号场景）。
	require.NoError(t, s.UpsertCursor(ctx, 1, "128"))
	got, err = s.GetCursor(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, "128", got)

	// 实例隔离。
	require.NoError(t, s.UpsertCursor(ctx, 2, "file-offset-42"))
	got, err = s.GetCursor(ctx, 2)
	require.NoError(t, err)
	assert.Equal(t, "file-offset-42", got)
	got, err = s.GetCursor(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, "128", got)

	// 空 instanceID 拒绝。
	_, err = s.GetCursor(ctx, 0)
	assert.Error(t, err)
	err = s.UpsertCursor(ctx, 0, "x")
	assert.Error(t, err)
}

// ---------------------------------------------------------------------------
// 3) MySQL 真库集成测试：DSN 门控（GORDS_TEST_SLOWQUERY_DSN），参照 das/dao 模式
// ---------------------------------------------------------------------------

// testMySQLDSN 由 TestMain 解析；未设置时在线用例逐个 t.Skip，离线用例照常运行。
var testMySQLDSN string

func TestMain(m *testing.M) {
	testMySQLDSN = os.Getenv("GORDS_TEST_SLOWQUERY_DSN")
	if testMySQLDSN == "" {
		fmt.Println("SKIP: 环境变量 GORDS_TEST_SLOWQUERY_DSN 未设置，跳过 MySQL 真库用例（离线用例不受影响）")
	}
	os.Exit(m.Run())
}

func newMySQLStore(t *testing.T) *Store {
	t.Helper()
	if testMySQLDSN == "" {
		t.Skip("GORDS_TEST_SLOWQUERY_DSN 未设置，跳过 MySQL 真库用例")
	}
	// 每次重建表，保证用例幂等可重复运行。
	db, err := gorm.Open(gormmysql.Open(testMySQLDSN), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Migrator().DropTable(&models.SlowQuery{}, &models.CollectCursor{}))
	s, err := Open(testMySQLDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestMySQLInsertBatchIdempotent(t *testing.T) {
	s := newMySQLStore(t)
	ctx := context.Background()

	ts := time.Unix(1766100000, 0)
	batch := []models.SlowQuery{
		{InstanceID: 1, DBType: "MySQL", Fingerprint: "select ?", SQLText: "SELECT 1", FirstSeenTS: ts.Unix(), QueryStartTS: ts, Source: "performance_schema", SourceID: "r1"},
		{InstanceID: 1, DBType: "MySQL", Fingerprint: "update ?", SQLText: "UPDATE t SET a=1", FirstSeenTS: ts.Unix(), QueryStartTS: ts},
	}
	inserted, skipped, err := s.InsertBatch(ctx, batch)
	require.NoError(t, err)
	assert.Equal(t, 2, inserted)
	assert.Equal(t, 0, skipped)

	// 幂等：重复批次全跳过，且 affected-rows 记账正确
	// （依赖 Open 强制 ClientFoundRows=false 的 DSN 修正）。
	inserted, skipped, err = s.InsertBatch(ctx, batch)
	require.NoError(t, err)
	assert.Equal(t, 0, inserted, "重复批次 inserted 必须为 0（ON DUPLICATE KEY UPDATE id=id 记账）")
	assert.Equal(t, 2, skipped)
}

func TestMySQLCursorRoundtrip(t *testing.T) {
	s := newMySQLStore(t)
	ctx := context.Background()

	got, err := s.GetCursor(ctx, 9)
	require.NoError(t, err)
	assert.Empty(t, got)

	require.NoError(t, s.UpsertCursor(ctx, 9, "1766100000"))
	got, err = s.GetCursor(ctx, 9)
	require.NoError(t, err)
	assert.Equal(t, "1766100000", got)

	require.NoError(t, s.UpsertCursor(ctx, 9, "1766100060"))
	got, err = s.GetCursor(ctx, 9)
	require.NoError(t, err)
	assert.Equal(t, "1766100060", got, "游标可覆盖推进")
}

// TestMySQLBareDSNCursorRoundtrip 固化 Open 的 DSN 修正回归：
// 裸 DSN（不含 parseTime/loc）打开后游标往返必须通过——
// LoadCursor 回读 collect_cursors.updated_at DATETIME 列依赖
// Open 强制注入的 parseTime（缺陷背景：无 parseTime 时驱动扫成
// []uint8 报 "unsupported Scan []uint8 into *time.Time"）。
func TestMySQLBareDSNCursorRoundtrip(t *testing.T) {
	if testMySQLDSN == "" {
		t.Skip("GORDS_TEST_SLOWQUERY_DSN 未设置，跳过 MySQL 真库用例")
	}

	cfg, err := gomysql.ParseDSN(testMySQLDSN)
	require.NoError(t, err)
	// 剥掉时间相关参数，构造审查者复现崩溃的裸 DSN 形态。
	delete(cfg.Params, "parseTime")
	delete(cfg.Params, "loc")
	bareDSN := cfg.FormatDSN()

	db, err := gorm.Open(gormmysql.Open(bareDSN), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Migrator().DropTable(&models.CollectCursor{}))

	s, err := Open(bareDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	ctx := context.Background()
	got, err := s.GetCursor(ctx, 99)
	require.NoError(t, err, "裸 DSN 下首采游标读取不得报 Scan 错误")
	assert.Empty(t, got)

	require.NoError(t, s.UpsertCursor(ctx, 99, "1766100000"))
	got, err = s.GetCursor(ctx, 99)
	require.NoError(t, err, "裸 DSN 下游标回读不得报 Scan 错误")
	assert.Equal(t, "1766100000", got)
}
