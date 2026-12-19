package mysql

import (
	"regexp"
	"strings"
	"testing"

	"github.com/keepsty/go_rds/internal/orders/api/base"
	"github.com/keepsty/go_rds/pkg/parser"
)

// ---------- rewriteToAlter 改写矩阵 ----------

// TestRewriteToAlter 验证 CREATE INDEX / DROP INDEX / RENAME TABLE 到等价
// ALTER TABLE 语句的改写：多行、大小写、多余空白、多列/带长度/表达式索引、
// 索引选项、UNIQUE 等输入形态。
// SPATIAL/VECTOR 拒绝改写、DROP INDEX IF EXISTS 剥离子句见各自独立用例。
func TestRewriteToAlter(t *testing.T) {
	cases := []struct {
		name    string
		sqlType string
		sql     string
		want    string
	}{
		// CREATE INDEX 基础形态
		{"create index basic", "CreateIndex",
			"CREATE INDEX idx_name ON t_user (name)",
			"ALTER TABLE `t_user` ADD INDEX `idx_name`(`name`)"},
		// 多列索引
		{"create index multi-column", "CreateIndex",
			"CREATE INDEX idx_multi ON t_user (a, b, c)",
			"ALTER TABLE `t_user` ADD INDEX `idx_multi`(`a`, `b`, `c`)"},
		// 前缀长度索引
		{"create index prefix length", "CreateIndex",
			"CREATE INDEX idx_prefix ON t_user (name(10), addr(20))",
			"ALTER TABLE `t_user` ADD INDEX `idx_prefix`(`name`(10), `addr`(20))"},
		// 多行 + 大小写 + 多余空白（AST 重建天然容忍）
		{"create index multiline", "CreateIndex",
			"create index\n  `idx_name`\n  ON `t_user` ( `name` )",
			"ALTER TABLE `t_user` ADD INDEX `idx_name`(`name`)"},
		{"create index extra spaces", "CreateIndex",
			"  CREATE   INDEX   idx_x   ON   t   (  col1 ,  col2  )  ",
			"ALTER TABLE `t` ADD INDEX `idx_x`(`col1`, `col2`)"},
		// UNIQUE INDEX
		{"create unique index", "CreateIndex",
			"CREATE UNIQUE INDEX uq_email ON t_user (email)",
			"ALTER TABLE `t_user` ADD UNIQUE `uq_email`(`email`)"},
		// 带索引选项
		{"create index with option", "CreateIndex",
			"CREATE INDEX idx_opt ON t_user (c) USING BTREE",
			"ALTER TABLE `t_user` ADD INDEX `idx_opt`(`c`) USING BTREE"},
		// 表达式（函数）索引
		{"create index expression", "CreateIndex",
			"CREATE INDEX idx_expr ON t_user ((lower(name)))",
			"ALTER TABLE `t_user` ADD INDEX `idx_expr`((LOWER(`name`)))"},
		// DROP INDEX 基础形态
		{"drop index basic", "DropIndex",
			"DROP INDEX idx_name ON t_user",
			"ALTER TABLE `t_user` DROP INDEX `idx_name`"},
		{"drop index multiline lowercase", "DropIndex",
			"drop index\n idx_old\n on t_old",
			"ALTER TABLE `t_old` DROP INDEX `idx_old`"},
		// RENAME TABLE 基础形态
		{"rename table basic", "RenameTable",
			"RENAME TABLE t_a TO t_b",
			"ALTER TABLE `t_a` RENAME TO `t_b`"},
		{"rename table multiline", "RenameTable",
			"rename\n table\n  t_a\n to\n  t_b",
			"ALTER TABLE `t_a` RENAME TO `t_b`"},
		// 库名限定表名
		{"rename table qualified", "RenameTable",
			"RENAME TABLE db1.t_a TO db1.t_b",
			"ALTER TABLE `db1`.`t_a` RENAME TO `db1`.`t_b`"},
	}

	for _, c := range cases {
		got, err := rewriteToAlter(c.sqlType, c.sql)
		if err != nil {
			t.Errorf("%s: rewriteToAlter(%q) error = %v, want nil", c.name, c.sql, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s: rewriteToAlter(%q) = %q, want %q", c.name, c.sql, got, c.want)
		}
	}
}

// TestRewriteToAlterDropsIfExists DROP INDEX IF EXISTS 改写时剥离 IF EXISTS 子句
// （MySQL 的 ALTER TABLE 不支持该语法）：语义差异为索引不存在时原语句静默跳过、
// 改写后执行将响亮报错（可追溯）。
func TestRewriteToAlterDropsIfExists(t *testing.T) {
	got, err := rewriteToAlter("DropIndex", "DROP INDEX IF EXISTS idx_name ON t_user")
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if strings.Contains(strings.ToUpper(got), "IF EXISTS") {
		t.Errorf("rewritten sql should not contain IF EXISTS: %q", got)
	}
	want := "ALTER TABLE `t_user` DROP INDEX `idx_name`"
	if got != want {
		t.Errorf("rewriteToAlter = %q, want %q", got, want)
	}
}

// TestRewriteToAlterErrors 解析失败/类型不匹配/多表重命名/SPATIAL/VECTOR →
// 明确错误，不做改写。
func TestRewriteToAlterErrors(t *testing.T) {
	cases := []struct {
		name    string
		sqlType string
		sql     string
	}{
		// SQL 解析失败
		{"syntax error", "CreateIndex", "CREATE INDEX idx ON"},
		{"empty sql", "DropIndex", ""},
		{"garbage", "RenameTable", "NOT A VALID SQL AT ALL"},
		// 语句类型与 sqlType 不匹配（防止错位改写）
		{"type mismatch createindex vs drop", "CreateIndex", "DROP TABLE t"},
		{"type mismatch droptable vs createindex", "DropIndex", "CREATE INDEX idx ON t (c)"},
		{"type mismatch select", "RenameTable", "SELECT 1"},
		// 多表重命名：gh-ost 为单表任务，无法覆盖
		{"multi rename", "RenameTable", "RENAME TABLE a TO b, c TO d"},
		// SPATIAL 索引：parser 无对应 Spatial 约束类型，降级 FULLTEXT 属语义污染 → 拒绝
		{"spatial index", "CreateIndex", "CREATE SPATIAL INDEX sp_idx ON t (geo)"},
		// VECTOR 索引：TiDB 特性，gh-ost 路径仅服务 MySQL → 拒绝
		{"vector index", "CreateIndex", "CREATE VECTOR INDEX vec_idx ON t (embedding)"},
	}

	for _, c := range cases {
		got, err := rewriteToAlter(c.sqlType, c.sql)
		if err == nil {
			t.Errorf("%s: rewriteToAlter(%q) = %q, want error", c.name, c.sql, got)
		}
		if got != "" {
			t.Errorf("%s: rewriteToAlter(%q) should not return sql on error, got %q", c.name, c.sql, got)
		}
	}
}

// ---------- 改写结果与 ExecuteDDLWithGhost 契约 ----------

// ghostAlterRegex 与 ExecuteDDLWithGhost 内部的 gh-ost 正则保持一致（契约镜像，
// 防止改写产出偏离 gh-ost 可接受的 ALTER TABLE 形态）。若执行器内部正则变更，
// 此处需同步更新。
var ghostAlterRegex = regexp.MustCompile(
	`(?i)^ALTER(\s+)TABLE(\s+)([\S]*)(\s+)(ADD|CHANGE|RENAME|MODIFY|DROP|ENGINE|CONVERT)(\s*)([\S\s]*)`)

// TestRewrittenSQLCompatibleWithGhost 改写结果必须：
// 1) 通过 GetTableNameFromAlterStatement 提取原表名（供 gh-ost --table）；
// 2) 匹配 ExecuteDDLWithGhost 的 ALTER TABLE 正则（供 gh-ost --alter 构造）。
func TestRewrittenSQLCompatibleWithGhost(t *testing.T) {
	sqls := []string{
		"CREATE INDEX idx_name ON t_user (name)",
		"CREATE UNIQUE INDEX uq ON t_user (email(16))",
		"create\n index\n  idx_m\n on\n t_m ( a , b(10) )",
		"DROP INDEX idx_name ON t_user",
		"drop index idx_old on t_old",
		"RENAME TABLE t_a TO t_b",
		"rename table db1.t_a to t_b",
	}
	for _, sql := range sqls {
		sqlType, terr := parser.GetSqlStatement(sql)
		if terr != nil {
			t.Fatalf("GetSqlStatement(%q) error = %v", sql, terr)
		}
		rewritten, err := rewriteToAlter(sqlType, sql)
		if err != nil {
			t.Fatalf("rewriteToAlter(%q) error = %v", sql, err)
		}

		tableName, terr := parser.GetTableNameFromAlterStatement(rewritten)
		if terr != nil {
			t.Errorf("GetTableNameFromAlterStatement(%q) error = %v", rewritten, terr)
		}
		if tableName == "" {
			t.Errorf("GetTableNameFromAlterStatement(%q) = empty table name", rewritten)
		}

		if !ghostAlterRegex.MatchString(rewritten) {
			t.Errorf("rewritten sql %q does not match ghost alter regex", rewritten)
		}
	}
}

// ---------- Run 路由（seam 注入 spy） ----------

// routeSpies 记录 route 分发时 ghost/online 收到的 SQL。
type routeSpies struct {
	ghostSQL  []string
	onlineSQL []string
	ghostRet  base.ReturnData
	onlineRet base.ReturnData
}

func (s *routeSpies) ghost(sql string) (base.ReturnData, error) {
	s.ghostSQL = append(s.ghostSQL, sql)
	return s.ghostRet, nil
}

func (s *routeSpies) online() (base.ReturnData, error) {
	s.onlineSQL = append(s.onlineSQL, "")
	return s.onlineRet, nil
}

func newRouteExecutor(sqlText string) *ExecuteMySQLDDL {
	return &ExecuteMySQLDDL{DBConfig: &base.DBConfig{
		SQL:     sqlText,
		OrderID: "order-1",
		TaskID:  "task-1",
	}}
}

// sqlTypeOrFatal 获取语句 SQL 类型，失败时终止测试。
func sqlTypeOrFatal(t *testing.T, sql string) string {
	t.Helper()
	sqlType, err := parser.GetSqlStatement(sql)
	if err != nil {
		t.Fatalf("GetSqlStatement(%q) error = %v", sql, err)
	}
	return sqlType
}

// TestRouteRewriteableTypesToGhost CreateIndex/DropIndex/RenameTable 必须改写后
// 路由 gh-ost（ghost 收到改写后的 ALTER TABLE 语句，online 不被调用）。
func TestRouteRewriteableTypesToGhost(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want string
	}{
		{"create index", "CREATE INDEX idx_name ON t_user (name)",
			"ALTER TABLE `t_user` ADD INDEX `idx_name`(`name`)"},
		{"drop index", "DROP INDEX idx_name ON t_user",
			"ALTER TABLE `t_user` DROP INDEX `idx_name`"},
		{"rename table", "RENAME TABLE t_a TO t_b",
			"ALTER TABLE `t_a` RENAME TO `t_b`"},
	}
	for _, c := range cases {
		e := newRouteExecutor(c.sql)
		spies := &routeSpies{}
		_, err := e.route(sqlTypeOrFatal(t, c.sql), spies.online, spies.ghost)
		if err != nil {
			t.Errorf("%s: route error = %v, want nil", c.name, err)
		}
		if len(spies.ghostSQL) != 1 {
			t.Errorf("%s: ghost called %d times, want 1", c.name, len(spies.ghostSQL))
		} else if spies.ghostSQL[0] != c.want {
			t.Errorf("%s: ghost sql = %q, want %q", c.name, spies.ghostSQL[0], c.want)
		}
		if len(spies.onlineSQL) != 0 {
			t.Errorf("%s: online should not be called, got %d calls", c.name, len(spies.onlineSQL))
		}
	}
}

// TestRouteAlterTablePassthrough ALTER TABLE 直传 gh-ost，不改写。
func TestRouteAlterTablePassthrough(t *testing.T) {
	sqlText := "ALTER TABLE t_user ADD COLUMN c1 INT"
	e := newRouteExecutor(sqlText)
	spies := &routeSpies{}
	if _, err := e.route(sqlTypeOrFatal(t, sqlText), spies.online, spies.ghost); err != nil {
		t.Fatalf("route error = %v, want nil", err)
	}
	if len(spies.ghostSQL) != 1 || spies.ghostSQL[0] != sqlText {
		t.Errorf("ghost sql = %v, want passthrough %q", spies.ghostSQL, sqlText)
	}
	if len(spies.onlineSQL) != 0 {
		t.Errorf("online should not be called, got %d calls", len(spies.onlineSQL))
	}
}

// TestRouteOnlineDDLTypes CreateTable/DropTable/TruncateTable/CreateDatabase/CreateView
// 走 ExecuteOnlineDDL（gh-ost 不适用非 ALTER 语句），ghost 不被调用。
func TestRouteOnlineDDLTypes(t *testing.T) {
	cases := []struct {
		name string
		sql  string
	}{
		{"create table", "CREATE TABLE t_new (id INT PRIMARY KEY)"},
		{"drop table", "DROP TABLE t_old"},
		{"truncate table", "TRUNCATE TABLE t_log"},
		{"create database", "CREATE DATABASE db_x"},
		{"create view", "CREATE VIEW v1 AS SELECT 1"},
	}
	for _, c := range cases {
		e := newRouteExecutor(c.sql)
		spies := &routeSpies{}
		if _, err := e.route(sqlTypeOrFatal(t, c.sql), spies.online, spies.ghost); err != nil {
			t.Errorf("%s: route error = %v, want nil", c.name, err)
		}
		if len(spies.onlineSQL) != 1 {
			t.Errorf("%s: online called %d times, want 1", c.name, len(spies.onlineSQL))
		}
		if len(spies.ghostSQL) != 0 {
			t.Errorf("%s: ghost should not be called, got sql %v", c.name, spies.ghostSQL)
		}
	}
}

// TestRouteRejectedTypes DropDatabase 拒绝；未匹配类型报错；改写失败不触达 gh-ost。
func TestRouteRejectedTypes(t *testing.T) {
	// DropDatabase
	e := newRouteExecutor("DROP DATABASE db_x")
	spies := &routeSpies{}
	if _, err := e.route(sqlTypeOrFatal(t, "DROP DATABASE db_x"), spies.online, spies.ghost); err == nil {
		t.Errorf("DropDatabase should be rejected")
	}
	if len(spies.ghostSQL)+len(spies.onlineSQL) != 0 {
		t.Errorf("DropDatabase should not reach any executor")
	}

	// 未匹配类型
	if _, err := e.route("UnknownType", spies.online, spies.ghost); err == nil {
		t.Errorf("UnknownType should error")
	}

	// CreateIndex 路由但 SQL 实为 RENAME TABLE（类型错位）→ 改写失败，不触达 gh-ost
	e = newRouteExecutor("RENAME TABLE a TO b")
	spies = &routeSpies{}
	if _, err := e.route("CreateIndex", spies.online, spies.ghost); err == nil {
		t.Errorf("type-mismatched rewrite should error")
	}
	if len(spies.ghostSQL)+len(spies.onlineSQL) != 0 {
		t.Errorf("failed rewrite should not reach any executor")
	}

	// 多表重命名 → 改写失败，不触达 gh-ost
	e = newRouteExecutor("RENAME TABLE a TO b, c TO d")
	spies = &routeSpies{}
	if _, err := e.route(sqlTypeOrFatal(t, "RENAME TABLE a TO b, c TO d"), spies.online, spies.ghost); err == nil {
		t.Errorf("multi-rename should error")
	}
	if len(spies.ghostSQL)+len(spies.onlineSQL) != 0 {
		t.Errorf("failed rewrite should not reach any executor")
	}
}
