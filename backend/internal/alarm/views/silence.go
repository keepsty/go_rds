package views

import (
	"time"

	"github.com/keepsty/go_rds/internal/alarm/forms"
	"github.com/keepsty/go_rds/internal/alarm/models"
	"github.com/keepsty/go_rds/internal/alarm/services"
	"github.com/keepsty/go_rds/pkg/response"

	"github.com/gin-gonic/gin"
)

// 静默管理 handler（/api/v1/admin/alarms/silences，5 号文档 7.2）

func GetSilencesView(c *gin.Context) {
	var pl forms.ParamSilenceList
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
	total, list, err := services.GetSilences(pl.Env, pl.SilenceType, pl.Status, pl.Page, pl.Size)
	if err != nil {
		response.Fail(c, "查询静默失败: "+err.Error())
		return
	}
	response.PaginationSuccess(c, total, list)
}

func CreateSilenceView(c *gin.Context) {
	username, ok := getUsername(c)
	if !ok {
		return
	}
	var f forms.CreateSilenceForm
	if err := c.ShouldBindJSON(&f); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	start, err1 := time.ParseInLocation("2006-01-02 15:04:05", f.StartTime, time.Local)
	end, err2 := time.ParseInLocation("2006-01-02 15:04:05", f.EndTime, time.Local)
	if err1 != nil || err2 != nil {
		response.ValidateFail(c, "时间格式必须为 2006-01-02 15:04:05")
		return
	}
	s := models.AlarmSilence{
		Env:         f.Env,
		SilenceType: f.SilenceType,
		ServiceID:   f.ServiceID,
		InstanceID:  f.InstanceID,
		AlarmKey:    f.AlarmKey,
		Severity:    f.Severity,
		StartTime:   models.LocalTime(start),
		EndTime:     models.LocalTime(end),
		Reason:      f.Reason,
	}
	if err := services.CreateSilence(&s, username); err != nil {
		response.Fail(c, "创建静默失败: "+err.Error())
		return
	}
	response.Success(c, nil, "静默已创建")
}

func CancelSilenceView(c *gin.Context) {
	username, ok := getUsername(c)
	if !ok {
		return
	}
	id, ok := parseUint64Param(c, "id")
	if !ok {
		return
	}
	if err := services.CancelSilence(id, username); err != nil {
		response.Fail(c, "解除静默失败: "+err.Error())
		return
	}
	response.Success(c, nil, "静默已解除")
}
