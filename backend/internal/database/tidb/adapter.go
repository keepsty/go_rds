// Package tidb 实现 TiDB 与 MySQL 的 database.SQLAdapter 适配器。
//
// 行为搬移自 backend/internal/das/dao/db.go 的 Open/Query/Execute：
// 无状态实现——每次 Query/Explain/Ping 独立建连（拨号超时 + MaxOpenConns=1）
// 用后即关；行值统一字符串化（RawBytes → string），NULL 以 nil 表示。
// das 业务层的 SQL 重写（hint/limit）与写操作外层门禁不在本适配器职责内。
package tidb

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/keepsty/go_rds/internal/database"
)

// dialTimeout 默认拨号超时，与 das/dao/db.go 的 Open 保持一致。
const dialTimeout = 3 * time.Second

// driverName 固定为 "mysql"（TiDB/MySQL 均兼容 MySQL 协议）。
// 独立成变量仅为测试注入伪驱动使用，生产代码不得修改。
var driverName = "mysql"

// 编译期断言：满足 database.SQLAdapter 契约。
var _ database.SQLAdapter = (*adapter)(nil)

// adapter TiDB/MySQL 共用实现，仅 Type() 不同。
// 无状态：不持有任何连接，所有方法按需建连、用后即关。
type adapter struct {
	dbType database.DatabaseType
}

// New 返回 TiDB 适配器。
func New() database.SQLAdapter { return &adapter{dbType: database.TypeTiDB} }

// NewMySQL 返回 MySQL 适配器（与 TiDB 共用同一实现）。
func NewMySQL() database.SQLAdapter { return &adapter{dbType: database.TypeMySQL} }

// Type 返回数据库类型，使用 database 包常量，与 insight_instances.db_type 对齐。
func (a *adapter) Type() database.DatabaseType { return a.dbType }

// Capabilities 声明 TiDB/MySQL 支持的能力集合。
func (a *adapter) Capabilities() []database.Capability {
	return []database.Capability{
		database.CapSQLQuery,
		database.CapExplain,
		database.CapSQLAudit,
		database.CapDDL,
		database.CapMetadata,
		database.CapSlowLog,
	}
}

// Close 无状态实现无需清理资源，恒返回 nil（保留给未来池化实现）。
func (a *adapter) Close() error { return nil }

// errPrefix 错误包装前缀，按类型区分便于日志定位；错误原样通过 %w 保留，
// 哨兵错误判断交由上层（errors.Is）。
func (a *adapter) errPrefix() string {
	if a.dbType == database.TypeMySQL {
		return "mysql"
	}
	return "tidb"
}

// buildDSN 构造 go-sql-driver DSN，参数与 das/dao/db.go 的 Open 保持一致：
// tcp 网络、AllowNativePasswords、params 原样透传；timeout <= 0 时取默认
// 拨号超时。独立暴露以便单测断言 DSN 参数（host/port/user/timeout 等）。
func buildDSN(host string, port int, user, password, schema string, timeout time.Duration, params map[string]string) string {
	if timeout <= 0 {
		timeout = dialTimeout
	}
	config := mysql.Config{
		User:                 user,
		Passwd:               password,
		Addr:                 fmt.Sprintf("%s:%d", host, port),
		Net:                  "tcp",
		DBName:               schema,
		AllowNativePasswords: true,
		Params:               params,
		Timeout:              timeout, // Dial timeout
	}
	return config.FormatDSN()
}

// openConn 按无状态约定建立单连接：MaxOpenConns=1（沿用 das/dao/db.go 现值）、
// MaxIdleConns=0，用后由调用方 Close，杜绝跨请求复用带来的会话状态残留
// （如会话变量、临时表）。注意 sql.Open 是惰性的，真实拨号错误由后续
// Ping/Query/Exec 返回。dial 超时取 cfg.Timeout，未设置时回退默认值。
// cfg.SessionParams 作为 DSN Params 原样透传（会话变量，如
// group_concat_max_len、sql_mode），nil 时与 das/dao/db.go 一致不注入参数。
func openConn(cfg database.ConnectionConfig) (*sql.DB, error) {
	dsn := buildDSN(cfg.Host, cfg.Port, cfg.User, cfg.Password, cfg.Schema, cfg.Timeout, cfg.SessionParams)
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	return db, nil
}

// Query 执行请求语句。
//
// SELECT 类语句（首关键字未命中 resultlessKeywords）返回行（Columns 与 Rows
// 按列对齐，值统一字符串化，NULL 为 nil）；非 SELECT 语句走 ExecContext 填充
// AffectedRows，Columns/Rows 为空。req.Schema 非空时覆盖 cfg.Schema（业务层
// 跨库查询场景）。写执行（DDL/DML）的外层门禁由调用方通过能力检查
// （CapDDL 等）实施，本方法内不做写操作鉴权。
//
// req.Timeout > 0 时以 context.WithTimeout 控制语句超时；
// req.MaxRows > 0 时截断并置 Truncated=true（仅当确认仍有下一行时置位，
// 结果恰好等于 MaxRows 不误报；连接随后整体关闭，无需排空）。
func (a *adapter) Query(ctx context.Context, cfg database.ConnectionConfig, req database.QueryRequest) (database.QueryResult, error) {
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	// req.Schema 非空时覆盖 cfg.Schema
	effective := cfg
	if req.Schema != "" {
		effective.Schema = req.Schema
	}

	res := database.QueryResult{QueryID: req.RequestID}
	start := time.Now()

	db, err := openConn(effective)
	if err != nil {
		return res, fmt.Errorf("%s open: %w", a.errPrefix(), err)
	}
	defer db.Close()

	// 非 SELECT 语句走执行路径以取回 AffectedRows（对齐 das/dao/db.go 的 Execute）。
	if isResultlessStatement(req.SQL) {
		result, err := db.ExecContext(ctx, req.SQL)
		if err != nil {
			return res, fmt.Errorf("%s exec: %w", a.errPrefix(), err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return res, fmt.Errorf("%s exec rows affected: %w", a.errPrefix(), err)
		}
		res.AffectedRows = affected
		res.DurationMS = time.Since(start).Milliseconds()
		return res, nil
	}

	rows, err := db.QueryContext(ctx, req.SQL)
	if err != nil {
		return res, fmt.Errorf("%s query: %w", a.errPrefix(), err)
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return res, fmt.Errorf("%s query columns: %w", a.errPrefix(), err)
	}

	// 与 das/dao/db.go 一致：RawBytes 扫描，每行立即字符串化拷贝。
	vals := make([]any, len(columns))
	for i := range vals {
		vals[i] = new(sql.RawBytes)
	}

	for rows.Next() {
		// 截断检查置于 Scan 之前：进入循环体说明 rows.Next() 已确认存在
		// 下一行，因此结果集恰好等于 MaxRows 时不会误报截断
		if req.MaxRows > 0 && int64(len(res.Rows)) >= req.MaxRows {
			res.Truncated = true
			break
		}
		if err := rows.Scan(vals...); err != nil {
			return res, fmt.Errorf("%s query scan: %w", a.errPrefix(), err)
		}
		row := make([]any, len(columns))
		for i, v := range vals {
			rb := v.(*sql.RawBytes)
			if *rb == nil {
				row[i] = nil
			} else {
				row[i] = string(*rb)
			}
		}
		res.Rows = append(res.Rows, row)
	}
	if !res.Truncated {
		// 与 das/dao/db.go 一致检查 Close 错误。注意：Go 1.23 中 Next 返回
		// false 时 Rows 已自动关闭，正常排空后此分支实际不可达，保留以对齐
		// 历史行为（未来驱动行为变化时仍生效）。
		if err = rows.Close(); err != nil {
			return res, fmt.Errorf("%s query close: %w", a.errPrefix(), err)
		}
		// Rows.Err 报告 Scan 迭代过程中遇到的最后一个错误。
		if err = rows.Err(); err != nil {
			return res, fmt.Errorf("%s query rows: %w", a.errPrefix(), err)
		}
	}

	res.Columns = columns
	res.DurationMS = time.Since(start).Milliseconds()
	return res, nil
}

// Explain 返回语句的执行计划（前置 EXPLAIN 后走统一 Query 路径）。
func (a *adapter) Explain(ctx context.Context, cfg database.ConnectionConfig, req database.QueryRequest) (database.QueryResult, error) {
	req.SQL = "EXPLAIN " + req.SQL
	return a.Query(ctx, cfg, req)
}

// Ping 建连并探活；独立建连、用后即关。
func (a *adapter) Ping(ctx context.Context, cfg database.ConnectionConfig) error {
	db, err := openConn(cfg)
	if err != nil {
		return fmt.Errorf("%s ping open: %w", a.errPrefix(), err)
	}
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("%s ping: %w", a.errPrefix(), err)
	}
	return nil
}

// resultlessKeywords 第一关键字属于这些的语句不返回结果集，走 ExecContext
// 以取回 AffectedRows；其余语句（SELECT/SHOW/DESC/EXPLAIN/WITH 等）默认走
// 查询路径。误判不会改变语句是否执行，仅影响返回元数据：误走查询路径时
// 语句仍被执行但 AffectedRows 为 0，误走执行路径时仅丢失行，因此默认取
// 查询路径更安全。
var resultlessKeywords = map[string]struct{}{
	"INSERT": {}, "UPDATE": {}, "DELETE": {}, "REPLACE": {},
	"CREATE": {}, "ALTER": {}, "DROP": {}, "TRUNCATE": {}, "RENAME": {},
	"GRANT": {}, "REVOKE": {}, "SET": {}, "USE": {}, "KILL": {},
	"FLUSH": {}, "LOCK": {}, "UNLOCK": {}, "OPTIMIZE": {}, "LOAD": {},
	"PURGE": {}, "CALL": {}, "DO": {}, "RESET": {}, "START": {},
	"BEGIN": {}, "COMMIT": {}, "ROLLBACK": {}, "SAVEPOINT": {}, "RELEASE": {},
}

// isResultlessStatement 判断语句是否走执行路径：
// 跳过前导空白与注释（块注释 /* */、行注释 -- 与 #）后取第一关键字判断。
func isResultlessStatement(query string) bool {
	_, ok := resultlessKeywords[leadingKeyword(query)]
	return ok
}

// leadingKeyword 提取语句第一关键字（大写）。无法提取时返回空串
// （即默认按查询路径处理）。
func leadingKeyword(query string) string {
	s := query
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			i++
		case strings.HasPrefix(s[i:], "/*"):
			if strings.HasPrefix(s[i+2:], "!") {
				// 可执行注释 /*!NNNNN stmt */（mysqldump 风格，内容会被执行）：
				// 跳过 /*! 与版本号后继续解析注释内容
				j := i + 3
				for j < len(s) && s[j] >= '0' && s[j] <= '9' {
					j++
				}
				i = j
				continue
			}
			// 普通块注释（含优化器 hint /*+ ... */），不支持嵌套，找最近的 */
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return ""
			}
			i += 2 + end + 2
		case strings.HasPrefix(s[i:], "--") && (i+2 >= len(s) || s[i+2] == ' ' || s[i+2] == '\t' || s[i+2] == '\n' || s[i+2] == '\r'):
			// MySQL 行注释要求 -- 后跟空白（"--1" 是双目减号，非注释）
			end := strings.IndexByte(s[i:], '\n')
			if end < 0 {
				return ""
			}
			i += end
		case c == '#':
			end := strings.IndexByte(s[i:], '\n')
			if end < 0 {
				return ""
			}
			i += end
		default:
			j := i
			for j < len(s) && isKeywordChar(s[j]) {
				j++
			}
			if j == i {
				return ""
			}
			return strings.ToUpper(s[i:j])
		}
	}
	return ""
}

// isKeywordChar 关键字字符：ASCII 字母、数字、下划线（非 ASCII 直接终止）。
func isKeywordChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}
