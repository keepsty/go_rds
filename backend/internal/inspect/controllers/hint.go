package controllers

import (
	"github.com/keepsty/go_rds/pkg/kv"

	"github.com/keepsty/go_rds/internal/inspect/config"
	"github.com/keepsty/go_rds/internal/inspect/controllers/dao"
)

// 规则级别常量：INFO/WARN 为现有审核规则级别（与 checker/level.go 同源）；
// ERROR 为高风险级别，C2 起由 SELECT 风险检查器（checker/select.go，
// SEL-003/SEL-004）产生，映射统一审核结果 RiskLevel=L3（见 checker/entry.go
// levelToRisk）。
const (
	LevelInfo  = "INFO"
	LevelWarn  = "WARN"
	LevelError = "ERROR"
)

// level: INFO/WARN/ERROR
type SummaryItem struct {
	Level   string `json:"level"` // 级别,INFO/WARN/ERROR
	Message string `json:"message"`
	// 规则编号与修复建议：C2 起仅 SELECT 风险检查器（checker/select.go，
	// SEL-00X）填充；现有规则命中点暂不回填编号（预期留空，见
	// checker/entry.go mapReturnData 注释）。omitempty 保证旧版前端审核
	// 表格（www 本阶段禁止改动）响应体不出现空字段。
	RuleID string `json:"rule_id,omitempty"`
	Advice string `json:"advice,omitempty"`
}

type RuleHint struct {
	Summary      []SummaryItem `json:"summary"`        // 摘要
	AffectedRows int           `json:"affected_rows"`  // 默认为0
	IsBreak      bool          `json:"skip_next_step"` // 是否跳过接下来的检查步骤
	MergeAlter   string        `json:"merge_alter,omitempty"`

	// 内部执行上下文：禁止输出到 JSON（避免泄露/序列化失败）
	DB            *dao.DB               `json:"-"`
	KV            *kv.KVCache           `json:"-"`
	Query         string                `json:"-"` // 原始SQL
	InspectParams *config.InspectParams `json:"-"`
}

func (r *RuleHint) AddSummary(level, message string) {
	if r == nil {
		return
	}
	r.Summary = append(r.Summary, SummaryItem{Message: message, Level: level})
}

func (r *RuleHint) Info(message string) { r.AddSummary(LevelInfo, message) }
func (r *RuleHint) Warn(message string) { r.AddSummary(LevelWarn, message) }
