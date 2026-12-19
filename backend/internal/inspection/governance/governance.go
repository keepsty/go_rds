// Package governance 实现巡检 Finding 的治理闭环（GORDS 阶段 E / E2a）：
// Finding 指纹编码、finding_status 状态跟踪、severity 双向升降级覆盖、
// 以及基于巡检历史（InspectionResult.ItemsJSON 拆平）的治理统计。
//
// 与 engine 的分工（参考方案口径）：engine 只负责产出 Finding 化结果
// （ItemsJSON 内携带 Category/FindingKey 及派生 fingerprint），**不写
// finding_status**——状态变更是治理操作（人工 open→processing→resolved
// /false_positive/reviewed_safe），由 API 驱动；本包提供状态模型与
// 访问函数供 API/报表层使用。
//
// 历史口径（参考方案 §17.1）：FindingKey 为空的 finding 不生成指纹、
// 不参与治理统计（无稳定实体标识即无法跨轮对比 new/fixed 与重复天数）；
// 查询侧统一按非空指纹过滤（SQL 条件置于代码块，避免 gofmt 文档注释
// 规范化改写引号字面量）：
//
//	fingerprint <> ''
//
// 不回填不兜底。
package governance

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/keepsty/go_rds/internal/inspection/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ---------- Finding 指纹（参考方案 §17.1 三处一致原则） ----------

// isHex32 判断 s 是否为 32 位十六进制串（SQL DIGEST / cw_digest 形态）。
func isHex32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		case c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// Fingerprint 计算 Finding 指纹（对齐参考方案 §17.1 三处一致原则：
// 落库 / 推送 / 统计三处对同一实体必须得出同一指纹）：
//
//   - FindingKey 已是 32-hex（SQL DIGEST / cw_digest）→ 原样保留；
//   - 其他明文实体标识（db.tbl / 索引名 / 指标名）→ md5(FindingKey)
//     32-hex 小写；
//   - FindingKey 为空 → 返回 ""（不参与治理统计；查询侧统一按
//     非空指纹过滤，SQL 字面量见包注释代码块，不回填不兜底）。
//
// 注：32-hex 输入原样保留（不二次哈希），保证慢查询 digest 与慢查询
// 模块落的指纹可直接关联。
func Fingerprint(findingKey string) string {
	if findingKey == "" {
		return ""
	}
	if isHex32(findingKey) {
		return findingKey
	}
	sum := md5.Sum([]byte(findingKey))
	return hex.EncodeToString(sum[:])
}

// ---------- FindingStatus 模型 ----------

// FindingStatus 五档状态常量。
const (
	StatusOpen          = "open"
	StatusProcessing    = "processing"
	StatusResolved      = "resolved"
	StatusFalsePositive = "false_positive"
	StatusReviewedSafe  = "reviewed_safe"
)

// SeverityOverride 合法取值（severity_override 双向升降级，参考方案
// §17.2）：critical 可升可降、warning 可升 critical 也可降 info。
// 空串 = 未覆盖（按原始 severity）。
const (
	OverrideEmpty    = ""
	OverrideCritical = "critical"
	OverrideWarning  = "warning"
	OverrideInfo     = "info"
)

// ValidStatus 判断 s 是否为 FindingStatus 五档合法取值。
func ValidStatus(s string) bool {
	switch s {
	case StatusOpen, StatusProcessing, StatusResolved, StatusFalsePositive, StatusReviewedSafe:
		return true
	}
	return false
}

// ValidSeverityOverride 判断 override 是否为合法覆盖值（三种级别或空）。
func ValidSeverityOverride(override string) bool {
	switch override {
	case OverrideEmpty, OverrideCritical, OverrideWarning, OverrideInfo:
		return true
	}
	return false
}

// EffectiveSeverity 计算有效级别（参考方案 §17.2 口径）：
// override 非空且合法即生效，否则按原始 severity。
//
// 红线：覆盖**绝不改写原始 severity**（原始值始终保留在 finding 记录中）；
// 统计、告警、推送全按有效级别口径。
//
// original 合法性：非五态时返回 ""（调用方可按需忽略——五态之外的
// 值在 engine 侧已收敛为 unknown，此处防御性处理不猜语义）。
// override 非法时忽略覆盖（fail-closed：坏配置不改变级别语义）。
func EffectiveSeverity(original, override string) string {
	if !models.ValidSeverity(original) {
		return ""
	}
	if ValidSeverityOverride(override) && override != OverrideEmpty {
		return override
	}
	// 巡检五态 ok 在治理口径上映射为 info（见 GovernanceSeverity）。
	if original == models.SeverityOK {
		return SeverityInfo
	}
	return original
}

// SeverityInfo 治理口径的 info 级别（五态 ok 的映射值）。
const SeverityInfo = "info"

// GovernanceSeverity 把巡检五态 severity 映射为治理三级口径（写死在本包，
// 与 EffectiveSeverity 的映射一致）：
//
//   - critical/warning 原样参与治理统计；
//   - ok → info（指标正常不是 finding，仅对 FindingKey 非空的条目有
//     理论意义，映射保证口径完整）；
//   - unknown/not_applicable → ""（不参与治理：前者是不可信数据，后者
//     是规则不适用，均不是"发现的问题"）。
func GovernanceSeverity(severity string) string {
	switch severity {
	case models.SeverityCritical:
		return models.SeverityCritical
	case models.SeverityWarning:
		return models.SeverityWarning
	case models.SeverityOK:
		return SeverityInfo
	default:
		// unknown / not_applicable 不参与治理统计。
		return ""
	}
}

// FindingStatus 单个 finding 的治理状态（唯一键 instance+category+
// fingerprint，参考方案 §17.2：只写 status/override，绝不改原始 severity）。
type FindingStatus struct {
	ID         uint64 `gorm:"primaryKey;autoIncrement"`
	InstanceID uint   `gorm:"uniqueIndex:uk_fs,priority:1;not null"`
	Category   string `gorm:"size:64;uniqueIndex:uk_fs,priority:2"`
	// Fingerprint 32-hex（Fingerprint 编码）；空指纹不建状态行。
	Fingerprint string `gorm:"size:32;uniqueIndex:uk_fs,priority:3"`
	Status      string `gorm:"size:16;default:'open';comment:open/processing/resolved/false_positive/reviewed_safe"`
	// SeverityOverride 双向升降级覆盖，空=未覆盖；生效规则见
	// EffectiveSeverity（绝不改原始 severity）。
	SeverityOverride string `gorm:"size:16;default:'';comment:双向升降级覆盖，空=未覆盖"`
	Operator         string `gorm:"size:64;default:''"`
	Remark           string `gorm:"size:255;default:''"`
	UpdatedAt        time.Time
	CreatedAt        time.Time
}

// TableName 表名。
func (FindingStatus) TableName() string { return "finding_status" }

// ---------- FindingStatus 访问函数（db 注入，平台库） ----------

// UpsertFindingStatus 按唯一键 (instance_id, category, fingerprint) 写入或
// 更新治理状态。冲突时只更新状态字段（Status/SeverityOverride/Operator/
// Remark），unique 键三列不可变。
//
// 入参校验：status/override 非法返回错误（fail-closed：坏状态值不落库）。
// fingerprint 为空返回错误（空指纹不参与治理）。
func UpsertFindingStatus(ctx context.Context, db *gorm.DB, fs *FindingStatus) error {
	if db == nil {
		return gorm.ErrInvalidDB
	}
	if fs == nil {
		return gorm.ErrInvalidData
	}
	if fs.Fingerprint == "" {
		return gorm.ErrInvalidData
	}
	if !ValidStatus(fs.Status) {
		return gorm.ErrInvalidData
	}
	if !ValidSeverityOverride(fs.SeverityOverride) {
		return gorm.ErrInvalidData
	}

	// OnConflict DoUpdates 指定列：不覆盖 CreatedAt，UpdatedAt 由 GORM
	// autoUpdateTime 维护。
	return db.WithContext(ctx).
		Clauses(clause.OnConflict{
			Columns: []clause.Column{
				{Name: "instance_id"},
				{Name: "category"},
				{Name: "fingerprint"},
			},
			DoUpdates: clause.AssignmentColumns([]string{
				"status", "severity_override", "operator", "remark", "updated_at",
			}),
		}).
		Create(fs).Error
}

// GetFindingStatus 按唯一键读取治理状态；不存在返回 gorm.ErrRecordNotFound。
func GetFindingStatus(ctx context.Context, db *gorm.DB, instanceID uint, category, fingerprint string) (*FindingStatus, error) {
	if db == nil {
		return nil, gorm.ErrInvalidDB
	}
	var row FindingStatus
	err := db.WithContext(ctx).
		Where("instance_id = ? AND category = ? AND fingerprint = ?", instanceID, category, fingerprint).
		First(&row).Error
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// ListFindingStatus 按筛选条件列出治理状态（instance/category/status
// 均为可选过滤，零值/空串不过滤）；limit <= 0 视为 100。
func ListFindingStatus(ctx context.Context, db *gorm.DB, instanceID uint, category, status string, offset, limit int) ([]FindingStatus, int64, error) {
	if db == nil {
		return nil, 0, gorm.ErrInvalidDB
	}
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}

	query := db.WithContext(ctx).Model(&FindingStatus{})
	if instanceID > 0 {
		query = query.Where("instance_id = ?", instanceID)
	}
	if category != "" {
		query = query.Where("category = ?", category)
	}
	if status != "" {
		query = query.Where("status = ?", status)
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	rows := make([]FindingStatus, 0)
	err := query.Order("updated_at DESC").Offset(offset).Limit(limit).Find(&rows).Error
	return rows, total, err
}

// FingerprintKey 批量查询的 (instance, category, fingerprint) 元组。
type FingerprintKey struct {
	InstanceID  uint
	Category    string
	Fingerprint string
}

// BatchGetByFingerprints 按 (instance, category, fingerprint) 元组 IN
// 批量读取治理状态（推送/报表层一次性取多实例多 finding 的覆盖配置）。
// keys 为空返回空切片。
func BatchGetByFingerprints(ctx context.Context, db *gorm.DB, keys []FingerprintKey) (map[FingerprintKey]FindingStatus, error) {
	result := make(map[FingerprintKey]FindingStatus)
	if db == nil {
		return nil, gorm.ErrInvalidDB
	}
	if len(keys) == 0 {
		return result, nil
	}

	// GORM 无原生元组 IN，按 (instance_id, category) 分组拼 OR
	// （同组内 fingerprint IN (...)），索引友好。
	groups := make(map[uint]map[string][]string)
	for _, k := range keys {
		if groups[k.InstanceID] == nil {
			groups[k.InstanceID] = make(map[string][]string)
		}
		groups[k.InstanceID][k.Category] = append(groups[k.InstanceID][k.Category], k.Fingerprint)
	}

	query := db.WithContext(ctx).Model(&FindingStatus{})
	first := true
	for inst, cats := range groups {
		for cat, fps := range cats {
			cond := gorm.Expr("(instance_id = ? AND category = ? AND fingerprint IN ?)", inst, cat, fps)
			if first {
				query = query.Where(cond)
				first = false
			} else {
				query = query.Or(cond)
			}
		}
	}

	rows := make([]FindingStatus, 0)
	if err := query.Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		key := FingerprintKey{InstanceID: row.InstanceID, Category: row.Category, Fingerprint: row.Fingerprint}
		result[key] = row
	}
	return result, nil
}

// ---------- 治理统计（基于 InspectionResult.ItemsJSON 拆平） ----------

// dateLayout 治理统计日期格式（FindingRecord.Date；字符串按字典序比较
// 即等价于日期序，无需解析回 time.Time）。
const dateLayout = "2006-01-02"

// FindingRecord 从巡检历史拆平出的单条 finding（治理统计的最小单元）。
type FindingRecord struct {
	InstanceID  uint
	Category    string
	Fingerprint string
	// Severity 有效级别（治理口径三级：critical/warning/info；来自
	// GovernanceSeverity 映射，unknown/not_applicable 条目直接不产出）。
	Severity string
	// Date 该轮巡检日期（YYYY-MM-DD，取 StartedAt 本地时区）。
	Date   string
	Detail string
}

// ExtractFindings 把巡检结果历史拆平为 FindingRecord 列表（E4 报告与
// 治理统计共用；SQL 聚合口径留 E4，本函数为内存口径）。
//
// 过滤规则：
//   - FindingKey 为空的巡检项不产出（无指纹不参与治理，§17.1）；
//   - unknown/not_applicable 不产出（不可信数据/规则不适用，均不是
//     "发现的问题"）；
//   - ItemsJSON 解析失败的整条结果跳过（历史数据损坏不应 panic 统计）。
//
// Date 取 result.StartedAt（巡检开始时间）；Category 空值归 general
// （与 engine 归一口径一致）。
func ExtractFindings(results []models.InspectionResult) []FindingRecord {
	records := make([]FindingRecord, 0)
	for _, res := range results {
		var items []models.ItemResult
		if err := json.Unmarshal([]byte(res.ItemsJSON), &items); err != nil {
			continue
		}
		date := res.StartedAt.Format(dateLayout)
		for _, item := range items {
			if item.FindingKey == "" {
				continue
			}
			severity := GovernanceSeverity(item.Severity)
			if severity == "" {
				continue
			}
			category := item.Category
			if category == "" {
				category = models.GeneralCategory
			}
			records = append(records, FindingRecord{
				InstanceID:  res.InstanceID,
				Category:    category,
				Fingerprint: Fingerprint(item.FindingKey),
				Severity:    severity,
				Date:        date,
				Detail:      item.Detail,
			})
		}
	}
	return records
}

// GovernanceSummary 治理状态分布计数（参考方案 dashboard/governance 口径）：
// 未处理（open）/ 处理中（processing）/ 已完成（resolved）/
// 误报+复核安全（false_positive + reviewed_safe 合并）。
type GovernanceSummary struct {
	Open       int64 `json:"open"`
	Processing int64 `json:"processing"`
	Resolved   int64 `json:"resolved"`
	// Dismissed false_positive + reviewed_safe 合并计数（均属"不再追"）。
	Dismissed int64 `json:"dismissed"`
}

// SummarizeFindingStatuses 对内存中的状态行做分布计数（纯函数，离线可测）。
// 按 instance 过滤由调用方在传入前完成（instanceID==0 即全局口径）。
func SummarizeFindingStatuses(rows []FindingStatus) GovernanceSummary {
	var s GovernanceSummary
	for _, r := range rows {
		switch r.Status {
		case StatusOpen:
			s.Open++
		case StatusProcessing:
			s.Processing++
		case StatusResolved:
			s.Resolved++
		case StatusFalsePositive, StatusReviewedSafe:
			s.Dismissed++
		}
	}
	return s
}

// findingKey 治理统计的 finding 归组键（instance + category + fingerprint）。
type findingKey struct {
	instanceID  uint
	category    string
	fingerprint string
}

// CountNew 统计"新发现"数（实现从简的内存口径，SQL 聚合留 E4 报告任务）：
//
//	new = 窗口 windowDays 内某 finding 首次出现日期落在最近 newDays 天。
//
// 口径注释：窗口外的历史不计入"首次出现"——若 finding 在窗口前已存在
// 但窗口内才被看到，会误判为 new；这是内存拆平口径的已知取舍（完整口径
// 需要跨窗口 SQL 聚合，属 E4）。instanceID==0 统计全部实例。
func CountNew(records []FindingRecord, instanceID uint, now time.Time, windowDays, newDays int) int {
	first := make(map[findingKey]string)
	for _, r := range records {
		if instanceID != 0 && r.InstanceID != instanceID {
			continue
		}
		key := findingKey{r.InstanceID, r.Category, r.Fingerprint}
		if old, ok := first[key]; !ok || r.Date < old {
			first[key] = r.Date
		}
	}

	windowStart := now.AddDate(0, 0, -windowDays).Format(dateLayout)
	newStart := now.AddDate(0, 0, -newDays).Format(dateLayout)
	count := 0
	for _, date := range first {
		if date >= windowStart && date >= newStart {
			count++
		}
	}
	return count
}

// CountFixed 统计"已消除"数（内存口径，SQL 聚合留 E4）：
//
//	fixed = 窗口 windowDays 内出现过、且最近 quietDays 天未复现的 finding。
//
// 口径注释：判定依据是"最后出现日期"，不依赖 finding_status（与人工
// 标记 resolved 互相独立——自动口径看数据事实，人工口径看处理动作）。
// instanceID==0 统计全部实例。
func CountFixed(records []FindingRecord, instanceID uint, now time.Time, windowDays, quietDays int) int {
	last := make(map[findingKey]string)
	for _, r := range records {
		if instanceID != 0 && r.InstanceID != instanceID {
			continue
		}
		key := findingKey{r.InstanceID, r.Category, r.Fingerprint}
		if old, ok := last[key]; !ok || r.Date > old {
			last[key] = r.Date
		}
	}

	windowStart := now.AddDate(0, 0, -windowDays).Format(dateLayout)
	quietStart := now.AddDate(0, 0, -quietDays).Format(dateLayout)
	count := 0
	for _, date := range last {
		// 窗口内出现过（最后出现 >= 窗口起点）且最近 quietDays 天未复现
		//（最后出现 < 静默线）。
		if date >= windowStart && date < quietStart {
			count++
		}
	}
	return count
}

// RepeatDays 统计某 finding 在最近 windowDays 天窗口内出现的不同日期数
// （重复出现天数，治理优先级参考：连续多日复现的问题优先处理）。
// 未出现返回 0。instanceID==0 不限实例。
func RepeatDays(records []FindingRecord, instanceID uint, category, fingerprint string, now time.Time, windowDays int) int {
	windowStart := now.AddDate(0, 0, -windowDays).Format(dateLayout)
	seen := make(map[string]struct{})
	for _, r := range records {
		if instanceID != 0 && r.InstanceID != instanceID {
			continue
		}
		if r.Category != category || r.Fingerprint != fingerprint {
			continue
		}
		if r.Date < windowStart {
			continue
		}
		seen[r.Date] = struct{}{}
	}
	return len(seen)
}
