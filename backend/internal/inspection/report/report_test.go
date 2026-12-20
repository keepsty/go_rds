// Package report 测试：报告生成纯函数（分组/排序/Top 选取/空日期）、
// GenerateDailyReport 的 UPSERT 幂等（SQLite）、GetReport 查询契约与
// 日期参数解析矩阵。
package report

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/keepsty/go_rds/internal/inspection/governance"
	"github.com/keepsty/go_rds/internal/inspection/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var testDBSeq int

// reportDate 测试锚定日期（本地时区 04:00——cron 生成时刻语义）。
func reportDate(t *testing.T) time.Time {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	return time.Date(2026, 12, 20, 4, 0, 0, 0, loc)
}

// result 构造一条巡检结果（ItemsJSON 含 items）。
func result(t *testing.T, instanceID uint, dbType string, startedAt time.Time, score int, items []models.ItemResult) models.InspectionResult {
	t.Helper()
	data, err := json.Marshal(items)
	require.NoError(t, err)
	return models.InspectionResult{
		InstanceID: instanceID,
		DBType:     dbType,
		Status:     models.StatusCompleted,
		Score:      score,
		StartedAt:  startedAt,
		FinishedAt: startedAt.Add(time.Minute),
		ItemsJSON:  string(data),
	}
}

// item 构造巡检项（FindingKey 化，engine 侧口径：Category/FindingKey）。
func item(severity, category, findingKey, detail, advice string) models.ItemResult {
	return models.ItemResult{
		RuleID: "R-" + category, Severity: severity, Category: category,
		FindingKey: findingKey, Detail: detail, Advice: advice,
	}
}

// marshalReportItems 序列化 ItemsJSON。
func marshalReportItems(t *testing.T, items []models.ItemResult) string {
	t.Helper()
	data, err := json.Marshal(items)
	require.NoError(t, err)
	return string(data)
}

func TestBuildDailyReport(t *testing.T) {
	date := reportDate(t)
	dateStr := date.Format("2006-01-02")
	fpA := governance.Fingerprint("digest-a")
	fpB := governance.Fingerprint("conn-pool")
	fpC := governance.Fingerprint("mem-ok")
	require.Len(t, fpA, 32)

	// 实例 1（MySQL）当天结果：critical A（当天最新一轮）+ warning B
	//（override 升级 critical）+ ok C（→info）；窗口内此前两天也出现
	// finding A（repeat_days=3）。
	day := date.Add(-time.Hour) // 当天 03:00（凌晨 1 点巡检语义）
	items := []models.ItemResult{
		item(models.SeverityCritical, "slow_queries", "digest-a", "慢查询超阈值", "加索引"),
		item(models.SeverityWarning, "connections", "conn-pool", "连接数高", "扩容"),
		item(models.SeverityOK, "memory", "mem-ok", "正常", ""),
	}
	results := []models.InspectionResult{
		// 窗口内历史（repeat 口径）：A 前两天出现。
		result(t, 1, "MySQL", date.AddDate(0, 0, -1), 80, []models.ItemResult{items[0]}),
		result(t, 1, "MySQL", date.AddDate(0, 0, -2), 85, []models.ItemResult{items[0]}),
		// 窗口外（超 30 天）：不计入 repeat_days。
		result(t, 1, "MySQL", date.AddDate(0, 0, -31), 90, []models.ItemResult{items[0]}),
		// 当天两轮（升序，后写覆盖）：第一轮仅 critical A，第二轮最新。
		result(t, 1, "MySQL", day.Add(-time.Hour), 60, []models.ItemResult{items[0]}),
		result(t, 1, "MySQL", day, 75, items),
	}

	// 状态：A=processing（不进全局 Top）；B open + override critical
	//（有效级别升级）；C 无状态行（视为从未处置=open 口径）。
	statuses := map[governance.FingerprintKey]governance.FindingStatus{
		{InstanceID: 1, Category: "slow_queries", Fingerprint: fpA}: {
			Status: governance.StatusProcessing, Operator: "op1",
		},
		{InstanceID: 1, Category: "connections", Fingerprint: fpB}: {
			Status: governance.StatusOpen, SeverityOverride: governance.OverrideCritical,
		},
	}

	content := BuildDailyReport(dateStr, results, map[uint]InstanceMeta{
		1: {Hostname: "db-1", DBType: "MySQL"},
	}, statuses, date)

	require.NotNil(t, content)
	assert.Equal(t, dateStr, content.Date)
	assert.Equal(t, date, content.GeneratedAt)

	// 实例小节：仅当天有巡检结果的实例进入报告。
	require.Len(t, content.Instances, 1)
	inst := content.Instances[0]
	assert.Equal(t, uint(1), inst.InstanceID)
	assert.Equal(t, "db-1", inst.Hostname)
	assert.Equal(t, "MySQL", inst.DBType)
	assert.Equal(t, 75, inst.Score) // 当天最新一轮评分

	// 计数（有效级别口径，B warning 被覆盖为 critical）：2 critical + 0 warning + 1 info。
	assert.Equal(t, 2, inst.CriticalCount)
	assert.Equal(t, 0, inst.WarningCount)
	assert.Equal(t, 1, inst.InfoCount)

	// 实例 Top 排序：critical 优先 → repeat_days 降序；A(critical, 3 天)
	// > B(override critical, 1) > C(info, 1)。
	require.Len(t, inst.TopRisks, 3)
	assert.Equal(t, fpA, inst.TopRisks[0].Fingerprint)
	assert.Equal(t, "critical", inst.TopRisks[0].Severity)
	assert.Equal(t, 3, inst.TopRisks[0].RepeatDays)
	assert.Equal(t, "加索引", inst.TopRisks[0].Advice)
	assert.Equal(t, fpB, inst.TopRisks[1].Fingerprint)
	assert.Equal(t, "critical", inst.TopRisks[1].Severity) // override 生效
	assert.Equal(t, governance.SeverityInfo, inst.TopRisks[2].Severity)

	// 全局 Top 待修复：仅 open（含无状态记录）；A 处理中被排除，B（critical）
	// 与 C（无状态=open，info）按 severity 降序。
	require.Len(t, content.GlobalTopRisks, 2)
	assert.Equal(t, fpB, content.GlobalTopRisks[0].Fingerprint)
	assert.Equal(t, fpC, content.GlobalTopRisks[1].Fingerprint)
	// 全局行携带实例归属信息。
	assert.Equal(t, uint(1), content.GlobalTopRisks[0].InstanceID)
	assert.Equal(t, "db-1", content.GlobalTopRisks[0].Hostname)
}

// TestBuildDailyReportOrdering 排序口径矩阵：severity 降序（critical 优先）
// → repeat_days 降序（同级别内重复天数多者优先）。
func TestBuildDailyReportOrdering(t *testing.T) {
	date := reportDate(t)
	dateStr := date.Format("2006-01-02")

	fpCriticalRepeat := governance.Fingerprint("k-crit-repeat")
	fpCriticalOnce := governance.Fingerprint("k-crit-once")

	day := date.Add(-time.Hour)
	results := []models.InspectionResult{
		// 窗口内历史：critical/warning/info 各自多日复现。
		result(t, 1, "MySQL", date.AddDate(0, 0, -1), 70, []models.ItemResult{
			item(models.SeverityCritical, "locks", "k-crit-repeat", "d1", "a1"),
			item(models.SeverityWarning, "memory", "k-warn-repeat", "d2", "a2"),
			item(models.SeverityOK, "connections", "k-info-repeat", "d3", "a3"),
		}),
		result(t, 1, "MySQL", date.AddDate(0, 0, -2), 70, []models.ItemResult{
			item(models.SeverityCritical, "locks", "k-crit-repeat", "d1", "a1"),
			item(models.SeverityWarning, "memory", "k-warn-repeat", "d2", "a2"),
			item(models.SeverityOK, "connections", "k-info-repeat", "d3", "a3"),
		}),
		// 报告日一轮：critical 两次（repeat 高 + 一次）/ warning / info（原始 ok）。
		result(t, 1, "MySQL", day, 70, []models.ItemResult{
			item(models.SeverityCritical, "locks", "k-crit-repeat", "d1", "a1"),
			item(models.SeverityCritical, "locks", "k-crit-once", "d1", "a1"),
			item(models.SeverityWarning, "memory", "k-warn-repeat", "d2", "a2"),
			item(models.SeverityOK, "connections", "k-info-repeat", "d3", "a3"),
		}),
	}

	content := BuildDailyReport(dateStr, results, nil, nil, date)
	require.Len(t, content.Instances, 1)
	require.Len(t, content.Instances[0].TopRisks, 4)

	top := content.Instances[0].TopRisks
	// critical 优先：repeat 高者在前。
	assert.Equal(t, fpCriticalRepeat, top[0].Fingerprint)
	assert.Equal(t, 3, top[0].RepeatDays)
	assert.Equal(t, "critical", top[0].Severity)
	// 同级别 repeat 降序。
	assert.Equal(t, fpCriticalOnce, top[1].Fingerprint)
	assert.Equal(t, 1, top[1].RepeatDays)
	assert.Equal(t, "critical", top[1].Severity)
	// warning（repeat=3）先于 info（repeat=3）——级别优先于 repeat。
	assert.Equal(t, "warning", top[2].Severity)
	assert.Equal(t, 3, top[2].RepeatDays)
	assert.Equal(t, "info", top[3].Severity)
}

// TestBuildDailyReportEmpty 空日期（当天无巡检结果）产出空小节且非 nil
// 切片（JSON 序列化为 [] 而非 null）。
func TestBuildDailyReportEmpty(t *testing.T) {
	date := reportDate(t)
	content := BuildDailyReport(date.Format("2006-01-02"), nil, nil, nil, date)
	require.NotNil(t, content)
	assert.Equal(t, date.Format("2006-01-02"), content.Date)
	assert.NotNil(t, content.Instances)
	assert.NotNil(t, content.GlobalTopRisks)
	assert.Empty(t, content.Instances)
	assert.Empty(t, content.GlobalTopRisks)

	// 仅有窗口内历史、无当天结果 → 实例不进报告（报告日口径）。
	old := result(t, 1, "MySQL", date.AddDate(0, 0, -3), 70,
		[]models.ItemResult{item(models.SeverityCritical, "locks", "k", "d", "a")})
	content = BuildDailyReport(date.Format("2006-01-02"),
		[]models.InspectionResult{old}, nil, nil, date)
	assert.Empty(t, content.Instances)
	assert.Empty(t, content.GlobalTopRisks)
}

// TestBuildDailyReportTopN Top 选取截断（ReportTopN）。
func TestBuildDailyReportTopN(t *testing.T) {
	date := reportDate(t)
	dateStr := date.Format("2006-01-02")

	items := make([]models.ItemResult, 0, ReportTopN+5)
	for i := 0; i < ReportTopN+5; i++ {
		items = append(items, item(models.SeverityCritical, "locks",
			fmt.Sprintf("k-%03d", i), fmt.Sprintf("d%d", i), "a"))
	}
	results := []models.InspectionResult{result(t, 1, "MySQL", date.Add(-time.Hour), 70, items)}

	content := BuildDailyReport(dateStr, results, nil, nil, date)
	require.Len(t, content.Instances, 1)
	assert.Len(t, content.Instances[0].TopRisks, ReportTopN)
	// 全局 Top 同口径截断（本例全部 open）。
	assert.Len(t, content.GlobalTopRisks, ReportTopN)
}

// ---------- GenerateDailyReport / GetReport（SQLite） ----------

// newReportTestDB 独立内存库：巡检结果/报告/治理状态三表 AutoMigrate；
// insight_instances 手建最小表（ENUM 列在 SQLite 语法错误，与 api 包测试
// 同口径：db_type/use_type 声明为 BLOB 规避驱动类型断言差异）。
func newReportTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	testDBSeq++
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:report_test_%d?mode=memory&cache=shared", testDBSeq)), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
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
		&InspectionReport{},
	))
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

// TestBuildDailyReportRepeatWindowBoundary repeat_days 窗口首日边界（纯函数
// 口径）：窗口首日（报告日 - ReportRepeatWindow）当天出现的 finding 计入
// repeat_days，首日再往前一天不计。
func TestBuildDailyReportRepeatWindowBoundary(t *testing.T) {
	date := reportDate(t)
	dateStr := date.Format("2006-01-02")
	fp := governance.Fingerprint("k-window-edge")
	require.Len(t, fp, 32)

	// 窗口首日（D-30）与窗口外一天（D-31）各一轮同一 finding。
	items := []models.ItemResult{
		item(models.SeverityCritical, "locks", "k-window-edge", "d", "a"),
	}
	results := []models.InspectionResult{
		result(t, 1, "MySQL", date.AddDate(0, 0, -(ReportRepeatWindow+1)), 70, items),
		result(t, 1, "MySQL", date.AddDate(0, 0, -ReportRepeatWindow), 70, items),
		// 报告日当天复现（同 finding 进当天口径）。
		result(t, 1, "MySQL", date.Add(-time.Hour), 70, items),
	}

	content := BuildDailyReport(dateStr, results, nil, nil, date)
	require.Len(t, content.Instances, 1)
	require.Len(t, content.Instances[0].TopRisks, 1)
	// 窗口首日 D-30 + 报告日 D = 2 天（D-31 窗口外不计）。
	assert.Equal(t, 2, content.Instances[0].TopRisks[0].RepeatDays)
}

// TestGenerateDailyReportRepeatWindowBoundary GenerateDailyReport 加载窗口
// 首日边界：窗口首日（D-30）当天的巡检结果须被加载（否则 D-30 出现的
// finding 在 repeat_days 中少计 1 天）。
func TestGenerateDailyReportRepeatWindowBoundary(t *testing.T) {
	db := newReportTestDB(t)
	ctx := context.Background()
	now := reportDate(t)
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())

	items := []models.ItemResult{
		{RuleID: "R", Severity: models.SeverityCritical, Category: "locks",
			FindingKey: "k-window-edge", Detail: "d", Advice: "a"},
	}
	windowFirstDay := dayStart.AddDate(0, 0, -ReportRepeatWindow)
	for _, startedAt := range []time.Time{
		windowFirstDay.Add(time.Hour), // 窗口首日 D-30 01:00（历史轮）
		dayStart.Add(3 * time.Hour),   // 报告日 D 03:00（当天轮）
	} {
		require.NoError(t, db.Create(&models.InspectionResult{
			InstanceID: 1, DBType: "MySQL", Status: models.StatusCompleted,
			StartedAt: startedAt, FinishedAt: startedAt.Add(time.Minute),
			ItemsJSON: marshalReportItems(t, items),
		}).Error)
	}

	content, err := GenerateDailyReportAt(ctx, db, now, now)
	require.NoError(t, err)
	require.Len(t, content.Instances, 1)
	require.Len(t, content.Instances[0].TopRisks, 1)
	// 加载窗口含首日 → repeat_days = 2（窗口首日 + 报告日）；
	// 若窗口首日未加载则为 1（回归哨兵）。
	assert.Equal(t, 2, content.Instances[0].TopRisks[0].RepeatDays)
}

// TestBuildDailyReportDBTypeDeterministic dbTypeOf 兜底取值确定性：实例
// 清单缺行时按 (category, fingerprint) 字典序最小键取 db_type（多次调用
// 结果一致，map 遍历序随机不影响）。
func TestBuildDailyReportDBTypeDeterministic(t *testing.T) {
	dayMap := map[findingKey]dayFinding{
		{instanceID: 1, category: "locks", fingerprint: "b"}:  {dbType: "TiDB"},
		{instanceID: 1, category: "locks", fingerprint: "a"}:  {dbType: "MySQL"},
		{instanceID: 1, category: "memory", fingerprint: "c"}: {dbType: "PgSQL"},
	}
	first := dbTypeOf(dayMap)
	assert.Equal(t, "MySQL", first) // category=locks 且 fingerprint "a" < "b"
	for i := 0; i < 50; i++ {
		assert.Equal(t, first, dbTypeOf(dayMap))
	}
	assert.Equal(t, "", dbTypeOf(nil))
}

// TestGenerateDailyReportUpsert 生成落库 + 同日重跑 UPSERT 覆盖幂等。
func TestGenerateDailyReportUpsert(t *testing.T) {
	db := newReportTestDB(t)
	ctx := context.Background()
	now := reportDate(t)

	require.NoError(t, db.Exec(`INSERT INTO insight_instances (id, hostname, db_type, use_type)
		VALUES (1, 'db-1', CAST('MySQL' AS BLOB), CAST('工单' AS BLOB))`).Error)
	day := now.Add(-time.Hour)
	require.NoError(t, db.Create(&models.InspectionResult{
		InstanceID: 1, DBType: "MySQL", Status: models.StatusCompleted,
		StartedAt: day, FinishedAt: day.Add(time.Minute),
		ItemsJSON: marshalReportItems(t, []models.ItemResult{
			{RuleID: "R", Severity: models.SeverityCritical, Category: "locks", FindingKey: "k1", Detail: "d"},
		}),
	}).Error)

	content, err := GenerateDailyReport(ctx, db, now)
	require.NoError(t, err)
	assert.Equal(t, now.Format("2006-01-02"), content.Date)
	require.Len(t, content.Instances, 1)
	assert.Equal(t, "db-1", content.Instances[0].Hostname)
	assert.Equal(t, "MySQL", content.Instances[0].DBType)
	assert.Equal(t, 1, content.Instances[0].CriticalCount)

	var row InspectionReport
	require.NoError(t, db.Where("report_date = ?", now.Format("2006-01-02")).Take(&row).Error)
	var persisted ReportContent
	require.NoError(t, json.Unmarshal([]byte(row.Content), &persisted))
	assert.Equal(t, content.Date, persisted.Date)
	require.Len(t, persisted.Instances, 1)

	// 同日重跑：数据清空后重生成 → 覆盖而非新增（幂等）。
	require.NoError(t, db.Where("1=1").Delete(&models.InspectionResult{}).Error)
	content2, err := GenerateDailyReport(ctx, db, now)
	require.NoError(t, err)
	assert.Empty(t, content2.Instances)

	var count int64
	require.NoError(t, db.Model(&InspectionReport{}).Count(&count).Error)
	assert.Equal(t, int64(1), count)
	require.NoError(t, db.Where("report_date = ?", now.Format("2006-01-02")).Take(&row).Error)
	var overwritten ReportContent
	require.NoError(t, json.Unmarshal([]byte(row.Content), &overwritten))
	assert.Empty(t, overwritten.Instances)
}

// TestGetReport 查询契约：命中返回反序列化内容；不存在返回
// gorm.ErrRecordNotFound（view 层映射 404"报告尚未生成"）。
func TestGetReport(t *testing.T) {
	db := newReportTestDB(t)
	ctx := context.Background()
	now := reportDate(t)

	_, err := GetReport(ctx, db, now)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)

	content := &ReportContent{
		Date:           now.Format(dateLayout),
		Instances:      []InstanceReport{},
		GlobalTopRisks: []ReportRisk{},
		GeneratedAt:    now,
	}
	data, err := json.Marshal(content)
	require.NoError(t, err)
	require.NoError(t, db.Create(&InspectionReport{
		ReportDate: now.Format(dateLayout), Content: string(data),
	}).Error)

	got, err := GetReport(ctx, db, now)
	require.NoError(t, err)
	assert.Equal(t, content.Date, got.Date)
}

// TestParseReportDate 日期参数解析矩阵（view 契约：空=今天，非法报错）。
func TestParseReportDate(t *testing.T) {
	now := time.Date(2026, 12, 20, 4, 0, 0, 0, time.Local)

	d, err := ParseReportDate("", now)
	require.NoError(t, err)
	assert.Equal(t, "2026-12-20", d.Format("2006-01-02"))

	d, err = ParseReportDate(" 2026-12-19 ", now)
	require.NoError(t, err)
	assert.Equal(t, "2026-12-19", d.Format("2006-01-02"))

	_, err = ParseReportDate("2026/12/20", now)
	assert.Error(t, err)
	_, err = ParseReportDate("garbage", now)
	assert.Error(t, err)
}

// TestReportTableName 表名契约（AutoMigrate 注册与 SQL 依赖）。
func TestReportTableName(t *testing.T) {
	assert.Equal(t, "inspection_reports", InspectionReport{}.TableName())
}
