// Package doris 实现 Apache Doris 的统一数据库适配器。
//
// Doris FE 兼容 MySQL 协议，因此本适配器直接复用 go.mod 中已有的
// github.com/go-sql-driver/mysql 驱动，不引入新依赖。
// 适配器保持无状态：每次方法调用独立建连、用后即关；
// 结构体本身不持有任何连接资源，Close() 恒返回 nil。
//
// 能力声明：CapSQLQuery, CapExplain, CapSQLAudit, CapDDL, CapMetadata。
// 写执行（DDL/DML，Doris 工单执行走 Query 的非 SELECT 路径）的外层门禁
// 由业务层通过能力检查实施，适配器内不做写操作鉴权。
package doris

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/keepsty/go_rds/internal/database"
)

// driverName 固定为 "mysql"（Doris FE 兼容 MySQL 协议）。
// 独立成变量仅为测试注入伪驱动使用，生产代码不得修改。
var driverName = "mysql"

// dialTimeout 为每次建连的拨号超时。
// 3s 与现有 das/dao/db.go 保持一致；如部署环境到 FE 网络延迟较大，
// 可按需调整该常量（建连慢的机房可放宽到 5s）。
const dialTimeout = 3 * time.Second

// readKeywords 返回行集语句的第一关键字白名单（大小写不敏感）。
// WITH（CTE）在 Doris 中最终指向 SELECT 查询，按行集处理。
//
// 路由默认方向的决策依据：两条路径都会真实执行语句，误路由不影响语句
// 执行结果，只影响返回元数据——
//   - 误走执行路径（本适配器的默认）：行集丢失，但 AffectedRows 正确；
//   - 误走查询路径（tidb 适配器的默认）：行集正确，但 AffectedRows 恒为 0。
//
// tidb 选择默认查询路径是因其查询场景占比更高；Doris 的工单 DDL/DML
// 执行（Wave 4）主走本适配器的写路径且必须取回 AffectedRows，
// 因此刻意选择默认写路径：白名单未命中的关键字（含无法解析出关键字的
// 情况）一律走 ExecContext。
var readKeywords = map[string]struct{}{
	"SELECT":   {},
	"SHOW":     {},
	"DESC":     {},
	"DESCRIBE": {},
	"EXPLAIN":  {},
	"WITH":     {},
}

// 编译期断言：满足 database.SQLAdapter 契约。
var _ database.SQLAdapter = (*Adapter)(nil)

// Adapter Doris 适配器。无状态：每次方法调用独立建连、用后即关。
type Adapter struct{}

// New 创建 Doris 适配器实例。
func New() database.SQLAdapter {
	return &Adapter{}
}

// Type 返回数据库类型标识（与 insight_instances.db_type 一致）。
func (a *Adapter) Type() database.DatabaseType {
	return database.TypeDoris
}

// Capabilities 返回 Doris 的能力声明。
func (a *Adapter) Capabilities() []database.Capability {
	return []database.Capability{
		database.CapSQLQuery,
		database.CapExplain,
		database.CapSQLAudit,
		database.CapDDL,
		database.CapMetadata,
	}
}

// Close 无状态实现无资源需要释放，恒返回 nil（见 database.Adapter 契约）。
func (a *Adapter) Close() error {
	return nil
}

// Ping 对目标 Doris FE 建连并执行协议级 ping。
func (a *Adapter) Ping(ctx context.Context, cfg database.ConnectionConfig) error {
	ctx, cancel := withFallbackTimeout(ctx, cfg.Timeout)
	defer cancel()
	db, err := connect(cfg)
	if err != nil {
		return fmt.Errorf("doris ping: %w", err)
	}
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("doris ping: %w", err)
	}
	return nil
}

// Query 执行请求语句。
//
// SELECT 类语句（首关键字命中 readKeywords，含 SHOW/DESC/WITH 等）返回
// 行集（Columns+Rows）；其余语句走 ExecContext 填充 AffectedRows
// （Doris 工单 DDL/DML 执行路径），路由方向取舍见 readKeywords 注释。
// 行值统一字符串化，NULL 以 nil 表示；MaxRows > 0 时截断并置 Truncated。
func (a *Adapter) Query(ctx context.Context, cfg database.ConnectionConfig, req database.QueryRequest) (database.QueryResult, error) {
	ctx, cancel := withFallbackTimeout(ctx, req.Timeout, cfg.Timeout)
	defer cancel()
	effective := cfg
	if req.Schema != "" {
		effective.Schema = req.Schema
	}

	start := time.Now()
	db, err := connect(effective)
	if err != nil {
		return database.QueryResult{QueryID: req.RequestID}, fmt.Errorf("doris query: %w", err)
	}
	defer db.Close()

	var res database.QueryResult
	if isReadStatement(req.SQL) {
		res, err = queryRows(ctx, db, req.SQL, req.MaxRows, start)
	} else {
		res, err = execWrite(ctx, db, req.SQL, start)
	}
	if res.QueryID == "" {
		res.QueryID = req.RequestID
	}
	return res, err
}

// Explain 执行 EXPLAIN <sql>。Doris 兼容 MySQL EXPLAIN 语法。
func (a *Adapter) Explain(ctx context.Context, cfg database.ConnectionConfig, req database.QueryRequest) (database.QueryResult, error) {
	explainReq := req
	explainReq.SQL = "EXPLAIN " + strings.TrimSpace(req.SQL)
	return a.Query(ctx, cfg, explainReq)
}

// isReadStatement 判断语句是否走查询路径：剥离前导空白、括号与注释
// （普通块注释 /* */、行注释 -- 与 #）后取第一关键字命中 readKeywords。
// 可执行注释 /*!NNNN ... */ 刻意不剥离其内容（mysqldump 风格、内容会被
// 执行，Doris 对其支持不完整），按写路径保守处理，见 readKeywords 注释。
func isReadStatement(query string) bool {
	_, ok := readKeywords[leadingKeyword(query)]
	return ok
}

// leadingKeyword 提取语句第一关键字（大写）。无法提取时返回空串
// （即默认按写路径处理，见 readKeywords 注释）。
func leadingKeyword(query string) string {
	s := query
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			i++
		case c == '(':
			// 括号包裹的行集语句，如 (SELECT 1) UNION (SELECT 2)
			i++
		case strings.HasPrefix(s[i:], "/*!"):
			// 可执行注释：内容会被服务端执行，刻意不猜测其内容，
			// 返回空串按写路径处理（见 isReadStatement 注释）
			return ""
		case strings.HasPrefix(s[i:], "/*"):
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

// connect 按无状态约定建立单连接：MaxOpenConns=1、MaxIdleConns=0，
// 用后由调用方 Close，杜绝跨请求复用带来的状态残留。
// 如未来需要提升吞吐，可在引入池化演进时一并调整（见 database.ConnectionConfig 注释）。
func connect(cfg database.ConnectionConfig) (*sql.DB, error) {
	db, err := sql.Open(driverName, buildDSN(cfg))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	return db, nil
}

// buildDSN 由连接配置构造 MySQL 协议 DSN。独立为内部函数以便单测断言参数。
// 拨号超时尊重 cfg.Timeout（>0 时覆盖默认 3s）；cfg.SessionParams 作为
// DSN Params 原样透传（会话变量），nil 时行为不变。
func buildDSN(cfg database.ConnectionConfig) string {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = dialTimeout
	}
	config := mysql.Config{
		User:                 cfg.User,
		Passwd:               cfg.Password,
		Net:                  "tcp",
		Addr:                 fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		DBName:               cfg.Schema,
		AllowNativePasswords: true,
		Params:               cfg.SessionParams,
		Timeout:              timeout,
	}
	return config.FormatDSN()
}

// queryRows 执行返回行集的语句并填充 QueryResult。
func queryRows(ctx context.Context, db *sql.DB, query string, maxRows int64, start time.Time) (database.QueryResult, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return database.QueryResult{}, fmt.Errorf("doris query: %w", err)
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return database.QueryResult{}, fmt.Errorf("doris query columns: %w", err)
	}

	res := database.QueryResult{Columns: columns}

	// 与 das/dao/db.go 一致使用 RawBytes：同一块缓冲在下次 Scan 前完成字符串化复制
	raw := make([]sql.RawBytes, len(columns))
	scanDest := make([]any, len(columns))
	for i := range raw {
		scanDest[i] = &raw[i]
	}

	for rows.Next() {
		if maxRows > 0 && int64(len(res.Rows)) >= maxRows {
			res.Truncated = true
			break
		}
		if err := rows.Scan(scanDest...); err != nil {
			return database.QueryResult{}, fmt.Errorf("doris query scan: %w", err)
		}
		row := make([]any, len(columns))
		for i := range raw {
			if raw[i] == nil {
				row[i] = nil // NULL → nil
			} else {
				row[i] = string(raw[i]) // 统一字符串化
			}
		}
		res.Rows = append(res.Rows, row)
	}
	if !res.Truncated {
		// 数据库写入等场景下 Close 可能报错，需检查（与 das/dao/db.go 一致）；
		// 截断路径由 defer 兜底，无需排空。
		if err := rows.Close(); err != nil {
			return res, fmt.Errorf("doris query close: %w", err)
		}
		// Rows.Err 报告 Scan 迭代过程中遇到的最后一个错误
		if err := rows.Err(); err != nil {
			return res, fmt.Errorf("doris query rows: %w", err)
		}
	}

	res.DurationMS = time.Since(start).Milliseconds()
	return res, nil
}

// execWrite 执行非 SELECT 语句，填充 AffectedRows。
func execWrite(ctx context.Context, db *sql.DB, query string, start time.Time) (database.QueryResult, error) {
	result, err := db.ExecContext(ctx, query)
	if err != nil {
		return database.QueryResult{}, fmt.Errorf("doris exec: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return database.QueryResult{}, fmt.Errorf("doris exec rows affected: %w", err)
	}
	return database.QueryResult{
		AffectedRows: affected,
		DurationMS:   time.Since(start).Milliseconds(),
	}, nil
}

// withFallbackTimeout 在 ctx 上叠加首个大于 0 的超时时长，返回派生 ctx 与
// cancel（无可用超时配置时返回原 ctx 和 no-op cancel）。
// 调用方必须 defer cancel()，由请求路径生命周期统一释放。
func withFallbackTimeout(ctx context.Context, timeouts ...time.Duration) (context.Context, context.CancelFunc) {
	for _, d := range timeouts {
		if d > 0 {
			return context.WithTimeout(ctx, d)
		}
	}
	return ctx, func() {}
}
