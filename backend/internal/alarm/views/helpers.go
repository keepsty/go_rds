package views

import (
	"strconv"

	"github.com/keepsty/go_rds/middleware"
	"github.com/keepsty/go_rds/pkg/response"

	"github.com/gin-gonic/gin"
)

// 告警中心 handler 辅助函数

func getUsername(c *gin.Context) (string, bool) {
	username, ok := middleware.GetUserNameFromJWT(c)
	if !ok {
		response.Fail(c, "认证信息无效")
		return "", false
	}
	return username, true
}

func parseUint64Param(c *gin.Context, name string) (uint64, bool) {
	raw := c.Param(name)
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		response.ValidateFail(c, "非法参数: "+name)
		return 0, false
	}
	return id, true
}
