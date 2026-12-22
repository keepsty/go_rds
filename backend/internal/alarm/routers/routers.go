package routers

import (
	"github.com/keepsty/go_rds/internal/alarm/views"
	"github.com/keepsty/go_rds/internal/global"
	"github.com/keepsty/go_rds/middleware"

	"github.com/gin-gonic/gin"
)

// 告警中心路由注册（plan/alarm_platform 6 号文档，API 前缀 /api/v1/alarms）
// 管理类操作使用管理员权限；查询类登录即可
func Routers(r *gin.Engine) {
	// 用户侧事件查询与处理（登录即可；6 号文档 9.3 权限粒度一期复用登录认证）
	events := r.Group("/api/v1/alarms/events")
	events.Use(global.App.JWT.MiddlewareFunc())
	{
		events.GET("", views.GetEventsView)
		events.GET(":id", views.GetEventDetailView)
		events.GET(":id/notifications", views.GetEventNotificationsView)
		events.GET(":id/history", views.GetEventHistoryView)
		events.POST(":id/ack", views.AckEventView)
		events.POST(":id/process", views.ProcessEventView)
		events.POST(":id/complete", views.CompleteEventView)
		events.POST(":id/reopen", views.ReopenEventView)
	}

	// 通知人工重试（按通知记录 ID）
	notifies := r.Group("/api/v1/alarms/notifies")
	notifies.Use(global.App.JWT.MiddlewareFunc())
	{
		notifies.POST(":id/retry", views.RetryNotifyView)
	}

	admin := r.Group("/api/v1/admin/alarms")
	admin.Use(global.App.JWT.MiddlewareFunc(), middleware.HasAdminPermission())
	{
		// 模板管理
		templates := admin.Group("/rule-templates")
		{
			templates.GET("", views.GetTemplatesView)
			templates.GET(":id", views.GetTemplateView)
			templates.POST("", views.CreateTemplateView)
			templates.PUT(":id", views.UpdateTemplateView)
			templates.DELETE(":id", views.DeleteTemplateView)
			templates.POST(":id/enable", views.EnableTemplateView)
		}

		// 服务模板绑定
		svc := admin.Group("/services/:service_id/templates")
		{
			svc.GET("", views.GetServiceBindingsView)
			svc.POST("", views.CreateServiceBindingView)
		}
		admin.PUT("/service-bindings/:id", views.UpdateServiceBindingView)
		admin.DELETE("/service-bindings/:id", views.DeleteServiceBindingView)

		// 实例规则
		instances := admin.Group("/instances/:service_id/rules")
		{
			instances.GET("", views.GetInstanceRulesView)
		}
		admin.PUT("/instance-rules/:id", views.UpdateInstanceRuleView)

		// alarm-key 管理
		keys := admin.Group("/keys")
		{
			keys.GET("", views.GetKeysView)
			keys.POST("", views.CreateKeyView)
			keys.PUT(":id", views.UpdateKeyView)
			keys.DELETE(":id", views.DeleteKeyView)
		}

		// 接收组管理
		receivers := admin.Group("/receivers")
		{
			receivers.GET("", views.GetReceiversView)
			receivers.POST("", views.CreateReceiverView)
			receivers.PUT(":id", views.UpdateReceiverView)
			receivers.DELETE(":id", views.DeleteReceiverView)
		}

		// 静默管理
		silences := admin.Group("/silences")
		{
			silences.GET("", views.GetSilencesView)
			silences.POST("", views.CreateSilenceView)
			silences.POST(":id/cancel", views.CancelSilenceView)
		}

		// 告警路由管理
		routes := admin.Group("/routes")
		{
			routes.GET("", views.GetRoutesView)
			routes.POST("", views.CreateRouteView)
			routes.PUT(":id", views.UpdateRouteView)
			routes.DELETE(":id", views.DeleteRouteView)
		}
	}
}
