package views

import (
	"github.com/keepsty/go_rds/internal/alarm/forms"
	"github.com/keepsty/go_rds/internal/alarm/services"
	"github.com/keepsty/go_rds/pkg/response"

	"github.com/gin-gonic/gin"
)

// 告警事件查询与处理 handler（/api/v1/alarms/events，4 号文档 10.1/10.2）

func GetEventsView(c *gin.Context) {
	var pl forms.ParamEventList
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
	total, list, err := services.GetEvents(&pl)
	if err != nil {
		response.Fail(c, "查询告警事件失败: "+err.Error())
		return
	}
	response.PaginationSuccess(c, total, list)
}

func GetEventDetailView(c *gin.Context) {
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	event, err := services.GetEventByID(id)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, event, "")
}

func GetEventNotificationsView(c *gin.Context) {
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	list, err := services.GetEventNotifications(id)
	if err != nil {
		response.Fail(c, "查询通知记录失败: "+err.Error())
		return
	}
	response.Success(c, list, "")
}

func GetEventHistoryView(c *gin.Context) {
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	list, err := services.GetEventHistory(id)
	if err != nil {
		response.Fail(c, "查询处理历史失败: "+err.Error())
		return
	}
	response.Success(c, list, "")
}

func eventAction(c *gin.Context, fn func(uint64, string, string) error, okMsg string) {
	username, ok := getUsername(c)
	if !ok {
		return
	}
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	var f forms.EventActionForm
	if err := c.ShouldBindJSON(&f); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	if err := fn(id, username, f.Comment); err != nil {
		response.Fail(c, "操作失败: "+err.Error())
		return
	}
	response.Success(c, nil, okMsg)
}

func AckEventView(c *gin.Context)      { eventAction(c, services.AckEvent, "已确认") }
func ProcessEventView(c *gin.Context)  { eventAction(c, services.ProcessEvent, "已标记处理中") }
func CompleteEventView(c *gin.Context) { eventAction(c, services.CompleteEvent, "已完成") }
func ReopenEventView(c *gin.Context)   { eventAction(c, services.ReopenEvent, "已重新打开") }

func RetryNotifyView(c *gin.Context) {
	username, ok := getUsername(c)
	if !ok {
		return
	}
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	if err := services.RetryNotify(id, username); err != nil {
		response.Fail(c, "重试失败: "+err.Error())
		return
	}
	response.Success(c, nil, "已加入重试队列")
}
