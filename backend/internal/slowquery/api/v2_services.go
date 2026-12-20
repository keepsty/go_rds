// v2 services：慢查询 v2 链路检索编排（routers → views → services）。
//
// db_type 路由：mysql/doris/tidb → ClickHouse（clickstore）；redis → 退回
// 现有 MySQL 存储链路（go_rds_slowquery.slow_queries，复用本包 v1 检索）。
// top-digests/trend/collect-status 仅 CH 链路提供。
package api

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	insight "github.com/keepsty/go_rds/internal/common/models"
	"github.com/keepsty/go_rds/internal/global"
	"github.com/keepsty/go_rds/internal/slowquery/clickstore"
	"github.com/keepsty/go_rds/internal/slowquery/models"
)

// chStore CH 只读存储进程级单例（连接惰性建立，失败 TTL 重试策略在
// clickstore.Store 内部）。
var (
	chStoreMu sync.Mutex
	chStore   *clickstore.Store
)

// getCHStore 取/建 CH 存储单例。slowquery.clickhouse 未配置时显式报错
// （Redis 链路不受影响）。
func getCHStore() (*clickstore.Store, error) {
	cfg := &global.App.Config.SlowQuery.ClickHouse
	if cfg.Host == "" {
		return nil, fmt.Errorf("slowquery v2: 配置缺失 slowquery.clickhouse 段，ClickHouse 链路不可用")
	}
	if cfg.Database == "" {
		return nil, fmt.Errorf("slowquery v2: 配置缺失 slowquery.clickhouse.database（表前缀取自该值）")
	}
	chStoreMu.Lock()
	defer chStoreMu.Unlock()
	if chStore == nil {
		chStore = clickstore.New(clickstore.Options{
			Host:     cfg.Host,
			Port:     cfg.Port,
			Database: cfg.Database,
			Username: cfg.Username,
			Password: cfg.Password,
			Timeout:  time.Duration(cfg.TimeoutSeconds) * time.Second,
		})
	}
	return chStore, nil
}

// resetCHStore 测试钩子（单测收尾恢复，避免污染其他用例）。
func resetCHStore() {
	chStoreMu.Lock()
	defer chStoreMu.Unlock()
	if chStore != nil {
		chStore.Close()
		chStore = nil
	}
}

// defaultQueryTimeoutSeconds 查询超时默认值（配置 timeout_seconds 缺省时）。
// FINAL 大聚合的量级评估：两表为慢查询明细（日增量千行级，TTL 90 天），
// 全窗 FINAL 聚合毫秒~秒级；30s 覆盖异常场景，防止 handler 无限挂住。
// timeout_seconds 同时是 clickstore 建连超时（Options.Timeout），语义见
// config.go 注释。
const defaultQueryTimeoutSeconds = 30

// queryCtx v2 CH 查询统一带超时 context（service 层兜底，clickstore 内部
// 不再自行设置）：所有明细/聚合查询共用，超时经 ctx 取消透传到驱动。
func queryCtx() (context.Context, context.CancelFunc) {
	sec := global.App.Config.SlowQuery.ClickHouse.TimeoutSeconds
	if sec <= 0 {
		sec = defaultQueryTimeoutSeconds
	}
	return context.WithTimeout(context.Background(), time.Duration(sec)*time.Second)
}

// v2Record 统一响应记录——直接复用 clickstore.Record 的 JSON 契约
// （snake_case，DV2b 前端依赖，字段名不许改；含 query_hash=md5(query)）。
type v2Record = clickstore.Record

// tsLayoutV2 响应时间格式（与 clickstore 口径一致）。
const tsLayoutV2 = "2006-01-02 15:04:05"

// listV2Records records 端点检索编排：按 db_type 路由 CH/Redis 链路。
func listV2Records(form *V2RecordsForm) ([]v2Record, int64, error) {
	if form.DBType == "redis" {
		return listRedisRecords(form)
	}
	store, err := getCHStore()
	if err != nil {
		return nil, 0, err
	}
	q, err := form.Query()
	if err != nil {
		return nil, 0, err
	}
	ctx, cancel := queryCtx()
	defer cancel()
	return store.ListRecords(ctx, form.DBType, q)
}

// listRedisRecords Redis 链路：退回 go_rds_slowquery MySQL 存储，
// 标准模型映射到统一响应契约。
//
// v1 存储无 user/keyword 筛选列，静默丢弃会让用户拿到未过滤全量（安全
// 缺陷）——对不支持的筛选显式报错（实现简单且 fail-safe，优于 service 层
// 内存过滤：分页语义在过滤前生效会产出错误页）。
func listRedisRecords(form *V2RecordsForm) ([]v2Record, int64, error) {
	if form.User != "" || form.Keyword != "" {
		return nil, 0, fmt.Errorf("slowquery v2: redis 链路不支持 user/keyword 筛选条件（请去除后重试）")
	}
	// instance_ids 集群过滤：v1 存储检索仅支持单实例等值下推。单实例 ID
	// 直接映射 v1 InstanceID；多实例不做内存过滤（分页语义在过滤前生效会
	// 产出错误页，同 user/keyword 的 fail-safe 口径），显式报错引导前端。
	instIDs, err := form.InstanceIDList()
	if err != nil {
		return nil, 0, err
	}
	var v1InstanceID uint
	switch len(instIDs) {
	case 0:
	case 1:
		v1InstanceID = uint(instIDs[0])
	default:
		return nil, 0, fmt.Errorf("slowquery v2: redis 链路暂不支持多实例（instance_ids）过滤，请传单个实例 ID")
	}
	db, err := getDB()
	if err != nil {
		return nil, 0, err
	}
	v1Form := &GetRecordsForm{
		Page:          form.Page,
		PageSize:      form.PageSize,
		InstanceID:    v1InstanceID,
		DBType:        "redis",
		DBName:        form.DB,
		Fingerprint:   form.Digest,
		MinDurationUS: form.MinQueryTimeUS,
		Start:         form.Start,
		End:           form.End,
	}
	v1List, total, err := ListRecords(db, v1Form)
	if err != nil {
		return nil, 0, err
	}
	list := make([]v2Record, 0, len(v1List))
	for i := range v1List {
		list = append(list, mapRedisRecord(&v1List[i]))
	}
	return list, total, nil
}

// mapRedisRecord models.SlowQuery → 统一响应契约。
// query_hash 由 SQL 原文现算（与 CH 链路 md5(query) 口径一致，DV2b 契约）。
func mapRedisRecord(m *models.SlowQuery) v2Record {
	return v2Record{
		EventTime:   m.QueryStartTS.Local().Format(tsLayoutV2),
		InstanceID:  uint32(m.InstanceID),
		DBType:      "redis",
		DB:          m.DBName,
		User:        m.UserHost,
		QueryTimeUS: m.DurationUS,
		ScanRows:    m.ScanRows,
		ReturnRows:  m.ReturnRows,
		Digest:      m.Fingerprint,
		QueryHash:   md5Hex(m.SQLText),
		Query:       m.SQLText,
		Plan:        "", // Redis 链路无执行计划语义
		ErrMsg:      m.ErrMsg,
	}
}

// md5Hex 32 位小写十六进制 md5（query_hash 口径）。
func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// listV2Export export 端点：同 records 筛选、不传 page/page_size（全量按
// 筛选导出），上限 clickstore.MaxExportRows=10000 行（DV2b 契约）。
// truncated=是否发生截断，由 CSV 文件头注明实际导出条数。
func listV2Export(form *V2ExportForm) ([]v2Record, bool, error) {
	if form.DBType == "redis" {
		return exportRedisRecords(form)
	}
	ctx, cancel := queryCtx()
	defer cancel()
	store, err := getCHStore()
	if err != nil {
		return nil, false, err
	}
	q, err := form.Query()
	if err != nil {
		return nil, false, err
	}
	return store.ListExport(ctx, form.DBType, q, clickstore.MaxExportRows)
}

// exportRedisRecords Redis 链路导出：按 page_size=100 分页循环，取
// MaxExportRows+1 行探测截断（与 CH 链路 ListExport 的 limit+1 口径一致）：
// 超上限截到 MaxExportRows 并置 truncated=true，保证 CSV 文件头能如实注记。
func exportRedisRecords(form *V2ExportForm) ([]v2Record, bool, error) {
	const pageSize = 100
	target := clickstore.MaxExportRows + 1 // 多取一行判定截断
	f := form.V2RecordsForm
	collect := make([]v2Record, 0, pageSize)
	for page := 1; len(collect) < target; page++ {
		f.Page = page
		f.PageSize = pageSize
		batch, total, err := listRedisRecords(&f)
		if err != nil {
			return nil, false, err
		}
		if len(batch) == 0 {
			break
		}
		collect = append(collect, batch...)
		if int64(page*pageSize) >= total {
			break
		}
	}
	truncated := len(collect) > clickstore.MaxExportRows
	if truncated {
		collect = collect[:clickstore.MaxExportRows]
	}
	return collect, truncated, nil
}

// topV2Digests top-digests 端点（仅 CH 链路）。
func topV2Digests(form *V2TopDigestsForm) (*clickstore.TopResult, error) {
	if form.DBType == "redis" {
		return nil, fmt.Errorf("slowquery v2: redis 链路暂不支持指纹排行（Redis 慢查询为独立采集口径）")
	}
	store, err := getCHStore()
	if err != nil {
		return nil, err
	}
	q, err := form.Query()
	if err != nil {
		return nil, err
	}
	ctx, cancel := queryCtx()
	defer cancel()
	return store.TopDigests(ctx, form.DBType, q)
}

// trendV2 trend 端点（仅 CH 链路）。
func trendV2(form *V2TrendForm) ([]clickstore.TrendPoint, error) {
	if form.DBType == "redis" {
		return nil, fmt.Errorf("slowquery v2: redis 链路暂不支持趋势聚合（Redis 慢查询为独立采集口径）")
	}
	store, err := getCHStore()
	if err != nil {
		return nil, err
	}
	g, err := form.GranularitySeconds()
	if err != nil {
		return nil, err
	}
	instIDs, err := ParseInstanceIDs(form.InstanceIDs)
	if err != nil {
		return nil, err
	}
	st, et, err := bindV2Time(form.Start, form.End)
	if err != nil {
		return nil, err
	}
	ctx, cancel := queryCtx()
	defer cancel()
	return store.Trend(ctx, form.DBType, time.Unix(st, 0), time.Unix(et, 0), g, instIDs)
}

// detailV2 detail 端点：三元组定位（event_time + digest + query_hash）。
func detailV2(form *V2DetailForm) (*v2Record, error) {
	if form.DBType == "redis" {
		return nil, fmt.Errorf("slowquery v2: redis 链路暂不支持三元组定位（Redis 无 query_hash 持久化口径）")
	}
	store, err := getCHStore()
	if err != nil {
		return nil, err
	}
	ctx, cancel := queryCtx()
	defer cancel()
	return store.GetDetail(ctx, form.DBType, form.EventTime, form.Digest, form.QueryHash)
}

// collectStatusItem collect-status 响应项。
type collectStatusItem struct {
	InstanceID    uint32 `json:"instance_id"`
	DBType        string `json:"db_type"`
	Status        string `json:"status"`          // normal/delayed/interrupted
	LastWriteTime string `json:"last_write_time"` // CH system.parts 最近写入
	LastEventTime string `json:"last_event_time"` // 最新慢查询时间（低峰期无慢查询属正常，仅参考）
	Rows          uint64 `json:"rows"`
}

// collectStatusResult collect-status 响应。
type collectStatusResult struct {
	Items []collectStatusItem `json:"items"`
	Note  string              `json:"note"` // 口径说明（最新慢查询时间仅作参考）
}

// collectV2Status collect-status：平台实例清单（MySQL/TiDB/Doris）×
// CH 写入/事件快照合并判定。Redis 实例不走 clicktail 链路，不纳入。
// instanceIDs 可选集群过滤（DV2c 契约：集群详情页只看本集群实例）——
// CH 快照仍取全量分组（聚合探针量级小），在合并阶段按集合筛平台实例清单。
func collectV2Status(instanceIDs []uint32) (*collectStatusResult, error) {
	store, err := getCHStore()
	if err != nil {
		return nil, err
	}
	ctx, cancel := queryCtx()
	defer cancel()
	snap, err := store.CollectStatus(ctx)
	if err != nil {
		return nil, err
	}
	instances, err := listClicktailInstances()
	if err != nil {
		return nil, err
	}
	if len(instanceIDs) > 0 {
		want := make(map[uint32]bool, len(instanceIDs))
		for _, id := range instanceIDs {
			want[id] = true
		}
		filtered := make([]clicktailInstance, 0, len(instanceIDs))
		for _, ins := range instances {
			if want[ins.id] {
				filtered = append(filtered, ins)
			}
		}
		instances = filtered
	}

	items := make([]collectStatusItem, 0, len(instances))
	for _, ins := range instances {
		// db_type 存量值首字母大写（'MySQL'/'TiDB'/'Doris'），统一小写后路由
		// （不归一会恒判 interrupted）
		var table string
		switch strings.ToLower(ins.dbType) {
		case "mysql", "doris":
			table = clickstore.TableNameMySQL
		case "tidb":
			table = clickstore.TableNameTiDB
		}
		snapshot := snap.Instances[table][ins.id]
		lastWrite := snap.LastWrite[table]
		items = append(items, collectStatusItem{
			InstanceID:    ins.id,
			DBType:        ins.dbType,
			Status:        clickstore.StatusOf(time.Now(), lastWrite, snapshot.Rows),
			LastWriteTime: formatOptTime(lastWrite),
			LastEventTime: formatOptTime(snapshot.LastEventTime),
			Rows:          snapshot.Rows,
		})
	}
	return &collectStatusResult{
		Items: items,
		Note:  clickstore.CollectNote,
	}, nil
}

// clicktailInstance 平台实例轻量投影（insight_instances）。
type clicktailInstance struct {
	id     uint32
	dbType string
}

// listClicktailInstances 读平台实例清单（主库 insight_instances，只读），
// 仅取 clicktail 链路涉及的 MySQL/TiDB/Doris 类型。
func listClicktailInstances() ([]clicktailInstance, error) {
	if global.App == nil || global.App.DB == nil {
		return nil, fmt.Errorf("slowquery v2: 主库未初始化，无法读取实例清单")
	}
	var rows []struct {
		ID     uint64
		DbType insight.EnumType
	}
	if err := global.App.DB.Model(&insight.InsightInstances{}).
		Select("id, db_type").
		Where("db_type IN ?", []string{"MySQL", "TiDB", "Doris"}).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("slowquery v2: 读取实例清单失败: %w", err)
	}
	instances := make([]clicktailInstance, 0, len(rows))
	for i := range rows {
		instances = append(instances, clicktailInstance{
			id:     uint32(rows[i].ID),
			dbType: string(rows[i].DbType),
		})
	}
	return instances, nil
}

// formatOptTime 时间格式化（零值输出空串——缺失语义不伪装）。
func formatOptTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format(tsLayoutV2)
}
