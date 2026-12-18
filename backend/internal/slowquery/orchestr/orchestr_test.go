package orchestr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/slowquery/collect"
	"github.com/keepsty/go_rds/internal/slowquery/models"
)

// ---------- 测试替身 ----------

// fakeCollector 可编程的 collect.Collector 假实现：记录调用入参，行为由 fn 注入。
type fakeCollector struct {
	typ database.DatabaseType
	fn  func(ctx context.Context, cfg database.ConnectionConfig, cursor string, batchLimit int) ([]models.SlowQuery, string, error)

	mu      sync.Mutex
	calls   []string // 每次调用记录 "instanceID|cursor|batchLimit"
	fetches int32
}

func (f *fakeCollector) Type() database.DatabaseType { return f.typ }

func (f *fakeCollector) Fetch(ctx context.Context, cfg database.ConnectionConfig, cursor string, batchLimit int) ([]models.SlowQuery, string, error) {
	atomic.AddInt32(&f.fetches, 1)
	f.mu.Lock()
	f.calls = append(f.calls, fmt.Sprintf("%d|%s|%d", cfg.InstanceID, cursor, batchLimit))
	f.mu.Unlock()
	if f.fn != nil {
		return f.fn(ctx, cfg, cursor, batchLimit)
	}
	return nil, cursor, nil
}

func (f *fakeCollector) callCount() int {
	return int(atomic.LoadInt32(&f.fetches))
}

// lastCursorFor 返回指定实例最近一次被传入的 cursor（无调用返回 ok=false）。
func (f *fakeCollector) lastCursorFor(instanceID uint) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prefix := fmt.Sprintf("%d|", instanceID)
	for i := len(f.calls) - 1; i >= 0; i-- {
		if strings.HasPrefix(f.calls[i], prefix) {
			parts := strings.SplitN(f.calls[i], "|", 3)
			return parts[1], true
		}
	}
	return "", false
}

// fakeStore Store 接口的内存假实现。
type fakeStore struct {
	mu        sync.Mutex
	cursors   map[uint]string
	saved     map[uint]string
	getErr    error
	insertErr error
	inserts   int
}

func newFakeStore(cursors map[uint]string) *fakeStore {
	return &fakeStore{cursors: cursors, saved: map[uint]string{}}
}

func (f *fakeStore) GetCursor(_ context.Context, instanceID uint) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return "", f.getErr
	}
	return f.cursors[instanceID], nil
}

func (f *fakeStore) InsertBatch(_ context.Context, batch []models.SlowQuery) (int, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inserts++
	if f.insertErr != nil {
		return 0, 0, f.insertErr
	}
	return len(batch), 0, nil
}

func (f *fakeStore) UpsertCursor(_ context.Context, instanceID uint, cursor string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saved[instanceID] = cursor
	return nil
}

// fakeLoader InstanceLoader 假实现。
type fakeLoader struct {
	instances []Instance
	err       error
}

func (f *fakeLoader) Load(_ context.Context) ([]Instance, error) {
	return f.instances, f.err
}

// fakeLock Lock 假实现。
type fakeLock struct {
	acquired   bool
	acqErr     error
	releaseErr error
	acquires   int32
	releases   int32
}

func (f *fakeLock) Acquire(_ context.Context) (bool, error) {
	atomic.AddInt32(&f.acquires, 1)
	return f.acquired, f.acqErr
}

func (f *fakeLock) Release(_ context.Context) error {
	atomic.AddInt32(&f.releases, 1)
	return f.releaseErr
}

// ctxAwareLock 还原 RedisLock.Release 的真实依赖：校验锁释放所用 context
// 未被取消（ctx 已取消时调用方必须派生不受取消影响的 ctx，否则真实实现
// 必然 context canceled、锁滞留至 TTL 过期）。
type ctxAwareLock struct {
	fakeLock
	liveReleases int32 // 释放时所携带 context 未取消的次数
}

func (f *ctxAwareLock) Release(ctx context.Context) error {
	if ctx.Err() == nil {
		atomic.AddInt32(&f.liveReleases, 1)
	}
	return f.fakeLock.Release(ctx)
}

// ---------- 测试辅助 ----------

func discardLogger() *logrus.Logger {
	l := logrus.New()
	l.SetOutput(io.Discard)
	return l
}

// fixedNow 固定时钟：2026-12-19 12:00:00 本地时区。
func fixedNow() time.Time {
	return time.Date(2026, 12, 19, 12, 0, 0, 0, time.Local)
}

// validConfig 返回一份通过默认值填充与校验的最小可用配置。
func validConfig() *Config {
	cfg := &Config{
		App:             AppSecret{SecretKey: "12345678901234567890123456789012"},
		StorageDSN:      "root:123123@tcp(127.0.0.1:3306)/go_rds_slowquery?charset=utf8mb4",
		RedisAddr:       "",
		IntervalSeconds: 300,
		LookbackMinutes: 10,
		BatchLimit:      200,
		MaxSQLLen:       16384,
	}
	cfg.applyDefaults()
	return cfg
}

// newTestOrchestrator 组装被测编排器：解密与时钟均注入确定性替身。
func newTestOrchestrator(t *testing.T, cfg *Config, st Store,
	collectors map[string]collect.Collector, loader InstanceLoader, lock Lock,
) *Orchestrator {
	t.Helper()
	if cfg == nil {
		cfg = validConfig()
	}
	o := New(cfg, discardLogger(), st, collectors, loader, lock)
	o.decrypt = func(s string) (string, error) { return "dec:" + s, nil }
	o.now = fixedNow
	return o
}

func inst(id uint, dbType string) Instance {
	return Instance{ID: id, Host: "127.0.0.1", Port: 3306, User: "u",
		Password: "cipher", DbType: dbType, DBNumber: 0}
}

func oneEvent(instanceID uint) models.SlowQuery {
	return models.SlowQuery{InstanceID: instanceID, Fingerprint: "fp", SQLText: "SELECT 1"}
}

// ---------- 编排核心逻辑 ----------

// 游标推进仅在 Fetch + InsertBatch 全部成功时发生。
func TestCursorAdvancesOnlyOnSuccess(t *testing.T) {
	tests := []struct {
		name       string
		fn         func() ([]models.SlowQuery, string, error)
		insertErr  error
		wantSaved  bool
		wantCursor string
		wantInsert bool
	}{
		{
			name: "成功：游标推进到 next",
			fn: func() ([]models.SlowQuery, string, error) {
				return []models.SlowQuery{oneEvent(1)}, "N1", nil
			},
			wantSaved: true, wantCursor: "N1", wantInsert: true,
		},
		{
			name: "Fetch 失败：游标不推进、不写库",
			fn: func() ([]models.SlowQuery, string, error) {
				return nil, "", errors.New("fetch boom")
			},
			wantSaved: false, wantInsert: false,
		},
		{
			name: "InsertBatch 失败：游标不推进",
			fn: func() ([]models.SlowQuery, string, error) {
				return []models.SlowQuery{oneEvent(1)}, "N1", nil
			},
			insertErr: errors.New("insert boom"),
			wantSaved: false, wantInsert: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			coll := &fakeCollector{typ: database.TypeMySQL, fn: func(_ context.Context, _ database.ConnectionConfig, _ string, _ int) ([]models.SlowQuery, string, error) {
				return tt.fn()
			}}
			st := newFakeStore(map[uint]string{1: ""})
			st.insertErr = tt.insertErr
			o := newTestOrchestrator(t, nil, st,
				map[string]collect.Collector{"MySQL": coll}, &fakeLoader{instances: []Instance{inst(1, "MySQL")}}, nil)

			o.runOnce(context.Background())

			got, saved := st.saved[1]
			if tt.wantSaved != saved {
				t.Fatalf("saved = %v, want %v", saved, tt.wantSaved)
			}
			if tt.wantSaved && got != tt.wantCursor {
				t.Fatalf("cursor = %q, want %q", got, tt.wantCursor)
			}
			if (st.inserts > 0) != tt.wantInsert {
				t.Fatalf("insertCalls = %d, wantInsert = %v", st.inserts, tt.wantInsert)
			}
			// 失败后应计数进入退避
			if !tt.wantSaved && o.state[1].failCount == 0 {
				t.Fatalf("失败后 failCount 应 > 0，当前 %d", o.state[1].failCount)
			}
		})
	}
}

// 单实例连续失败：退避跳过后续轮次（第 1 次失败 → 跳过下 1 轮 → 第 3 轮重试）。
func TestFailureBackoffSkipsRounds(t *testing.T) {
	coll := &fakeCollector{typ: database.TypeMySQL, fn: func(_ context.Context, _ database.ConnectionConfig, _ string, _ int) ([]models.SlowQuery, string, error) {
		return nil, "", errors.New("always fail")
	}}
	o := newTestOrchestrator(t, nil, newFakeStore(nil),
		map[string]collect.Collector{"MySQL": coll}, &fakeLoader{instances: []Instance{inst(1, "MySQL")}}, nil)

	ctx := context.Background()
	o.runOnce(ctx)
	if n := coll.callCount(); n != 1 {
		t.Fatalf("第 1 轮 fetch 次数 = %d, want 1", n)
	}
	if o.state[1].skipRemaining != 1 {
		t.Fatalf("首次失败 skipRemaining = %d, want 1", o.state[1].skipRemaining)
	}

	o.runOnce(ctx)
	if n := coll.callCount(); n != 1 {
		t.Fatalf("第 2 轮应退避跳过，fetch 次数 = %d, want 1", n)
	}

	o.runOnce(ctx)
	if n := coll.callCount(); n != 2 {
		t.Fatalf("第 3 轮应恢复重试，fetch 次数 = %d, want 2", n)
	}
	if o.state[1].failCount != 2 {
		t.Fatalf("failCount = %d, want 2", o.state[1].failCount)
	}
}

// 成功后失败计数与退避清零。
func TestBackoffResetOnSuccess(t *testing.T) {
	var calls int32
	coll := &fakeCollector{typ: database.TypeMySQL, fn: func(_ context.Context, _ database.ConnectionConfig, _ string, _ int) ([]models.SlowQuery, string, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			return nil, "", errors.New("once fail")
		}
		return []models.SlowQuery{oneEvent(1)}, "N1", nil
	}}
	st := newFakeStore(nil)
	o := newTestOrchestrator(t, nil, st,
		map[string]collect.Collector{"MySQL": coll}, &fakeLoader{instances: []Instance{inst(1, "MySQL")}}, nil)

	ctx := context.Background()
	o.runOnce(ctx) // 失败，skip=1
	o.runOnce(ctx) // 退避跳过
	o.runOnce(ctx) // 成功
	if stt := o.state[1]; stt.failCount != 0 || stt.skipRemaining != 0 {
		t.Fatalf("成功后 failCount=%d skipRemaining=%d, want 0/0", stt.failCount, stt.skipRemaining)
	}
	if cursor := st.saved[1]; cursor != "N1" {
		t.Fatalf("cursor = %q, want N1", cursor)
	}
	o.runOnce(ctx) // 成功后下一轮正常执行（无退避）
	if n := coll.callCount(); n != 3 {
		t.Fatalf("第 4 轮 fetch 次数 = %d, want 3（无退避）", n)
	}
}

// 锁未获得：整轮跳过。
func TestLockNotAcquiredSkipsRound(t *testing.T) {
	coll := &fakeCollector{typ: database.TypeMySQL}
	lock := &fakeLock{acquired: false}
	o := newTestOrchestrator(t, nil, newFakeStore(nil),
		map[string]collect.Collector{"MySQL": coll}, &fakeLoader{instances: []Instance{inst(1, "MySQL")}}, lock)

	o.runOnce(context.Background())

	if n := coll.callCount(); n != 0 {
		t.Fatalf("未获锁不应采集，fetch 次数 = %d", n)
	}
	if n := atomic.LoadInt32(&lock.acquires); n != 1 {
		t.Fatalf("acquires = %d, want 1", n)
	}
}

// 锁获得：本轮结束后释放。
func TestLockAcquiredAndReleased(t *testing.T) {
	coll := &fakeCollector{typ: database.TypeMySQL}
	lock := &fakeLock{acquired: true}
	o := newTestOrchestrator(t, nil, newFakeStore(nil),
		map[string]collect.Collector{"MySQL": coll}, &fakeLoader{instances: []Instance{inst(1, "MySQL")}}, lock)

	o.runOnce(context.Background())

	if n := coll.callCount(); n != 1 {
		t.Fatalf("fetch 次数 = %d, want 1", n)
	}
	if n := atomic.LoadInt32(&lock.releases); n != 1 {
		t.Fatalf("releases = %d, want 1", n)
	}
}

// 锁获取出错：保守跳过本轮（宁可少采不越锁）。
func TestLockAcquireErrorSkipsRound(t *testing.T) {
	coll := &fakeCollector{typ: database.TypeMySQL}
	lock := &fakeLock{acqErr: errors.New("redis down")}
	o := newTestOrchestrator(t, nil, newFakeStore(nil),
		map[string]collect.Collector{"MySQL": coll}, &fakeLoader{instances: []Instance{inst(1, "MySQL")}}, lock)

	o.runOnce(context.Background())
	if n := coll.callCount(); n != 0 {
		t.Fatalf("锁出错不应采集，fetch 次数 = %d", n)
	}
}

// 有界并发：同时在途的 Fetch 不超过并发上限。
func TestConcurrencyCap(t *testing.T) {
	var inflight, maxInflight int32
	coll := &fakeCollector{typ: database.TypeMySQL, fn: func(_ context.Context, _ database.ConnectionConfig, _ string, _ int) ([]models.SlowQuery, string, error) {
		cur := atomic.AddInt32(&inflight, 1)
		for {
			m := atomic.LoadInt32(&maxInflight)
			if cur <= m || atomic.CompareAndSwapInt32(&maxInflight, m, cur) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		atomic.AddInt32(&inflight, -1)
		return nil, "N", nil
	}}
	instances := make([]Instance, 0, 10)
	for i := uint(1); i <= 10; i++ {
		instances = append(instances, inst(i, "MySQL"))
	}
	o := newTestOrchestrator(t, nil, newFakeStore(nil),
		map[string]collect.Collector{"MySQL": coll}, &fakeLoader{instances: instances}, nil)
	o.concurrency = 4

	o.runOnce(context.Background())

	got := atomic.LoadInt32(&maxInflight)
	if got > 4 {
		t.Fatalf("最大并发 = %d, want <= 4", got)
	}
	if got < 2 {
		t.Fatalf("最大并发 = %d, want >= 2（应并发执行）", got)
	}
}

// 配置显式指定 instances 时只采集列出的 ID。
func TestInstanceFilterByConfig(t *testing.T) {
	coll := &fakeCollector{typ: database.TypeMySQL}
	cfg := validConfig()
	cfg.Instances = []InstanceSpec{{ID: 2}, {ID: 3}}
	o := newTestOrchestrator(t, cfg, newFakeStore(nil),
		map[string]collect.Collector{"MySQL": coll},
		&fakeLoader{instances: []Instance{inst(1, "MySQL"), inst(2, "MySQL"), inst(3, "MySQL"), inst(4, "MySQL")}}, nil)

	o.runOnce(context.Background())

	if n := coll.callCount(); n != 2 {
		t.Fatalf("fetch 次数 = %d, want 2", n)
	}
	for _, id := range []uint{1, 4} {
		if _, called := coll.lastCursorFor(id); called {
			t.Fatalf("实例 %d 不应被采集", id)
		}
	}
	for _, id := range []uint{2, 3} {
		if _, called := coll.lastCursorFor(id); !called {
			t.Fatalf("实例 %d 应被采集", id)
		}
	}
}

// 不受支持的 db_type：记失败继续（不影响其他实例）。
func TestUnsupportedDbTypeIsolated(t *testing.T) {
	good := &fakeCollector{typ: database.TypeMySQL}
	o := newTestOrchestrator(t, nil, newFakeStore(nil),
		map[string]collect.Collector{"MySQL": good},
		&fakeLoader{instances: []Instance{inst(1, "Oracle"), inst(2, "MySQL")}}, nil)

	o.runOnce(context.Background())

	if _, called := collLastFor(good, 2); !called {
		t.Fatalf("实例 2 应正常采集")
	}
	if _, called := collLastFor(good, 1); called {
		t.Fatalf("实例 1（不受支持类型）不应有 fetch 调用")
	}
	if o.state[1].failCount == 0 {
		t.Fatalf("实例 1 应记入失败计数")
	}
	if o.state[2].failCount != 0 {
		t.Fatalf("实例 2 不应受实例 1 失败影响")
	}
}

func collLastFor(f *fakeCollector, id uint) (string, bool) { return f.lastCursorFor(id) }

// 实例密码解密失败：该实例记失败，游标不推进。
func TestDecryptFailureIsRecorded(t *testing.T) {
	coll := &fakeCollector{typ: database.TypeMySQL}
	o := newTestOrchestrator(t, nil, newFakeStore(nil),
		map[string]collect.Collector{"MySQL": coll}, &fakeLoader{instances: []Instance{inst(1, "MySQL")}}, nil)
	o.decrypt = func(string) (string, error) { return "", errors.New("bad key") }

	o.runOnce(context.Background())

	if n := coll.callCount(); n != 0 {
		t.Fatalf("解密失败不应发起 Fetch，次数 = %d", n)
	}
	if o.state[1].failCount == 0 {
		t.Fatalf("解密失败应记入失败计数")
	}
}

// 退避封顶：连续失败时跳轮数不超过 maxBackoffRounds。
func TestBackoffCapAtMaxRounds(t *testing.T) {
	coll := &fakeCollector{typ: database.TypeMySQL, fn: func(_ context.Context, _ database.ConnectionConfig, _ string, _ int) ([]models.SlowQuery, string, error) {
		return nil, "", errors.New("always fail")
	}}
	o := newTestOrchestrator(t, nil, newFakeStore(nil),
		map[string]collect.Collector{"MySQL": coll}, &fakeLoader{instances: []Instance{inst(1, "MySQL")}}, nil)

	// 预置已连续失败 10 次（跳轮已耗尽），本轮再次失败后跳轮数必须封顶
	o.mu.Lock()
	o.state[1] = &instanceState{failCount: maxBackoffRounds}
	o.mu.Unlock()

	o.runOnce(context.Background())

	if st := o.state[1]; st.failCount != maxBackoffRounds+1 {
		t.Fatalf("failCount = %d, want %d", st.failCount, maxBackoffRounds+1)
	}
	if st := o.state[1]; st.skipRemaining != maxBackoffRounds {
		t.Fatalf("skipRemaining = %d, want 封顶 %d", st.skipRemaining, maxBackoffRounds)
	}
}

// GetCursor 失败：不发起 Fetch、记入失败计数（游标读取是闭环第一步，
// 失败等同于本轮无法安全采集）。
func TestGetCursorFailureRecorded(t *testing.T) {
	coll := &fakeCollector{typ: database.TypeMySQL}
	st := newFakeStore(nil)
	st.getErr = errors.New("store down")
	o := newTestOrchestrator(t, nil, st,
		map[string]collect.Collector{"MySQL": coll}, &fakeLoader{instances: []Instance{inst(1, "MySQL")}}, nil)

	o.runOnce(context.Background())

	if n := coll.callCount(); n != 0 {
		t.Fatalf("游标读取失败不应发起 Fetch, 次数 = %d", n)
	}
	if o.state[1].failCount == 0 {
		t.Fatal("游标读取失败应记入失败计数")
	}
	if len(st.saved) != 0 {
		t.Fatalf("游标读取失败不应写游标, saved = %v", st.saved)
	}
}

// 锁释放失败仅告警（TTL 兜底过期），不影响本轮采集结果。
func TestReleaseErrorDoesNotAffectRound(t *testing.T) {
	coll := &fakeCollector{typ: database.TypeMySQL}
	lock := &fakeLock{acquired: true, releaseErr: errors.New("redis down on release")}
	st := newFakeStore(nil)
	o := newTestOrchestrator(t, nil, st,
		map[string]collect.Collector{"MySQL": coll}, &fakeLoader{instances: []Instance{inst(1, "MySQL")}}, lock)

	o.runOnce(context.Background())

	if n := coll.callCount(); n != 1 {
		t.Fatalf("锁释放失败不应影响本轮采集, fetch 次数 = %d", n)
	}
	if _, ok := st.saved[1]; !ok {
		t.Fatal("锁释放失败不应中断游标保存")
	}
}

// ---------- 初始游标约束（各采集器游标语义映射） ----------

// 空游标首采时按 db_type 传递初始时间下界：
// TiDB/Doris 毫秒格式、ClickHouse 秒格式、MySQL/Redis 传空。
func TestInitialCursorMapping(t *testing.T) {
	o := newTestOrchestrator(t, nil, newFakeStore(nil), nil, &fakeLoader{}, nil)

	tests := []struct {
		dbType string
		layout string // 空 = 期望传空串
	}{
		{dbType: "TiDB", layout: "2006-01-02 15:04:05.000"},
		{dbType: "Doris", layout: "2006-01-02 15:04:05.000"},
		{dbType: "ClickHouse", layout: "2006-01-02 15:04:05"},
		{dbType: "MySQL"},
		{dbType: "Redis"},
	}

	want := fixedNow().Add(-10 * time.Minute)
	for _, tt := range tests {
		got := o.initialCursor(tt.dbType)
		if tt.layout == "" {
			if got != "" {
				t.Fatalf("%s: 初始游标 = %q, want 空串", tt.dbType, got)
			}
			continue
		}
		parsed, err := time.ParseInLocation(tt.layout, got, time.Local)
		if err != nil {
			t.Fatalf("%s: 初始游标 %q 不符合格式 %s: %v", tt.dbType, got, tt.layout, err)
		}
		if !parsed.Equal(want) {
			t.Fatalf("%s: 初始游标 = %s, want %s", tt.dbType, parsed.Format(tt.layout), want.Format(tt.layout))
		}
	}
}

// 已有游标时原样传递，不叠加初始下界。
func TestExistingCursorPassedThrough(t *testing.T) {
	coll := &fakeCollector{typ: database.TypeTiDB}
	st := newFakeStore(map[uint]string{1: "2026-12-19 08:00:00.000"})
	o := newTestOrchestrator(t, nil, st,
		map[string]collect.Collector{"TiDB": coll}, &fakeLoader{instances: []Instance{inst(1, "TiDB")}}, nil)

	o.runOnce(context.Background())

	got, ok := coll.lastCursorFor(1)
	if !ok {
		t.Fatal("应发生 Fetch")
	}
	if got != "2026-12-19 08:00:00.000" {
		t.Fatalf("cursor = %q, want 原样传递", got)
	}
}

// batchLimit 透传给 Fetch。
func TestBatchLimitPassedThrough(t *testing.T) {
	coll := &fakeCollector{typ: database.TypeMySQL}
	o := newTestOrchestrator(t, nil, newFakeStore(nil),
		map[string]collect.Collector{"MySQL": coll}, &fakeLoader{instances: []Instance{inst(1, "MySQL")}}, nil)

	o.runOnce(context.Background())

	coll.mu.Lock()
	last := coll.calls[len(coll.calls)-1]
	coll.mu.Unlock()
	if !strings.HasSuffix(last, "|200") {
		t.Fatalf("batchLimit 未透传: %q", last)
	}
}

// Redis 实例：cfg.Schema 承载 db_number 数字串（D3c 契约）。
func TestRedisSchemaCarriesDBNumber(t *testing.T) {
	var gotSchema string
	var gotPass string
	coll := &fakeCollector{typ: database.TypeRedis, fn: func(_ context.Context, cfg database.ConnectionConfig, _ string, _ int) ([]models.SlowQuery, string, error) {
		gotSchema = cfg.Schema
		gotPass = cfg.Password
		return nil, "0", nil
	}}
	redisInst := inst(7, "Redis")
	redisInst.DBNumber = 3
	o := newTestOrchestrator(t, nil, newFakeStore(nil),
		map[string]collect.Collector{"Redis": coll}, &fakeLoader{instances: []Instance{redisInst}}, nil)

	o.runOnce(context.Background())

	if gotSchema != "3" {
		t.Fatalf("Redis cfg.Schema = %q, want \"3\"（db_number 数字串）", gotSchema)
	}
	if gotPass != "dec:cipher" {
		t.Fatalf("Redis 密码未解密: %q", gotPass)
	}
}

// 实例清单读取失败：整轮跳过且不采任何实例。
func TestLoaderErrorSkipsRound(t *testing.T) {
	coll := &fakeCollector{typ: database.TypeMySQL}
	o := newTestOrchestrator(t, nil, newFakeStore(nil),
		map[string]collect.Collector{"MySQL": coll},
		&fakeLoader{err: errors.New("platform db down")}, nil)

	o.runOnce(context.Background())
	if n := coll.callCount(); n != 0 {
		t.Fatalf("清单读取失败不应采集，fetch 次数 = %d", n)
	}
}

// ---------- 优雅退出 ----------

// SIGTERM → ctx 取消：Run 返回时进行中的一轮已等待完成（游标已落库），
// 且锁释放成功（释放不得携带已取消的 ctx）。
func TestGracefulExitWaitsInFlightRound(t *testing.T) {
	started := make(chan struct{})
	coll := &fakeCollector{typ: database.TypeMySQL, fn: func(ctx context.Context, _ database.ConnectionConfig, _ string, _ int) ([]models.SlowQuery, string, error) {
		close(started)
		time.Sleep(150 * time.Millisecond) // 模拟在途采集（假实现忽略 ctx）
		return []models.SlowQuery{oneEvent(1)}, "N1", nil
	}}
	st := newFakeStore(nil)
	cfg := validConfig()
	cfg.IntervalSeconds = 1 // 轮询间隔远大于采集时长，只会跑一轮
	// 带锁运行：Run 返回时必须已释放锁（且释放所用 context 未被取消——
	// 否则真实 RedisLock.Release 必然失败，锁滞留至 TTL 过期引入采集空窗）。
	lock := &ctxAwareLock{fakeLock: fakeLock{acquired: true}}
	o := newTestOrchestrator(t, cfg, st,
		map[string]collect.Collector{"MySQL": coll}, &fakeLoader{instances: []Instance{inst(1, "MySQL")}}, lock)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- o.Run(ctx) }()

	<-started // 等待首轮 Fetch 开始
	cancel()  // 采集进行中发出退出信号
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run 应优雅返回 nil, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run 未在预期时间内退出")
	}

	if cursor := st.saved[1]; cursor != "N1" {
		t.Fatalf("进行中的一轮应等待完成并推进游标, got %q", cursor)
	}
	if n := atomic.LoadInt32(&lock.releases); n != 1 {
		t.Fatalf("锁释放次数 = %d, want 1", n)
	}
	if n := atomic.LoadInt32(&lock.liveReleases); n != 1 {
		t.Fatal("锁释放必须使用未取消的 context（否则带锁重启时锁滞留至 TTL，引入采集空窗）")
	}
}

// ---------- 配置加载 ----------

func writeTempYAML(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "collector.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfigValidation(t *testing.T) {
	base := `
app:
  secret_key: "12345678901234567890123456789012"
platform_db:
  host: 127.0.0.1
  port: 3306
  database: go_rds
  username: root
  password: "123123"
storage_dsn: "root:123123@tcp(127.0.0.1:3306)/go_rds_slowquery?charset=utf8mb4"
redis_addr: "127.0.0.1:6379"
redis_db: 0
lock_key: "gorods:collector:lock"
lock_ttl_seconds: 600
interval_seconds: 300
lookback_minutes: 10
batch_limit: 200
max_sql_len: 16384
instances: []
`

	tests := []struct {
		name    string
		mutate  func(y string) string
		wantErr string
	}{
		{
			name: "缺 storage_dsn",
			mutate: func(y string) string {
				return strings.Replace(y, `storage_dsn: "root:123123@tcp(127.0.0.1:3306)/go_rds_slowquery?charset=utf8mb4"`, "", 1)
			},
			wantErr: "storage_dsn",
		},
		{
			name:    "缺 platform_db.host",
			mutate:  func(y string) string { return strings.Replace(y, "  host: 127.0.0.1", "", 1) },
			wantErr: "platform_db.host",
		},
		{
			name: "缺 app.secret_key",
			mutate: func(y string) string {
				return strings.Replace(y, `  secret_key: "12345678901234567890123456789012"`, "", 1)
			},
			wantErr: "secret_key",
		},
		{
			name:    "secret_key 长度非 32",
			mutate:  func(y string) string { return strings.Replace(y, "12345678901234567890123456789012", "short-key", 1) },
			wantErr: "32",
		},
		{
			name:    "lock_ttl_seconds 不大于 interval_seconds",
			mutate:  func(y string) string { return strings.Replace(y, "lock_ttl_seconds: 600", "lock_ttl_seconds: 100", 1) },
			wantErr: "lock_ttl_seconds",
		},
		{
			name:   "合法最小配置",
			mutate: func(y string) string { return y },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeTempYAML(t, tt.mutate(base))
			cfg, err := LoadConfig(path)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("期望加载成功, got %v", err)
				}
				if cfg.IntervalSeconds != 300 || cfg.BatchLimit != 200 {
					t.Fatalf("字段未正确绑定: %+v", cfg)
				}
				return
			}
			if err == nil {
				t.Fatalf("期望报错含 %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("错误信息应含 %q, got %v", tt.wantErr, err)
			}
		})
	}
}

// 示例配置必须可被加载并通过校验（防止示例腐化）。
func TestExampleConfigLoads(t *testing.T) {
	cfg, err := LoadConfig("../../../collector.example.yaml")
	if err != nil {
		t.Fatalf("示例配置加载失败: %v", err)
	}
	if cfg.StorageDSN == "" {
		t.Fatal("storage_dsn 不应为空")
	}
	if cfg.IntervalSeconds != 300 {
		t.Fatalf("interval_seconds = %d, want 300", cfg.IntervalSeconds)
	}
	if cfg.BatchLimit != 200 {
		t.Fatalf("batch_limit = %d, want 200", cfg.BatchLimit)
	}
	if cfg.LookbackMinutes != 10 {
		t.Fatalf("lookback_minutes = %d, want 10", cfg.LookbackMinutes)
	}
	if len(cfg.Instances) != 0 {
		t.Fatalf("instances 应为空列表, got %d 项", len(cfg.Instances))
	}
}

// RedisAddr 留空：单实例部署跳过互斥，TTL 不校验。
func TestLoadConfigWithoutRedis(t *testing.T) {
	y := `
app:
  secret_key: "12345678901234567890123456789012"
platform_db:
  host: h
  database: go_rds
  username: root
storage_dsn: "root:x@tcp(127.0.0.1:3306)/go_rds_slowquery"
interval_seconds: 900
lock_ttl_seconds: 100
`
	path := writeTempYAML(t, y)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("无 Redis 配置应加载成功, got %v", err)
	}
	if cfg.IntervalSeconds != 900 {
		t.Fatalf("interval_seconds = %d, want 900", cfg.IntervalSeconds)
	}
}

// 平台库 DSN 构造：parseTime/loc/charset 齐备。
func TestBuildPlatformDSN(t *testing.T) {
	dsn := buildPlatformDSN(PlatformDBConfig{
		Host: "10.0.0.1", Port: 3307, Database: "go_rds", Username: "root", Password: "p@ss",
	})
	for _, want := range []string{"root:p@ss@tcp(10.0.0.1:3307)/go_rds", "parseTime=true", "loc=Local", "charset=utf8mb4"} {
		if !strings.Contains(dsn, want) {
			t.Fatalf("DSN %q 缺少 %q", dsn, want)
		}
	}
}
