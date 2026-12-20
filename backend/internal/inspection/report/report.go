// Package report 实现每日巡检报告（GORDS 阶段 E / E4 报告）：
// inspection_reports 模型、每日报告生成（巡检结果拆平 → 按实例分组 →
// 计数 + Top 风险 → 全局 Top 待修复风险）与查询访问函数。
//
// 与 governance 的分工：governance 承担 finding 指纹/状态/拆平统计原语，
// 本包是面向"每日报告"的消费端——口径全部复用 governance（ExtractFindings
// 拆平、EffectiveSeverity 有效级别、RepeatDays 重复天数），不重实现。
//
// 业务状态持久化口径（用户约束）：报告落 go_rds 平台库 MySQL
// （inspection_reports，report_date 唯一，同日重跑 UPSERT 覆盖幂等）。
//
// 时序依据：正常巡检凌晨 1 点跑（生产 config.inspection.cron），报告在
// 凌晨 4 点生成（config.inspection.report.cron，默认 0 4 * * *）——3 小时
// 余量确保汇总到当天（前一天深夜）已完成的全量巡检结果；报告口径为
// "started_at 落在 date 当天"的巡检结果。
package report

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	commonModels "github.com/keepsty/go_rds/internal/common/models"
	"github.com/keepsty/go_rds/internal/inspection/governance"
	inspectionModels "github.com/keepsty/go_rds/internal/inspection/models"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// dateLayout 报告日期格式（与 governance 内部口径一致：日期字符串按
// 字典序即日期序）。
const dateLayout = "2006-01-02"

// DefaultCron 报告生成调度默认表达式（每日 04:00；config.inspection.report.cron
// 为空时取用）。巡检凌晨 1 点跑（生产配置口径），4 点生成报告。
const DefaultCron = "0 4 * * *"

// ReportRepeatWindow 报告 repeat_days 统计窗口（天）：与集群风险页签
// days=30 口径一致。
const ReportRepeatWindow = 30

// ReportTopN 每实例与全局 Top 风险列表长度上限。
const ReportTopN = 10

// ---------- 模型 ----------

// InspectionReport 每日巡检报告（report_date 唯一，同日重跑 UPSERT 覆盖；
// Content 为 ReportContent 的 JSON 序列化，MEDIUMTEXT 承载）。
//
// ReportDate 用 size:10 的日期字符串（YYYY-MM-DD）而非 time.Time DATE 列：
// SQLite/MySQL 驱动对 DATE 列的扫描返回类型差异大（string/time.Time），
// 字符串口径与 governance 统计的日期字符串完全一致，唯一索引保证一天一档。
type InspectionReport struct {
	ID uint64 `gorm:"primaryKey;autoIncrement" json:"id"`
	// ReportDate 报告日期（YYYY-MM-DD 唯一键）。
	ReportDate string    `gorm:"size:10;uniqueIndex:uk_report_date" json:"report_date"`
	Content    string    `gorm:"type:mediumtext;comment:报告内容 JSON" json:"content"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// TableName 表名。
func (InspectionReport) TableName() string { return "inspection_reports" }

// ---------- 报告内容结构（content JSON 契约） ----------

// ReportRisk 报告中的单条风险条目（实例 Top 与全局 Top 共用行结构）。
type ReportRisk struct {
	InstanceID uint `json:"instance_id,omitempty"`
	// Hostname 实例主机名（从 insight_instances 映射；实例 Top 列表内
	// 单实例口径为空，全局 Top 列表填充）。
	Hostname string `json:"hostname,omitempty"`
	Category string `json:"category"`
	// Fingerprint 32-hex finding 指纹（governance.Fingerprint 编码，
	// 与治理列表/详情三处一致）。
	Fingerprint string `json:"fingerprint"`
	// Severity 有效级别（治理三级 critical/warning/info；override
	// 非空合法即生效口径）。
	Severity   string `json:"severity"`
	Detail     string `json:"detail"`
	Advice     string `json:"advice"`
	RepeatDays int    `json:"repeat_days"`
}

// InstanceReport 单实例报告小节。
type InstanceReport struct {
	InstanceID uint   `json:"instance_id"`
	Hostname   string `json:"hostname"`
	DBType     string `json:"db_type"`
	// Score 当天最新一轮巡检健康评分（无当天结果默认 0）。
	Score int `json:"score"`
	// CriticalCount/WarningCount/InfoCount 当天 finding 计数（有效级别
	// 口径，按 (category, fingerprint) 去重——同日多轮取最新）。
	CriticalCount int `json:"critical_count"`
	WarningCount  int `json:"warning_count"`
	InfoCount     int `json:"info_count"`
	// TopRisks 当天 Top 风险（critical 优先、repeat_days 降序，
	// Top ReportTopN）。
	TopRisks []ReportRisk `json:"top_risks"`
}

// ReportContent 报告内容（inspection_reports.content 的 JSON 结构，同时
// 是 GET /api/v1/inspection/report 的响应体）：
//
//	{date, instances:[{instance_id,hostname,db_type,score,critical_count,
//	  warning_count,info_count,top_risks:[...]}],
//	 global_top_risks:[...], generated_at}
type ReportContent struct {
	Date string `json:"date"`
	// Instances 当天有巡检结果的实例小节（按 instance_id 升序）。
	Instances []InstanceReport `json:"instances"`
	// GlobalTopRisks 全局 Top 待修复风险（仅 open 状态——含无状态记录
	// 即从未处置的 finding；severity 降序 + repeat_days 降序，Top ReportTopN）。
	GlobalTopRisks []ReportRisk `json:"global_top_risks"`
	GeneratedAt    time.Time    `json:"generated_at"`
}

// InstanceMeta 实例静态元数据（hostname/db_type 映射，来自 insight_instances）。
type InstanceMeta struct {
	Hostname string
	DBType   string
}

// ---------- 生成（纯函数 + 落库） ----------

// findingKey 报告内部归组键（instance + category + fingerprint）。
type findingKey struct {
	instanceID  uint
	category    string
	fingerprint string
}

// severityRank 治理三级排序权重（小=更严重；异常值兜底为最轻）。
func severityRank(s string) int {
	switch s {
	case inspectionModels.SeverityCritical:
		return 0
	case inspectionModels.SeverityWarning:
		return 1
	default:
		return 2
	}
}

// sortRisks 排序口径（Top 列表共用）：severity 降序（critical 优先）→
// repeat_days 降序 → (category, fingerprint) 字典序（同权重确定性，
// 纯函数输出稳定可测）。
func sortRisks(rows []ReportRisk) {
	sort.Slice(rows, func(i, j int) bool {
		ri, rj := rows[i], rows[j]
		if rankI, rankJ := severityRank(ri.Severity), severityRank(rj.Severity); rankI != rankJ {
			return rankI < rankJ
		}
		if ri.RepeatDays != rj.RepeatDays {
			return ri.RepeatDays > rj.RepeatDays
		}
		if ri.Category != rj.Category {
			return ri.Category < rj.Category
		}
		return ri.Fingerprint < rj.Fingerprint
	})
}

// dayFinding 当天 finding 的归组值（最新一轮展示值）。
type dayFinding struct {
	rawSeverity string // 五态原始值（EffectiveSeverity 入参口径）
	detail      string
	advice      string
	dbType      string
}

// BuildDailyReport 生成某日报告内容（纯函数，离线可测）：
//
//   - results：窗口（报告日往前 ReportRepeatWindow 天起，含窗口首日与
//     报告日，共 ReportRepeatWindow+1 个日期）内的巡检结果，
//     按 id 升序；函数内部按 StartedAt 日期拆"当天"与"窗口"两个口径：
//     当天口径（实例清单/计数/Top 风险）取 StartedAt 落在 date 当天的
//     结果拆平，窗口口径（repeat_days）取全窗口不同日期数；
//   - meta：实例元数据映射（hostname/db_type；缺省实例 hostname 空串）；
//   - statuses：finding_status 全量行映射（状态 + override），有效级别
//     按 governance.EffectiveSeverity 语义（override 非空合法即生效）；
//   - 全局 Top 待修复风险：仅 open 状态（无状态记录 = 从未处置，计入
//     open 口径；processing/resolved/false_positive/reviewed_safe 排除）。
func BuildDailyReport(date string, results []inspectionModels.InspectionResult, meta map[uint]InstanceMeta, statuses map[governance.FingerprintKey]governance.FindingStatus, generatedAt time.Time) *ReportContent {
	content := &ReportContent{
		Date:           date,
		Instances:      []InstanceReport{},
		GlobalTopRisks: []ReportRisk{},
		GeneratedAt:    generatedAt,
	}

	// 窗口口径：拆平 + repeat_days 一次算好（窗口内出现日期数）。
	records := governance.ExtractFindings(results)

	// 当天口径拆平：按 (instance, category, fingerprint) 归组取最新展示值
	//（结果升序，后写覆盖前写），实例顺序与评分按当天最新一轮。
	dayByInst := make(map[uint]map[findingKey]dayFinding)
	instScore := make(map[uint]int)
	instOrder := make([]uint, 0, 8)
	for _, res := range results {
		if res.StartedAt.Format(dateLayout) != date {
			continue
		}
		if _, ok := dayByInst[res.InstanceID]; !ok {
			dayByInst[res.InstanceID] = make(map[findingKey]dayFinding)
			instOrder = append(instOrder, res.InstanceID)
		}
		var items []inspectionModels.ItemResult
		if res.ItemsJSON != "" {
			if err := json.Unmarshal([]byte(res.ItemsJSON), &items); err != nil {
				continue // 历史数据损坏跳过（与 ExtractFindings 口径一致）
			}
		}
		instScore[res.InstanceID] = res.Score // 升序后写 = 当天最新一轮
		for _, it := range items {
			if it.FindingKey == "" {
				continue
			}
			if governance.GovernanceSeverity(it.Severity) == "" {
				continue // unknown/not_applicable 不产出
			}
			category := it.Category
			if category == "" {
				category = inspectionModels.GeneralCategory
			}
			fp := it.Fingerprint
			if fp == "" {
				fp = governance.Fingerprint(it.FindingKey)
			}
			key := findingKey{res.InstanceID, category, fp}
			dayByInst[res.InstanceID][key] = dayFinding{
				rawSeverity: it.Severity, detail: it.Detail, advice: it.Advice, dbType: res.DBType,
			}
		}
	}
	if len(instOrder) == 0 {
		return content
	}
	sort.Slice(instOrder, func(i, j int) bool { return instOrder[i] < instOrder[j] })

	globalAll := make([]ReportRisk, 0, len(instOrder))
	for _, instanceID := range instOrder {
		dayMap := dayByInst[instanceID]
		m := meta[instanceID]

		inst := InstanceReport{
			InstanceID: instanceID,
			Hostname:   m.Hostname,
			DBType:     firstNonEmpty(m.DBType, dbTypeOf(dayMap)),
			Score:      instScore[instanceID],
			TopRisks:   []ReportRisk{},
		}

		for key, df := range dayMap {
			// 有效级别：直调 governance.EffectiveSeverity（五态原始入参，
			// ok→info 映射与 override 生效规则均在包内）。
			override := ""
			if st, ok := statuses[governance.FingerprintKey{
				InstanceID: key.instanceID, Category: key.category, Fingerprint: key.fingerprint,
			}]; ok {
				override = st.SeverityOverride
				// 状态分布计数不区分处理状态（报告口径：当天发现的问题按
				// 有效级别计数；open 过滤仅作用于全局 Top 待修复）。
			}
			effective := governance.EffectiveSeverity(df.rawSeverity, override)
			risk := ReportRisk{
				InstanceID:  key.instanceID,
				Hostname:    m.Hostname,
				Category:    key.category,
				Fingerprint: key.fingerprint,
				Severity:    effective,
				Detail:      df.detail,
				Advice:      df.advice,
				RepeatDays: governance.RepeatDays(records, key.instanceID,
					key.category, key.fingerprint, generatedAt, ReportRepeatWindow),
			}

			switch effective {
			case inspectionModels.SeverityCritical:
				inst.CriticalCount++
			case inspectionModels.SeverityWarning:
				inst.WarningCount++
			default:
				inst.InfoCount++
			}

			inst.TopRisks = append(inst.TopRisks, risk)
			globalAll = append(globalAll, risk)
		}

		sortRisks(inst.TopRisks)
		if len(inst.TopRisks) > ReportTopN {
			inst.TopRisks = inst.TopRisks[:ReportTopN]
		}
		content.Instances = append(content.Instances, inst)
	}

	// 全局 Top 待修复：仅 open（含无状态记录=从未处置）。
	for _, risk := range globalAll {
		key := governance.FingerprintKey{
			InstanceID: risk.InstanceID, Category: risk.Category, Fingerprint: risk.Fingerprint,
		}
		if st, ok := statuses[key]; ok && st.Status != governance.StatusOpen {
			continue
		}
		content.GlobalTopRisks = append(content.GlobalTopRisks, risk)
	}
	sortRisks(content.GlobalTopRisks)
	if len(content.GlobalTopRisks) > ReportTopN {
		content.GlobalTopRisks = content.GlobalTopRisks[:ReportTopN]
	}
	return content
}

// dbTypeOf 从当天 finding 归组值取实例 db_type（结果行透传，实例清单
// 缺行时兜底）。map 遍历序随机，按 (category, fingerprint) 取字典序最小
// 键——同一实例各结果行 db_type 一致，确定性取值只为输出稳定可测。
func dbTypeOf(dayMap map[findingKey]dayFinding) string {
	var min findingKey
	found := false
	for k := range dayMap {
		if !found || k.category < min.category ||
			(k.category == min.category && k.fingerprint < min.fingerprint) {
			min = k
			found = true
		}
	}
	if !found {
		return ""
	}
	return dayMap[min].dbType
}

// firstNonEmpty 返回第一个非空串。
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// GenerateDailyReport 生成（或覆盖）date 当日的巡检报告并落库：
//
//  1. 加载窗口（报告日往前 ReportRepeatWindow 天起，含窗口首日与报告日，
//     与 RepeatDays 锚 generatedAt-ReportRepeatWindow 的日期窗口对齐——
//     窗口首日 D-ReportRepeatWindow 当天的 finding 同样计入 repeat_days）
//     内的巡检结果（BuildDailyReport 按日期拆当天/窗口两个口径）；
//  2. 加载 insight_instances（hostname/db_type 映射）与 finding_status
//     全量（open 判定 + override 生效；报告为每日一次的批任务，全表量级
//     = finding 实体数，一次载入内存）；
//  3. BuildDailyReport 生成内容，按 report_date UPSERT 落库（幂等）。
func GenerateDailyReport(ctx context.Context, db *gorm.DB, date time.Time) (*ReportContent, error) {
	return GenerateDailyReportAt(ctx, db, date, time.Now())
}

// GenerateDailyReportAt GenerateDailyReport 的可注入时钟版本（generatedAt
// 作为 repeat_days 统计锚点，测试确定性用；生产走 time.Now()）。
func GenerateDailyReportAt(ctx context.Context, db *gorm.DB, date, generatedAt time.Time) (*ReportContent, error) {
	if db == nil {
		return nil, gorm.ErrInvalidDB
	}
	dayStart := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, date.Location())
	dayEnd := dayStart.AddDate(0, 0, 1)
	// 窗口首日 = 报告日 - ReportRepeatWindow（与 RepeatDays 的
	// now-ReportRepeatWindow 日期锚对齐，含首日当天）。
	windowStart := dayStart.AddDate(0, 0, -ReportRepeatWindow)

	results := make([]inspectionModels.InspectionResult, 0)
	if err := db.WithContext(ctx).Model(&inspectionModels.InspectionResult{}).
		Where("started_at >= ? AND started_at < ?", windowStart, dayEnd).
		Order("id ASC").
		Find(&results).Error; err != nil {
		return nil, fmt.Errorf("加载巡检结果失败: %w", err)
	}

	var instances []commonModels.InsightInstances
	if err := db.WithContext(ctx).Find(&instances).Error; err != nil {
		return nil, fmt.Errorf("加载实例清单失败: %w", err)
	}
	meta := make(map[uint]InstanceMeta, len(instances))
	for i := range instances {
		meta[uint(instances[i].ID)] = InstanceMeta{
			Hostname: instances[i].Hostname,
			DBType:   string(instances[i].DbType),
		}
	}

	var statusRows []governance.FindingStatus
	if err := db.WithContext(ctx).Find(&statusRows).Error; err != nil {
		return nil, fmt.Errorf("加载 finding 状态失败: %w", err)
	}
	statuses := make(map[governance.FingerprintKey]governance.FindingStatus, len(statusRows))
	for _, row := range statusRows {
		statuses[governance.FingerprintKey{
			InstanceID: row.InstanceID, Category: row.Category, Fingerprint: row.Fingerprint,
		}] = row
	}

	content := BuildDailyReport(dayStart.Format(dateLayout), results, meta, statuses, generatedAt)

	data, err := json.Marshal(content)
	if err != nil {
		return nil, fmt.Errorf("序列化报告内容失败: %w", err)
	}
	row := InspectionReport{
		ReportDate: dayStart.Format(dateLayout),
		Content:    string(data),
	}
	if err := db.WithContext(ctx).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "report_date"}},
			DoUpdates: clause.AssignmentColumns([]string{"content", "updated_at"}),
		}).
		Create(&row).Error; err != nil {
		return nil, fmt.Errorf("写入巡检报告失败: %w", err)
	}
	return content, nil
}

// GetReport 读取某日报告（content 反序列化为 ReportContent）；不存在返回
// gorm.ErrRecordNotFound（view 层映射为 404"报告尚未生成（每日 04:00 生成）"）。
func GetReport(ctx context.Context, db *gorm.DB, date time.Time) (*ReportContent, error) {
	if db == nil {
		return nil, gorm.ErrInvalidDB
	}
	day := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, date.Location())
	var row InspectionReport
	if err := db.WithContext(ctx).
		Where("report_date = ?", day.Format(dateLayout)).
		Take(&row).Error; err != nil {
		return nil, err
	}
	var content ReportContent
	if err := json.Unmarshal([]byte(row.Content), &content); err != nil {
		return nil, fmt.Errorf("解析报告内容失败: %w", err)
	}
	return &content, nil
}

// ParseReportDate 解析报告日期参数（view 契约）：空/全空白 = 今天（本地
// 时区零点）；非法格式返回错误（要求 YYYY-MM-DD）。
func ParseReportDate(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()), nil
	}
	d, err := time.ParseInLocation(dateLayout, s, now.Location())
	if err != nil {
		return time.Time{}, fmt.Errorf("date 参数非法: %q（要求 YYYY-MM-DD 格式日期）", s)
	}
	return d, nil
}
