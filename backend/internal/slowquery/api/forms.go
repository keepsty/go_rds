// Package api 慢查询检索 API：routers → views → services → forms 单包组织。
//
// 数据来源为独立存储库 go_rds_slowquery 的 slow_queries 表（只读，
// 建表/写入由 slowquery/store 与采集器负责）；连接管理见 services.go。
package api

import (
	"fmt"
	"time"
)

// 支持的查询开始时间格式：前端默认传 "YYYY-MM-DD HH:mm:ss"，
// 同时兼容 RFC3339（含时区的 ISO8601）。
var acceptedTimeLayouts = []string{
	"2006-01-02 15:04:05",
	time.RFC3339,
}

// parseFilterTime 解析筛选时间参数。
func parseFilterTime(s string) (time.Time, error) {
	for _, layout := range acceptedTimeLayouts {
		t, err := time.ParseInLocation(layout, s, time.Local)
		if err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("时间格式非法: %q（支持 YYYY-MM-DD HH:mm:ss 或 RFC3339）", s)
}

// RecordFilter 检索条件（时间窗/维度筛选的解析结果）。
type RecordFilter struct {
	InstanceID    uint
	DBType        string
	DBName        string
	Fingerprint   string
	MinDurationUS uint64
	Start         *time.Time
	End           *time.Time
}

// validate 校验时间窗合法性：start 不得晚于 end。
func (f *RecordFilter) validate() error {
	if f.Start != nil && f.End != nil && f.Start.After(*f.End) {
		return fmt.Errorf("开始时间晚于结束时间")
	}
	return nil
}

// GetRecordsForm GET /api/v1/slowquery/records 请求绑定。
// 恒为分页语义（page/page_size 非法时服务层取默认 1/10），
// 不引入 is_page 全量开关。
type GetRecordsForm struct {
	Page          int    `form:"page"`
	PageSize      int    `form:"page_size"`
	InstanceID    uint   `form:"instance_id"`
	DBType        string `form:"db_type"`
	DBName        string `form:"db_name"`
	Fingerprint   string `form:"fingerprint"`
	MinDurationUS uint64 `form:"min_duration_us"`
	Start         string `form:"start"`
	End           string `form:"end"`
}

// Filter 将表单解析为检索条件；时间参数为空表示不限。
func (f *GetRecordsForm) Filter() (*RecordFilter, error) {
	rf := &RecordFilter{
		InstanceID:    f.InstanceID,
		DBType:        f.DBType,
		DBName:        f.DBName,
		Fingerprint:   f.Fingerprint,
		MinDurationUS: f.MinDurationUS,
	}
	var err error
	if f.Start != "" {
		t, e := parseFilterTime(f.Start)
		if e != nil {
			return nil, fmt.Errorf("start 参数: %w", e)
		}
		rf.Start = &t
	}
	if f.End != "" {
		t, e := parseFilterTime(f.End)
		if e != nil {
			return nil, fmt.Errorf("end 参数: %w", e)
		}
		rf.End = &t
	}
	if err = rf.validate(); err != nil {
		return nil, err
	}
	return rf, nil
}

// GetSummaryForm GET /api/v1/slowquery/summary 请求绑定。
// 筛选维度与 records 一致；TopN 指纹条数默认 10、上限 100。
type GetSummaryForm struct {
	GetRecordsForm
	TopN int `form:"top_n"`
}

// TopNOrDefault 归一化 TopN：<=0 取默认 10，超过 100 截断为 100。
func (f *GetSummaryForm) TopNOrDefault() int {
	if f.TopN <= 0 {
		return 10
	}
	if f.TopN > 100 {
		return 100
	}
	return f.TopN
}
