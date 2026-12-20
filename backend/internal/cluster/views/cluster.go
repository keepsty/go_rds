package views

import (
	"github.com/gin-gonic/gin"
	"github.com/go-playground/validator/v10"

	"github.com/keepsty/go_rds/internal/cluster/forms"
	"github.com/keepsty/go_rds/internal/cluster/models"
	"github.com/keepsty/go_rds/internal/cluster/services"
	"github.com/keepsty/go_rds/pkg/response"
)

// ClustersHandler 获取集群列表
func ClustersHandler(c *gin.Context) {
	cl := forms.ParamClusterList{
		Page: 1,
		Size: 10,
	}
	if err := c.ShouldBindQuery(&cl); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	data, err := services.GetClusters(&cl)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	resData := new(models.ServiceGroupResponse)
	resData.Total = len(data)
	resData.Page = cl.Page
	resData.Clusters = data
	response.Success(c, resData, "success")
}

// GetClusterByIDHandler 根据ID获取集群详情
func GetClusterByIDHandler(c *gin.Context) {
	id, ok := parseInt64Param(c, "id")
	if !ok {
		return
	}
	data, err := services.GetClusterByID(id)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, data, "success")
}

// GetClusterInsByIDHandler 根据ID获取集群实例
func GetClusterInsByIDHandler(c *gin.Context) {
	id, ok := parseInt64Param(c, "id")
	if !ok {
		return
	}
	data, err := services.GetClusterInsByID(id)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, data, "success")
}

// GetClusterDBsByIDHandler 根据ID获取集群数据库列表
func GetClusterDBsByIDHandler(c *gin.Context) {
	id, ok := parseInt64Param(c, "id")
	if !ok {
		return
	}
	data, err := services.GetClusterDBSByID(id)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, data, "success")
}

// GetClusterDBDetailByIDHandler 根据ID获取数据库表详情
func GetClusterDBDetailByIDHandler(c *gin.Context) {
	id, ok := parseInt64Param(c, "id")
	if !ok {
		return
	}
	data, err := services.GetClusterDBDetailByID(id)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, data, "success")
}

// GetClusterProxyListByIDHandler 根据ID获取ProxySQL列表
func GetClusterProxyListByIDHandler(c *gin.Context) {
	id, ok := parseInt64Param(c, "id")
	if !ok {
		return
	}
	data, err := services.GetClusterProxyListByID(id)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, data, "success")
}

// SetInstanceStatusByIDHandler 设置实例状态（上线/下线）
func SetInstanceStatusByIDHandler(c *gin.Context) {
	ins := new(forms.InstanceDetail)
	if err := c.ShouldBindJSON(ins); err != nil {
		if _, ok := err.(validator.ValidationErrors); !ok {
			response.ValidateFail(c, "参数错误")
			return
		}
		response.ValidateFail(c, err.Error())
		return
	}
	data, err := services.SetInstanceStatusByID(ins.ID, ins.Status)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, data, "success")
}

// CreateClusterHandler 创建集群
func CreateClusterHandler(c *gin.Context) {
	var form forms.CreateClusterForm
	if err := c.ShouldBindJSON(&form); err != nil {
		handleValidationError(c, err)
		return
	}
	id, err := services.CreateCluster(&form)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, gin.H{"id": id}, "创建成功")
}

// UpdateClusterHandler 更新集群
func UpdateClusterHandler(c *gin.Context) {
	id, ok := parseInt64Param(c, "id")
	if !ok {
		return
	}
	var form forms.UpdateClusterForm
	if err := c.ShouldBindJSON(&form); err != nil {
		handleValidationError(c, err)
		return
	}
	if err := services.UpdateCluster(id, &form); err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, nil, "更新成功")
}

// DeleteClusterHandler 删除集群
func DeleteClusterHandler(c *gin.Context) {
	id, ok := parseInt64Param(c, "id")
	if !ok {
		return
	}
	if err := services.DeleteCluster(id); err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, nil, "删除成功")
}

// ---------- 库表数据量快照 / 集群监控 ----------

// GetClusterTablesSizeHandler 集群库表数据量与每日趋势（集群详情"库表数据量"页签）。
// 入参 id=集群 servicegroup_id；days 为趋势回溯天数（默认 7，上限 90）。
func GetClusterTablesSizeHandler(c *gin.Context) {
	id, ok := parseInt64Param(c, "id")
	if !ok {
		return
	}
	var query struct {
		Days int `form:"days"`
	}
	if err := c.ShouldBindQuery(&query); err != nil {
		response.ValidateFail(c, "参数错误: days")
		return
	}
	days := query.Days
	if days <= 0 {
		days = services.TablesSizeDefaultDays
	}
	if days > services.TablesSizeMaxDays {
		days = services.TablesSizeMaxDays
	}
	data, err := services.GetClusterTablesSize(id, days)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, data, "success")
}

// GetClusterMonitorHandler 集群监控（Grafana）跳转地址。
// grafana_base_url 未配置时返回空串（前端显示"未配置监控"）。
func GetClusterMonitorHandler(c *gin.Context) {
	id, ok := parseInt64Param(c, "id")
	if !ok {
		return
	}
	grafanaURL, err := services.GetClusterMonitor(id)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, gin.H{"grafana_url": grafanaURL}, "success")
}
