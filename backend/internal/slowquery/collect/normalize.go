package collect

import (
	"strconv"
	"strings"
	"time"

	"github.com/keepsty/go_rds/internal/slowquery/models"
	"github.com/keepsty/go_rds/pkg/query"
)

// maxFingerprintLen 对齐 models.SlowQuery.Fingerprint 的 varchar(255)；
// 超长指纹截断——唯一键基于截断后的指纹，截断规则全局一致即可保证幂等正确。
const maxFingerprintLen = 255

// RawEvent 采集器解析源端一行后的中间表示，是 Normalize 的输入。
// 字段语义与 models.SlowQuery 一一对应；数值字段缺失时保留 0，
// 是否能区分"缺失"与"真实 0"由各采集器结合 Source/SourceID 说明
// （见 models.SlowQuery 缺失指标语义注释）。
type RawEvent struct {
	DBType     string // database.DatabaseType 常量值（MySQL/TiDB/ClickHouse/Doris/Redis）
	InstanceID uint
	DBName     string
	SQLText    string
	UserHost   string
	DurationUS uint64
	ScanRows   uint64
	ReturnRows uint64
	ErrMsg     string
	QueryStart time.Time
	Source     string
	SourceID   string
}

// Normalize 原始行 → 标准化慢查询记录：
//   - SQL 指纹复用 pkg/query.Fingerprint，基于截断后的 SQL 文本计算
//     （截断发生在指纹计算之前，保证入库原文与指纹一致、幂等键稳定）；
//   - FirstSeenTS 取 QueryStart 的秒级 Unix 时间戳（幂等键组成部分）；
//   - SQL 原文按 models.DefaultMaxSQLLen 截断。
//
// 其余定长字符串列（DBName/UserHost/ErrMsg/Source 等）不做截断，
// 由 store 写入前统一兜底收敛到列宽。
func Normalize(in RawEvent) models.SlowQuery {
	sqlText := models.TruncateUTF8(in.SQLText, models.DefaultMaxSQLLen)

	return models.SlowQuery{
		DBType:       in.DBType,
		InstanceID:   in.InstanceID,
		DBName:       in.DBName,
		Fingerprint:  models.TruncateUTF8(query.Fingerprint(sqlText), maxFingerprintLen),
		SQLText:      sqlText,
		UserHost:     in.UserHost,
		DurationUS:   in.DurationUS,
		ScanRows:     in.ScanRows,
		ReturnRows:   in.ReturnRows,
		ErrMsg:       in.ErrMsg,
		QueryStartTS: in.QueryStart,
		FirstSeenTS:  in.QueryStart.Unix(),
		Source:       in.Source,
		SourceID:     in.SourceID,
	}
}

// ParseUint64 解析源端字符串化数值列。
// 依据 database.QueryResult 约定，适配层所有列值统一字符串化返回（NULL 为 nil，
// 采集器取列时通常得到空串）。返回值 ok=false 表示"无法可信解析"：
//   - 空串（缺失语义，源端 NULL）；
//   - 非法字符串或负数。
//
// ok=false 时数值恒为 0，调用方按 models.SlowQuery 的缺失语义处理：
// 保守保留 0 并结合 Source/SourceID 说明，不得捏造数值。
// 兼容带正负号/前后空白/小数形式（小数向下取整，负数按非法处理）。
func ParseUint64(s string) (uint64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	}
	// 小数形式（如慢日志 Query_time=0.5 的字符串化），向下取整。
	if f, err := strconv.ParseFloat(s, 64); err == nil && f >= 0 {
		return uint64(f), true
	}
	return 0, false
}

// DurationToUS 将源端耗时数值按给定单位换算为微秒（向下取整）。
// unit 取值：ps（皮秒，performance_schema TIMER_WAIT）、ns、us、ms、s。
// 未知单位按纳秒处理并返回原值语义（调用方应使用受控常量，不透传用户输入）。
func DurationToUS(value uint64, unit string) uint64 {
	switch unit {
	case "ps":
		return value / 1e6
	case "ns":
		return value / 1e3
	case "us":
		return value
	case "ms":
		return value * 1e3
	case "s":
		return value * 1e6
	default:
		return value / 1e3
	}
}
