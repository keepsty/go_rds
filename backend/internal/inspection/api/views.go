// Gin handler 层（只做绑定/响应/权限，业务逻辑在 services/runner）。
package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/keepsty/go_rds/internal/inspection/governance"
	"github.com/keepsty/go_rds/internal/inspection/report"
	"github.com/keepsty/go_rds/middleware"
	"github.com/keepsty/go_rds/pkg/response"

	"github.com/gin-contrib/requestid"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// respondError409/429 与 middleware.HasAdminPermission 的错误体风格一致
//（HTTP 状态码区分 + gin.H 载荷）。

func respond409(c *gin.Context, msg string) {
	c.AbortWithStatusJSON(http.StatusConflict, gin.H{
		"code": 409, "msg": msg, "data": nil, "request_id": requestid.Get(c),
	})
}

func respond429(c *gin.Context, msg string) {
	c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
		"code": 429, "msg": msg, "data": nil, "request_id": requestid.Get(c),
	})
}

// respond400 入参语义校验失败（与绑定错误走 ValidateFail 不同：这里
// 返回 HTTP 400 + 明确文案，前端据此提示修正选项）。
func respond400(c *gin.Context, msg string) {
	c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
		"code": 400, "msg": msg, "data": nil, "request_id": requestid.Get(c),
	})
}

// respond404 资源不存在（与 respond400/409/429 同风格；报告查询用于
// "报告尚未生成"空态文案区分）。
func respond404(c *gin.Context, msg string) {
	c.AbortWithStatusJSON(http.StatusNotFound, gin.H{
		"code": 404, "msg": msg, "data": nil, "request_id": requestid.Get(c),
	})
}

// RunView POST /api/v1/inspection/run 手动触发单实例巡检（同步执行，
// 巡检一轮秒级）。
//
// 限流语义：
//   - 409 同实例正在巡检中（进程内防重入）；
//   - 429 同实例 60s 冷却未过；
//   - config.inspection.enabled=false 时整体关闭（返回业务失败）。
func RunView(c *gin.Context) {
	var form RunForm
	if err := BindForm(c, &form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}

	cfg := globalAppConfig()
	if !cfg.Enabled {
		response.Fail(c, "巡检未启用（config.inspection.enabled=false）")
		return
	}

	now := time.Now()
	ok, isReentry := tryAcquireRun(form.InstanceID, now)
	if !ok {
		if isReentry {
			respond409(c, "该实例巡检正在执行中，请勿重复触发")
		} else {
			respond429(c, "触发过于频繁，同实例 60 秒内仅允许一次")
		}
		return
	}
	// 执行结束释放（冷却起点 = 获取时刻）。
	defer releaseRun(form.InstanceID, now)

	db := globalDB()
	inst, err := loadInstance(db, form.InstanceID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			response.Fail(c, "实例不存在")
		} else {
			response.Fail(c, err.Error())
		}
		return
	}

	summary, err := runInstanceOnce(c.Request.Context(), buildInstanceDeps(db, cfg), inst)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, summary, "success")
}

// ListResultsView GET /api/v1/inspection/results 结果列表（摘要，不含
// ItemsJSON 大字段）。
func ListResultsView(c *gin.Context) {
	var form ListResultsForm
	if err := BindForm(c, &form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	list, total, err := ListInstanceResults(c.Request.Context(), globalDB(),
		form.InstanceID, form.Page, form.PageSize)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.PaginationSuccess(c, total, list)
}

// GetResultView GET /api/v1/inspection/results/:id 结果详情（Items 反
// 序列化 + FindingStatus 并入）。
func GetResultView(c *gin.Context) {
	var form ResultIDForm
	if err := c.ShouldBindUri(&form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	detail, err := GetResultDetail(c.Request.Context(), globalDB(), form.ID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			response.Fail(c, "巡检结果不存在")
		} else {
			response.Fail(c, err.Error())
		}
		return
	}
	response.Success(c, detail, "success")
}

// ListFindingsView GET /api/v1/inspection/findings 治理列表。
//
// 实例过滤两级口径：instance_ids 逗号分隔集合（集群页签）优先；
// 非法值返回 HTTP 400 明确文案（对齐 slowquery ParseInstanceIDs 模式）。
func ListFindingsView(c *gin.Context) {
	var form ListFindingsForm
	if err := BindForm(c, &form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	instanceIDs, err := ParseInstanceIDs(form.InstanceIDs)
	if err != nil {
		respond400(c, err.Error())
		return
	}
	rows, err := ListFindings(c.Request.Context(), globalDB(),
		form.InstanceID, instanceIDs, time.Now(), form.Days)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, rows, "success")
}

// GovernanceSummaryView GET /api/v1/inspection/governance/summary 治理分布。
func GovernanceSummaryView(c *gin.Context) {
	var form GovernanceSummaryForm
	if err := BindForm(c, &form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	result, err := GetGovernanceSummary(c.Request.Context(), globalDB(),
		form.InstanceID, time.Now())
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, result, "success")
}

// ListAlertsView GET /api/v1/inspection/alerts 告警历史（inspection_alerts
// 落库查询，分页 + 筛选）。
func ListAlertsView(c *gin.Context) {
	var form ListAlertsForm
	if err := BindForm(c, &form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	list, total, err := ListAlertHistory(c.Request.Context(), globalDB(),
		form.InstanceID, form.Category, form.Severity, form.Page, form.PageSize)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.PaginationSuccess(c, total, list)
}

// UpdateFindingStatusView PUT /api/v1/inspection/findings/status（管理员）。
//
// 入参校验口径（E4b 契约补充）：status 合法值为后端五档
// open/processing/resolved/false_positive/reviewed_safe，收到其他值
// 返回 HTTP 400 明确错误（governance.ValidStatus 权威定义）。
func UpdateFindingStatusView(c *gin.Context) {
	var form UpdateFindingStatusForm
	if err := BindForm(c, &form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if !governance.ValidStatus(form.Status) {
		respond400(c, "非法 status 值 "+form.Status+
			"（合法值：open/processing/resolved/false_positive/reviewed_safe）")
		return
	}
	if form.Fingerprint == "" || len(form.Fingerprint) != 32 {
		respond400(c, "fingerprint 须为 32 位指纹串（governance.Fingerprint 编码口径）")
		return
	}
	operator := form.Operator
	if operator == "" {
		// 未显式传操作人时取 JWT claims 用户名（审计归属）。
		operator = currentUserName(c)
	}
	if err := UpdateFindingStatus(c.Request.Context(), globalDB(),
		form.InstanceID, form.Category, form.Fingerprint, form.Status, operator, form.Remark); err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, nil, "success")
}

// UpdateFindingSeverityView PUT /api/v1/inspection/findings/severity
// （管理员）：设置 severity 覆盖。红线：绝不改原始 severity（见
// UpdateFindingSeverity 注释）。
func UpdateFindingSeverityView(c *gin.Context) {
	var form UpdateFindingSeverityForm
	if err := BindForm(c, &form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if form.Fingerprint == "" || len(form.Fingerprint) != 32 {
		respond400(c, "fingerprint 须为 32 位指纹串（governance.Fingerprint 编码口径）")
		return
	}
	if err := UpdateFindingSeverity(c.Request.Context(), globalDB(),
		form.InstanceID, form.Category, form.Fingerprint, form.SeverityOverride,
		currentUserName(c)); err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, nil, "success")
}

// ReportView GET /api/v1/inspection/report?date=YYYY-MM-DD 每日巡检报告。
//
// 契约：date 缺省今天（本地时区）；报告不存在返回 HTTP 404 + 明确文案
// "报告尚未生成（每日 04:00 生成）"（前端据此渲染空态引导）；date 非法
// 返回 HTTP 400。响应体为 report.ReportContent（content JSON 原样）。
func ReportView(c *gin.Context) {
	date, err := report.ParseReportDate(c.Query("date"), time.Now())
	if err != nil {
		respond400(c, err.Error())
		return
	}
	content, err := report.GetReport(c.Request.Context(), globalDB(), date)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			respond404(c, "报告尚未生成（每日 04:00 生成）")
			return
		}
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, content, "success")
}

// currentUserName 从 JWT claims 取用户名（复用 middleware 统一实现，
// 无 claims 返回空串）。
func currentUserName(c *gin.Context) string {
	name, _ := middleware.GetUserNameFromJWT(c)
	return name
}
