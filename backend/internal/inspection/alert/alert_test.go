package alert

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/keepsty/go_rds/internal/inspection/governance"
	"github.com/keepsty/go_rds/internal/inspection/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// testDBSeq 测试库序号（命名共享内存库，理由见 api 包同型注释）。
var testDBSeq int

func newTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	testDBSeq++
	dsn := fmt.Sprintf("file:alert_test_db_%d?mode=memory&cache=shared", testDBSeq)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	require.NoError(t, db.AutoMigrate(&InspectionAlert{}))
	return db
}

// baseRules 默认一条 critical 全分类规则。
func baseRules() []Rule {
	return []Rule{{Category: "*", MinSeverity: models.SeverityCritical}}
}

func TestMatchRuleSeverityOrdered(t *testing.T) {
	rule := Rule{Category: "*", MinSeverity: models.SeverityWarning}

	cases := []struct {
		severity string
		want     bool
	}{
		{governance.SeverityInfo, false},
		{models.SeverityWarning, true},
		{models.SeverityCritical, true}, // 规则 warning ≤ finding critical
		{"unknown", false},              // 非法级别不命中（fail-closed）
		{"", false},
	}
	for _, c := range cases {
		got := MatchRule(rule, Finding{Category: "locks", Severity: c.severity})
		assert.Equal(t, c.want, got, "severity=%s", c.severity)
	}
}

func TestMatchRuleCategory(t *testing.T) {
	wildcard := Rule{Category: "*", MinSeverity: models.SeverityCritical}
	specific := Rule{Category: "slow_queries", MinSeverity: models.SeverityCritical}

	assert.True(t, MatchRule(wildcard, Finding{Category: "locks", Severity: models.SeverityCritical}))
	assert.True(t, MatchRule(specific, Finding{Category: "slow_queries", Severity: models.SeverityCritical}))
	assert.False(t, MatchRule(specific, Finding{Category: "locks", Severity: models.SeverityCritical}))
}

func TestMatchRuleInvalidMinSeverity(t *testing.T) {
	// 规则 MinSeverity 非法 → 永不命中（fail-closed）。
	rule := Rule{Category: "*", MinSeverity: "fatal"}
	assert.False(t, MatchRule(rule, Finding{Category: "locks", Severity: models.SeverityCritical}))
}

func TestEvaluateCooldown(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.Local)
	a := NewAlerter(nil)
	a.now = func() time.Time { return now }

	findings := []Finding{
		{RuleID: "MYSQL-SLOW-002", Category: "slow_queries", Severity: models.SeverityCritical, Detail: "慢查询超阈值"},
	}

	// 首轮命中（只读：不写冷却）。
	fired := a.Evaluate(baseRules(), 1, "MySQL", findings)
	require.Len(t, fired, 1)
	assert.Equal(t, uint(1), fired[0].InstanceID)
	assert.Equal(t, "MySQL", fired[0].DBType)
	assert.Equal(t, "*|critical", fired[0].RuleID)
	assert.Equal(t, models.SeverityCritical, fired[0].Severity)
	assert.Contains(t, fired[0].Message, "MYSQL-SLOW-002")

	// 未 Commit 前冷却未登记——同实例再次评估仍命中（模拟落库失败重发）。
	assert.Len(t, a.Evaluate(baseRules(), 1, "MySQL", findings), 1)

	// Commit 登记冷却后：冷却期内同实例不重复告警。
	a.Commit(baseRules(), fired)
	a.now = func() time.Time { return now.Add(10 * time.Minute) }
	assert.Empty(t, a.Evaluate(baseRules(), 1, "MySQL", findings))

	// 不同实例不受冷却影响。
	a.now = func() time.Time { return now.Add(10 * time.Minute) }
	fired2 := a.Evaluate(baseRules(), 2, "MySQL", findings)
	require.Len(t, fired2, 1)

	// 冷却过期后重新告警。
	a.now = func() time.Time { return now.Add(31 * time.Minute) }
	fired3 := a.Evaluate(baseRules(), 1, "MySQL", findings)
	require.Len(t, fired3, 1)
}

func TestEvaluateCooldownPerRule(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.Local)
	a := NewAlerter(nil)
	a.now = func() time.Time { return now }

	rules := []Rule{
		{Category: "*", MinSeverity: models.SeverityCritical},
		{Category: "*", MinSeverity: models.SeverityWarning, CooldownMinutes: 60},
	}
	findings := []Finding{
		{RuleID: "R1", Category: "locks", Severity: models.SeverityCritical, Detail: "d"},
	}

	fired := a.Evaluate(rules, 1, "MySQL", findings)
	// critical finding 同时命中两条规则（有序匹配），各自独立冷却。
	require.Len(t, fired, 2)

	// Commit 登记后：冷却期内两条都不再告警。
	a.Commit(rules, fired)
	a.now = func() time.Time { return now.Add(5 * time.Minute) }
	assert.Empty(t, a.Evaluate(rules, 1, "MySQL", findings))

	// 30 分钟后第一条过期恢复，第二条（60min）仍在冷却。
	a.now = func() time.Time { return now.Add(31 * time.Minute) }
	fired2 := a.Evaluate(rules, 1, "MySQL", findings)
	require.Len(t, fired2, 1)
	assert.Equal(t, "*|critical", fired2[0].RuleID)
}

func TestCommitNotifiesOnly(t *testing.T) {
	// Evaluate 不通知；Commit（落库成功后）才触发渠道通知。
	var notified []InspectionAlert
	a := NewAlerter(func(f InspectionAlert) { notified = append(notified, f) })
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.Local)
	a.now = func() time.Time { return now }

	findings := []Finding{
		{RuleID: "R1", Category: "locks", Severity: models.SeverityCritical, Detail: "d"},
	}
	fired := a.Evaluate(baseRules(), 1, "MySQL", findings)
	require.Len(t, fired, 1)
	assert.Empty(t, notified) // 评估阶段不通知

	a.Commit(baseRules(), fired)
	require.Len(t, notified, 1) // 登记阶段通知
	assert.Equal(t, "*|critical", notified[0].RuleID)

	// 冷却期内 Commit 同一告警不重复通知（防重复告警）。
	a.Commit(baseRules(), fired)
	assert.Len(t, notified, 1)
}

func TestCommitUnknownRuleFallbackCooldown(t *testing.T) {
	// 评估与提交之间规则配置变更（fired 的 RuleID 在当前 rules 中找不到）
	// → 按 DefaultCooldown 兜底登记，不 panic 不丢冷却。
	a := NewAlerter(nil)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.Local)
	a.now = func() time.Time { return now }

	fired := []InspectionAlert{{
		InstanceID: 1, Category: "*", RuleID: "*|critical",
		Severity: models.SeverityCritical, Message: "m", CreatedAt: now,
	}}
	a.Commit(nil, fired) // rules 为空 → 全部走 DefaultCooldown

	a.now = func() time.Time { return now.Add(DefaultCooldown - time.Minute) }
	assert.Empty(t, a.Evaluate(baseRules(), 1, "MySQL", []Finding{
		{RuleID: "R1", Category: "locks", Severity: models.SeverityCritical, Detail: "d"},
	}))
}

func TestEvaluateMultipleFindingsMerged(t *testing.T) {
	a := NewAlerter(nil)
	findings := []Finding{
		{RuleID: "MYSQL-CONN-001", Category: "connections", Severity: models.SeverityCritical, Detail: "连接数超限"},
		{RuleID: "MYSQL-LOCK-004", Category: "locks", Severity: models.SeverityCritical, Detail: "锁等待"},
		{RuleID: "MYSQL-SLOW-002", Category: "slow_queries", Severity: models.SeverityWarning, Detail: "不命中 critical 规则"},
	}
	fired := a.Evaluate(baseRules(), 7, "MySQL", findings)
	require.Len(t, fired, 1)
	msg := fired[0].Message
	assert.Contains(t, msg, "命中 2 项")
	assert.Contains(t, msg, "MYSQL-CONN-001")
	assert.Contains(t, msg, "MYSQL-LOCK-004")
	assert.NotContains(t, msg, "MYSQL-SLOW-002")
}

func TestBuildMessageTruncate(t *testing.T) {
	rule := Rule{Category: "*", MinSeverity: models.SeverityCritical}
	long := strings.Repeat("测", 300) // 900 字节，超 maxDetailLen 与 maxMessageLen
	findings := []Finding{
		{RuleID: "R1", Category: "c", Severity: models.SeverityCritical, Detail: long},
	}
	msg := BuildMessage(1, "MySQL", rule, findings)
	assert.LessOrEqual(t, len(msg), maxMessageLen)
	// 截断不得破坏 UTF-8 字符边界。
	assert.True(t, utf8.ValidString(msg))
}

func TestSaveAlerts(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	alerts := []InspectionAlert{
		{InstanceID: 1, DBType: "MySQL", Category: "*", RuleID: "*|critical",
			Severity: models.SeverityCritical, Message: "m1", CreatedAt: time.Now()},
		{InstanceID: 1, DBType: "MySQL", Category: "locks", RuleID: "locks|warning",
			Severity: models.SeverityWarning, Message: "m2", CreatedAt: time.Now()},
	}
	require.NoError(t, SaveAlerts(ctx, db, alerts))

	var count int64
	require.NoError(t, db.Model(&InspectionAlert{}).Count(&count).Error)
	assert.Equal(t, int64(2), count)

	var first InspectionAlert
	require.NoError(t, db.Where("instance_id = ?", 1).Order("id ASC").First(&first).Error)
	assert.Equal(t, "*|critical", first.RuleID)

	// nil db / 空列表边界。
	assert.Error(t, SaveAlerts(ctx, nil, alerts))
	assert.NoError(t, SaveAlerts(ctx, db, nil))
}
