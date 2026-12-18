package api

import (
	"github.com/keepsty/go_rds/pkg/response"

	"github.com/gin-gonic/gin"
)

// GetRecordsView GET /api/v1/slowquery/records
// handler 只做绑定/响应，检索逻辑在 services。
func GetRecordsView(c *gin.Context) {
	var form GetRecordsForm
	if err := c.ShouldBind(&form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	list, total, err := ListRecords(nil, &form)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.PaginationSuccess(c, total, list)
}

// GetSummaryView GET /api/v1/slowquery/summary
func GetSummaryView(c *gin.Context) {
	var form GetSummaryForm
	if err := c.ShouldBind(&form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	result, err := Summarize(nil, &form)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, result, "success")
}
