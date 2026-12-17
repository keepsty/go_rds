package tidb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/keepsty/go_rds/pkg/parser"
	"github.com/keepsty/go_rds/pkg/utils"

	"github.com/keepsty/go_rds/internal/orders/api/base"

	"github.com/go-sql-driver/mysql"
	"github.com/pingcap/tidb/pkg/parser/ast"
)

// 执行Online DDL语句
func (e *ExecuteTiDBDDL) ExecuteOnlineDDL() (data base.ReturnData, err error) {
	logger := base.NewExecuteLogger()
	publisher := base.NewRedisPublisher()

	log := func(msg string) {
		cleaned := strings.TrimSpace(msg)
		formatted := logger.Add(cleaned) + "\n"
		publisher.Publish(e.OrderID, e.TaskID, utils.RenderLogStream, formatted)
	}

	// CREATE A NEW DATABASE CONNECTION
	db, err := NewTiDBCnx(e.DBConfig)
	if err != nil {
		log(fmt.Sprintf("访问数据库(%s:%d)失败，错误：%s", e.Hostname, e.Port, err.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}
	defer db.Close()
	log(fmt.Sprintf("访问数据库(%s:%d)成功", e.Hostname, e.Port))

	// GET CONNECTION ID
	connectionID, err := DaoGetTiDBConnectionID(db)
	if err != nil {
		log(fmt.Sprintf("获取数据库Connection ID失败，错误：%s", err.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}
	log(fmt.Sprintf("数据库Connection ID：%d", connectionID))

	// SHOW PROCESS
	ch1 := make(chan int64)
	go DaoTiDBGetProcesslist(e.DBConfig, e.OrderID, connectionID, ch1)

	// 执行SQL
	startTime := time.Now()
	affectedRows, err := DaoTiDBExecute(db, e.SQL, ch1)
	if err != nil {
		// C4：客户端超时/取消/连接中断类错误——DB 端 DDL Job 可能仍在执行，
		// 先查 information_schema.ddl_jobs 定性，禁止直接判 FAILED 后盲目重试
		if isClientTimeoutError(err) {
			return e.classifyAfterClientError(db, err, startTime, log, logger, data)
		}
		// 普通 SQL 失败：必须先 log 后快照（C4 审查#1 时序回归修复），
		// 保证"SQL执行失败"错误轨迹进入持久化 result JSON
		log(fmt.Sprintf("SQL执行失败，错误：%s", err.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}
	endTime := time.Now()
	executeCostTime := utils.HumanfriendlyTimeUnit(endTime.Sub(startTime))
	log(fmt.Sprintf("SQL执行成功，影响行数%d，执行耗时：%s", affectedRows, executeCostTime))

	// C4：DDL 执行成功后尽力查询并记录 DDL Job 状态（仅观测日志，不影响执行结果）
	if job, jobErr := findRelatedDDLJob(db, e.Schema, e.SQL); jobErr != nil {
		log(fmt.Sprintf("DDL Job 跟踪查询失败（不影响执行结果）：%s", jobErr.Error()))
	} else if job != nil {
		log(fmt.Sprintf("DDL Job 跟踪：job_id=%d，state=%s，row_count=%d", job.JobID, job.State, job.RowCount))
	}

	// 返回数据
	data.ExecuteLog = logger.String()
	data.AffectedRows = affectedRows
	data.ExecuteCostTime = executeCostTime
	return
}

// TiDB DDL
type ExecuteTiDBDDL struct {
	*base.DBConfig
}

// ==================== C4：TiDB 原生 DDL Job 状态跟踪 ====================

// DDL Job 状态判定常量（parseDDLJobState 的输出）
const (
	ddlJobStateRunning = "RUNNING" // 执行中（running/pending/queueing）
	ddlJobStateSuccess = "SUCCESS" // 已完成（synced/done/completed）
	ddlJobStateFailed  = "FAILED"  // 已失败/取消/回滚
	ddlJobStateUnknown = "UNKNOWN" // 空值或无法识别的状态
)

// ddlOutcome 客户端超时/连接中断后依据 DDL Job 状态得出的执行定性
type ddlOutcome int

const (
	ddlOutcomeSuccess        ddlOutcome = iota // Job 已完成，执行成功
	ddlOutcomeFailed                           // Job 已失败/取消/回滚
	ddlOutcomePendingConfirm                   // 状态待确认（Job 仍在执行或无法定位），禁止盲目重试
)

// DDLStatePendingConfirmError DDL 执行结果状态待确认。
// 客户端连接超时/中断时，DB 端 DDL Job 可能仍在执行；此时禁止将任务
// 判定为 FAILED 后盲目重试，需人工核对 ADMIN SHOW DDL JOBS。
// services 层依据该错误类型将任务标记为"状态待确认"（见 execute_tasks.go）。
type DDLStatePendingConfirmError struct {
	Err error
}

func (e DDLStatePendingConfirmError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return "DDL 状态待确认"
}

// ddlJobRow information_schema.ddl_jobs 查询结果（相关字段）
type ddlJobRow struct {
	JobID    int64
	DBName   string
	Table    string
	State    string
	RowCount int64
	Query    string
}

// containsAny 判断 s 是否包含任一关键字（不区分大小写由调用方先行 Lower）
func containsAny(s string, keywords ...string) bool {
	for _, k := range keywords {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

// parseDDLJobState 将 ddl_jobs.STATE 映射为判定：
// RUNNING/PENDING 类→执行中、COMPLETED 类→成功、FAILED/CANCELLED/ROLLBACK 类→失败、
// 空值/其余→未知。注意匹配顺序：先失败后成功（"rollback done" 含 "done" 须优先判失败）。
func parseDDLJobState(state string) string {
	s := strings.ToLower(strings.TrimSpace(state))
	switch {
	case s == "":
		return ddlJobStateUnknown
	case containsAny(s, "failed", "cancel", "rollback", "rollingback"):
		return ddlJobStateFailed
	case containsAny(s, "synced", "completed", "done"):
		return ddlJobStateSuccess
	case containsAny(s, "running", "pending", "queueing"):
		return ddlJobStateRunning
	default:
		return ddlJobStateUnknown
	}
}

// classifyDDLJobOutcome 依据 DDL Job 状态定性执行结果（纯函数，便于离线测试）。
// jobFound=false（查无相关 Job）一律视为状态待确认，禁止盲目重试。
func classifyDDLJobOutcome(jobFound bool, jobState string) ddlOutcome {
	if !jobFound {
		return ddlOutcomePendingConfirm
	}
	switch parseDDLJobState(jobState) {
	case ddlJobStateSuccess:
		return ddlOutcomeSuccess
	case ddlJobStateFailed:
		return ddlOutcomeFailed
	default: // RUNNING / UNKNOWN
		return ddlOutcomePendingConfirm
	}
}

// isClientTimeoutError 判断执行错误是否为客户端超时/取消/连接中断类。
// 该类错误发生时 DB 端 DDL Job 可能仍在执行（TiDB 的 DDL 由 DDL owner
// 异步执行，客户端会话中断不会终止 Job），须先查 ddl_jobs 定性而非直接判失败。
func isClientTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, mysql.ErrInvalidConn) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return containsAny(msg,
		"invalid connection",
		"bad connection",
		"unexpected eof",
		"use of closed network connection",
		"broken pipe",
		"connection reset",
		"connection refused",
		"i/o timeout",
		"context canceled",
		"context deadline exceeded",
		"was killed",
		"interrupted",
		// MySQL/代理主动断连的经典报错（代理/服务端超时掐断连接时，
		// DB 端 DDL Job 可能仍在执行，漏判会直接 FAILED 引发盲目重试）
		"lost connection to mysql server", // Error 2013
		"mysql server has gone away",      // Error 2006
	)
}

// escapeSQLLiteral 转义 SQL 字符串字面量中的反斜杠与单引号
func escapeSQLLiteral(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "'", "\\'")
	return s
}

// buildDDLJobsQuery 构造 information_schema.ddl_jobs 查询 SQL（离线可测）。
// dbName 必填；tableName 为空时（如 CREATE DATABASE 等无法定位表的语句）
// 退化为仅按 db_name 过滤。标识符中的单引号/反斜杠需转义。
func buildDDLJobsQuery(dbName, tableName string) (string, bool) {
	db := escapeSQLLiteral(strings.TrimSpace(dbName))
	if db == "" {
		return "", false
	}
	query := fmt.Sprintf(
		"SELECT job_id, db_name, table_name, state, row_count, query "+
			"FROM information_schema.ddl_jobs WHERE db_name = '%s'", db)
	if t := escapeSQLLiteral(strings.TrimSpace(tableName)); t != "" {
		query += fmt.Sprintf(" AND table_name = '%s'", t)
	}
	query += " ORDER BY job_id DESC"
	return query, true
}

// extractDDLTableName 从 DDL 语句提取表名（用于 ddl_jobs 按表定位）。
// 提取失败（如 CREATE DATABASE 等库级语句、非 DDL）返回空串。
func extractDDLTableName(sqlText string) string {
	stmt, err := parser.NewParseOneStmt(sqlText, "", "")
	if err != nil {
		return ""
	}
	switch s := stmt.(type) {
	case *ast.AlterTableStmt:
		return s.Table.Name.L
	case *ast.CreateTableStmt:
		return s.Table.Name.L
	case *ast.CreateViewStmt:
		return s.ViewName.Name.L
	case *ast.CreateIndexStmt:
		return s.Table.Name.L
	case *ast.DropIndexStmt:
		return s.Table.Name.L
	case *ast.DropTableStmt:
		if len(s.Tables) > 0 {
			return s.Tables[0].Name.L
		}
	case *ast.TruncateTableStmt:
		return s.Table.Name.L
	case *ast.RenameTableStmt:
		if len(s.TableToTables) > 0 && s.TableToTables[0].OldTable != nil {
			return s.TableToTables[0].OldTable.Name.L
		}
	}
	return ""
}

// ddlJobCol 从 DaoTiDBQuery 的行 map 中取列值；兼容列名大小写差异
// （information_schema.ddl_jobs 与 ADMIN SHOW DDL JOBS 返回的列名大小写不同）
func ddlJobCol(row map[string]interface{}, key string) (string, bool) {
	if v, ok := row[key]; ok {
		if v == nil {
			return "", true
		}
		if s, ok := v.(string); ok {
			return s, true
		}
		return fmt.Sprintf("%v", v), true
	}
	if v, ok := row[strings.ToUpper(key)]; ok {
		if v == nil {
			return "", true
		}
		if s, ok := v.(string); ok {
			return s, true
		}
		return fmt.Sprintf("%v", v), true
	}
	return "", false
}

// convertDDLJobRows 将 DaoTiDBQuery 结果转换为 ddlJobRow 列表
func convertDDLJobRows(rows []map[string]interface{}) []ddlJobRow {
	list := make([]ddlJobRow, 0, len(rows))
	for _, row := range rows {
		job := ddlJobRow{}
		if v, ok := ddlJobCol(row, "job_id"); ok && strings.TrimSpace(v) != "" {
			if id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				job.JobID = id
			}
		}
		if v, ok := ddlJobCol(row, "row_count"); ok && strings.TrimSpace(v) != "" {
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				job.RowCount = n
			}
		}
		job.DBName, _ = ddlJobCol(row, "db_name")
		job.Table, _ = ddlJobCol(row, "table_name")
		job.State, _ = ddlJobCol(row, "state")
		job.Query, _ = ddlJobCol(row, "query")
		list = append(list, job)
	}
	return list
}

// matchDDLJobRow 以执行语句精确匹配（容忍首尾空白）定位相关 DDL Job。
// 不做模糊/时间匹配：宁可查无（→UNKNOWN，人工核对），不得误取同表历史 Job
// 导致误判成功。
func matchDDLJobRow(rows []ddlJobRow, executedSQL string) *ddlJobRow {
	want := strings.TrimSpace(executedSQL)
	if want == "" {
		return nil
	}
	for i := range rows {
		if strings.TrimSpace(rows[i].Query) == want {
			return &rows[i]
		}
	}
	return nil
}

// findRelatedDDLJob 查询 DDL Job 并以执行语句（QUERY 列）精确匹配定位相关 Job。
// information_schema.ddl_jobs 查询失败时回退 ADMIN SHOW DDL JOBS（旧版本
// TiDB 兼容，返回字段与 ddl_jobs 同名）。查无匹配返回 (nil, nil)。
func findRelatedDDLJob(db *sql.DB, schemaName, executedSQL string) (*ddlJobRow, error) {
	query, ok := buildDDLJobsQuery(schemaName, extractDDLTableName(executedSQL))
	if !ok {
		return nil, errors.New("无法构造 DDL Job 查询：db 名为空")
	}
	rows, err := DaoTiDBQuery(db, query)
	if err != nil {
		rows, err = DaoTiDBQuery(db, "ADMIN SHOW DDL JOBS LIMIT 20")
		if err != nil {
			return nil, err
		}
	}
	if rows == nil {
		return nil, nil
	}
	return matchDDLJobRow(convertDDLJobRows(*rows), executedSQL), nil
}

// classifyAfterClientError 客户端超时/取消/连接中断后的定性：
// 先查 DB 端 ddl_jobs 的 Job 状态——COMPLETED→任务成功、FAILED 类→失败、
// RUNNING/PENDING 或查无→UNKNOWN（状态待确认，不自动重试）。
// logger 用于在每个 return 前重设 data.ExecuteLog 快照（C4 审查#1）：
// 定性过程中经 log 推送的轨迹（连接异常、job_id/state、状态待确认文案）
// 必须进入持久化 result JSON，供"人工核对 ADMIN SHOW DDL JOBS"场景追溯。
func (e *ExecuteTiDBDDL) classifyAfterClientError(db *sql.DB, execErr error, startTime time.Time, log func(string), logger *base.ExecuteLogger, data base.ReturnData) (base.ReturnData, error) {
	data.ExecuteCostTime = utils.HumanfriendlyTimeUnit(time.Since(startTime))
	snapshot := func() base.ReturnData {
		data.ExecuteLog = logger.String()
		return data
	}

	const pendingConfirmMsg = "DDL 状态待确认，禁止盲目重试，请人工核对 ADMIN SHOW DDL JOBS"

	job, queryErr := findRelatedDDLJob(db, e.Schema, e.SQL)
	if queryErr != nil {
		log(fmt.Sprintf("客户端连接异常（%s），查询 DDL Job 失败：%s", execErr.Error(), queryErr.Error()))
		msg := fmt.Sprintf("%s（客户端连接异常：%s；DDL Job 查询失败：%s）", pendingConfirmMsg, execErr.Error(), queryErr.Error())
		data.Error = msg
		return snapshot(), DDLStatePendingConfirmError{Err: errors.New(msg)}
	}
	if job == nil {
		log(fmt.Sprintf("客户端连接异常（%s），未在 DDL Job 中找到匹配的执行语句", execErr.Error()))
		msg := fmt.Sprintf("%s（客户端连接异常：%s；未找到匹配的 DDL Job）", pendingConfirmMsg, execErr.Error())
		data.Error = msg
		return snapshot(), DDLStatePendingConfirmError{Err: errors.New(msg)}
	}

	switch classifyDDLJobOutcome(true, job.State) {
	case ddlOutcomeSuccess:
		log(fmt.Sprintf("客户端连接异常（%s），但 DDL Job(job_id=%d) 已完成（state=%s），按执行成功处理", execErr.Error(), job.JobID, job.State))
		data.AffectedRows = job.RowCount
		return snapshot(), nil
	case ddlOutcomeFailed:
		log(fmt.Sprintf("客户端连接异常（%s），DDL Job(job_id=%d) 已失败/回滚（state=%s）", execErr.Error(), job.JobID, job.State))
		msg := fmt.Sprintf("DDL Job(job_id=%d) 已失败/回滚（state=%s），客户端错误：%s", job.JobID, job.State, execErr.Error())
		data.Error = msg
		return snapshot(), base.SQLExecuteError{Err: errors.New(msg)}
	default: // ddlOutcomePendingConfirm
		log(fmt.Sprintf("客户端连接异常（%s），DDL Job(job_id=%d) 仍在执行或状态未知（state=%s），标记为状态待确认", execErr.Error(), job.JobID, job.State))
		msg := fmt.Sprintf("%s（客户端连接异常：%s；DDL Job(job_id=%d) state=%s）", pendingConfirmMsg, execErr.Error(), job.JobID, job.State)
		data.Error = msg
		return snapshot(), DDLStatePendingConfirmError{Err: errors.New(msg)}
	}
}

func (e *ExecuteTiDBDDL) Run() (data base.ReturnData, err error) {
	// Create/Drop/Truncate/Rename/Alter
	sqlType, err := parser.GetSqlStatement(e.SQL)
	if err != nil {
		return
	}

	switch sqlType {
	case "CreateDatabase", "CreateTable", "CreateView":
		return e.ExecuteOnlineDDL()
	case "DropTable", "DropIndex":
		return e.ExecuteOnlineDDL()
	case "TruncateTable":
		return e.ExecuteOnlineDDL()
	case "RenameTable":
		return e.ExecuteOnlineDDL()
	case "CreateIndex":
		return e.ExecuteOnlineDDL()
	case "DropDatabase":
		return data, errors.New("【风险】禁止执行drop database操作")
	case "AlterTable":
		return e.ExecuteOnlineDDL()
	default:
		return data, fmt.Errorf("当前SQL未匹配到规则，执行失败，SQL类型为：%s", sqlType)
	}
}
