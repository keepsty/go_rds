package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fmt"
	"github.com/keepsty/go_rds/internal/inspection/alert"
	"github.com/keepsty/go_rds/internal/inspection/governance"
	"github.com/keepsty/go_rds/internal/inspection/models"

	"github.com/keepsty/go_rds/internal/inspection/prom"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// testDBSeq 测试库序号：每用例独立的命名共享内存库。不用匿名 file::memory:
// ——组合测试运行时曾在多连接/多 *gorm.DB 实例场景出现 database/sql 开连
// 阻塞；命名共享库 + 用例结束 Close 规避。
var testDBSeq int

// newTestDB 独立内存库：AutoMigrate 巡检结果/治理状态/告警/推送状态四表。
// insight_instances 不走 AutoMigrate——其 UseType/DbType 列的 MySQL ENUM
// 定义在 SQLite 产生语法错误，改为手建最小表（覆盖 runner 扫描所需列）。
func newTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	testDBSeq++
	dsn := fmt.Sprintf("file:api_test_db_%d?mode=memory&cache=shared", testDBSeq)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	// 单连接池：SQLite 共享缓存库并发写会报 database is locked（runner
	// 有界并发 worker 落告警场景），限单连接串行化访问。
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	require.NoError(t, db.AutoMigrate(
		&models.InspectionResult{},
		&governance.FindingStatus{},
		&alert.InspectionAlert{},
		&prom.PushState{},
	))
	// db_type/use_type 声明为 BLOB：EnumType.Scan 断言 []byte（MySQL 驱动
	// 语义），SQLite 驱动对 TEXT 列返回 string 会 panic（且 panic 在 gorm
	// 回调内会卡死 Rows.Close）——BLOB 列驱动返回 []byte，规避该差异。
	require.NoError(t, db.Exec(`CREATE TABLE insight_instances (
		id INTEGER PRIMARY KEY,
		instance_id TEXT DEFAULT '',
		hostname TEXT DEFAULT '',
		port INTEGER DEFAULT 0,
		user TEXT DEFAULT '',
		password TEXT DEFAULT '',
		db_type BLOB DEFAULT 'MySQL',
		use_type BLOB DEFAULT '工单',
		db_number INTEGER DEFAULT 0,
		environment INTEGER,
		organization_key TEXT DEFAULT '',
		organization_path JSON,
		remark TEXT DEFAULT '',
		created_at DATETIME,
		updated_at DATETIME
	)`).Error)
	return db
}

// seedResult 落一条巡检结果（items 为 ItemsJSON 内容）。
func seedResult(t *testing.T, db *gorm.DB, instanceID uint, startedAt time.Time, items []models.ItemResult) models.InspectionResult {
	t.Helper()
	if items == nil {
		items = []models.ItemResult{}
	}
	data, err := json.Marshal(items)
	require.NoError(t, err)
	res := models.InspectionResult{
		InstanceID:  instanceID,
		DBType:      "MySQL",
		Status:      models.StatusCompleted,
		StartedAt:   startedAt,
		FinishedAt:  startedAt.Add(time.Minute),
		ItemsJSON:   string(data),
		RuleVersion: "v1",
	}
	require.NoError(t, db.Create(&res).Error)
	return res
}

func TestListInstanceResultsStripsItems(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	seedResult(t, db, 1, time.Now(), []models.ItemResult{{RuleID: "R1", Severity: models.SeverityOK, Detail: "d"}})
	seedResult(t, db, 1, time.Now(), nil)

	list, total, err := ListInstanceResults(ctx, db, 1, 1, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	require.Len(t, list, 2)

	// 列表项序列化不含 items_json（ResultSummary 无该字段）。
	data, _ := json.Marshal(list)
	assert.NotContains(t, string(data), "items_json")

	// 分页。
	page2, total, err := ListInstanceResults(ctx, db, 1, 2, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	assert.Len(t, page2, 1)
}

func TestGetResultDetailJoinsStatus(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	items := []models.ItemResult{
		{RuleID: "MYSQL-SLOW-002", Severity: models.SeverityCritical, Category: "slow_queries",
			FindingKey: "db1.tbl1", Detail: "慢查询超阈值"},
		{RuleID: "MYSQL-CONN-001", Severity: models.SeverityOK, Category: "connections",
			FindingKey: "conn-count", Detail: "正常"},
		{RuleID: "MYSQL-LOCK-004", Severity: models.SeverityUnknown, Category: "locks",
			Detail: "采集失败"}, // 无 FindingKey → 不参与治理
	}
	res := seedResult(t, db, 1, time.Now(), items)

	// 给第一个 finding 建状态 + 覆盖（warning 升降级均可，此处 critical→warning）。
	fp := governance.Fingerprint("db1.tbl1")
	require.Len(t, fp, 32)
	require.NoError(t, governance.UpsertFindingStatus(ctx, db, &governance.FindingStatus{
		InstanceID: 1, Category: "slow_queries", Fingerprint: fp,
		Status: governance.StatusProcessing, SeverityOverride: governance.OverrideWarning,
		Operator: "op1", Remark: "处理中",
	}))

	detail, err := GetResultDetail(ctx, db, res.ID)
	require.NoError(t, err)
	require.Len(t, detail.Items, 3)

	first := detail.Items[0]
	assert.Equal(t, governance.StatusProcessing, first.Status)
	assert.Equal(t, governance.OverrideWarning, first.SeverityOverride)
	assert.True(t, first.SeverityOverridden) // E4b：覆盖标记
	assert.Equal(t, governance.OverrideWarning, first.EffectiveSeverity)
	assert.Equal(t, models.SeverityCritical, first.Severity) // 原始 severity 保留（绝不改写）

	second := detail.Items[1]
	assert.Equal(t, "", second.Status)
	assert.False(t, second.SeverityOverridden)
	// ok → info（治理口径映射）。
	assert.Equal(t, governance.SeverityInfo, second.EffectiveSeverity)
	assert.Equal(t, models.SeverityOK, second.Severity)

	// unknown 原样透传（无状态记录）。
	third := detail.Items[2]
	assert.Equal(t, models.SeverityUnknown, third.EffectiveSeverity)

	// 详情响应同时保留原始 severity 与 effective_severity/severity_overridden。
	data, _ := json.Marshal(detail)
	assert.Contains(t, string(data), `"effective_severity"`)
	assert.Contains(t, string(data), `"severity_overridden"`)

	// 不存在的结果。
	_, err = GetResultDetail(ctx, db, 9999)
	assert.Error(t, err)
}

func TestUpdateFindingStatus(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	fp := strings.Repeat("a", 32)

	// 新建。
	require.NoError(t, UpdateFindingStatus(ctx, db, 1, "locks", fp, governance.StatusOpen, "op1", "r1"))
	row, err := governance.GetFindingStatus(ctx, db, 1, "locks", fp)
	require.NoError(t, err)
	assert.Equal(t, governance.StatusOpen, row.Status)
	assert.Equal(t, "op1", row.Operator)

	// 更新。
	require.NoError(t, UpdateFindingStatus(ctx, db, 1, "locks", fp, governance.StatusResolved, "op2", "done"))
	row, err = governance.GetFindingStatus(ctx, db, 1, "locks", fp)
	require.NoError(t, err)
	assert.Equal(t, governance.StatusResolved, row.Status)

	// 非法状态 / 空指纹 fail-closed。
	assert.Error(t, UpdateFindingStatus(ctx, db, 1, "locks", fp, "bogus", "op", ""))
	assert.Error(t, UpdateFindingStatus(ctx, db, 1, "locks", "", governance.StatusOpen, "op", ""))
}

func TestUpdateFindingSeverity(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	fp := strings.Repeat("b", 32)

	// 未有状态行 → 以 open 建档并设置覆盖。
	require.NoError(t, UpdateFindingSeverity(ctx, db, 1, "slow_queries", fp, governance.OverrideCritical, "op1"))
	row, err := governance.GetFindingStatus(ctx, db, 1, "slow_queries", fp)
	require.NoError(t, err)
	assert.Equal(t, governance.OverrideCritical, row.SeverityOverride)
	assert.Equal(t, governance.StatusOpen, row.Status)

	// 已有状态行 → 保留状态只改覆盖（降级 warning）。
	require.NoError(t, UpdateFindingStatus(ctx, db, 1, "slow_queries", fp, governance.StatusProcessing, "op", ""))
	require.NoError(t, UpdateFindingSeverity(ctx, db, 1, "slow_queries", fp, governance.OverrideWarning, "op2"))
	row, err = governance.GetFindingStatus(ctx, db, 1, "slow_queries", fp)
	require.NoError(t, err)
	assert.Equal(t, governance.OverrideWarning, row.SeverityOverride)
	assert.Equal(t, governance.StatusProcessing, row.Status)

	// 空串清除覆盖。
	require.NoError(t, UpdateFindingSeverity(ctx, db, 1, "slow_queries", fp, governance.OverrideEmpty, "op3"))
	row, err = governance.GetFindingStatus(ctx, db, 1, "slow_queries", fp)
	require.NoError(t, err)
	assert.Equal(t, governance.OverrideEmpty, row.SeverityOverride)

	// 非法覆盖值 fail-closed。
	assert.Error(t, UpdateFindingSeverity(ctx, db, 1, "slow_queries", fp, "fatal", "op"))
}

func TestListFindings(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Now()

	// 同一 finding 两天出现（repeat_days=2），窗口 7 天内。
	items := []models.ItemResult{
		{RuleID: "MYSQL-SLOW-002", Severity: models.SeverityCritical, Category: "slow_queries",
			FindingKey: "digest-1", Detail: "slow d1"},
		{RuleID: "MYSQL-CONN-001", Severity: models.SeverityOK, Category: "connections",
			FindingKey: "conn", Detail: "ok"}, // ok → info 级 finding
	}
	seedResult(t, db, 1, now.AddDate(0, 0, -2), items)
	seedResult(t, db, 1, now.AddDate(0, 0, -1), items)
	// 另一实例的 finding（instanceID 过滤验证）。
	seedResult(t, db, 2, now.AddDate(0, 0, -1), items)

	rows, err := ListFindings(ctx, db, 0, now, 7)
	require.NoError(t, err)
	require.Len(t, rows, 4) // 全实例口径：2 finding × 2 实例（按键归组，跨天合并）

	var slow *FindingRow
	for i := range rows {
		// 同指纹跨实例多行，断言锚定实例 1 的行（后写覆盖会导致指针漂移）。
		if rows[i].Fingerprint == governance.Fingerprint("digest-1") && rows[i].InstanceID == 1 {
			slow = &rows[i]
			break
		}
	}
	require.NotNil(t, slow)
	assert.Equal(t, 2, slow.RepeatDays) // 窗口内两天
	assert.Equal(t, models.SeverityCritical, slow.Severity)
	assert.Equal(t, models.SeverityCritical, slow.EffectiveSeverity)
	assert.False(t, slow.SeverityOverridden)

	// ok → info 映射（实例 1 的 conn finding）。
	var conn *FindingRow
	for i := range rows {
		if rows[i].Fingerprint == governance.Fingerprint("conn") && rows[i].InstanceID == 1 {
			conn = &rows[i]
			break
		}
	}
	require.NotNil(t, conn)
	// 五态原始 severity 保留（ok），治理三级映射在 effective_severity。
	assert.Equal(t, models.SeverityOK, conn.Severity)
	assert.Equal(t, governance.SeverityInfo, conn.EffectiveSeverity)

	// 覆盖生效：给 slow finding 设 override warning → effective 变 warning。
	require.NoError(t, governance.UpsertFindingStatus(ctx, db, &governance.FindingStatus{
		InstanceID: 1, Category: "slow_queries", Fingerprint: governance.Fingerprint("digest-1"),
		Status: governance.StatusOpen, SeverityOverride: governance.OverrideWarning,
	}))
	rows, err = ListFindings(ctx, db, 0, now, 7)
	require.NoError(t, err)
	for i := range rows {
		if rows[i].Fingerprint == governance.Fingerprint("digest-1") && rows[i].InstanceID == 1 {
			assert.Equal(t, governance.OverrideWarning, rows[i].EffectiveSeverity)
			assert.True(t, rows[i].SeverityOverridden)
		}
	}

	// instanceID 过滤。
	rows, err = ListFindings(ctx, db, 2, now, 7)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, r := range rows {
		assert.Equal(t, uint(2), r.InstanceID)
	}
}

func TestGetGovernanceSummary(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Now()

	// 状态分布：2 open / 1 resolved / 1 false_positive。
	for i, st := range []string{governance.StatusOpen, governance.StatusOpen,
		governance.StatusResolved, governance.StatusFalsePositive} {
		require.NoError(t, governance.UpsertFindingStatus(ctx, db, &governance.FindingStatus{
			InstanceID: 1, Category: "c", Fingerprint: strings.Repeat(string(rune('e'+i)), 32),
			Status: st,
		}))
	}
	// 窗口内 1 条 finding（new=1，fixed=0）。
	seedResult(t, db, 1, now, []models.ItemResult{
		{RuleID: "R", Severity: models.SeverityCritical, Category: "c", FindingKey: "k1"},
	})

	summary, err := GetGovernanceSummary(ctx, db, 0, now)
	require.NoError(t, err)
	assert.Equal(t, int64(2), summary.Statuses.Open)
	assert.Equal(t, int64(1), summary.Statuses.Resolved)
	assert.Equal(t, int64(1), summary.Statuses.Dismissed)
	assert.Equal(t, 1, summary.NewCount)
	assert.Equal(t, 0, summary.FixedCount)
	assert.Equal(t, GovernanceSummaryWindow, summary.WindowDays)
}

func TestListAlertHistory(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	require.NoError(t, alert.SaveAlerts(ctx, db, []alert.InspectionAlert{
		{InstanceID: 1, DBType: "MySQL", Category: "*", RuleID: "*|critical",
			Severity: models.SeverityCritical, Message: "m1", CreatedAt: time.Now()},
		{InstanceID: 2, DBType: "TiDB", Category: "locks", RuleID: "locks|warning",
			Severity: models.SeverityWarning, Message: "m2", CreatedAt: time.Now()},
	}))

	list, total, err := ListAlertHistory(ctx, db, 0, "", "", 1, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	require.Len(t, list, 2)

	// 筛选。
	list, total, err = ListAlertHistory(ctx, db, 2, "", "", 1, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	assert.Equal(t, "locks|warning", list[0].RuleID)

	list, _, err = ListAlertHistory(ctx, db, 0, "", models.SeverityCritical, 1, 10)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "*|critical", list[0].RuleID)
}
