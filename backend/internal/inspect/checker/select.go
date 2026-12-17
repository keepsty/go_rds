package checker

import (
	"fmt"
	"strings"

	"github.com/keepsty/go_rds/internal/inspect/controllers"

	"github.com/pingcap/tidb/pkg/parser/ast"
)

// SELECT 风险检查器（C2，基于 TiDB parser AST，方言先行 MySQL/TiDB）。
//
// 替代 check.go 原"SELECT语句不允许审核"短路，规则编号 SEL-00X：
//
//	SEL-001  无 WHERE 边界的全表扫 SELECT（有 FROM 且无 WHERE）
//	         → WARN，RiskLevel 映射 L2（一般）
//	SEL-002  跨库访问：访问了非当前 Schema（AuditRequest.Schema）的库表
//	         → WARN，RiskLevel 映射 L2（一般）
//	SEL-003  系统库表访问（information_schema.* / mysql.*，名单常量起步）
//	         → ERROR，RiskLevel 映射 L3（高风险）
//	SEL-004  多语句/注释混淆绕过形态（可执行注释 /*!NNNN、非纯前导注释、
//	         多语句分片）→ ERROR，直接拒绝，RiskLevel 映射 L3 且 Pass=false
//
// 规则编号（RuleID）与修复建议（Advice）自此填充；现有 53 条规则的命中点
// 无独立编号，RuleID/Advice 留空属预期（见 entry.go mapReturnData 注释）。
//
// 解析复用：本检查器接收 check.go Run() 已由 SyntaxInspectService.parser()
// 解析出的 ast.StmtNode，不重复解析。
const (
	RuleIDSelectFullScan    = "SEL-001"
	RuleIDSelectCrossSchema = "SEL-002"
	RuleIDSelectSystemTable = "SEL-003"
	RuleIDSelectObfuscation = "SEL-004"
)

// selectSystemSchemas 系统库名单（可配置名单常量起步；后续如需按实例定制
// 可迁移至 InspectParams 配置化）。名单内的库表访问命中 SEL-003。
var selectSystemSchemas = map[string]struct{}{
	"information_schema": {},
	"mysql":              {},
}

// SelectStmt 检查 SELECT/UNION 语句风险（check.go Run 的 SelectStmt/
// SetOprStmt 分支入口；UNION 属 SELECT 族，同样做 SEL 风险检查）。
// 无命中时与其余语句检查器保持一致，注入"语句检查通过"INFO 提示。
func (s *Stmt) SelectStmt(stmt ast.StmtNode, fingerId string) ReturnData {
	var data ReturnData = ReturnData{FingerId: fingerId, Query: stmt.Text(), Type: "DML"}
	// 注释混淆检测使用原始请求 SQL（Audit.Query）：stmt.Text() 会保留语句
	// 内注释，但位于末尾分号之后的注释会被丢弃；原始 SQL 才是用户提交的
	// 完整文本，绕过形态必须基于它检测。多语句分片同样基于原始请求判定。
	hits := selectRiskChecks(stmt, s.Audit.Query, len(s.Audit.TiStmt), s.DBSchema)
	if len(hits) == 0 {
		data.Summary = append(data.Summary, controllers.SummaryItem{Level: LevelInfo, Message: "语句检查通过"})
		return data
	}
	data.Summary = append(data.Summary, hits...)
	return data
}

// selectRiskChecks SELECT/UNION 风险规则集（纯函数，便于单测直测）。
// AST 语义规则作用于 SELECT 单语句或 UNION 的每个 SELECT 分支（SetOprStmt
// 的 SelectStmts）。执行顺序：SEL-004（绕过形态，直接拒绝）→ SEL-003
// （系统库表，ERROR，短路返回）→ SEL-002（跨库访问）→ SEL-001（全表扫描）。
func selectRiskChecks(stmt ast.StmtNode, rawSQL string, stmtCount int, schema string) []controllers.SummaryItem {
	// SEL-004：多语句/注释混淆绕过形态，直接拒绝（Pass 必为 false）
	if stmtCount > 1 {
		return []controllers.SummaryItem{{
			Level:   controllers.LevelError,
			RuleID:  RuleIDSelectObfuscation,
			Message: fmt.Sprintf("请求包含%d条语句，SELECT与其他语句分片提交属于审核绕过形态，请单独提交", stmtCount),
			Advice:  "请移除多余语句，仅提交单条SELECT语句重新审核",
		}}
	}
	if hasObfuscationComment(rawSQL) {
		return []controllers.SummaryItem{{
			Level:   controllers.LevelError,
			RuleID:  RuleIDSelectObfuscation,
			Message: "SELECT语句包含可执行注释或非前导位置的注释，属于注释混淆绕过形态",
			Advice:  "请移除可执行注释（/*!...*/）及语句中部/尾部的注释（优化器hint /*+...*/ 除外），仅保留语句前的说明注释后重新审核",
		}}
	}

	// AST 语义规则：SELECT 单语句与 UNION 各分支共用同一规则集
	var sels []*ast.SelectStmt
	switch v := stmt.(type) {
	case *ast.SelectStmt:
		sels = []*ast.SelectStmt{v}
	case *ast.SetOprStmt:
		sels = selectStmtArms(v)
	default:
		return nil
	}

	var hits []controllers.SummaryItem
	for _, sel := range sels {
		// SEL-003：系统库表访问（ERROR，任一分支命中即短路返回）
		tables := collectTableNames(sel)
		if names, hit := systemTableNames(tables); hit {
			return append(hits, controllers.SummaryItem{
				Level:   controllers.LevelError,
				RuleID:  RuleIDSelectSystemTable,
				Message: fmt.Sprintf("SELECT语句访问了系统库表：%s，系统库结构与数据属平台管理范围", names),
				Advice:  "请勿直接查询系统库（information_schema/mysql）表；如需库表元数据请使用平台提供的元数据查询功能",
			})
		}

		// SEL-002：跨库访问非当前 Schema（WARN，可与 SEL-001 叠加）
		if names, hit := crossSchemaTableNames(tables, schema); hit {
			hits = append(hits, controllers.SummaryItem{
				Level:   controllers.LevelWarn,
				RuleID:  RuleIDSelectCrossSchema,
				Message: fmt.Sprintf("SELECT语句访问了非当前Schema（`%s`）的库表：%s", schema, names),
				Advice:  "跨库访问需确认权限与网络边界，请改用当前Schema内已授权的库表，或为目标库单独申请查询权限",
			})
		}

		// SEL-001：无 WHERE 边界的全表扫描（WARN）
		if sel.Where == nil && sel.From != nil {
			hits = append(hits, controllers.SummaryItem{
				Level:   controllers.LevelWarn,
				RuleID:  RuleIDSelectFullScan,
				Message: "SELECT语句未包含WHERE条件，将产生全表扫描",
				Advice:  "请为SELECT语句添加WHERE过滤条件以限定扫描范围，避免全表扫描带来的性能风险",
			})
		}
	}

	return hits
}

// selectStmtArms 展开 UNION（SetOprStmt）的全部 SELECT 分支（含括号嵌套
// UNION 递归展开）。
func selectStmtArms(stmt *ast.SetOprStmt) []*ast.SelectStmt {
	var sels []*ast.SelectStmt
	for _, s := range stmt.SelectList.Selects {
		switch v := s.(type) {
		case *ast.SelectStmt:
			sels = append(sels, v)
		case *ast.SetOprStmt:
			sels = append(sels, selectStmtArms(v)...)
		}
	}
	return sels
}

// tableNameCollector 收集语句中的全部表名节点（含 FROM/JOIN 与子查询）。
type tableNameCollector struct {
	tables []*ast.TableName
}

func (c *tableNameCollector) Enter(n ast.Node) (ast.Node, bool) {
	if tn, ok := n.(*ast.TableName); ok {
		c.tables = append(c.tables, tn)
	}
	return n, false // 不跳过子树，继续深入子查询
}

func (c *tableNameCollector) Leave(n ast.Node) (ast.Node, bool) {
	return n, true
}

// collectTableNames 遍历 SELECT 语句 AST 收集表名。
func collectTableNames(sel *ast.SelectStmt) []*ast.TableName {
	c := &tableNameCollector{}
	sel.Accept(c)
	return c.tables
}

// systemTableNames 返回命中系统库名单的表名（schema.table 逗号串）。
func systemTableNames(tables []*ast.TableName) (string, bool) {
	var names []string
	for _, tn := range tables {
		if _, ok := selectSystemSchemas[strings.ToLower(tn.Schema.O)]; ok {
			names = append(names, fmt.Sprintf("`%s`.`%s`", tn.Schema.O, tn.Name.O))
		}
	}
	return strings.Join(names, "、"), len(names) > 0
}

// crossSchemaTableNames 返回显式指定且不等于当前 Schema 的表名。
// Schema 比较大小写不敏感（MySQL 库名大小写行为随平台配置，从宽告警）。
func crossSchemaTableNames(tables []*ast.TableName, schema string) (string, bool) {
	var names []string
	for _, tn := range tables {
		if tn.Schema.O != "" && !strings.EqualFold(tn.Schema.O, schema) {
			names = append(names, fmt.Sprintf("`%s`.`%s`", tn.Schema.O, tn.Name.O))
		}
	}
	return strings.Join(names, "、"), len(names) > 0
}

// hasObfuscationComment 检测语句文本中的注释混淆形态（单遍联合词法状态机：
// 引号态/注释态/普通态按输入顺序自然切换——引号内不识别注释、注释内不识别
// 引号，避免注释内撇号污染引号态（如 /* don't worry */）或字符串内注释样
// 文本误报）：
//
//   - 可执行注释 /*!NNNN ...*/：可按版本条件改变语句语义，任何位置出现即命中；
//   - 优化器 hint（/*+ ...*/）之外的块注释/行注释出现在非纯前导位置（语句
//     首 token 之前的连续注释为纯前导，允许；出现在语句中部或尾部均视为混淆，
//     覆盖紧贴注释 select/*x*/1 与尾缀注释 select 1 /*x*/、select 1; -- x）。
//
// 字符串字面量（'...'/"..."，含反斜杠转义与成对转义 ”）与反引号标识符
// （含成对转义 “）整段跳过，其中的注释样文本不参与检测。
func hasObfuscationComment(rawSQL string) bool {
	seenCode := false
	for i := 0; i < len(rawSQL); i++ {
		ch := rawSQL[i]
		switch {
		case ch == '\'':
			// 单引号字符串态：跳过反斜杠转义对与成对转义 ''
			i++
			for i < len(rawSQL) {
				if rawSQL[i] == '\\' && i+1 < len(rawSQL) {
					i += 2
					continue
				}
				if rawSQL[i] == '\'' {
					if i+1 < len(rawSQL) && rawSQL[i+1] == '\'' {
						i += 2
						continue
					}
					break
				}
				i++
			}
		case ch == '"':
			// 双引号字符串态
			i++
			for i < len(rawSQL) {
				if rawSQL[i] == '\\' && i+1 < len(rawSQL) {
					i += 2
					continue
				}
				if rawSQL[i] == '"' {
					break
				}
				i++
			}
		case ch == '`':
			// 反引号标识符态：成对 `` 为转义反引号
			i++
			for i < len(rawSQL) {
				if rawSQL[i] == '`' {
					if i+1 < len(rawSQL) && rawSQL[i+1] == '`' {
						i += 2
						continue
					}
					break
				}
				i++
			}
		case strings.HasPrefix(rawSQL[i:], "/*!"):
			// 可执行注释：任何位置均为绕过形态
			return true
		case strings.HasPrefix(rawSQL[i:], "/*"):
			end := strings.Index(rawSQL[i+2:], "*/")
			if end < 0 {
				// 未闭合块注释，保守视为混淆
				return true
			}
			// 优化器 hint（/*+...*/）由 das 重写链与用户正常使用，放行
			isHint := i+2 < len(rawSQL) && rawSQL[i+2] == '+'
			if seenCode && !isHint {
				return true
			}
			i = i + 2 + end + 1 // 跳过整个注释体（循环自增补回 i++ 的 1）
		case strings.HasPrefix(rawSQL[i:], "-- "), strings.HasPrefix(rawSQL[i:], "--\t"),
			strings.HasPrefix(rawSQL[i:], "--\n"), strings.HasPrefix(rawSQL[i:], "--\r"):
			// 行注释态（MySQL 要求 -- 后跟空白才是注释），整段跳到行尾
			if seenCode {
				return true
			}
			if nl := strings.IndexByte(rawSQL[i:], '\n'); nl >= 0 {
				i += nl // 前导行注释：跳到行尾
			} else {
				return false
			}
		case ch == '#':
			// 行注释态，整段跳到行尾
			if seenCode {
				return true
			}
			if nl := strings.IndexByte(rawSQL[i:], '\n'); nl >= 0 {
				i += nl
			} else {
				return false
			}
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == ';':
			// 空白与语句分隔符不计为代码 token
		default:
			seenCode = true
		}
	}
	return false
}
