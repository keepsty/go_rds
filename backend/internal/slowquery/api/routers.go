package api

import (
	"github.com/keepsty/go_rds/internal/global"

	"github.com/gin-gonic/gin"
)

// Routers 注册慢查询检索路由（JWT 保护，只读检索接口）。
// v1：Redis/MySQL 存储链路（保留不动）；v2：ClickHouse 链路（阶段 D-v2）。
func Routers(r *gin.Engine) {
	apiV1 := r.Group("/api/v1/slowquery")
	apiV1.Use(global.App.JWT.MiddlewareFunc())
	{
		apiV1.GET("records", GetRecordsView)
		apiV1.GET("summary", GetSummaryView)
	}

	apiV2 := r.Group("/api/v1/slowquery/v2")
	apiV2.Use(global.App.JWT.MiddlewareFunc())
	{
		apiV2.GET("records", GetV2RecordsView)
		apiV2.GET("detail", GetV2DetailView)
		apiV2.GET("top-digests", GetV2TopDigestsView)
		apiV2.GET("trend", GetV2TrendView)
		apiV2.GET("collect-status", GetV2CollectStatusView)
		apiV2.GET("export", GetV2ExportView)
	}
}
