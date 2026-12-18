package api

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/keepsty/go_rds/internal/config"
	"github.com/keepsty/go_rds/internal/global"
	"github.com/keepsty/go_rds/internal/slowquery/models"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// DefaultStorageDatabase storage_database 未配置时的默认库名。
const DefaultStorageDatabase = "go_rds_slowquery"

// dbRetryInterval 连接失败后的重试间隔：失败结果带 TTL，过期后允许重试——
// 保留防日志风暴意图（TTL 内复用同一错误），瞬时故障可自愈。
var dbRetryInterval = 30 * time.Second

// openFunc 打开存储库的 seam：生产走 openSlowQueryDB，单测注入失败/成功实现。
var openFunc = openSlowQueryDB

// dbCache 检索服务的独立存储库连接缓存：
// 成功结果进程内长期复用；失败结果仅缓存 dbRetryInterval（TTL 后重试）。
// 与主库连接分离：go_rds_slowquery 与业务库 go_rds 同实例但不同库，
// host/port/凭据复用主 database 配置段，仅库名取 slowquery.storage_database。
var (
	dbMu       sync.Mutex
	dbInstance *gorm.DB
	dbFailErr  error
	dbFailedAt time.Time
)

// getDB 返回慢查询存储库连接（并发安全）。
// TTL 内的后续请求直接复用缓存错误，避免反复重连打满日志；成功后缓存连接。
func getDB() (*gorm.DB, error) {
	dbMu.Lock()
	defer dbMu.Unlock()
	if dbInstance != nil {
		return dbInstance, nil
	}
	if dbFailErr != nil && time.Since(dbFailedAt) < dbRetryInterval {
		return nil, dbFailErr
	}
	db, err := openFunc(&global.App.Config)
	if err != nil {
		dbFailErr, dbFailedAt = err, time.Now()
		return nil, err
	}
	dbInstance, dbFailErr, dbFailedAt = db, nil, time.Time{}
	return dbInstance, nil
}

// resetDBCache 测试钩子：清空连接缓存状态（单测收尾必须恢复，避免污染其他用例）。
func resetDBCache() {
	dbMu.Lock()
	defer dbMu.Unlock()
	dbInstance, dbFailErr, dbFailedAt = nil, nil, time.Time{}
}

// openSlowQueryDB 从主配置派生 DSN 并打开独立存储库连接。
// 检索为只读访问：不 AutoMigrate（建表由 slowquery/store 在采集侧负责）。
func openSlowQueryDB(cfg *config.Configuration) (*gorm.DB, error) {
	dbCfg := &cfg.Database
	if dbCfg.Host == "" || dbCfg.UserName == "" {
		return nil, errors.New("slowquery api: 主 database 配置缺失 host/username，无法派生存储库 DSN")
	}
	name := cfg.SlowQuery.StorageDatabase
	if name == "" {
		name = DefaultStorageDatabase
	}
	dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=%s&parseTime=True&loc=Local",
		dbCfg.UserName, dbCfg.Password, dbCfg.Host, dbCfg.Port, name, dbCfg.Charset)
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{
		// 检索为只读场景，静默 gorm 日志噪音：错误经返回值透传给 handler。
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("slowquery api: 打开存储库 %s 失败: %w", name, err)
	}
	return db, nil
}

// applyFilter 在查询上追加检索条件（纯函数，SQLite 单测可覆盖）。
func applyFilter(tx *gorm.DB, f *RecordFilter) *gorm.DB {
	if f == nil {
		return tx
	}
	if f.InstanceID > 0 {
		tx = tx.Where("instance_id = ?", f.InstanceID)
	}
	if f.DBType != "" {
		tx = tx.Where("db_type = ?", f.DBType)
	}
	if f.DBName != "" {
		tx = tx.Where("db_name = ?", f.DBName)
	}
	if f.Fingerprint != "" {
		// 指纹为唯一索引维度，精确匹配：详情页"查同指纹"场景由此入口。
		tx = tx.Where("fingerprint = ?", f.Fingerprint)
	}
	if f.MinDurationUS > 0 {
		tx = tx.Where("duration_us >= ?", f.MinDurationUS)
	}
	if f.Start != nil {
		tx = tx.Where("query_start_ts >= ?", *f.Start)
	}
	if f.End != nil {
		// 闭区间右端：<= 端点时刻（前端传 "YYYY-MM-DD 23:59:59" 即当日全含）。
		tx = tx.Where("query_start_ts <= ?", *f.End)
	}
	return tx
}

// ListRecords 分页检索慢查询记录，按查询开始时间倒序。
// db 为 nil 时使用进程级单例连接（生产路径）；测试注入 SQLite 连接。
func ListRecords(db *gorm.DB, form *GetRecordsForm) (list []models.SlowQuery, total int64, err error) {
	if db == nil {
		if db, err = getDB(); err != nil {
			return nil, 0, err
		}
	}
	filter, err := form.Filter()
	if err != nil {
		return nil, 0, err
	}

	tx := applyFilter(db.Model(&models.SlowQuery{}), filter)
	if err := tx.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("slowquery api: 统计记录数失败: %w", err)
	}

	pageSize, page := form.PageSize, form.Page
	if pageSize < 1 {
		pageSize = 10
	}
	if page < 1 {
		page = 1
	}
	if err := applyFilter(db.Model(&models.SlowQuery{}), filter).
		Order("query_start_ts DESC").
		Limit(pageSize).Offset(pageSize * (page - 1)).
		Find(&list).Error; err != nil {
		return nil, 0, fmt.Errorf("slowquery api: 查询记录失败: %w", err)
	}
	return list, total, nil
}

// DayTrend 按天聚合趋势项。
type DayTrend struct {
	Day           string  `json:"day"`                     // YYYY-MM-DD
	Count         int64   `json:"count" gorm:"column:cnt"` // 当日慢查询条数
	AvgDurationUS float64 `json:"avg_duration_us"`         // 当日平均耗时（微秒）
	MaxDurationUS uint64  `json:"max_duration_us"`         // 当日最大耗时（微秒）
}

// FingerprintStat TopN 指纹聚合项。
type FingerprintStat struct {
	Fingerprint   string  `json:"fingerprint"`
	Count         int64   `json:"count" gorm:"column:cnt"` // 出现次数
	AvgDurationUS float64 `json:"avg_duration_us"`         // 平均耗时（微秒）
	MaxDurationUS uint64  `json:"max_duration_us"`         // 最大耗时（微秒）
	DBType        string  `json:"db_type"`
	DBName        string  `json:"db_name"`
	SampleSQLText string  `json:"sample_sql_text"` // 组内任一 SQL 原文样本
}

// SummaryResult 聚合趋势响应。
type SummaryResult struct {
	Trend           []DayTrend        `json:"trend"`             // 按天聚合（时间倒序，最多 30 天）
	TopFingerprints []FingerprintStat `json:"top_fingerprints"`  // TopN 指纹（按出现次数倒序）
	TotalCount      int64             `json:"total_count"`       // 筛选条件下记录总数
	TotalDurationUS uint64            `json:"total_duration_us"` // 筛选条件下耗时合计（微秒）
}

// Summarize 聚合趋势：按天 COUNT/AVG/MAX 耗时 + TopN 指纹。
// db 为 nil 时使用进程级单例连接。全部为只读聚合 SQL。
//
// 聚合 SQL 保持跨方言可测（MySQL + SQLite）：样例 SQL 原文不走
// GROUP_CONCAT（SQLite 不支持 SEPARATOR 语法且受 group_concat_max_len
// 截断），而是对 TopN 指纹逐个取组内耗时最高的一条原文。
func Summarize(db *gorm.DB, form *GetSummaryForm) (*SummaryResult, error) {
	if db == nil {
		var err error
		if db, err = getDB(); err != nil {
			return nil, err
		}
	}
	filter, err := form.Filter()
	if err != nil {
		return nil, err
	}
	topN := form.TopNOrDefault()

	result := &SummaryResult{}

	var totals struct {
		TotalCount      int64
		TotalDurationUS uint64
	}
	if err := applyFilter(db.Model(&models.SlowQuery{}), filter).
		Select("COUNT(*) AS total_count, COALESCE(SUM(duration_us), 0) AS total_duration_us").
		Scan(&totals).Error; err != nil {
		return nil, fmt.Errorf("slowquery api: 聚合总量失败: %w", err)
	}
	result.TotalCount = totals.TotalCount
	result.TotalDurationUS = totals.TotalDurationUS

	if err := applyFilter(db.Model(&models.SlowQuery{}), filter).
		Select("DATE(query_start_ts) AS day, COUNT(*) AS cnt, AVG(duration_us) AS avg_duration_us, MAX(duration_us) AS max_duration_us").
		Group("day").Order("day DESC").Limit(30).
		Scan(&result.Trend).Error; err != nil {
		return nil, fmt.Errorf("slowquery api: 按天聚合失败: %w", err)
	}

	if err := applyFilter(db.Model(&models.SlowQuery{}), filter).
		Select("fingerprint, COUNT(*) AS cnt, AVG(duration_us) AS avg_duration_us, MAX(duration_us) AS max_duration_us, MAX(db_type) AS db_type, MAX(db_name) AS db_name").
		Group("fingerprint").Order("cnt DESC, max_duration_us DESC").Limit(topN).
		Scan(&result.TopFingerprints).Error; err != nil {
		return nil, fmt.Errorf("slowquery api: TopN 指纹聚合失败: %w", err)
	}

	// TopN 指纹补取样例 SQL 原文（组内耗时最高的一条）。
	for i := range result.TopFingerprints {
		var sample struct {
			SQLText string
		}
		err := applyFilter(db.Model(&models.SlowQuery{}), filter).
			Where("fingerprint = ?", result.TopFingerprints[i].Fingerprint).
			Select("sql_text").Order("duration_us DESC").Limit(1).
			Scan(&sample).Error
		if err != nil {
			return nil, fmt.Errorf("slowquery api: 读取样例 SQL 失败: %w", err)
		}
		result.TopFingerprints[i].SampleSQLText = sample.SQLText
	}

	return result, nil
}
