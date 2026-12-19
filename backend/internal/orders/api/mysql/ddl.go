package mysql

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/keepsty/go_rds/internal/global"

	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/pingcap/tidb/pkg/parser/format"

	"github.com/keepsty/go_rds/pkg/parser"
	"github.com/keepsty/go_rds/pkg/utils"

	"github.com/keepsty/go_rds/internal/orders/api/base"
)

// MySQL DDL
type ExecuteMySQLDDL struct {
	*base.DBConfig
}

func (e *ExecuteMySQLDDL) ExecuteCommand(binary string, args []string) (data []string, err error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch := make(chan string, 100)

	// 读取输出 & 推送
	done := make(chan struct{})
	go func() {
		defer close(done)
		for v := range ch {
			data = append(data, v)

			if perr := utils.Publish(context.Background(), e.OrderID, e.TaskID, utils.RenderGhostStream, v); perr != nil {
				global.App.Log.Error(perr)
			}
		}
	}()

	err = base.Command(ctx, ch, binary, args)
	close(ch) // 明确关闭
	<-done    // 等待消费完成

	return
}

// 执行Online DDL语句
func (e *ExecuteMySQLDDL) ExecuteOnlineDDL() (data base.ReturnData, err error) {
	logger := base.NewExecuteLogger()
	publisher := base.NewRedisPublisher()

	log := func(msg string) {
		cleaned := strings.TrimSpace(msg)
		formatted := logger.Add(cleaned) + "\n"
		publisher.Publish(e.OrderID, e.TaskID, utils.RenderLogStream, formatted)
	}

	// CREATE A NEW DATABASE CONNECTION
	db, err := NewMySQLCnx(e.DBConfig)
	if err != nil {
		log(fmt.Sprintf("访问数据库(%s:%d)失败，错误：%s", e.Hostname, e.Port, err.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}
	defer db.Close()

	log(fmt.Sprintf("访问数据库(%s:%d)成功", e.Hostname, e.Port))

	// GET CONNECTION ID
	connectionID, err := DaoMySQLGetConnectionID(db)
	if err != nil {
		log(fmt.Sprintf("获取数据库Connection ID失败，错误：%s", err.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}
	log(fmt.Sprintf("数据库Connection ID：%d", connectionID))

	// SHOW PROCESS
	ch1 := make(chan int64)
	go DaoMySQLGetProcesslist(e.DBConfig, e.OrderID, connectionID, ch1)

	// 执行SQL
	startTime := time.Now()
	affectedRows, err := DaoMySQLExecute(db, e.SQL, ch1)
	if err != nil {
		log(fmt.Sprintf("SQL执行失败，错误：%s", err.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}
	endTime := time.Now()
	executeCostTime := utils.HumanfriendlyTimeUnit(endTime.Sub(startTime))
	log(fmt.Sprintf("SQL执行成功，影响行数%d，执行耗时：%s", affectedRows, executeCostTime))

	// 返回数据
	data.ExecuteLog = logger.String()
	data.AffectedRows = affectedRows
	data.ExecuteCostTime = executeCostTime
	return
}

// 执行ghost封装后的DDL
func (e *ExecuteMySQLDDL) ExecuteDDLWithGhost(sql string) (data base.ReturnData, err error) {
	logger := base.NewExecuteLogger()
	publisher := base.NewRedisPublisher()

	log := func(msg string) {
		cleaned := strings.TrimSpace(msg)
		formatted := logger.Add(cleaned) + "\n"
		publisher.Publish(e.OrderID, e.TaskID, utils.RenderGhostStream, formatted)
	}

	// 移除字符串前后的所有空白字符，包括空格、制表符、换行符等
	newSQL := strings.TrimSpace(sql)
	log("移除SQL语句前后的所有空白字符，包括空格、制表符、换行符等")

	// 获取表名
	tableName, err := parser.GetTableNameFromAlterStatement(sql)
	if err != nil {
		log(fmt.Sprintf("解析SQL提取表名失败，错误：%s", err.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}
	log("从SQL语句中提取表名成功")

	// 正则匹配
	syntax := `(?i)^ALTER(\s+)TABLE(\s+)([\S]*)(\s+)(ADD|CHANGE|RENAME|MODIFY|DROP|ENGINE|CONVERT)(\s*)([\S\s]*)`
	re, err := regexp.Compile(syntax)
	if err != nil {
		log(fmt.Sprintf("正则匹配SQL语句失败，错误：%s", err.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}
	match := re.FindStringSubmatch(newSQL)
	if len(match) < 5 {
		log("正则匹配SQL语句失败，未匹配到预期结果")
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: errors.New("正则匹配SQL语句失败，未匹配到预期结果")}
	}
	log("正则匹配SQL语句成功")

	//  将反引号处理为空，将双引号处理成单引号
	vv := strings.ReplaceAll(strings.ReplaceAll(strings.Join(match[5:], ""), "`", ""), "\"", "'")
	log("将反引号处理为空，将双引号处理成单引号")

	// 生成ghost命令
	log("生成gh-ost执行命令")

	ghostBinary := global.App.Config.Ghost.Path
	ghostArgs := make([]string, 0, len(global.App.Config.Ghost.Args)+8)
	ghostArgs = append(ghostArgs, global.App.Config.Ghost.Args...)
	ghostArgs = append(ghostArgs,
		fmt.Sprintf("--user=%s", e.UserName),
		fmt.Sprintf("--password=%s", e.Password),
		fmt.Sprintf("--host=%s", e.Hostname),
		fmt.Sprintf("--port=%d", e.Port),
		fmt.Sprintf("--database=%s", e.Schema),
		fmt.Sprintf("--table=%s", tableName),
		fmt.Sprintf("--alter=%s", vv),
		"--execute",
	)

	if strings.Contains(e.Hostname, "rds.aliyuncs.com") {
		ghostArgs = append(ghostArgs, "-aliyun-rds=true")
		ghostArgs = append(ghostArgs, fmt.Sprintf("-assume-master-host=%s", e.Hostname))
	}

	startTime := time.Now()
	printGhostCMD := base.RenderCommandForLog(ghostBinary, ghostArgs)
	log(fmt.Sprintf("执行gh-ost命令：%s", printGhostCMD))
	// 执行ghost命令
	elog, eerr := e.ExecuteCommand(ghostBinary, ghostArgs)
	for _, l := range elog {
		log(l)
	}
	if eerr != nil {
		log(fmt.Sprintf("gh-ost命令执行失败，错误：%s", eerr.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: eerr}
	}
	log("gh-ost命令执行成功")
	endTime := time.Now()
	executeCostTime := utils.HumanfriendlyTimeUnit(endTime.Sub(startTime))

	// 返回数据
	data.ExecuteLog = logger.String()
	data.ExecuteCostTime = executeCostTime
	return
}

// indexKeyTypeToConstraintType 将 CREATE INDEX 的索引类型映射为
// ALTER TABLE ADD 约束类型（CREATE INDEX 本质是 ADD INDEX 的语法糖）。
// SPATIAL/VECTOR 显式拒绝而非降级映射：
//   - SPATIAL：parser 无对应的 Spatial 约束类型，降级 FULLTEXT 属语义污染；
//   - VECTOR：TiDB 特性，gh-ost 路径仅服务 MySQL，原生 Online DDL 路径
//     不支持该语句类型，如需支持属后续扩展。
func indexKeyTypeToConstraintType(kt ast.IndexKeyType) (ast.ConstraintType, error) {
	switch kt {
	case ast.IndexKeyTypeUnique:
		return ast.ConstraintUniq, nil
	case ast.IndexKeyTypeSpatial:
		return 0, errors.New("SPATIAL 索引不支持通过 gh-ost 变更，请手动处理")
	case ast.IndexKeyTypeVector:
		return 0, errors.New("VECTOR 索引不支持通过 gh-ost 变更（TiDB 特性，gh-ost 路径仅服务 MySQL；如需支持属后续扩展），请手动处理")
	default:
		return ast.ConstraintIndex, nil
	}
}

// restoreRewrittenAlter 将改写生成的 ALTER TABLE AST 还原为 SQL 文本。
// 统一大写关键字、单引号字符串、反引号标识符；ExecuteDDLWithGhost 内部
// 会剥离反引号并按 ALTER TABLE 表名后的子句构造 gh-ost --alter 参数。
func restoreRewrittenAlter(alter *ast.AlterTableStmt) (string, error) {
	buf := new(bytes.Buffer)
	ctx := format.NewRestoreCtx(format.DefaultRestoreFlags|format.RestoreSpacesAroundBinaryOperation, buf)
	if err := alter.Restore(ctx); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// rewriteToAlter 将 CREATE INDEX / DROP INDEX / RENAME TABLE 语句改写为等价的
// ALTER TABLE 语句，使其可路由 gh-ost 执行（gh-ost 仅接受 ALTER TABLE 形态）：
//
//	CREATE INDEX idx ON tbl (col)   →  ALTER TABLE tbl ADD INDEX idx (col)
//	DROP INDEX idx ON tbl           →  ALTER TABLE tbl DROP INDEX idx
//	RENAME TABLE a TO b             →  ALTER TABLE a RENAME TO b
//
// 边界与语义差异：
//   - SPATIAL / VECTOR 索引显式拒绝，不做改写（见 indexKeyTypeToConstraintType）；
//   - DROP INDEX IF EXISTS 剥离 IF EXISTS 子句（MySQL 的 ALTER TABLE 不支持该
//     语法）：索引不存在时原语句静默跳过、改写后执行将响亮报错，可追溯；
//   - 多表重命名（gh-ost 为单表任务）显式拒绝。
//
// 改写基于 TiDB parser AST 重建语句，天然容忍多行/大小写/多余空白；
// 解析失败、类型不匹配等场景返回明确错误，不做改写。
// 改写为纯文本变换，不执行任何 SQL。
func rewriteToAlter(sqlType, sql string) (string, error) {
	stmt, err := parser.NewParseOneStmt(sql, "", "")
	if err != nil {
		return "", fmt.Errorf("SQL解析失败，无法改写为ALTER TABLE语句：%s", err.Error())
	}

	var alter *ast.AlterTableStmt
	switch sqlType {
	case "CreateIndex":
		s, ok := stmt.(*ast.CreateIndexStmt)
		if !ok {
			return "", fmt.Errorf("SQL类型 %s 与实际语句不匹配，无法改写为ALTER TABLE语句", sqlType)
		}
		constraintTp, terr := indexKeyTypeToConstraintType(s.KeyType)
		if terr != nil {
			return "", terr
		}
		alter = &ast.AlterTableStmt{
			Table: s.Table,
			Specs: []*ast.AlterTableSpec{{
				Tp: ast.AlterTableAddConstraint,
				Constraint: &ast.Constraint{
					Tp:     constraintTp,
					Name:   s.IndexName,
					Keys:   s.IndexPartSpecifications,
					Option: s.IndexOption,
				},
			}},
		}
	case "DropIndex":
		s, ok := stmt.(*ast.DropIndexStmt)
		if !ok {
			return "", fmt.Errorf("SQL类型 %s 与实际语句不匹配，无法改写为ALTER TABLE语句", sqlType)
		}
		// 剥离 IF EXISTS：MySQL 的 ALTER TABLE 不支持 DROP INDEX IF EXISTS
		// （MariaDB/TiDB 语法）。语义差异：索引不存在时原语句静默跳过、
		// 改写后执行将响亮报错（可追溯）。
		alter = &ast.AlterTableStmt{
			Table: s.Table,
			Specs: []*ast.AlterTableSpec{{
				Tp:   ast.AlterTableDropIndex,
				Name: s.IndexName,
			}},
		}
	case "RenameTable":
		s, ok := stmt.(*ast.RenameTableStmt)
		if !ok {
			return "", fmt.Errorf("SQL类型 %s 与实际语句不匹配，无法改写为ALTER TABLE语句", sqlType)
		}
		if len(s.TableToTables) != 1 || s.TableToTables[0].OldTable == nil || s.TableToTables[0].NewTable == nil {
			return "", errors.New("暂不支持改写包含多个表重命名的RENAME TABLE语句为ALTER TABLE，请拆分为单表重命名语句")
		}
		alter = &ast.AlterTableStmt{
			Table: s.TableToTables[0].OldTable,
			Specs: []*ast.AlterTableSpec{{
				Tp:       ast.AlterTableRenameTable,
				NewTable: s.TableToTables[0].NewTable,
			}},
		}
	default:
		return "", fmt.Errorf("SQL类型 %s 不支持改写为ALTER TABLE语句", sqlType)
	}

	rewritten, err := restoreRewrittenAlter(alter)
	if err != nil {
		return "", fmt.Errorf("ALTER TABLE语句生成失败：%s", err.Error())
	}
	// TiDB AST 对表重命名的还原形式为 "RENAME AS"，统一为语义等价的
	// "RENAME TO"（MySQL 中 ALTER TABLE ... RENAME [TO|AS] 等价）
	if sqlType == "RenameTable" {
		rewritten = strings.Replace(rewritten, "RENAME AS", "RENAME TO", 1)
	}
	return rewritten, nil
}

func (e *ExecuteMySQLDDL) Run() (data base.ReturnData, err error) {
	// Create/Drop/Truncate/Rename/Alter
	sqlType, err := parser.GetSqlStatement(e.SQL)
	if err != nil {
		return
	}

	// online/ghost 执行入口以参数注入（seam），便于路由层测试；
	// 生产调用传入自身方法，行为不变。
	return e.route(sqlType, e.ExecuteOnlineDDL, e.ExecuteDDLWithGhost)
}

// route 按 SQL 类型分发执行路径：
//   - CreateDatabase/CreateTable/CreateView/DropTable/TruncateTable：直接执行
//     （gh-ost 不适用非 ALTER 语句——gh-ost 要求 --alter 为 ALTER TABLE 子句形态，
//     CREATE/DROP/TRUNCATE 等语句无表结构变更子句，走原生 Online DDL）
//   - CreateIndex/DropIndex/RenameTable：改写为等价 ALTER TABLE 语句后路由 gh-ost
//   - AlterTable：直接路由 gh-ost
//   - DropDatabase：拒绝执行
func (e *ExecuteMySQLDDL) route(sqlType string, online func() (base.ReturnData, error), ghost func(string) (base.ReturnData, error)) (data base.ReturnData, err error) {
	switch sqlType {
	case "CreateDatabase", "CreateTable", "CreateView":
		return online()
	case "DropTable":
		return online()
	case "TruncateTable":
		return online()
	case "CreateIndex", "DropIndex", "RenameTable":
		// RENAME TABLE 改写为 ALTER TABLE ... RENAME TO 后路由 gh-ost：
		// gh-ost 对 --alter 含 RENAME 的支持取决于 gh-ost 版本，
		// 生产验证列入部署清单；执行失败会响亮报错，可追溯。
		rewritten, rerr := rewriteToAlter(sqlType, e.SQL)
		if rerr != nil {
			return data, rerr
		}
		return ghost(rewritten)
	case "DropDatabase":
		return data, errors.New("【风险】禁止执行drop database操作")
	case "AlterTable":
		return ghost(e.SQL)
	default:
		return data, fmt.Errorf("当前SQL未匹配到规则，执行失败，SQL类型为：%s", sqlType)
	}
}
