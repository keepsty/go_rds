// Package database 定义统一数据库适配层的类型、能力声明与适配器接口。
//
// 该包是整个适配层的地基：保持零内部依赖（不 import 任何 internal 包），
// 供后续各数据库驱动子包（tidb/clickhouse/doris/redis）实现，
// 以及业务服务层（das/orders 等）面向接口调用。
//
// DatabaseType 常量值与 insight_instances.db_type 列（ENUM）保持一致。
package database

import (
	"context"
	"time"
)

// DatabaseType 数据库类型，取值与 insight_instances.db_type 一致。
type DatabaseType string

const (
	TypeMySQL      DatabaseType = "MySQL"
	TypeTiDB       DatabaseType = "TiDB"
	TypeClickHouse DatabaseType = "ClickHouse"
	TypeDoris      DatabaseType = "Doris"
	TypeRedis      DatabaseType = "Redis"
)

// Capability 数据库能力标识，按需声明，供能力检查与功能开关使用。
// 注意：声明了但业务层尚未消费的能力是合法的（能力集是数据库的事实描述，
// 不以当前调用方是否使用为准）。
type Capability string

const (
	CapSQLQuery Capability = "sql.query"
	CapExplain  Capability = "sql.explain"
	CapSQLAudit Capability = "sql.audit"
	CapDDL      Capability = "ddl.execute"
	CapMetadata Capability = "metadata.read"
	CapSlowLog  Capability = "slowlog.read"
	CapKVRead   Capability = "kv.read"
	CapKVWrite  Capability = "kv.write"
	CapBackup   Capability = "backup"
)

// ConnectionConfig 由业务服务层从受控凭据构造，密码为解密后的明文，仅内存传递，
// 不得写入日志或持久化。
//
// 连接生命周期约定：Adapter 实现必须无状态——每次方法调用独立建连、用后即关
// （与现有 das/dao/db.go 的 Open/defer Close 行为一致）；本结构仅描述单次连接
// 参数，不支持连接池参数，池化属后续演进。
type ConnectionConfig struct {
	InstanceID uint
	Host       string
	Port       int
	User       string
	Password   string
	Schema     string
	// Timeout 拨号超时覆盖：>0 时覆盖适配器默认拨号超时（3s），<=0 时使用默认值。
	// 语句级超时不由本字段承担——由 QueryRequest.Timeout 控制（req.Timeout 未设置
	// 时适配器可回退本字段，现状即如此，见各适配器 Query 实现）。
	Timeout time.Duration
	// SessionParams 连接级会话参数（如 group_concat_max_len、sql_mode）。
	// tidb/doris：作为 DSN Params 透传；clickhouse：作为 Options.Settings；
	// redis：忽略。nil 时与现行为一致（tidb/doris 不注入默认 sql_mode）。
	SessionParams map[string]string
}

// QueryRequest 统一查询请求。SQL 为待执行语句；MaxRows 为返回行数上限
// （<=0 表示由适配器/服务层决定默认值）。
//
// Schema 语义：非空时覆盖 ConnectionConfig.Schema（tidb/doris 已实现；
// clickhouse 按需接线，Auth.Database 即库概念，同样支持覆盖）。
type QueryRequest struct {
	SQL       string
	Schema    string
	Timeout   time.Duration
	MaxRows   int64
	RequestID string
	Operator  string
}

// QueryResult 统一查询结果。Columns 与 Rows 按列对齐；
// Rows 中的 nil 表示 NULL；Truncated 表示结果因 MaxRows 被截断。
//
// 值类型约定：所有列值统一字符串化返回（与现有 das/dao/db.go 的
// RawBytes 字符串化行为一致，B7 接入时按此约定），NULL 以 nil 表示。
type QueryResult struct {
	Columns      []string
	Rows         [][]any
	AffectedRows int64
	DurationMS   int64
	QueryID      string
	Truncated    bool
}

// KVOptions Redis 命令执行附加选项（DB 编号等）。
type KVOptions struct {
	DBIndex int
}

// Adapter 所有数据库适配器的最小契约。
//
// 实现必须无状态：每次方法调用独立建连、用后即关（见 ConnectionConfig）。
// Close() 保留给未来池化实现做资源清理，无状态实现返回 nil。
type Adapter interface {
	Type() DatabaseType
	Capabilities() []Capability
	Ping(ctx context.Context, cfg ConnectionConfig) error
	Close() error
}

// SQLAdapter SQL 类数据库（MySQL/TiDB/ClickHouse/Doris）适配器契约。
type SQLAdapter interface {
	Adapter
	// Query 执行请求语句。SELECT 类语句返回行（Columns+Rows）；
	// 非 SELECT 语句填充 AffectedRows，Columns/Rows 为空。
	// 写执行（DDL/DML）的外层门禁由调用方通过能力检查（CapDDL 等）实施，
	// Adapter 内不做写操作鉴权。
	Query(ctx context.Context, cfg ConnectionConfig, req QueryRequest) (QueryResult, error)
	Explain(ctx context.Context, cfg ConnectionConfig, req QueryRequest) (QueryResult, error)
}

// KVAdapter KV 类数据库（仅 Redis）适配器契约。
type KVAdapter interface {
	Adapter
	// ExecuteCommand 执行单条 KV 命令，结果包装为 QueryResult 返回：
	// 标量/简单结果映射为单行单列（Columns 长度为 1），
	// 集合类结果每项映射为一行，AffectedRows 恒为 0。
	ExecuteCommand(ctx context.Context, cfg ConnectionConfig, cmd []string, opts KVOptions) (QueryResult, error)
	ScanKeys(ctx context.Context, cfg ConnectionConfig, pattern string, limit int64) ([]string, error)
}
