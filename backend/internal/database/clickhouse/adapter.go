// Package clickhouse 实现 database.SQLAdapter 的 ClickHouse 只读适配器。
//
// 行为搬移自 internal/das/dao/clickhouse.go 的 connect/Query：连接参数
// （LZ4 压缩、DialTimeout 3s、单连接）与值字符串化语义保持一致；每次调用
// 独立建连、用后即关；行值统一字符串化返回（NULL 以 nil 表示），列名保留
// 原生（重复列名自动加别名）。
//
// 只读边界：仅实现 Query 与 Explain，不实现任何写路径；能力声明不含
// CapDDL/CapSQLAudit（审核失败关闭原则，工单写路径另行实现）。
//
// 如果 clickhouse 版本大于 22.3，请使用高版本的 clickhouse-go
// 参考：https://github.com/ClickHouse/clickhouse-go/blob/v2.8.3/resources/meta.yml
package clickhouse

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/spf13/cast"

	"github.com/keepsty/go_rds/internal/database"
)

// capabilities ClickHouse 声明的能力集：仅只读能力。
// 不声明 CapDDL/CapSQLAudit——ClickHouse 走工单写路径另行实现，
// 未声明能力被调用方使用时返回 ErrCapabilityNotSupport。
var capabilities = []database.Capability{
	database.CapSQLQuery,
	database.CapExplain,
	database.CapMetadata,
	database.CapSlowLog,
}

// dialTimeout 与 das/dao/clickhouse.go 保持一致的建连超时。
const dialTimeout = 3 * time.Second

// Adapter ClickHouse 只读适配器，无状态：每次方法调用独立建连、用后即关。
type Adapter struct{}

// New 创建 ClickHouse 只读适配器实例。
func New() database.SQLAdapter {
	return &Adapter{}
}

// Type 返回数据库类型。
func (a *Adapter) Type() database.DatabaseType {
	return database.TypeClickHouse
}

// Capabilities 返回能力声明：仅只读能力，不含写与审核能力。
func (a *Adapter) Capabilities() []database.Capability {
	return capabilities
}

// Ping 探活：独立建连后立即关闭。
func (a *Adapter) Ping(ctx context.Context, cfg database.ConnectionConfig) error {
	ctx, cancel := withTimeout(ctx, cfg.Timeout)
	defer cancel()

	conn, err := a.connect(ctx, cfg)
	if err != nil {
		return fmt.Errorf("clickhouse ping: %w", err)
	}
	defer conn.Close()
	return nil
}

// Close 无状态实现无需清理，恒返回 nil。
func (a *Adapter) Close() error {
	return nil
}

// connect 独立建连（对齐 das/dao/clickhouse.go 的 connect：
// LZ4 压缩、DialTimeout 3s、单连接），用后由调用方负责关闭。
// Ping 使用调用方传入的 ctx；请求级超时由调用方通过 withTimeout 施加。
// cfg.SessionParams 作为 Options.Settings 透传（连接级会话设置，
// 对齐 dao.ClickhouseDB.Settings），nil 时行为不变。
func (a *Adapter) connect(ctx context.Context, cfg database.ConnectionConfig) (driver.Conn, error) {
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)},
		Auth: clickhouse.Auth{
			Database: cfg.Schema,
			Username: cfg.User,
			Password: cfg.Password,
		},
		Compression: &clickhouse.Compression{
			Method: clickhouse.CompressionLZ4,
		},
		DialTimeout:  dialTimeout,
		MaxOpenConns: 1,
		MaxIdleConns: 1,
		Settings:     buildSettings(cfg.SessionParams),
	})
	if err != nil {
		return nil, err
	}
	if err := conn.Ping(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// Query 执行请求语句（ClickHouse 只读适配器仅承载 SELECT/EXPLAIN/SHOW 类语句，
// 写路径门禁由调用方能力检查实施）。
// 行值统一字符串化返回，NULL 以 nil 表示；MaxRows > 0 时截断并置 Truncated=true，
// MaxRows <= 0 不限制行数（对齐 das/dao/clickhouse.go 返回全部行的现行为）。
func (a *Adapter) Query(ctx context.Context, cfg database.ConnectionConfig, req database.QueryRequest) (database.QueryResult, error) {
	return a.executeQuery(ctx, cfg, req, "clickhouse query")
}

// Explain 执行 EXPLAIN <req.SQL> 并返回计划行。
// explain format 子句剥离（ReplaceClickHouseExplain）属 das 层职责，此处仅拼装执行。
func (a *Adapter) Explain(ctx context.Context, cfg database.ConnectionConfig, req database.QueryRequest) (database.QueryResult, error) {
	req.SQL = buildExplainSQL(req.SQL)
	return a.executeQuery(ctx, cfg, req, "clickhouse explain")
}

// executeQuery Query/Explain 的公共执行体，errPrefix 用于错误 wrap 区分调用来源。
// 请求级超时覆盖整个执行体（建连、conn.Query 与行迭代）：
// req.Timeout 优先，未设置时回退 cfg.Timeout，均未设置则不额外限制。
// req.Schema 非空时覆盖 cfg.Schema（tidb/doris 同语义，Auth.Database 即库概念）。
func (a *Adapter) executeQuery(ctx context.Context, cfg database.ConnectionConfig, req database.QueryRequest, errPrefix string) (database.QueryResult, error) {
	start := time.Now()

	// 请求级超时优先；未设置时回退连接配置超时
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = cfg.Timeout
	}
	ctx, cancel := withTimeout(ctx, timeout)
	defer cancel()

	conn, err := a.connect(ctx, withSchemaOverride(cfg, req))
	if err != nil {
		return database.QueryResult{}, fmt.Errorf("%s: %w", errPrefix, err)
	}
	defer conn.Close()

	rows, err := conn.Query(ctx, req.SQL)
	if err != nil {
		return database.QueryResult{}, fmt.Errorf("%s: %w", errPrefix, err)
	}
	defer rows.Close()

	columns := rows.Columns()
	columnTypes := rows.ColumnTypes()

	vals := make([]interface{}, len(columns))
	for i := range columnTypes {
		vals[i] = reflect.New(columnTypes[i].ScanType()).Interface()
	}

	resultRows := make([][]any, 0)
	var truncated bool
	for rows.Next() {
		if req.MaxRows > 0 && int64(len(resultRows)) >= req.MaxRows {
			truncated = true
			break
		}
		if err := rows.Scan(vals...); err != nil {
			return database.QueryResult{}, fmt.Errorf("%s: %w", errPrefix, err)
		}
		resultRows = append(resultRows, stringifyRow(columns, vals))
	}
	if err := rows.Err(); err != nil {
		return database.QueryResult{}, fmt.Errorf("%s: %w", errPrefix, err)
	}

	return database.QueryResult{
		Columns:    columns,
		Rows:       resultRows,
		DurationMS: time.Since(start).Milliseconds(),
		Truncated:  truncated,
	}, nil
}

// stringifyRow 将驱动 Scan 出的指针值转换为字符串行。
// 列名保留原生；重复列名自动追加别名（对齐 das/dao/clickhouse.go）。
func stringifyRow(columns []string, vals []interface{}) []any {
	row := make([]any, len(vals))
	// 解决 select 1 as id,2 as id,3 as id 列名重复的问题，自动加别名
	seen := make(map[string]struct{}, len(columns))
	for i, v := range vals {
		if _, ok := seen[columns[i]]; ok {
			columns[i] = fmt.Sprintf("%s_%s[别名]", columns[i], uuid.New())
		}
		seen[columns[i]] = struct{}{}
		row[i] = stringifyValue(v)
	}
	return row
}

// timeType 用于识别驱动返回的 *time.Time/*DateTime 列值。
var timeType = reflect.TypeOf(time.Time{})

// stringifyValue 统一值字符串化：
//   - NULL（空指针链）→ nil；
//   - string → 原样返回；
//   - time.Time → 格式化为 "2006-01-02 15:04:05"；
//   - 其余类型 → cast.ToString 字符串化。
//
// 驱动按 ScanType Scan 进指针（可空列为指针链），需逐级解引用。
func stringifyValue(v interface{}) any {
	if v == nil {
		return nil
	}
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.Invalid:
		return nil
	case reflect.Struct:
		if rv.Type() == timeType {
			return rv.Interface().(time.Time).Format("2006-01-02 15:04:05")
		}
	case reflect.String:
		return rv.String()
	}
	return cast.ToString(rv.Interface())
}

// buildExplainSQL 拼装 EXPLAIN 语句。explain format 剥离属 das 层职责，此处仅加前缀。
func buildExplainSQL(sql string) string {
	return "EXPLAIN " + sql
}

// withTimeout 在 d > 0 时为 ctx 设置超时，否则原样返回（cancel 为空操作）。
func withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

// buildSettings 将 ConnectionConfig.SessionParams 转换为 clickhouse.Settings
// （Options.Settings 类型为 map[string]any，协议层最终以字符串下发，
// 字符串值经 fmt.Sprint 后与原 dao 直传 map[string]any 的线上值一致）。
// 空参返回 nil，对齐原 dao 未传 Settings 时的行为。
func buildSettings(sessionParams map[string]string) clickhouse.Settings {
	if len(sessionParams) == 0 {
		return nil
	}
	settings := make(clickhouse.Settings, len(sessionParams))
	for k, v := range sessionParams {
		settings[k] = v
	}
	return settings
}

// withSchemaOverride req.Schema 非空时覆盖 cfg.Schema（与 tidb/doris 适配器
// 同语义；ClickHouse 的 Auth.Database 即库概念），为空时沿用 cfg.Schema。
func withSchemaOverride(cfg database.ConnectionConfig, req database.QueryRequest) database.ConnectionConfig {
	if req.Schema != "" {
		cfg.Schema = req.Schema
	}
	return cfg
}
