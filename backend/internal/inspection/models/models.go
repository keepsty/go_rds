// Package models 定义自动巡检的持久化数据模型与访问函数（GORDS 阶段 E / E1）。
//
// 与慢查询（slowquery）不同：巡检结果落 go_rds 平台库（一次巡检一条汇总
// 记录 + 若干巡检项 JSON，数据量小，无独立库必要；plan 9 无独立存储要求）。
// 建表（AutoMigrate &InspectionResult{}）由 bootstrap 接线，留待 E4 任务，
// 本包不做 bootstrap 修改。
//
// 访问函数（SaveResult/GetLatestResult/ListResults）以 *gorm.DB 参数传入，
// 由调用方提供平台库连接——本包不持有全局连接，便于离线测试与 collector
// 等独立进程复用。
package models

import (
	"context"
	"time"

	"gorm.io/gorm"
)

// 巡检项严重度五态（plan 9.2）。语义：
//
//   - ok            规则执行完成，指标处于阈值内；
//   - warning       超过预警阈值；
//   - critical      超过严重阈值；
//   - unknown       指标缺失/采集失败/规则异常——不得按正常计分
//     （plan 9.2 红线：采集失败伪装成 ok 会把故障实例评为健康），
//     评分逻辑必须将 unknown 视为不可信数据而非健康项；
//   - not_applicable 该规则对该实例类型不适用（能力门控未通过等）。
const (
	SeverityOK            = "ok"
	SeverityWarning       = "warning"
	SeverityCritical      = "critical"
	SeverityUnknown       = "unknown"
	SeverityNotApplicable = "not_applicable"
)

// ValidSeverity 判断 s 是否为五态合法取值。
// engine 用它做防御：规则实现返回五态之外的值一律收敛为 unknown
// （失败关闭语义——不能让非法值被评分逻辑当作健康项）。
func ValidSeverity(s string) bool {
	switch s {
	case SeverityOK, SeverityWarning, SeverityCritical, SeverityUnknown, SeverityNotApplicable:
		return true
	}
	return false
}

// 一次巡检执行的整体状态：
//
//   - completed 所有规则均执行并得出确定结论（ok/warning/critical/
//     not_applicable），含"发现问题"的情形——发现问题不是执行失败；
//   - partial   存在 unknown 项（采集失败/超时/panic），结果不完整，
//     评分可信度降级（E4 评分逻辑应将 partial 与 completed 区分对待）；
//   - failed    整次巡检未能执行（引擎级失败，如 ctx 已取消），
//     由 engine 产生，不落库（见 engine.Run 注释）。
const (
	StatusCompleted = "completed"
	StatusPartial   = "partial"
	StatusFailed    = "failed"
)

// InspectionResult 一次巡检执行的汇总记录（一次 Run 一条）。
//
// ItemsJSON 为 []ItemResult 的 JSON 数组（一条规则一个结果项），
// 采用 JSON 列而非子表：巡检项集合随规则集版本演进，子表结构会随之
// 频繁迁移；检索场景只按实例/时间取整条结果，JSON 列足够。
type InspectionResult struct {
	ID         uint64 `gorm:"primaryKey;autoIncrement" json:"id"`
	InstanceID uint   `gorm:"index:idx_inst_time,priority:1;not null;comment:平台实例ID" json:"instance_id"`
	DBType     string `gorm:"size:16;comment:数据库类型" json:"db_type"`
	Status     string `gorm:"size:16;comment:completed/failed/partial" json:"status"`
	// Score 健康评分 0-100。E1 恒为 0（评分逻辑属 E4：五态加权聚合，
	// unknown 不得按正常计分）；engine 只汇总状态，不计算分数。
	Score       int       `gorm:"default:0;comment:健康评分 0-100" json:"score"`
	StartedAt   time.Time `gorm:"comment:开始时间" json:"started_at"`
	FinishedAt  time.Time `gorm:"comment:结束时间" json:"finished_at"`
	ItemsJSON   string    `gorm:"type:text;comment:巡检项结果 JSON" json:"items_json"`
	RuleVersion string    `gorm:"size:32;comment:规则集版本" json:"rule_version"`
	// ErrorMsg 执行失败原因（引擎级失败）；仅 failed 状态填充。
	ErrorMsg  string    `gorm:"size:255;default:'';comment:执行失败原因" json:"error_msg"`
	CreatedAt time.Time `json:"created_at"`
}

// TableName 表名。
func (InspectionResult) TableName() string { return "inspection_results" }

// GeneralCategory 空 Category 的归一值：规则实现未填分类时由 engine
// 统一归入 general，治理统计按分类聚合不会出现空分组。
const GeneralCategory = "general"

// ItemResult 单条巡检规则的结果（InspectionResult.ItemsJSON 的元素）。
//
// Value/Threshold 均为字符串化指标：巡检项指标异构（连接数/内存占用/
// 主从延迟等），字符串化统一承载，具体解释由产生它的规则实现负责。
type ItemResult struct {
	RuleID string `json:"rule_id"`
	// Severity 五态（见 Severity* 常量）：缺失/失败必须 unknown，
	// 不得伪装 ok（plan 9.2 红线）。
	Severity  string `json:"severity"`
	Detail    string `json:"detail"`
	Value     string `json:"value"`
	Threshold string `json:"threshold"`
	Advice    string `json:"advice"`
	// Category 检查分类 slug（slow_queries/locks/memory/connections/
	// replication 等）。规则实现按需填写；空值由 engine 统一归一为
	// "general"（E2a 接线），保证治理统计按分类聚合时口径完整。
	// 已有字段语义不变，本字段为纯增量（JSON 反序列化旧数据时为零值）。
	Category string `json:"category,omitempty"`
	// FindingKey 稳定实体标识：SQL DIGEST / db.tbl / 指标名等——同一
	// 实体跨轮巡检取值稳定，是 Finding 指纹的输入。规则实现无法给出
	// 稳定实体标识时留空；留空的 finding 不参与治理统计（无指纹即
	// 无法跨轮对比 new/fixed 与重复出现天数，参考方案 §17.1：
	// 历史空指纹行统一 fingerprint <> '' 过滤，不回填不兜底）。
	FindingKey string `json:"finding_key,omitempty"`
	// Fingerprint Finding 指纹（governance.Fingerprint 编码，§17.1 三处
	// 一致原则）。**引擎派生字段**：规则实现不得填写（engine 在产出
	// ItemsJSON 前按 FindingKey 统一计算，保证编码单一来源）；空值 =
	// 该 finding 不参与治理统计。
	Fingerprint string `json:"fingerprint,omitempty"`
}

// SaveResult 写入一条巡检结果（db 由调用方提供，通常为平台库连接）。
func SaveResult(ctx context.Context, db *gorm.DB, r *InspectionResult) error {
	if db == nil {
		return gorm.ErrInvalidDB
	}
	return db.WithContext(ctx).Create(r).Error
}

// GetLatestResult 返回实例最近一次巡检结果（按 id 倒序取第一条）。
// 实例尚无巡检记录时返回 gorm.ErrRecordNotFound（由调用方按需处理）。
func GetLatestResult(ctx context.Context, db *gorm.DB, instanceID uint) (*InspectionResult, error) {
	if db == nil {
		return nil, gorm.ErrInvalidDB
	}
	var row InspectionResult
	err := db.WithContext(ctx).
		Where("instance_id = ?", instanceID).
		Order("id DESC").
		First(&row).Error
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// ListResults 按时间倒序分页返回实例的巡检结果（offset/limit 由调用方
// 控制，limit <= 0 视为 10）；total 为该实例结果总数（供分页组件）。
func ListResults(ctx context.Context, db *gorm.DB, instanceID uint, offset, limit int) ([]InspectionResult, int64, error) {
	if db == nil {
		return nil, 0, gorm.ErrInvalidDB
	}
	if limit <= 0 {
		limit = 10
	}
	if offset < 0 {
		offset = 0
	}

	var total int64
	if err := db.WithContext(ctx).
		Model(&InspectionResult{}).
		Where("instance_id = ?", instanceID).
		Count(&total).Error; err != nil {
		return nil, 0, err
	}

	rows := make([]InspectionResult, 0)
	err := db.WithContext(ctx).
		Where("instance_id = ?", instanceID).
		Order("id DESC").
		Offset(offset).
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}
