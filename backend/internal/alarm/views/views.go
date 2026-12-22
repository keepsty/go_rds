package views

import (
	"github.com/keepsty/go_rds/internal/alarm/forms"
	"github.com/keepsty/go_rds/internal/alarm/services"
	"github.com/keepsty/go_rds/pkg/response"

	"github.com/gin-gonic/gin"
)

// 模板管理 handler（/api/v1/alarms/rule-templates）

func GetTemplatesView(c *gin.Context) {
	var pl forms.ParamTemplateList
	if err := c.ShouldBindQuery(&pl); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if pl.Page < 1 {
		pl.Page = 1
	}
	if pl.Size <= 0 || pl.Size > 100 {
		pl.Size = 20
	}
	total, list, err := services.GetTemplates(&pl)
	if err != nil {
		response.Fail(c, "查询模板失败: "+err.Error())
		return
	}
	response.PaginationSuccess(c, total, list)
}

func GetTemplateView(c *gin.Context) {
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	t, err := services.GetTemplateByID(id)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, t, "")
}

func CreateTemplateView(c *gin.Context) {
	username, ok := getUsername(c)
	if !ok {
		return
	}
	var f forms.CreateTemplateForm
	if err := c.ShouldBindJSON(&f); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if err := services.CreateTemplate(&f, username); err != nil {
		response.Fail(c, "创建模板失败: "+err.Error())
		return
	}
	response.Success(c, nil, "创建成功")
}

func UpdateTemplateView(c *gin.Context) {
	username, ok := getUsername(c)
	if !ok {
		return
	}
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	var f forms.UpdateTemplateForm
	if err := c.ShouldBindJSON(&f); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if err := services.UpdateTemplate(id, &f, username); err != nil {
		response.Fail(c, "更新模板失败: "+err.Error())
		return
	}
	response.Success(c, nil, "更新成功")
}

func DeleteTemplateView(c *gin.Context) {
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	if err := services.DeleteTemplate(id); err != nil {
		response.Fail(c, "删除模板失败: "+err.Error())
		return
	}
	response.Success(c, nil, "删除成功")
}

func EnableTemplateView(c *gin.Context) {
	username, ok := getUsername(c)
	if !ok {
		return
	}
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	var f forms.EnableForm
	if err := c.ShouldBindJSON(&f); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if err := services.EnableTemplate(id, f.IsEnabled, username); err != nil {
		response.Fail(c, "更新模板状态失败: "+err.Error())
		return
	}
	response.Success(c, nil, "操作成功")
}

// 服务绑定 handler（/api/v1/alarms/services/:service_id/templates）

func GetServiceBindingsView(c *gin.Context) {
	serviceID, ok := parseUint64Param(c, "service_id")
	if !ok {
		return
	}
	var pl forms.ParamServiceBinding
	if err := c.ShouldBindQuery(&pl); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if pl.Page < 1 {
		pl.Page = 1
	}
	if pl.Size <= 0 || pl.Size > 100 {
		pl.Size = 20
	}
	pl.ServiceID = serviceID
	total, list, err := services.GetServiceBindings(&pl)
	if err != nil {
		response.Fail(c, "查询服务绑定失败: "+err.Error())
		return
	}
	response.PaginationSuccess(c, total, list)
}

func CreateServiceBindingView(c *gin.Context) {
	username, ok := getUsername(c)
	if !ok {
		return
	}
	serviceID, ok := parseUint64Param(c, "service_id")
	if !ok {
		return
	}
	var f forms.CreateServiceBindingForm
	if err := c.ShouldBindJSON(&f); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	f.ServiceID = serviceID
	if err := services.CreateServiceBinding(&f, username); err != nil {
		response.Fail(c, "创建绑定失败: "+err.Error())
		return
	}
	response.Success(c, nil, "绑定成功")
}

func UpdateServiceBindingView(c *gin.Context) {
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	var f forms.UpdateServiceBindingForm
	if err := c.ShouldBindJSON(&f); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if err := services.UpdateServiceBinding(id, &f); err != nil {
		response.Fail(c, "更新绑定失败: "+err.Error())
		return
	}
	response.Success(c, nil, "操作成功")
}

func DeleteServiceBindingView(c *gin.Context) {
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	if err := services.DeleteServiceBinding(id); err != nil {
		response.Fail(c, "解除绑定失败: "+err.Error())
		return
	}
	response.Success(c, nil, "解除成功")
}

// 实例规则 handler（/api/v1/alarms/instances/:service_id/rules）

func GetInstanceRulesView(c *gin.Context) {
	serviceID, ok := parseUint64Param(c, "service_id")
	if !ok {
		return
	}
	var pl forms.ParamInstanceRuleList
	if err := c.ShouldBindQuery(&pl); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if pl.Page < 1 {
		pl.Page = 1
	}
	if pl.Size <= 0 || pl.Size > 100 {
		pl.Size = 20
	}
	pl.ServiceID = serviceID
	total, list, err := services.GetInstanceRules(&pl)
	if err != nil {
		response.Fail(c, "查询实例规则失败: "+err.Error())
		return
	}
	response.PaginationSuccess(c, total, list)
}

func UpdateInstanceRuleView(c *gin.Context) {
	username, ok := getUsername(c)
	if !ok {
		return
	}
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	var f forms.UpdateInstanceRuleForm
	if err := c.ShouldBindJSON(&f); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if err := services.UpdateInstanceRule(id, &f, username); err != nil {
		response.Fail(c, "更新实例规则失败: "+err.Error())
		return
	}
	response.Success(c, nil, "操作成功")
}

// alarm-key handler（/api/v1/alarms/keys）

func GetKeysView(c *gin.Context) {
	var pl forms.ParamKeyList
	if err := c.ShouldBindQuery(&pl); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if pl.Page < 1 {
		pl.Page = 1
	}
	if pl.Size <= 0 || pl.Size > 100 {
		pl.Size = 20
	}
	total, list, err := services.GetKeys(&pl)
	if err != nil {
		response.Fail(c, "查询 alarm-key 失败: "+err.Error())
		return
	}
	response.PaginationSuccess(c, total, list)
}

func CreateKeyView(c *gin.Context) {
	var f forms.CreateKeyForm
	if err := c.ShouldBindJSON(&f); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if err := services.CreateKey(&f); err != nil {
		response.Fail(c, "创建 alarm-key 失败: "+err.Error())
		return
	}
	response.Success(c, nil, "创建成功")
}

func UpdateKeyView(c *gin.Context) {
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	var f forms.UpdateKeyForm
	if err := c.ShouldBindJSON(&f); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if err := services.UpdateKey(id, &f); err != nil {
		response.Fail(c, "更新 alarm-key 失败: "+err.Error())
		return
	}
	response.Success(c, nil, "操作成功")
}

func DeleteKeyView(c *gin.Context) {
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	if err := services.DeleteKey(id); err != nil {
		response.Fail(c, "删除 alarm-key 失败: "+err.Error())
		return
	}
	response.Success(c, nil, "删除成功")
}

// 接收组 handler（/api/v1/alarms/receivers）

func GetReceiversView(c *gin.Context) {
	var pl forms.ParamReceiverList
	if err := c.ShouldBindQuery(&pl); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if pl.Page < 1 {
		pl.Page = 1
	}
	if pl.Size <= 0 || pl.Size > 100 {
		pl.Size = 20
	}
	total, list, err := services.GetReceivers(&pl)
	if err != nil {
		response.Fail(c, "查询接收组失败: "+err.Error())
		return
	}
	response.PaginationSuccess(c, total, list)
}

func CreateReceiverView(c *gin.Context) {
	username, ok := getUsername(c)
	if !ok {
		return
	}
	var f forms.CreateReceiverForm
	if err := c.ShouldBindJSON(&f); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if err := services.CreateReceiver(&f, username); err != nil {
		response.Fail(c, "创建接收组失败: "+err.Error())
		return
	}
	response.Success(c, nil, "创建成功")
}

func UpdateReceiverView(c *gin.Context) {
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	var f forms.UpdateReceiverForm
	if err := c.ShouldBindJSON(&f); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if err := services.UpdateReceiver(id, &f); err != nil {
		response.Fail(c, "更新接收组失败: "+err.Error())
		return
	}
	response.Success(c, nil, "操作成功")
}

func DeleteReceiverView(c *gin.Context) {
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	if err := services.DeleteReceiver(id); err != nil {
		response.Fail(c, "删除接收组失败: "+err.Error())
		return
	}
	response.Success(c, nil, "删除成功")
}

// 路由 handler（/api/v1/alarms/routes）

func GetRoutesView(c *gin.Context) {
	var pl forms.ParamRouteList
	if err := c.ShouldBindQuery(&pl); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if pl.Page < 1 {
		pl.Page = 1
	}
	if pl.Size <= 0 || pl.Size > 100 {
		pl.Size = 20
	}
	total, list, err := services.GetRoutes(&pl)
	if err != nil {
		response.Fail(c, "查询路由失败: "+err.Error())
		return
	}
	response.PaginationSuccess(c, total, list)
}

func CreateRouteView(c *gin.Context) {
	var f forms.CreateRouteForm
	if err := c.ShouldBindJSON(&f); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if err := services.CreateRoute(&f); err != nil {
		response.Fail(c, "创建路由失败: "+err.Error())
		return
	}
	response.Success(c, nil, "创建成功")
}

func UpdateRouteView(c *gin.Context) {
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	var f forms.UpdateRouteForm
	if err := c.ShouldBindJSON(&f); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if err := services.UpdateRoute(id, &f); err != nil {
		response.Fail(c, "更新路由失败: "+err.Error())
		return
	}
	response.Success(c, nil, "操作成功")
}

func DeleteRouteView(c *gin.Context) {
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	if err := services.DeleteRoute(id); err != nil {
		response.Fail(c, "删除路由失败: "+err.Error())
		return
	}
	response.Success(c, nil, "删除成功")
}
