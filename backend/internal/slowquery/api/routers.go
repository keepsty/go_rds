package api

import (
	"github.com/keepsty/go_rds/internal/global"

	"github.com/gin-gonic/gin"
)

// Routers 注册慢查询检索路由（JWT 保护，只读检索接口）。
func Routers(r *gin.Engine) {
	apiV1 := r.Group("/api/v1/slowquery")
	apiV1.Use(global.App.JWT.MiddlewareFunc())
	{
		apiV1.GET("records", GetRecordsView)
		apiV1.GET("summary", GetSummaryView)
	}
}
