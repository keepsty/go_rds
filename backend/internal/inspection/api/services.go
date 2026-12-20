// 巡检检索与治理服务层（GORDS 阶段 E / E4a）：结果列表/详情、finding
// 治理操作、治理统计与告警历史查询。db 由调用方注入（views 传 global.App.DB，
// 测试传 SQLite 内存库），本包不持有全局连接。
package api

import (
	"context"
	"fmt"
	"time"

	"github.com/keepsty/go_rds/internal/inspection/alert"
	"github.com/keepsty/go_rds/internal/inspection/governance"
	"github.com/keepsty/go_rds/internal/inspection/models"

	"gorm.io/gorm"
)

// ---------- 结果列表 / 详情 ----------

// ResultSummary 结果列表项（不含 ItemsJSON 大字段，只回摘要）。
type ResultSummary struct {
	ID          uint64    `json:"id"`
	InstanceID  uint      `json:"instance_id"`
	DBType      string    `json:"db_type"`
	Status      string    `json:"status"`
	Score       int       `json:"score"`
	StartedAt   time.Time `json:"started_at"`
	FinishedAt  time.Time `json:"finished_at"`
	RuleVersion string    `json:"rule_version"`
	ErrorMsg    string    `json:"error_msg"`
}

// toSummary InspectionResult → ResultSummary（剥 ItemsJSON）。
func toSummary(r models.InspectionResult) ResultSummary {
	return ResultSummary{
		ID:          r.ID,
		InstanceID:  r.InstanceID,
		DBType:      r.DBType,
		Status:      r.Status,
		Score:       r.Score,
		StartedAt:   r.StartedAt,
		FinishedAt:  r.FinishedAt,
		RuleVersion: r.RuleVersion,
		ErrorMsg:    r.ErrorMsg,
	}
}

// ListInstanceResults 结果列表（时间倒序分页；列表不回 ItemsJSON 大字段）。
func ListInstanceResults(ctx context.Context, db *gorm.DB, instanceID uint, page, pageSize int) ([]ResultSummary, int64, error) {
	offset := 0
	limit := 10
	if pageSize > 0 {
		limit = pageSize
	}
	if page > 1 {
		offset = (page - 1) * limit
	}
	rows, total, err := models.ListResults(ctx, db, instanceID, offset, limit)
	if err != nil {
		return nil, 0, err
	}
	summaries := make([]ResultSummary, 0, len(rows))
	for _, r := range rows {
		summaries = append(summaries, toSummary(r))
	}
	return summaries, total, nil
}

// ResultItemDetail 结果详情中的单巡检项：ItemResult 并入治理状态
// （当前处理状态 + 有效级别 + 覆盖值）。
type ResultItemDetail struct {
	models.ItemResult
	// Status 当前治理状态（无状态记录时为空串）。
	Status string `json:"status"`
	// EffectiveSeverity 有效级别（governance.EffectiveSeverity 口径：
	// override 非空合法即生效；治理三级 critical/warning/info，ok→info，
	// unknown/not_applicable 原样透传；无 override 时为治理口径映射值）。
	EffectiveSeverity string `json:"effective_severity"`
	// SeverityOverride 覆盖值（空串 = 未覆盖，按原始 severity）。
	SeverityOverride string `json:"severity_override"`
	// SeverityOverridden 是否已设置覆盖（前端"已覆盖"标记专用：
	// 不能靠比较 Severity 与 EffectiveSeverity 判断——两者口径不同，
	// 前者为五态、后者为治理三级且 ok→info）。
	SeverityOverridden bool   `json:"severity_overridden"`
	Operator           string `json:"operator"`
	Remark             string `json:"remark"`
}

// ResultDetail 结果详情响应体。
type ResultDetail struct {
	Result ResultSummary      `json:"result"`
	Items  []ResultItemDetail `json:"items"`
}

// GetResultDetail 结果详情：InspectionResult + ItemsJSON 反序列化 +
// FindingStatus 并入（每 finding 带当前处理状态与有效级别）。
func GetResultDetail(ctx context.Context, db *gorm.DB, id uint64) (*ResultDetail, error) {
	var row models.InspectionResult
	if err := db.WithContext(ctx).Take(&row, id).Error; err != nil {
		return nil, fmt.Errorf("加载巡检结果 %d 失败: %w", id, err)
	}

	items, err := parseItems(row)
	if err != nil {
		return nil, fmt.Errorf("解析 ItemsJSON 失败: %w", err)
	}

	// 批量读治理状态（仅非空指纹参与）。
	keys := make([]governance.FingerprintKey, 0)
	for _, item := range items {
		if item.FindingKey == "" {
			continue
		}
		fp := item.Fingerprint
		if fp == "" {
			fp = governance.Fingerprint(item.FindingKey)
		}
		keys = append(keys, governance.FingerprintKey{
			InstanceID: row.InstanceID, Category: item.Category, Fingerprint: fp,
		})
	}
	statusMap, err := governance.BatchGetByFingerprints(ctx, db, keys)
	if err != nil {
		return nil, fmt.Errorf("批量读取 finding 状态失败: %w", err)
	}

	details := make([]ResultItemDetail, 0, len(items))
	for _, item := range items {
		detail := ResultItemDetail{ItemResult: item}
		// 有效级别对所有巡检项计算（E4b 口径：governance.EffectiveSeverity
		// 对 unknown/not_applicable 原样透传；治理状态 join 仅限非空指纹）。
		if item.FindingKey != "" {
			fp := item.Fingerprint
			if fp == "" {
				fp = governance.Fingerprint(item.FindingKey)
			}
			key := governance.FingerprintKey{InstanceID: row.InstanceID, Category: item.Category, Fingerprint: fp}
			if st, ok := statusMap[key]; ok {
				detail.Status = st.Status
				detail.SeverityOverride = st.SeverityOverride
				detail.SeverityOverridden = st.SeverityOverride != ""
				detail.Operator = st.Operator
				detail.Remark = st.Remark
			}
		}
		detail.EffectiveSeverity = governance.EffectiveSeverity(item.Severity, detail.SeverityOverride)
		details = append(details, detail)
	}

	return &ResultDetail{Result: toSummary(row), Items: details}, nil
}

// ---------- finding 治理操作（管理员） ----------

// UpdateFindingStatus 更新 finding 治理状态（校验由 governance.Upsert
// 承担：五档状态 fail-closed，空指纹拒绝）。
func UpdateFindingStatus(ctx context.Context, db *gorm.DB, instanceID uint,
	category, fingerprint, status, operator, remark string,
) error {
	return governance.UpsertFindingStatus(ctx, db, &governance.FindingStatus{
		InstanceID:  instanceID,
		Category:    category,
		Fingerprint: fingerprint,
		Status:      status,
		Operator:    operator,
		Remark:      remark,
	})
}

// UpdateFindingSeverity 更新 severity 覆盖（双向升降级）。
//
// 红线：绝不改原始 severity——原始值始终保留在巡检结果 ItemsJSON 中，
// 本操作只写 finding_status.severity_override；统计/告警/推送全按
// EffectiveSeverity（override 优先）的有效级别口径消费。
//
// 状态行不存在时以 open 档建档（覆盖生效需要状态行存在）；已存在时
// 保留原状态仅改覆盖字段。operator 记录本次覆盖操作人（审计归属）。
func UpdateFindingSeverity(ctx context.Context, db *gorm.DB, instanceID uint,
	category, fingerprint, severityOverride, operator string,
) error {
	if !governance.ValidSeverityOverride(severityOverride) {
		return fmt.Errorf("非法 severity 覆盖值 %q（合法：critical/warning/info/空串清除）", severityOverride)
	}

	status := governance.StatusOpen
	if existing, err := governance.GetFindingStatus(ctx, db, instanceID, category, fingerprint); err == nil {
		status = existing.Status
	} else if err != gorm.ErrRecordNotFound {
		return err
	}

	return governance.UpsertFindingStatus(ctx, db, &governance.FindingStatus{
		InstanceID:       instanceID,
		Category:         category,
		Fingerprint:      fingerprint,
		Status:           status,
		SeverityOverride: severityOverride,
		Operator:         operator,
	})
}

// ---------- 治理列表 / 统计 ----------

// FindingWindowDays 治理列表默认统计窗口（天）。
const FindingWindowDays = 7

// FindingRow 治理列表行（ExtractFindings 拆平 + finding_status join +
// 有效级别 + repeat_days）。
type FindingRow struct {
	InstanceID  uint   `json:"instance_id"`
	Category    string `json:"category"`
	Fingerprint string `json:"fingerprint"`
	// Severity 原始 severity（五态：ok/warning/critical——E4b 契约"响应
	// 中同时保留原始 severity 字段"；治理三级映射由 effective_severity
	// 字段承担）。
	Severity string `json:"severity"`
	// EffectiveSeverity 有效级别（governance.EffectiveSeverity 口径：
	// override 非空合法即生效；unknown/not_applicable 不进入本列表
	// ——ExtractFindings 不产出）。
	EffectiveSeverity string `json:"effective_severity"`
	// SeverityOverride 覆盖值（空串 = 未覆盖）。
	SeverityOverride string `json:"severity_override"`
	// SeverityOverridden 是否已设置覆盖（前端"已覆盖"标记专用，口径
	// 说明见 ResultItemDetail.SeverityOverridden）。
	SeverityOverridden bool   `json:"severity_overridden"`
	Status             string `json:"status"`
	Operator           string `json:"operator"`
	Remark             string `json:"remark"`
	// RepeatDays 窗口内出现的不同日期数（治理优先级参考）。
	RepeatDays int    `json:"repeat_days"`
	Detail     string `json:"detail"`
	// Advice 处理建议（ItemsJSON 原样透传，集群风险页签行内展示）。
	Advice string `json:"advice"`
	// DBType 实例数据库类型（取自巡检结果行；集群页签按它做分类导航
	// 定制——集群实例清单 API 不回 db_type，随行透传避免前端额外查询）。
	DBType string `json:"db_type"`
}

// ListFindings 治理列表（实现从简的内存口径）：
//
//  1. 取窗口（days 天，默认 FindingWindowDays）内的巡检结果（按 id 升序），
//     governance.ExtractFindings 拆平为 FindingRecord；
//  2. 按 (instance, category, fingerprint) 归组，取最新一条的
//     severity/detail（结果升序，后写覆盖前写）；
//  3. 批量 join finding_status（状态 + override），有效级别按
//     EffectiveSeverity 语义（override 非空合法即生效）；
//  4. repeat_days 用 governance.RepeatDays（窗口内出现日期数）。
//
// 实例过滤（两级，instance_ids 集合优先）：
//   - instanceIDs 非空：按集合 IN 过滤（集群页签口径，空=全量）；
//   - 否则 instanceID > 0：单实例过滤。
//
// 窗口外的历史不计入（窗口口径取舍见 governance.CountNew 注释）。
func ListFindings(ctx context.Context, db *gorm.DB, instanceID uint, instanceIDs []uint, now time.Time, days int) ([]FindingRow, error) {
	if days <= 0 {
		days = FindingWindowDays
	}
	windowStart := now.AddDate(0, 0, -days)

	query := db.WithContext(ctx).Model(&models.InspectionResult{}).
		Where("started_at >= ?", windowStart).
		Order("id ASC")
	if len(instanceIDs) > 0 {
		query = query.Where("instance_id IN ?", instanceIDs)
	} else if instanceID > 0 {
		query = query.Where("instance_id = ?", instanceID)
	}
	rows := make([]models.InspectionResult, 0)
	if err := query.Find(&rows).Error; err != nil {
		return nil, err
	}

	records := governance.ExtractFindings(rows)

	// 归组：最新 severity/detail + 状态查询键。severity 直取 ItemsJSON 的
	// 五态原始值（不用 FindingRecord.Severity——那是治理三级映射值，
	// ok→info 后非五态，不能作为 governance.EffectiveSeverity 入参；
	// E4 质量审查修正：此处直调包内函数，消除就地重实现漂移）。
	type group struct {
		severity string // 五态原始值（ok/warning/critical）
		detail   string
		advice   string
		dbType   string
	}
	groups := make(map[governance.FingerprintKey]group, len(records))
	order := make([]governance.FingerprintKey, 0, len(records))
	for _, res := range rows {
		items, err := parseItems(res)
		if err != nil {
			continue // 历史数据损坏跳过（与 ExtractFindings 口径一致）
		}
		for _, item := range items {
			if item.FindingKey == "" {
				continue
			}
			if governance.GovernanceSeverity(item.Severity) == "" {
				continue // unknown/not_applicable 不产出
			}
			// 空分类归一 general（与 ExtractFindings/engine 口径一致，
			// 保证 RepeatDays 的 records 匹配键一致）。
			if item.Category == "" {
				item.Category = models.GeneralCategory
			}
			fp := item.Fingerprint
			if fp == "" {
				fp = governance.Fingerprint(item.FindingKey)
			}
			key := governance.FingerprintKey{
				InstanceID:  res.InstanceID,
				Category:    item.Category,
				Fingerprint: fp,
			}
			if _, ok := groups[key]; !ok {
				order = append(order, key)
			}
			// 升序后写覆盖（同 finding 取最新一轮的展示值）。
			groups[key] = group{severity: item.Severity, detail: item.Detail, advice: item.Advice, dbType: res.DBType}
		}
	}
	if len(order) == 0 {
		return []FindingRow{}, nil
	}

	statusMap, err := governance.BatchGetByFingerprints(ctx, db, order)
	if err != nil {
		return nil, fmt.Errorf("批量读取 finding 状态失败: %w", err)
	}

	out := make([]FindingRow, 0, len(order))
	for _, key := range order {
		g := groups[key]
		st := statusMap[key]
		override := st.SeverityOverride

		// 有效级别：直调 governance.EffectiveSeverity（五态原始入参，
		// ok→info 映射与 override 生效规则均在包内）。
		effective := governance.EffectiveSeverity(g.severity, override)

		out = append(out, FindingRow{
			InstanceID:         key.InstanceID,
			Category:           key.Category,
			Fingerprint:        key.Fingerprint,
			Severity:           g.severity,
			EffectiveSeverity:  effective,
			SeverityOverride:   override,
			SeverityOverridden: override != "",
			Status:             st.Status,
			Operator:           st.Operator,
			Remark:             st.Remark,
			RepeatDays:         governance.RepeatDays(records, key.InstanceID, key.Category, key.Fingerprint, now, days),
			Detail:             g.detail,
			Advice:             g.advice,
			DBType:             g.dbType,
		})
	}
	return out, nil
}

// GovernanceSummaryWindow 治理统计窗口（new/fixed 计数窗口天数）。
const GovernanceSummaryWindow = 30

// GovernanceWindowDays new 计数"最近 N 天首次出现"窗口。
const GovernanceNewDays = 7

// GovernanceFixedQuietDays fixed 计数"最近 N 天未复现"静默线。
const GovernanceFixedQuietDays = 7

// GovernanceSummaryResult 治理分布响应体。
type GovernanceSummaryResult struct {
	// Statuses 状态分布（open/processing/resolved/dismissed）。
	Statuses governance.GovernanceSummary `json:"statuses"`
	// NewCount 窗口 30 天内最近 7 天首次出现的新发现数。
	NewCount int `json:"new_count"`
	// FixedCount 窗口 30 天内出现过、最近 7 天未复现的已消除数。
	FixedCount int `json:"fixed_count"`
	WindowDays int `json:"window_days"`
}

// GetGovernanceSummary 治理分布（SummarizeFindingStatuses + CountNew/
// CountFixed；内存口径，SQL 聚合留后续报告任务）。
func GetGovernanceSummary(ctx context.Context, db *gorm.DB, instanceID uint, now time.Time) (*GovernanceSummaryResult, error) {
	// 状态分布：finding_status 全量（instance 过滤可选）。
	statusRows, _, err := governance.ListFindingStatus(ctx, db, instanceID, "", "", 0, 1000)
	if err != nil {
		return nil, err
	}

	// new/fixed：窗口内巡检结果拆平统计。
	windowStart := now.AddDate(0, 0, -GovernanceSummaryWindow)
	query := db.WithContext(ctx).Model(&models.InspectionResult{}).
		Where("started_at >= ?", windowStart).
		Order("id ASC")
	if instanceID > 0 {
		query = query.Where("instance_id = ?", instanceID)
	}
	rows := make([]models.InspectionResult, 0)
	if err := query.Find(&rows).Error; err != nil {
		return nil, err
	}
	records := governance.ExtractFindings(rows)

	return &GovernanceSummaryResult{
		Statuses:   governance.SummarizeFindingStatuses(statusRows),
		NewCount:   governance.CountNew(records, instanceID, now, GovernanceSummaryWindow, GovernanceNewDays),
		FixedCount: governance.CountFixed(records, instanceID, now, GovernanceSummaryWindow, GovernanceFixedQuietDays),
		WindowDays: GovernanceSummaryWindow,
	}, nil
}

// ---------- 告警历史 ----------

// ListAlertHistory 告警历史（inspection_alerts 落库查询；分页 + 筛选）。
func ListAlertHistory(ctx context.Context, db *gorm.DB, instanceID uint, category, severity string, page, pageSize int) ([]alert.InspectionAlert, int64, error) {
	offset := 0
	limit := 10
	if pageSize > 0 {
		limit = pageSize
	}
	if page > 1 {
		offset = (page - 1) * limit
	}

	query := db.WithContext(ctx).Model(&alert.InspectionAlert{})
	if instanceID > 0 {
		query = query.Where("instance_id = ?", instanceID)
	}
	if category != "" {
		query = query.Where("category = ?", category)
	}
	if severity != "" {
		query = query.Where("severity = ?", severity)
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	rows := make([]alert.InspectionAlert, 0)
	err := query.Order("id DESC").Offset(offset).Limit(limit).Find(&rows).Error
	return rows, total, err
}
