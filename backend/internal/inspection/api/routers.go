// 路由注册（/api/v1/inspection，JWT 保护；治理变更类端点额外要求管理员）。
package api

import (
	"github.com/keepsty/go_rds/internal/global"
	"github.com/keepsty/go_rds/middleware"

	"github.com/gin-gonic/gin"
)

// Routers 注册巡检路由（由 internal/app/api.Include 接线）。
//
// 权限模型：
//   - 全部端点 JWT 认证（global.App.JWT.MiddlewareFunc）；
//   - 治理变更类（findings/status、findings/severity）叠加
//     middleware.HasAdminPermission（管理员专属）。
func Routers(r *gin.Engine) {
	v1 := r.Group("/api/v1/inspection")
	v1.Use(global.App.JWT.MiddlewareFunc())
	{
		v1.POST("run", RunView)
		v1.GET("results", ListResultsView)
		v1.GET("results/:id", GetResultView)
		v1.GET("findings", ListFindingsView)
		v1.GET("report", ReportView)
		v1.GET("governance/summary", GovernanceSummaryView)
		v1.GET("alerts", ListAlertsView)
	}

	// 管理员端点：治理状态与 severity 覆盖变更（不影响 JWT 组的路由）。
	admin := r.Group("/api/v1/inspection")
	admin.Use(global.App.JWT.MiddlewareFunc(), middleware.HasAdminPermission())
	{
		admin.PUT("findings/status", UpdateFindingStatusView)
		admin.PUT("findings/severity", UpdateFindingSeverityView)
	}
}
