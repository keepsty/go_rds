// Package models 定义慢查询采集的持久化数据模型（plan 8.3 标准字段）。
//
// 本包模型由独立库（go_rds_slowquery）的 store 子包负责建表（AutoMigrate），
// 不归 bootstrap 的主库迁移管理——采集存储与业务库隔离，采集器可独立部署。
package models

import (
	"time"
	"unicode/utf8"
)

// DefaultMaxSQLLen SQL 原文默认截断长度（16KB）。
// 采集端 Normalize 与存储端 store 均以此（或其配置覆盖值）为界，
// 保证唯一索引指纹与入库原文基于同一份截断文本。
const DefaultMaxSQLLen = 16 * 1024

// SlowQuery 标准化慢查询记录（对齐 plan.md 8.3）。
//
// 缺失指标语义（不得伪装）：
//
//   - 数值字段（ScanRows/ReturnRows/DurationUS）类型为 uint64，无法区分
//     "缺失"与"真实 0"。约定：字段保留源端原值（缺失为 0），语义由 Source
//     （来源表/接口）+ SourceID（源端记录 ID）解释——采集器实现必须在
//     Source 中写明来源，便于回溯源端原始行判断 0 是缺失还是真实值。
//     例：MySQL performance_schema 的 rows_examined 为 0 可能是真实全表
//     常量扫描，也可能是源端版本未提供该列；Redis 无 scan 概念，恒为 0。
//   - 无法区分时各采集器保守处理：不要捏造数值；字符串类缺失字段
//     （DBName/UserHost/ErrMsg）留空，不写占位符。
//   - FirstSeenTS 取源端查询开始时间的秒级时间戳，作为幂等键的一部分；
//     源端无时间信息时采集器应自行决定跳过该行或使用可回溯的替代时间，
//     不得统一写成 0（否则同指纹同秒的记录会被唯一键误合并）。
type SlowQuery struct {
	ID           uint64    `gorm:"primaryKey;autoIncrement" json:"id"`
	InstanceID   uint      `gorm:"uniqueIndex:idx_uniq,priority:1;type:int unsigned;not null;comment:平台实例ID" json:"instance_id"`
	DBType       string    `gorm:"size:16;index;comment:MySQL/TiDB/ClickHouse/Doris/Redis" json:"db_type"`
	DBName       string    `gorm:"size:64;default:'';comment:库名，缺失留空" json:"db_name"`
	Fingerprint  string    `gorm:"size:255;uniqueIndex:idx_uniq,priority:2;index:idx_fp;comment:SQL指纹" json:"fingerprint"`
	SQLText      string    `gorm:"type:text;comment:SQL原文（超长截断）" json:"sql_text"`
	UserHost     string    `gorm:"size:128;default:'';comment:用户@来源，缺失留空" json:"user_host"`
	DurationUS   uint64    `gorm:"default:0;comment:耗时微秒" json:"duration_us"`
	ScanRows     uint64    `gorm:"default:0;comment:扫描行数，缺失为0" json:"scan_rows"`
	ReturnRows   uint64    `gorm:"default:0;comment:返回行数，缺失为0" json:"return_rows"`
	ErrMsg       string    `gorm:"size:255;default:'';comment:错误信息" json:"err_msg"`
	QueryStartTS time.Time `gorm:"index;comment:查询开始时间" json:"query_start_ts"`
	FirstSeenTS  int64     `gorm:"uniqueIndex:idx_uniq,priority:3;comment:首次采集到的秒级时间戳（幂等键）" json:"first_seen_ts"`
	Source       string    `gorm:"size:32;default:'';comment:采集来源表/接口" json:"source"`
	SourceID     string    `gorm:"size:64;default:'';comment:源端记录ID" json:"source_id"`
	CollectBatch string    `gorm:"size:32;index;comment:采集批次" json:"collect_batch"`
	CreatedAt    time.Time `json:"created_at"`
}

// TableName 表名。
func (SlowQuery) TableName() string { return "slow_queries" }

// CollectCursor 采集游标（断点续采）。
//
// instance_id 为主键即唯一键：一个平台实例同时只有一种数据库类型、
// 一类采集器，游标按实例粒度唯一。cursor 的具体语义（时间戳/慢日志序号/
// 文件偏移等）由各采集器自定义，store 与模型层不解释其内容。
type CollectCursor struct {
	InstanceID uint      `gorm:"primaryKey;type:int unsigned;not null;comment:平台实例ID"`
	Cursor     string    `gorm:"size:255;not null;default:'';comment:游标，语义由各采集器自定义"`
	UpdatedAt  time.Time `gorm:"comment:游标更新时间"`
}

// TableName 表名。
func (CollectCursor) TableName() string { return "collect_cursors" }

// TruncateUTF8 按 UTF-8 字符安全截断到 max 字节：截断点落在多字节字符中间时
// 回退到该字符起始处，保证结果仍是合法 UTF-8。max <= 0 时返回空串。
func TruncateUTF8(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := s[:max]
	// 最多回退 3 字节即可回到 rune 边界（UTF-8 最长 4 字节）。
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}
