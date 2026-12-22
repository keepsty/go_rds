package api

import (
	"net/http"

	"github.com/keepsty/go_rds/internal/alarm/services"
	"github.com/keepsty/go_rds/internal/global"

	"github.com/gin-gonic/gin"
)

// Rule Sync 内部 API（plan/alarm_platform 3 号文档 §5）
//
// 独立于用户 API：不接入 JWT，使用 X-Sync-Token 共享令牌认证（config.alarm.sync_token）。
// 仅允许 Rule Sync CLI 调用；令牌未配置时拒绝全部请求（基线 §10.1/10.2）。

// SyncTokenAuth 内部同步接口认证中间件
func SyncTokenAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		token := global.App.Config.Alarm.SyncToken
		if token == "" {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"code": "FORBIDDEN", "message": "sync_token 未配置，内部同步接口关闭",
			})
			return
		}
		provided := c.GetHeader("X-Sync-Token")
		if provided == "" || provided != token {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"code": "UNAUTHORIZED", "message": "无效的同步令牌",
			})
			return
		}
		c.Next()
	}
}

// GetRulesHandler GET /api/internal/alarm/rules?env=&target_id=
func GetRulesHandler(c *gin.Context) {
	env := c.Query("env")
	targetID := c.Query("target_id")
	if env == "" || targetID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID", "message": "env 与 target_id 必填"})
		return
	}
	resp, err := services.BuildRulesResponse(env, targetID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": "ERROR", "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, resp)
}

// PostSyncResultHandler POST /api/internal/alarm/sync-result（按 batch_id 幂等）
func PostSyncResultHandler(c *gin.Context) {
	var req services.SyncResultRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID", "message": err.Error()})
		return
	}
	if err := services.RecordSyncResult(&req); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": "ERROR", "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "OK", "message": ""})
}

// Routers 内部 API 路由注册（app.go api.Include）
func Routers(r *gin.Engine) {
	internal := r.Group("/api/internal/alarm")
	internal.Use(SyncTokenAuth())
	{
		internal.GET("/rules", GetRulesHandler)
		internal.POST("/sync-result", PostSyncResultHandler)
	}

	// Alertmanager Webhook（独立认证：Bearer token / X-Sync-Token）
	webhook := r.Group("/api/internal/alarms/webhook")
	{
		webhook.POST("/alertmanager", AlertmanagerWebhookHandler)
	}
}

// AlertmanagerWebhookHandler POST /api/internal/alarms/webhook/alertmanager
// AM 标准格式；Bearer token 或 X-Sync-Token 认证（AM http_config 支持 bearer）
func AlertmanagerWebhookHandler(c *gin.Context) {
	token := global.App.Config.Alarm.SyncToken
	if token == "" {
		c.JSON(http.StatusForbidden, gin.H{"code": "FORBIDDEN", "message": "webhook 未启用"})
		return
	}
	if !matchSyncToken(c, token) {
		c.JSON(http.StatusUnauthorized, gin.H{"code": "UNAUTHORIZED", "message": "无效令牌"})
		return
	}
	var payload services.AMWebhookPayload
	if err := c.ShouldBindJSON(&payload); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID", "message": err.Error()})
		return
	}
	accepted, rejected := services.ProcessAlertmanagerWebhook(&payload)
	c.JSON(http.StatusOK, gin.H{
		"code":     "OK",
		"accepted": accepted,
		"rejected": rejected,
	})
}

func matchSyncToken(c *gin.Context, token string) bool {
	if c.GetHeader("X-Sync-Token") == token {
		return true
	}
	// Authorization: Bearer <token>（Alertmanager http_config bearer_token）
	auth := c.GetHeader("Authorization")
	return auth == "Bearer "+token
}
