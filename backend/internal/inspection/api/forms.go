// Package api 实现自动巡检的 HTTP 接口层（GORDS 阶段 E / E4a）：
// 手动触发、结果检索、finding 治理操作、治理统计与告警历史。
//
// 与 slowquery/api 无关（巡检是独立模块，路由前缀 /api/v1/inspection）。
// 分层遵循项目约定：routers → views（handler，只做绑定/响应）→ services
// /runner（业务逻辑，可离线测试）。
//
// 权限模型：检索类接口（results/findings/summary/alerts/run）JWT 即可；
// 治理变更类接口（findings/status、findings/severity）额外叠加
// middleware.HasAdminPermission（管理员专属）。
package api

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

// RunForm POST /api/v1/inspection/run 手动触发单实例巡检。
type RunForm struct {
	InstanceID uint `json:"instance_id" form:"instance_id" binding:"required"`
}

// ListResultsForm GET /api/v1/inspection/results 结果列表查询。
type ListResultsForm struct {
	InstanceID uint `json:"instance_id" form:"instance_id" binding:"required"`
	Page       int  `json:"page" form:"page"`
	PageSize   int  `json:"page_size" form:"page_size"`
}

// ResultIDForm GET /api/v1/inspection/results/:id 路径参数。
type ResultIDForm struct {
	ID uint64 `uri:"id" binding:"required"`
}

// ListFindingsForm GET /api/v1/inspection/findings 治理列表查询。
type ListFindingsForm struct {
	InstanceID uint `json:"instance_id" form:"instance_id"`
	// InstanceIDs 可选逗号分隔实例 ID 集合（如 "1,3,7"，集群页签按集群
	// 实例集合过滤）；非空时优先于 InstanceID（空=全量/单值口径不变）。
	InstanceIDs string `json:"instance_ids" form:"instance_ids"`
	// Days 统计窗口天数（>0 生效，<=0 取默认 FindingWindowDays）。
	Days int `json:"days" form:"days"`
}

// ParseInstanceIDs 解析逗号分隔实例 ID（如 "1,3,7"）为 uint 切片。对齐
// slowquery/api 的 ParseInstanceIDs 模式：数字白名单化口径——parse 通过后
// 才进查询条件（SQL 以参数化占位符拼 IN，值不进 SQL 文本）；空串/全空白
// 返回 nil（不过滤=全量视图）；容忍尾逗号/连续逗号。
func ParseInstanceIDs(s string) ([]uint, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	parts := strings.Split(s, ",")
	ids := make([]uint, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue // 容忍尾逗号/连续逗号
		}
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("instance_ids 参数非法: %q（要求逗号分隔的实例 ID 数字，如 instance_ids=1,3,7）", p)
		}
		ids = append(ids, uint(n))
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return ids, nil
}

// GovernanceSummaryForm GET /api/v1/inspection/governance/summary。
type GovernanceSummaryForm struct {
	InstanceID uint `json:"instance_id" form:"instance_id"`
}

// ListAlertsForm GET /api/v1/inspection/alerts 告警历史查询。
type ListAlertsForm struct {
	InstanceID uint   `json:"instance_id" form:"instance_id"`
	Category   string `json:"category" form:"category"`
	Severity   string `json:"severity" form:"severity"`
	Page       int    `json:"page" form:"page"`
	PageSize   int    `json:"page_size" form:"page_size"`
}

// UpdateFindingStatusForm PUT /api/v1/inspection/findings/status
// （管理员）：更新 finding 治理状态。
type UpdateFindingStatusForm struct {
	InstanceID  uint   `json:"instance_id" form:"instance_id" binding:"required"`
	Category    string `json:"category" form:"category" binding:"required"`
	Fingerprint string `json:"fingerprint" form:"fingerprint" binding:"required"`
	// Status 五档：open/processing/resolved/false_positive/reviewed_safe。
	Status   string `json:"status" form:"status" binding:"required"`
	Operator string `json:"operator" form:"operator"`
	Remark   string `json:"remark" form:"remark"`
}

// UpdateFindingSeverityForm PUT /api/v1/inspection/findings/severity
// （管理员）：设置 severity 覆盖（双向升降级）。
//
// 红线：覆盖绝不改原始 severity（原始值始终保留在巡检结果 ItemsJSON 中），
// 本操作只写 finding_status.severity_override；OverrideEmpty（空串）表示
// 清除覆盖、恢复按原始 severity——故不做 required 绑定，合法性由
// governance.ValidSeverityOverride 校验。
type UpdateFindingSeverityForm struct {
	InstanceID       uint   `json:"instance_id" form:"instance_id" binding:"required"`
	Category         string `json:"category" form:"category" binding:"required"`
	Fingerprint      string `json:"fingerprint" form:"fingerprint" binding:"required"`
	SeverityOverride string `json:"severity_override" form:"severity_override"`
}

// BindForm 统一 ShouldBind 错误处理（views 层薄封装）。
func BindForm(c *gin.Context, form interface{}) error {
	return c.ShouldBind(form)
}
