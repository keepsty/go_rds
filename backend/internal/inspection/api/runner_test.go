package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/keepsty/go_rds/internal/config"
	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/alert"
	"github.com/keepsty/go_rds/internal/inspection/governance"
	"github.com/keepsty/go_rds/internal/inspection/models"
	"github.com/keepsty/go_rds/internal/inspection/prom"

	commonModels "github.com/keepsty/go_rds/internal/common/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// ---------- mock 实现 ----------

// mockRunner 巡检执行假实现：返回预设结果/错误并记录调用。
type mockRunner struct {
	mu      sync.Mutex
	calls   []uint
	results map[uint]models.InspectionResult
	errs    map[uint]error
}

func (m *mockRunner) Run(_ context.Context, cfg database.ConnectionConfig, _ database.DatabaseType) (models.InspectionResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, cfg.InstanceID)
	if err, ok := m.errs[cfg.InstanceID]; ok {
		return models.InspectionResult{}, err
	}
	return m.results[cfg.InstanceID], nil
}

func (m *mockRunner) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

// criticalResult 构造含一条活跃 critical finding 的结果（ItemsJSON 已由
// engine 侧口径填充：Category/FindingKey/Fingerprint）。
func criticalResult(instanceID uint, findingKey, category string) models.InspectionResult {
	items := []models.ItemResult{
		{RuleID: "MYSQL-SLOW-002", Severity: models.SeverityCritical, Category: category,
			FindingKey: findingKey, Detail: "慢查询超阈值"},
	}
	data := marshalItems(items)
	return models.InspectionResult{
		InstanceID: instanceID, DBType: "MySQL", Status: models.StatusCompleted,
		ItemsJSON: data, RuleVersion: "v1",
	}
}

func marshalItems(items []models.ItemResult) string {
	data, _ := json.Marshal(items)
	return string(data)
}

// fakeHTTPClient HTTP 假实现（记录请求，返回 2xx）。
type fakeHTTPClient struct {
	status int
	reqs   []*http.Request
	bodies []string
}

func (f *fakeHTTPClient) Do(req *http.Request) (*http.Response, error) {
	f.reqs = append(f.reqs, req)
	body, _ := io.ReadAll(req.Body)
	f.bodies = append(f.bodies, string(body))
	return &http.Response{StatusCode: f.status, Body: io.NopCloser(strings.NewReader(""))}, nil
}

// mockLock SetNX 锁假实现：可预设抢锁失败。
type mockLock struct {
	setnxOK bool // SetNX 返回值
	setnxEr error
	locked  bool
	deleted bool
}

func (m *mockLock) SetNX(_ context.Context, _ string, _ interface{}, _ time.Duration) (bool, error) {
	if m.setnxEr != nil {
		return false, m.setnxEr
	}
	m.locked = m.setnxOK
	return m.setnxOK, nil
}

func (m *mockLock) Del(_ context.Context, _ ...string) error {
	m.deleted = true
	return nil
}

// passthroughDecrypt 解密透传（测试不需要真实加密）。
func passthroughDecrypt(s string) (string, error) { return s, nil }

// collectLog 日志收集。
func collectLog(mu *sync.Mutex, out *[]string) LogFunc {
	return func(format string, args ...interface{}) {
		mu.Lock()
		defer mu.Unlock()
		*out = append(*out, fmt.Sprintf(format, args...))
	}
}

func testInstance(id uint) commonModels.InsightInstances {
	return commonModels.InsightInstances{Model: &commonModels.Model{ID: uint64(id)},
		Hostname: fmt.Sprintf("host-%d", id), Port: 3306,
		User: "u", Password: "enc", DbType: "MySQL"}
}

// seedInstance 原生 SQL 插入实例行（db_type 走 CAST AS BLOB——EnumType.Scan
// 断言 []byte，SQLite TEXT 存储类经驱动返回 string 会 panic，见 services_test
// newTestDB 注释）。
func seedInstance(t *testing.T, db *gorm.DB, id uint) {
	t.Helper()
	require.NoError(t, db.Exec(
		`INSERT INTO insight_instances (id, hostname, port, user, password, db_type, use_type)
		 VALUES (?, ?, ?, ?, ?, CAST(? AS BLOB), CAST('工单' AS BLOB))`,
		id, fmt.Sprintf("host-%d", id), 3306, "u", "enc", "MySQL").Error)
}

func newTestDeps(db *gorm.DB, runner InstanceRunner, logs *[]string, mu *sync.Mutex) *InstanceDeps {
	return &InstanceDeps{
		DB:         db,
		Runner:     runner,
		Alerter:    alert.NewAlerter(nil),
		Pusher:     &prom.Pusher{}, // URL 空 = 禁用
		AlertRules: []alert.Rule{{Category: "*", MinSeverity: models.SeverityCritical}},
		Decrypt:    passthroughDecrypt,
		Log:        collectLog(mu, logs),
	}
}

func TestRunInstanceOnceAlertsPersisted(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	runner := &mockRunner{results: map[uint]models.InspectionResult{
		1: criticalResult(1, "digest-9", "slow_queries"),
	}}
	var logs []string
	var mu sync.Mutex
	deps := newTestDeps(db, runner, &logs, &mu)

	inst := testInstance(1)
	summary, err := runInstanceOnce(ctx, deps, &inst)
	require.NoError(t, err)
	assert.Equal(t, models.StatusCompleted, summary.Status)
	assert.Equal(t, 1, summary.RuleCount)
	assert.Equal(t, 1, summary.AlertCount)
	assert.False(t, summary.Pushed) // URL 空 = 禁用

	// 告警落库（inspection_alerts）。
	var alerts []alert.InspectionAlert
	require.NoError(t, db.Find(&alerts).Error)
	require.Len(t, alerts, 1)
	assert.Equal(t, "*|critical", alerts[0].RuleID)
	assert.Equal(t, uint(1), alerts[0].InstanceID)
}

func TestRunInstanceOnceDecryptFailure(t *testing.T) {
	db := newTestDB(t)
	var logs []string
	var mu sync.Mutex
	deps := newTestDeps(db, &mockRunner{}, &logs, &mu)
	deps.Decrypt = func(string) (string, error) { return "", errors.New("bad key") }

	inst := testInstance(1)
	_, err := runInstanceOnce(context.Background(), deps, &inst)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "解密实例")
}

func TestRunInstanceOnceRunnerFailureSkipsPostProcess(t *testing.T) {
	db := newTestDB(t)
	var logs []string
	var mu sync.Mutex
	runner := &mockRunner{errs: map[uint]error{1: errors.New("connection refused")}}
	deps := newTestDeps(db, runner, &logs, &mu)

	inst := testInstance(1)
	_, err := runInstanceOnce(context.Background(), deps, &inst)
	require.Error(t, err)

	// 失败不落告警。
	var count int64
	require.NoError(t, db.Model(&alert.InspectionAlert{}).Count(&count).Error)
	assert.Equal(t, int64(0), count)
}

func TestRunInstanceOncePromPush(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	client := &fakeHTTPClient{status: 200}
	pusher := prom.NewPusherWithClient("http://pg:9091", "db_inspector", client)

	runner := &mockRunner{results: map[uint]models.InspectionResult{
		1: criticalResult(1, "digest-7", "slow_queries"),
	}}
	var logs []string
	var mu sync.Mutex
	deps := newTestDeps(db, runner, &logs, &mu)
	deps.Pusher = pusher

	inst := testInstance(1)
	summary, err := runInstanceOnce(ctx, deps, &inst)
	require.NoError(t, err)
	assert.True(t, summary.Pushed)
	require.Len(t, client.reqs, 1)
	assert.Contains(t, client.bodies[0], "instance=\"host-1\"")

	// 推送状态落库（prometheus_push_state）。
	var states []prom.PushState
	require.NoError(t, db.Find(&states).Error)
	require.Len(t, states, 1)
	assert.Equal(t, governance.Fingerprint("digest-7"), states[0].Fingerprint)
}

func TestRunRoundLockAndConcurrency(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	// 三个实例，全部成功。
	runner := &mockRunner{results: map[uint]models.InspectionResult{
		1: criticalResult(1, "d1", "c"),
		2: criticalResult(2, "d2", "c"),
		3: {InstanceID: 3, DBType: "MySQL", Status: models.StatusCompleted, ItemsJSON: "[]"},
	}}
	for _, id := range []uint{1, 2, 3} {
		seedInstance(t, db, id)
	}

	var logs []string
	var mu sync.Mutex
	lock := &mockLock{setnxOK: true}

	deps := RoundDeps{
		DB:      db,
		Lock:    lock,
		Cfg:     config.Inspection{Enabled: true},
		Runner:  runner,
		Decrypt: passthroughDecrypt,
		Alerter: alert.NewAlerter(nil),
		Pusher:  &prom.Pusher{},
		Log:     collectLog(&mu, &logs),
		Now:     time.Now,
	}
	summary := runRound(ctx, deps)
	assert.False(t, summary.Skipped)
	assert.Equal(t, 3, summary.Total)
	assert.Equal(t, 3, summary.OK)
	assert.Equal(t, 0, summary.Failed)
	assert.Equal(t, 2, summary.Alerts)
	assert.Equal(t, 3, runner.callCount())
	assert.True(t, lock.deleted) // defer 释放锁

	// 锁被占 → 本轮跳过。
	lock2 := &mockLock{setnxOK: false}
	deps.Lock = lock2
	summary = runRound(ctx, deps)
	assert.True(t, summary.Skipped)
	assert.Equal(t, 0, summary.Total) // 抢锁失败不读实例清单
	assert.Equal(t, 3, runner.callCount())

	// 锁获取报错 → 本轮跳过。
	lock3 := &mockLock{setnxEr: errors.New("redis down")}
	deps.Lock = lock3
	summary = runRound(ctx, deps)
	assert.True(t, summary.Skipped)

	// 单实例失败退避跳过：其余实例继续。
	runner2 := &mockRunner{
		results: map[uint]models.InspectionResult{
			1: {InstanceID: 1, Status: models.StatusCompleted, ItemsJSON: "[]"},
			2: {InstanceID: 2, Status: models.StatusCompleted, ItemsJSON: "[]"},
			3: {InstanceID: 3, Status: models.StatusCompleted, ItemsJSON: "[]"},
		},
		errs: map[uint]error{2: errors.New("timeout")},
	}
	deps.Runner = runner2
	deps.Lock = &mockLock{setnxOK: true}
	summary = runRound(ctx, deps)
	assert.Equal(t, 3, summary.Total)
	assert.Equal(t, 2, summary.OK)
	assert.Equal(t, 1, summary.Failed)
}

func TestRunRoundEmptyInstances(t *testing.T) {
	db := newTestDB(t)
	var logs []string
	var mu sync.Mutex
	deps := RoundDeps{
		DB: db, Cfg: config.Inspection{Enabled: true},
		Runner: &mockRunner{}, Decrypt: passthroughDecrypt,
		Pusher: &prom.Pusher{}, Log: collectLog(&mu, &logs), Now: time.Now,
	}
	summary := runRound(context.Background(), deps)
	assert.Equal(t, 0, summary.Total)
	assert.Equal(t, 0, summary.OK)
}

// testRunIDSeq 手动触发限流测试的实例 ID 计数器（包级，跨 -count 复跑递增）。
var testRunIDSeq int64

func TestTryAcquireRunReentryAndCooldown(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.Local)

	// lastManualRun 为包级状态：用唯一实例 ID 隔离，避免 -count>1 复跑时
	// 上轮冷却残留影响断言。
	id := uint(atomic.AddInt64(&testRunIDSeq, 1) + 100000)

	ok, reentry := tryAcquireRun(id, now)
	require.True(t, ok)
	assert.False(t, reentry)

	// 执行中重入 → 409。
	ok, reentry = tryAcquireRun(id, now.Add(5*time.Second))
	assert.False(t, ok)
	assert.True(t, reentry)

	releaseRun(id, now)

	// 冷却期内 → 429。
	ok, reentry = tryAcquireRun(id, now.Add(30*time.Second))
	assert.False(t, ok)
	assert.False(t, reentry)

	// 冷却过期 → 放行。
	ok, reentry = tryAcquireRun(id, now.Add(61*time.Second))
	assert.True(t, ok)
	assert.False(t, reentry)
	releaseRun(id, now.Add(61*time.Second))
}

func TestAlertRulesFromConfig(t *testing.T) {
	// 空配置 → 默认一条 critical 全分类。
	rules := alertRulesFromConfig(config.Inspection{})
	require.Len(t, rules, 1)
	assert.Equal(t, "*", rules[0].Category)
	assert.Equal(t, models.SeverityCritical, rules[0].MinSeverity)

	// 配置透传。
	rules = alertRulesFromConfig(config.Inspection{
		AlertRules: []config.InspectionAlertRule{
			{Category: "locks", MinSeverity: "warning", CooldownMinutes: 10},
		},
	})
	require.Len(t, rules, 1)
	assert.Equal(t, "locks", rules[0].Category)
	assert.Equal(t, "warning", rules[0].MinSeverity)
	assert.Equal(t, 10, rules[0].CooldownMinutes)
}
