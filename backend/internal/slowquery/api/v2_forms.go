// v2 表单：慢查询 v2 链路（ClickHouse）端点的请求绑定。
//
// 契约（DV2b 前端并行依赖，参数名/响应字段名不许改）：
//
//	GET /api/v1/slowquery/v2/records        db_type(必) start/end(必)
//	                                        user/db/digest/min_query_time_us/
//	                                        keyword(≤24h 强制)/page/page_size
//	                                        instance_ids(可选，集群过滤 DV2c)
//	GET /api/v1/slowquery/v2/detail         db_type/event_time/digest/query_hash
//	GET /api/v1/slowquery/v2/top-digests    db_type/start/end/metric/limit/min_count
//	                                        instance_ids(可选)
//	GET /api/v1/slowquery/v2/trend          db_type/start/end/granularity
//	                                        instance_ids(可选)
//	GET /api/v1/slowquery/v2/collect-status instance_ids(可选)
//	GET /api/v1/slowquery/v2/export         同 records（不传 page/page_size，
//	                                        全量按筛选导出，≤10000 行上限）
//
// 统一响应字段（snake_case）：
// event_time, instance_id, db_type, db, user, query_time_us, scan_rows,
// return_rows, digest, query_hash, query, plan, err_msg。
package api

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/keepsty/go_rds/internal/slowquery/clickstore"
)

// V2RecordsForm GET /api/v1/slowquery/v2/records 请求绑定。
type V2RecordsForm struct {
	DBType         string `form:"db_type" binding:"required"`
	Start          string `form:"start" binding:"required"`
	End            string `form:"end" binding:"required"`
	InstanceIDs    string `form:"instance_ids"`
	User           string `form:"user"`
	DB             string `form:"db"`
	Digest         string `form:"digest"`
	MinQueryTimeUS uint64 `form:"min_query_time_us"`
	Keyword        string `form:"keyword"`
	Page           int    `form:"page"`
	PageSize       int    `form:"page_size"`
}

// ParseInstanceIDs 解析逗号分隔实例 ID（如 "1,3,7"）为 uint 切片。
// 数字白名单化口径：parse 通过后才进查询条件，clickstore 层仅以参数化
// 占位符拼 IN，值不进 SQL 文本。空串/全空白返回 nil（不过滤=全局视图）。
// 与 db_type 不做强校验：集群内实例同类型，实例清单由前端从集群详情 API
// 取得后传入；若传入 ID 与 db_type 不符（实例不存在或类型不符），查询结果
// 自然为空——空结果即是错误的信号，不引入额外一次实例存在性查询。
func ParseInstanceIDs(s string) ([]uint32, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	parts := strings.Split(s, ",")
	ids := make([]uint32, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue // 容忍尾逗号/连续逗号
		}
		n, err := strconv.ParseUint(p, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("instance_ids 参数非法: %q（要求逗号分隔的实例 ID 数字，如 instance_ids=1,3,7）", p)
		}
		ids = append(ids, uint32(n))
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return ids, nil
}

// InstanceIDList 解析表单 instance_ids 参数。
func (f *V2RecordsForm) InstanceIDList() ([]uint32, error) {
	return ParseInstanceIDs(f.InstanceIDs)
}

// V2ExportForm GET /api/v1/slowquery/v2/export 请求绑定：同 records 但不收
// page/page_size（全量按筛选导出，上限 clickstore.MaxExportRows——DV2b 契约）。
type V2ExportForm struct {
	V2RecordsForm
}

// bindV2Time 解析必填 start/end（复用 v1 的 parseFilterTime 口径），
// 返回秒级时间戳（V2Records/V2TopDigests/V2Trend 共用）。
func bindV2Time(start, end string) (int64, int64, error) {
	st, err := parseFilterTime(start)
	if err != nil {
		return 0, 0, fmt.Errorf("start 参数: %w", err)
	}
	et, err := parseFilterTime(end)
	if err != nil {
		return 0, 0, fmt.Errorf("end 参数: %w", err)
	}
	if st.After(et) {
		return 0, 0, fmt.Errorf("开始时间晚于结束时间")
	}
	return st.Unix(), et.Unix(), nil
}

// Query 组装 records 检索条件（CH 链路；instance_ids 集群过滤可选）。
func (f *V2RecordsForm) Query() (*clickstore.RecordQuery, error) {
	st, et, err := bindV2Time(f.Start, f.End)
	if err != nil {
		return nil, err
	}
	instIDs, err := f.InstanceIDList()
	if err != nil {
		return nil, err
	}
	return &clickstore.RecordQuery{
		Start:          time.Unix(st, 0),
		End:            time.Unix(et, 0),
		InstanceIDs:    instIDs,
		User:           f.User,
		DB:             f.DB,
		Digest:         f.Digest,
		MinQueryTimeUS: f.MinQueryTimeUS,
		Keyword:        f.Keyword,
		Page:           f.Page,
		PageSize:       f.PageSize,
	}, nil
}

// V2DetailForm GET /api/v1/slowquery/v2/detail 请求绑定（三元组定位）。
type V2DetailForm struct {
	DBType    string `form:"db_type" binding:"required"`
	EventTime string `form:"event_time" binding:"required"`
	Digest    string `form:"digest" binding:"required"`
	QueryHash string `form:"query_hash" binding:"required"`
}

// V2TopDigestsForm GET /api/v1/slowquery/v2/top-digests 请求绑定。
type V2TopDigestsForm struct {
	DBType      string `form:"db_type" binding:"required"`
	Start       string `form:"start" binding:"required"`
	End         string `form:"end" binding:"required"`
	InstanceIDs string `form:"instance_ids"`
	Metric      string `form:"metric"`
	Limit       int    `form:"limit"`
	MinCount    uint64 `form:"min_count"`
}

// Query 组装排行检索条件（metric 缺省 total_time；limit 走 ClampLimit）。
func (f *V2TopDigestsForm) Query() (*clickstore.TopQuery, error) {
	st, et, err := bindV2Time(f.Start, f.End)
	if err != nil {
		return nil, err
	}
	instIDs, err := ParseInstanceIDs(f.InstanceIDs)
	if err != nil {
		return nil, err
	}
	metric := f.Metric
	if metric == "" {
		metric = "total_time"
	}
	return &clickstore.TopQuery{
		Start:       time.Unix(st, 0),
		End:         time.Unix(et, 0),
		InstanceIDs: instIDs,
		Metric:      metric,
		MinCount:    f.MinCount,
		Limit:       clickstore.ClampLimit(f.Limit),
	}, nil
}

// V2TrendForm GET /api/v1/slowquery/v2/trend 请求绑定。
// granularity: auto/60/3600/86400；auto 按时间窗换算（≤6h→1min，
// ≤7d→1h，更长→1d）。
type V2TrendForm struct {
	DBType      string `form:"db_type" binding:"required"`
	Start       string `form:"start" binding:"required"`
	End         string `form:"end" binding:"required"`
	InstanceIDs string `form:"instance_ids"`
	Granularity string `form:"granularity"`
}

// GranularitySeconds 解析粒度（秒）。
func (f *V2TrendForm) GranularitySeconds() (int, error) {
	switch f.Granularity {
	case "", "auto":
		st, et, err := bindV2Time(f.Start, f.End)
		if err != nil {
			return 0, err
		}
		return clickstore.TrendGranularity(time.Unix(et, 0).Sub(time.Unix(st, 0))), nil
	case "60", "3600", "86400":
		g, err := strconv.Atoi(f.Granularity)
		if err != nil {
			return 0, fmt.Errorf("granularity 参数非法: %w", err)
		}
		return g, nil
	default:
		return 0, fmt.Errorf("granularity %q 非法（支持 auto/60/3600/86400）", f.Granularity)
	}
}

// V2CollectStatusForm GET /api/v1/slowquery/v2/collect-status 请求绑定。
type V2CollectStatusForm struct {
	// InstanceIDs 可选集群过滤：集群详情页只看本集群实例（空=全部）。
	InstanceIDs string `form:"instance_ids"`
}
