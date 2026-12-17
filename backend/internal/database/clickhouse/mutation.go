// mutation.go 提供工单执行链路使用的 ClickHouse mutation 辅助函数：
// mutation 类语句识别、ALTER TABLE 目标表提取、system.mutations 跟踪查询构造。
//
// ClickHouse 的 ALTER TABLE ... DELETE/UPDATE/MATERIALIZE（及 DROP/DETACH PARTITION）
// 实质是异步 mutation：语句提交后立即返回，后台执行，状态记录在 system.mutations。
// 工单链路据此在执行后轮询跟踪；本文件只负责"SQL → 跟踪查询"的构造，轮询逻辑
// 在 internal/orders/api/clickhouse。
package clickhouse

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// alterTablePrefixRe 匹配 ALTER TABLE [IF EXISTS] 前缀（大小写不敏感、跨行）。
var alterTablePrefixRe = regexp.MustCompile(`(?is)^\s*ALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?`)

// mutationActionNameRe 匹配 mutation 动作关键字（大小写不敏感）。
// 说明：仅识别常见 mutation 类（DELETE/UPDATE/MATERIALIZE、DROP/DETACH PARTITION）；
// ALTER ADD/MODIFY COLUMN 等元数据类 ALTER 由服务端同步完成，不按 mutation 跟踪
// （DDL 执行路径另有按表兜底跟踪，见 orders/api/clickhouse）。
// 已知边界：轻量删除 `DELETE FROM t WHERE ...`（CH 22.8+，底层同为异步 mutation）
// 未纳入识别与跟踪，工单 DML 对其按同步语句处理——如需覆盖需另行扩展。
var mutationActionNameRe = regexp.MustCompile(`(?is)^\s*(DELETE|UPDATE|MATERIALIZE)\b|^\s*(DROP|DETACH)\s+PARTITION\b`)

// dropDatabaseRe 匹配 DROP DATABASE/SCHEMA（风险守卫，与 tidb 执行器对齐）。
var dropDatabaseRe = regexp.MustCompile(`(?is)^\s*DROP\s+(?:DATABASE|SCHEMA)\b`)

// 词法识别说明：以上 ALTER TABLE 前缀 / mutation 动作 / DROP DATABASE 三套正则
// 均为词法匹配，所有公开入口（IsMutationSQL/ExtractAlterTable/MutationActionOf/
// IsDropDatabaseSQL/CheckDropDatabaseGuard）一律先经 StripComments 剥离注释再匹配，
// 防 `/*x*/ ALTER TABLE t DELETE ...`、`DROP/*x*/DATABASE` 等注释混淆逃逸。

// IsMutationSQL 判断 SQL 是否属于 mutation 类（ALTER TABLE ... DELETE/UPDATE/
// MATERIALIZE/DROP PARTITION/DETACH PARTITION）。此类语句提交后异步执行，
// 需通过 system.mutations 跟踪完成状态。
func IsMutationSQL(sql string) bool {
	rest, ok := cutAfterAlterTable(StripComments(sql))
	if !ok {
		return false
	}
	return mutationActionName(rest) != ""
}

// IsDropDatabaseSQL 判断 SQL 是否为 DROP DATABASE/SCHEMA。
// 先做引号态感知的注释剥离再匹配，防 `/*x*/ DROP DATABASE db1`、
// `DROP/*x*/DATABASE` 等注释混淆绕过（执行侧守卫为防线性质，见
// CheckDropDatabaseGuard——CH 工单审核在提交链路被豁免，此处是最后一道）。
func IsDropDatabaseSQL(sql string) bool {
	return dropDatabaseRe.MatchString(StripComments(sql))
}

// CheckDropDatabaseGuard DROP DATABASE/SCHEMA 执行侧风险守卫（防线性质：
// CH 工单审核在提交链路被豁免，tidb 侧同类守卫是 AST 定型、天然免疫注释混淆，
// CH 侧为词法防线，故先剥离注释再匹配）。返回：
//   - 直接命中 → 错误"【风险】禁止执行drop database操作"；
//   - 剥离注释后命中（注释混淆形态）→ 错误"检测到注释混淆，拒绝执行"；
//   - 未命中 → nil，放行。
func CheckDropDatabaseGuard(sql string) error {
	if !dropDatabaseRe.MatchString(StripComments(sql)) {
		return nil
	}
	if dropDatabaseRe.MatchString(sql) {
		return errors.New("【风险】禁止执行drop database操作")
	}
	return errors.New("检测到注释混淆，拒绝执行")
}

// MutationActionOf 从 ALTER TABLE 语句提取 mutation 动作关键字
// （"DELETE"/"UPDATE"/"MATERIALIZE"/"DROP PARTITION"/"DETACH PARTITION"，
// 非 ALTER TABLE 或无法识别返回空串）。用于 mutation 失败归因比对。
func MutationActionOf(sql string) string {
	rest, ok := cutAfterAlterTable(StripComments(sql))
	if !ok {
		return ""
	}
	return mutationActionName(rest)
}

// MutationCommandAction 从 system.mutations.command 文本提取动作关键字
// （command 形如 "DELETE FROM t WHERE ..."，即不含 ALTER TABLE 前缀的动作文本）。
func MutationCommandAction(command string) string {
	return mutationActionName(command)
}

// mutationActionName 匹配文本起始的 mutation 动作关键字。
func mutationActionName(s string) string {
	m := mutationActionNameRe.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	if m[1] != "" {
		return m[1]
	}
	return m[2] + " PARTITION"
}

// ExtractAlterTable 从 ALTER TABLE 语句中提取目标库与表名（先剥离注释再匹配）。
// 支持 `db`.`tbl`、"db".tbl、db.tbl 及仅表名（库为空，由调用方用当前库兜底）。
// 反引号/双引号整体剥除；标识符内含引号或点号的写法不受支持（已知限制）。
// 返回 ok=false 表示非 ALTER TABLE 语句或未解析到表名。
func ExtractAlterTable(sql string) (db, table string, ok bool) {
	rest, ok := cutAlterTablePrefix(StripComments(sql))
	if !ok {
		return "", "", false
	}
	end := strings.IndexAny(rest, " \t\r\n(;")
	if end <= 0 {
		return "", "", false
	}
	token := strings.NewReplacer("`", "", `"`, "").Replace(rest[:end])
	if token == "" {
		return "", "", false
	}
	if i := strings.Index(token, "."); i >= 0 {
		return token[:i], token[i+1:], true
	}
	return "", token, true
}

// QuoteCHString 将值转义为 ClickHouse 字符串字面量（单引号与反斜杠转义）。
func QuoteCHString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

// StripComments 剥离 SQL 中的注释，每段注释以单个空格占位（保证相邻 token
// 边界：DROP/*x*/DATABASE → "DROP DATABASE"）。
// 支持 ClickHouse 注释形态：`--` 行注释、`#!` 与 `#` 行注释（legacy）、
// `/* */` 块注释（不嵌套）；单引号字符串（含 \ 转义与 ” 转义）、反引号/
// 双引号标识符内部的注释样文本原样保留。
func StripComments(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	i, n := 0, len(sql)
	for i < n {
		c := sql[i]
		switch {
		case c == '\'' || c == '`' || c == '"':
			// 引号段整体原样拷贝（字符串内 \ 转义、'' 转义）
			quote := c
			b.WriteByte(c)
			i++
			for i < n {
				ch := sql[i]
				b.WriteByte(ch)
				if quote == '\'' && ch == '\\' && i+1 < n {
					b.WriteByte(sql[i+1])
					i += 2
					continue
				}
				i++
				if ch == quote {
					if quote == '\'' && i < n && sql[i] == '\'' { // '' 转义
						b.WriteByte('\'')
						i++
						continue
					}
					break
				}
			}
		case c == '/' && i+1 < n && sql[i+1] == '*':
			i += 2
			for i < n && !(sql[i] == '*' && i+1 < n && sql[i+1] == '/') {
				i++
			}
			if i < n {
				i += 2
			}
			b.WriteByte(' ')
		case c == '-' && i+1 < n && sql[i+1] == '-':
			i += 2
			for i < n && sql[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
		case c == '#':
			i++ // # 与 #! 行注释
			for i < n && sql[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// BuildLatestMutationQuery 构造"目标表最新一条 mutation"查询（含刚提交的），
// 执行器在提交后用它获取 mutation 标识。db 为空时使用 currentDatabase()。
func BuildLatestMutationQuery(db, table string) string {
	return fmt.Sprintf(
		"SELECT mutation_id, command, is_done, latest_fail_reason "+
			"FROM system.mutations WHERE %s AND table = %s "+
			"ORDER BY create_time DESC, mutation_id DESC LIMIT 1",
		buildDatabaseFilter(db), QuoteCHString(table),
	)
}

// BuildMutationStatusByIDQuery 按 mutation_id 构造单条 mutation 状态跟踪查询
// （mutation_id 全局唯一，无需库表过滤；表名未解析到时也可使用）。
// 返回列：is_done、latest_fail_reason。
func BuildMutationStatusByIDQuery(mutationID string) string {
	return fmt.Sprintf(
		"SELECT is_done, latest_fail_reason FROM system.mutations "+
			"WHERE mutation_id = %s",
		QuoteCHString(mutationID),
	)
}

// BuildPendingMutationQuery 构造"目标表未完成 mutation 数量"查询（兜底跟踪：
// 未取到 mutation_id 时按表轮询，数量归零即全部完成）。
// db 为空时使用 currentDatabase()。
func BuildPendingMutationQuery(db, table string) string {
	return fmt.Sprintf(
		"SELECT count() FROM system.mutations "+
			"WHERE %s AND table = %s AND NOT is_done",
		buildDatabaseFilter(db), QuoteCHString(table),
	)
}

// buildDatabaseFilter db 非空时生成 database = 'db' 过滤，空时回退 currentDatabase()。
func buildDatabaseFilter(db string) string {
	if db == "" {
		return "database = currentDatabase()"
	}
	return "database = " + QuoteCHString(db)
}

// cutAfterAlterTable 剥除 "ALTER TABLE [IF EXISTS] <表名>" 前缀，返回表名之后的
// 剩余部分；非 ALTER TABLE 或未解析到表名返回 ok=false。
func cutAfterAlterTable(sql string) (string, bool) {
	rest, ok := cutAlterTablePrefix(sql)
	if !ok {
		return "", false
	}
	end := strings.IndexAny(rest, " \t\r\n(;")
	if end <= 0 {
		return "", false
	}
	return rest[end:], true
}

// cutAlterTablePrefix 剥除 "ALTER TABLE [IF EXISTS] " 前缀；非 ALTER TABLE 返回 ok=false。
func cutAlterTablePrefix(sql string) (string, bool) {
	loc := alterTablePrefixRe.FindStringIndex(sql)
	if loc == nil {
		return "", false
	}
	return sql[loc[1]:], true
}
