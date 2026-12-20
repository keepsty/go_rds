// v2 views：慢查询 v2 链路 Gin handler（只做绑定/响应/导出流，检索逻辑
// 在 v2_services）。
package api

import (
	"bufio"
	"encoding/csv"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/keepsty/go_rds/internal/global"
	"github.com/keepsty/go_rds/internal/slowquery/clickstore"
	"github.com/keepsty/go_rds/middleware"
	"github.com/keepsty/go_rds/pkg/response"
)

// GetV2RecordsView GET /api/v1/slowquery/v2/records
func GetV2RecordsView(c *gin.Context) {
	var form V2RecordsForm
	if err := c.ShouldBind(&form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	list, total, err := listV2Records(&form)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.PaginationSuccess(c, total, list)
}

// GetV2DetailView GET /api/v1/slowquery/v2/detail（三元组定位）。
func GetV2DetailView(c *gin.Context) {
	var form V2DetailForm
	if err := c.ShouldBind(&form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	rec, err := detailV2(&form)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	if rec == nil {
		response.Fail(c, "未找到匹配的慢查询记录（event_time/digest/query_hash 三元组不命中）")
		return
	}
	response.Success(c, rec, "success")
}

// GetV2TopDigestsView GET /api/v1/slowquery/v2/top-digests
func GetV2TopDigestsView(c *gin.Context) {
	var form V2TopDigestsForm
	if err := c.ShouldBind(&form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	result, err := topV2Digests(&form)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, result, "success")
}

// GetV2TrendView GET /api/v1/slowquery/v2/trend
func GetV2TrendView(c *gin.Context) {
	var form V2TrendForm
	if err := c.ShouldBind(&form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	series, err := trendV2(&form)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, gin.H{"series": series}, "success")
}

// GetV2CollectStatusView GET /api/v1/slowquery/v2/collect-status
// instance_ids 可选（DV2c：集群详情页只看本集群实例）。
func GetV2CollectStatusView(c *gin.Context) {
	var form V2CollectStatusForm
	if err := c.ShouldBind(&form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	instIDs, err := ParseInstanceIDs(form.InstanceIDs)
	if err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	result, err := collectV2Status(instIDs)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Success(c, result, "success")
}

// v2ExportCSVColumns 导出 CSV 列（与统一响应契约一致）。
var v2ExportCSVColumns = []string{
	"event_time", "instance_id", "db_type", "db", "user",
	"query_time_us", "scan_rows", "return_rows", "digest", "query_hash",
	"query", "plan", "err_msg",
}

// GetV2ExportView GET /api/v1/slowquery/v2/export：CSV 流式下载。
// 上限 clickstore.MaxExportRows=10000 行（DV2b 契约），文件头注明实际导出
// 条数；每次导出写平台操作审计日志（logrus，与 orders 审计豁免日志同口径）。
func GetV2ExportView(c *gin.Context) {
	var form V2ExportForm
	if err := c.ShouldBind(&form); err != nil {
		response.ValidateFail(c, err.Error())
		return
	}
	list, truncated, err := listV2Export(&form)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}

	logV2Export(c, &form.V2RecordsForm, len(list), truncated)

	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition",
		fmt.Sprintf(`attachment; filename="slowquery_v2_export_%d.csv"`, nowUnixMilli()))
	c.Status(http.StatusOK)

	w := bufio.NewWriter(c.Writer)
	defer w.Flush() //nolint:errcheck // handler 返回前尽力冲刷

	// 文件头注记：上限与实际导出条数（DV2b 契约：超出取前 10000 并注明）
	fmt.Fprintf(w, "# 慢查询 v2 导出：最多导出 %d 行，本次实际导出 %d 行%s\n",
		clickstore.MaxExportRows, len(list), truncatedNote(truncated))

	cw := csv.NewWriter(w)
	if err := cw.Write(v2ExportCSVColumns); err != nil {
		return
	}
	for i := range list {
		if err := cw.Write([]string{
			list[i].EventTime,
			strconv.FormatUint(uint64(list[i].InstanceID), 10),
			escapeCSVFormula(list[i].DBType),
			escapeCSVFormula(list[i].DB),
			escapeCSVFormula(list[i].User),
			strconv.FormatUint(list[i].QueryTimeUS, 10),
			strconv.FormatUint(list[i].ScanRows, 10),
			strconv.FormatUint(list[i].ReturnRows, 10),
			list[i].Digest,
			list[i].QueryHash,
			escapeCSVFormula(list[i].Query),
			escapeCSVFormula(list[i].Plan),
			escapeCSVFormula(list[i].ErrMsg),
		}); err != nil {
			return
		}
	}
	cw.Flush()
}

// escapeCSVFormula CSV 公式注入转义：源自数据库内容的自由文本（SQL 原文/
// 计划/用户/库名等）可能被构造为 =/+/-/@ 开头的公式，Excel/WPS 打开时会被
// 当作公式执行。惯例处理：此类单元格前缀单引号使其按文本呈现（OWASP CSV
// Injection 防护）。数值/时间列（纯数字/固定格式）不受影响，无需转义。
func escapeCSVFormula(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

// truncatedNote 截断提示。
func truncatedNote(truncated bool) string {
	if truncated {
		return "（筛选结果超出上限，已截断）"
	}
	return ""
}

// logV2Export 导出操作审计（Info 级）：操作人/筛选条件/导出条数/是否截断。
// global.App.Log 未初始化时静默跳过（仅测试场景；生产 bootstrap 必然初始化）。
func logV2Export(c *gin.Context, form *V2RecordsForm, rows int, truncated bool) {
	if global.App == nil || global.App.Log == nil {
		return
	}
	operator, _ := middleware.GetUserNameFromJWT(c)
	global.App.Log.WithFields(map[string]any{
		"operator":     operator,
		"db_type":      form.DBType,
		"start":        form.Start,
		"end":          form.End,
		"instance_ids": form.InstanceIDs,
		"user":         form.User,
		"db":           form.DB,
		"digest":       form.Digest,
		"keyword":      form.Keyword,
		"rows":         rows,
		"truncated":    truncated,
		"max_rows":     clickstore.MaxExportRows,
		"action":       "slowquery_v2_export",
	}).Info("慢查询 v2 数据导出")
}

// nowUnixMilli 毫秒时间戳（导出文件名用）。
func nowUnixMilli() int64 { return time.Now().UnixMilli() }
