package views

import (
	"github.com/keepsty/go_rds/pkg/response"

	"github.com/keepsty/go_rds/internal/orders/forms"
	"github.com/keepsty/go_rds/internal/orders/services"

	"github.com/gin-gonic/gin"
)

// 提交恢复工单（阶段 F3，plan.md 10.4 恢复安全）。
// 高风险操作：仅管理员可达——路由挂 middleware.HasAdminPermission
// （routers/api.go POST restore），审批走现有 ApprovalFlow 绑定。
func CreateRestoreOrderView(c *gin.Context) {
	username, ok := getUsername(c)
	if !ok {
		return
	}
	var form forms.CreateRestoreOrderForm
	if err := c.ShouldBind(&form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	service := services.CreateRestoreOrderService{
		CreateRestoreOrderForm: &form,
		C:                      c,
		Username:               username,
	}
	if err := service.Run(); err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, nil, "success")
}
