package clickhouse

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/keepsty/go_rds/internal/database"
)

// TestExecutorInterfaceAssertion 工单链路通过独立 Executor 接口断言使用执行能力：
// New() 返回值必须可断言为 Executor，且不进 Capabilities()。
func TestExecutorInterfaceAssertion(t *testing.T) {
	a := New()

	exec, ok := a.(Executor)
	assert.True(t, ok, "Adapter 必须实现 Executor 写执行扩展契约")
	assert.NotNil(t, exec)

	// 执行能力不进能力声明：das 只读边界不变
	caps := a.Capabilities()
	assert.NotContains(t, caps, database.CapDDL)
}

// TestExecuteUnreachableHost Execute 对不可达地址返回错误而非 panic，
// 错误前缀标识 execute 来源。
func TestExecuteUnreachableHost(t *testing.T) {
	a := New()
	exec := a.(Executor)
	cfg := database.ConnectionConfig{
		Host:    "127.0.0.1",
		Port:    1, // 保留端口，必然无监听
		User:    "test",
		Schema:  "default",
		Timeout: 300 * time.Millisecond,
	}

	_, err := exec.Execute(context.Background(), cfg, database.QueryRequest{SQL: "INSERT INTO t VALUES (1)"})
	assert.Error(t, err, "unreachable host must return error")
	assert.NotContains(t, err.Error(), "panic")
	assert.Contains(t, err.Error(), "clickhouse execute")
}

// TestIsMutationSQL mutation 类语句识别：DELETE/UPDATE/MATERIALIZE/DROP|DETACH PARTITION
// 为 mutation；元数据类 ALTER 与非 ALTER 语句不是。
func TestIsMutationSQL(t *testing.T) {
	mutations := []string{
		"ALTER TABLE t DELETE WHERE id = 1",
		"alter table db.tbl update status = 'x' where id > 0",
		"ALTER TABLE `t` MATERIALIZE INDEX idx_name",
		"ALTER TABLE t MATERIALIZE TTL",
		"ALTER TABLE t DROP PARTITION '2024-01-01'",
		"ALTER TABLE t DETACH PARTITION '2024-01-01'",
		"ALTER TABLE IF EXISTS t DELETE WHERE id = 1",
		"  alter  table  if  exists  `db`.`tbl`  delete  where  id = 1;",
		// 非行首带换行/注释空白的写法
		"\nALTER TABLE t UPDATE c1 = 1 WHERE id = 2",
		// 注释混淆形态：剥离注释后命中，不逃逸 mutation 跟踪
		"/*x*/ ALTER TABLE t DELETE WHERE id = 1",
		"ALTER/*x*/TABLE t UPDATE a = 1 WHERE 1",
		"-- note\nALTER TABLE t DELETE WHERE 1",
	}
	for _, sql := range mutations {
		assert.True(t, IsMutationSQL(sql), "应识别为 mutation：%s", sql)
	}

	nonMutations := []string{
		"INSERT INTO t VALUES (1)",
		"ALTER TABLE t ADD COLUMN c Int8",
		"ALTER TABLE t MODIFY COLUMN c String",
		"ALTER TABLE t DROP COLUMN c",     // 元数据类，非 mutation
		"ALTER TABLE t ADD INDEX idx (c)", // 元数据类
		"CREATE TABLE t (id UInt8) ENGINE = MergeTree() ORDER BY id",
		"DROP TABLE t",
		"SELECT 1",
		"ALTER TABLE t", // 无动作
		"",              // 空串
	}
	for _, sql := range nonMutations {
		assert.False(t, IsMutationSQL(sql), "不应识别为 mutation：%s", sql)
	}
}

// TestIsDropDatabaseSQL DROP DATABASE/SCHEMA 风险识别（注释剥离后匹配，
// 注释混淆形态同样命中）。
func TestIsDropDatabaseSQL(t *testing.T) {
	assert.True(t, IsDropDatabaseSQL("DROP DATABASE db1"))
	assert.True(t, IsDropDatabaseSQL("drop schema if exists db1"))
	assert.True(t, IsDropDatabaseSQL("\nDROP   DATABASE  `db1`"))
	// 注释混淆形态：剥离注释后命中
	assert.True(t, IsDropDatabaseSQL("/*x*/ DROP DATABASE db1"))
	assert.True(t, IsDropDatabaseSQL("DROP/*x*/DATABASE db1"))
	assert.True(t, IsDropDatabaseSQL("-- note\nDROP DATABASE db1"))
	assert.False(t, IsDropDatabaseSQL("DROP TABLE t"))
	assert.False(t, IsDropDatabaseSQL("CREATE DATABASE db1"))
	assert.False(t, IsDropDatabaseSQL("ALTER TABLE t DELETE WHERE 1"))
	// 字符串字面量中的注释/关键字样文本不参与匹配
	assert.False(t, IsDropDatabaseSQL("SELECT 'drop database x'"))
	assert.False(t, IsDropDatabaseSQL("SELECT 'a/*b*/c' AS c"))
}

// TestCheckDropDatabaseGuard DROP DATABASE 执行侧守卫：直接命中与注释混淆
// 形态分别返回可区分的错误，未命中放行。
func TestCheckDropDatabaseGuard(t *testing.T) {
	err := CheckDropDatabaseGuard("DROP DATABASE db1")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "【风险】禁止执行drop database操作")

	// 注释混淆形态：独立错误文案
	err = CheckDropDatabaseGuard("/*x*/ DROP DATABASE db1")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "检测到注释混淆，拒绝执行")

	err = CheckDropDatabaseGuard("DROP/*x*/DATABASE db1")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "检测到注释混淆，拒绝执行")

	err = CheckDropDatabaseGuard("-- note\nDROP DATABASE db1")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "检测到注释混淆，拒绝执行")

	// 放行
	assert.NoError(t, CheckDropDatabaseGuard("DROP TABLE t"))
	assert.NoError(t, CheckDropDatabaseGuard("ALTER TABLE t ADD COLUMN c Int8"))
	assert.NoError(t, CheckDropDatabaseGuard("SELECT 'drop database x'"))
}

// TestStripComments 注释剥离（引号态感知）：块/行注释以单空格占位，
// 字符串与标识符内部的注释样文本保留。
func TestStripComments(t *testing.T) {
	// 注释以单个空格占位（与相邻原字符叠加为多空格，正则 \s* 不受影响）
	assert.Equal(t, "  DROP DATABASE db1", StripComments("/*x*/ DROP DATABASE db1"))
	assert.Equal(t, "DROP DATABASE db1", StripComments("DROP/*x*/DATABASE db1"))
	assert.Equal(t, "SELECT 1  \n, 2", StripComments("SELECT 1 -- comment\n, 2"))
	assert.Equal(t, "SELECT 1  \n, 2", StripComments("SELECT 1 #comment\n, 2"))
	assert.Equal(t, "SELECT 1  \n, 2", StripComments("SELECT 1 #!comment\n, 2"))
	assert.Equal(t, " ", StripComments("/*a*/"))
	assert.Equal(t, " ", StripComments("/*未闭合"))
	// 字符串字面量保留（含 \ 转义与 '' 转义）
	assert.Equal(t, `SELECT 'a/*b*/c'`, StripComments(`SELECT 'a/*b*/c'`))
	assert.Equal(t, `SELECT 'a\'-- b'`, StripComments(`SELECT 'a\'-- b'`))
	assert.Equal(t, "SELECT 'it''s /*x*/ fine'", StripComments("SELECT 'it''s /*x*/ fine'"))
	// 反引号/双引号标识符保留
	assert.Equal(t, "SELECT `a/*b` FROM \"t/*c\"", StripComments("SELECT `a/*b` FROM \"t/*c\""))
}

// TestMutationActions 动作关键字提取（mutation 失败归因比对用）。
func TestMutationActions(t *testing.T) {
	assert.Equal(t, "DELETE", MutationActionOf("ALTER TABLE t DELETE WHERE 1"))
	assert.Equal(t, "UPDATE", MutationActionOf("ALTER TABLE db.t UPDATE a = 1 WHERE 1"))
	assert.Equal(t, "MATERIALIZE", MutationActionOf("ALTER TABLE t MATERIALIZE TTL"))
	assert.Equal(t, "DROP PARTITION", MutationActionOf("ALTER TABLE t DROP PARTITION 'p'"))
	assert.Equal(t, "DETACH PARTITION", MutationActionOf("ALTER TABLE IF EXISTS t DETACH PARTITION 'p'"))
	assert.Equal(t, "", MutationActionOf("ALTER TABLE t ADD COLUMN c Int8"))
	assert.Equal(t, "", MutationActionOf("INSERT INTO t VALUES (1)"))

	assert.Equal(t, "DELETE", MutationCommandAction("DELETE FROM t WHERE id = 1"))
	assert.Equal(t, "UPDATE", MutationCommandAction("UPDATE t SET a = 1 WHERE id = 1"))
	assert.Equal(t, "MATERIALIZE", MutationCommandAction("MATERIALIZE INDEX idx IN t"))
	assert.Equal(t, "", MutationCommandAction("ADD COLUMN c Int8"))
	assert.Equal(t, "", MutationCommandAction(""))
}

// TestExtractAlterTable ALTER TABLE 目标库表提取：含库/不含库/反引号/双引号/IF EXISTS。
func TestExtractAlterTable(t *testing.T) {
	tests := []struct {
		sql   string
		db    string
		table string
		ok    bool
	}{
		{"ALTER TABLE t DELETE WHERE 1", "", "t", true},
		{"ALTER TABLE db.t UPDATE a = 1 WHERE 1", "db", "t", true},
		{"ALTER TABLE `db`.`tbl` DELETE WHERE 1", "db", "tbl", true},
		{`ALTER TABLE "db"."tbl" DELETE WHERE 1`, "db", "tbl", true},
		{"ALTER TABLE IF EXISTS t DROP PARTITION '2024'", "", "t", true},
		{"alter table t_materialize_test update x=1", "", "t_materialize_test", true},
		// 注释混淆形态：剥离注释后解析
		{"/*x*/ ALTER TABLE `db`.`tbl` DELETE WHERE 1", "db", "tbl", true},
		{"ALTER/*c*/TABLE t DELETE WHERE 1", "", "t", true},
		{"ALTER TABLE t", "", "", false}, // 无表名
		{"INSERT INTO t VALUES (1)", "", "", false},
		{"SELECT 1", "", "", false},
		{"", "", "", false},
	}
	for _, tt := range tests {
		db, table, ok := ExtractAlterTable(tt.sql)
		assert.Equal(t, tt.ok, ok, "ok 不匹配：%s", tt.sql)
		if ok {
			assert.Equal(t, tt.db, db, "db 不匹配：%s", tt.sql)
			assert.Equal(t, tt.table, table, "table 不匹配：%s", tt.sql)
		}
	}
}

// TestQuoteCHString 字符串字面量转义：单引号与反斜杠。
func TestQuoteCHString(t *testing.T) {
	assert.Equal(t, "'tbl'", QuoteCHString("tbl"))
	assert.Equal(t, `'a\'b'`, QuoteCHString("a'b"))
	assert.Equal(t, `'a\\b'`, QuoteCHString(`a\b`))
	assert.Equal(t, "''", QuoteCHString(""))
}

// TestBuildMutationQueries SQL → system.mutations 跟踪查询构造：
// 含库/不含库（currentDatabase 兜底）与转义。
func TestBuildMutationQueries(t *testing.T) {
	// 最新一条 mutation（提交后取标识）
	assert.Equal(t,
		"SELECT mutation_id, command, is_done, latest_fail_reason "+
			"FROM system.mutations WHERE database = currentDatabase() AND table = 't' "+
			"ORDER BY create_time DESC, mutation_id DESC LIMIT 1",
		BuildLatestMutationQuery("", "t"),
	)
	assert.Equal(t,
		"SELECT mutation_id, command, is_done, latest_fail_reason "+
			"FROM system.mutations WHERE database = 'db' AND table = 't' "+
			"ORDER BY create_time DESC, mutation_id DESC LIMIT 1",
		BuildLatestMutationQuery("db", "t"),
	)

	// 按 mutation_id 状态查询（mutation_id 全局唯一，无库表过滤）
	assert.Equal(t,
		"SELECT is_done, latest_fail_reason FROM system.mutations "+
			"WHERE mutation_id = 'm-1'",
		BuildMutationStatusByIDQuery("m-1"),
	)
	assert.Equal(t,
		"SELECT is_done, latest_fail_reason FROM system.mutations "+
			"WHERE mutation_id = 'm\\'1'",
		BuildMutationStatusByIDQuery("m'1"),
	)

	// 未完成数量兜底查询
	assert.Equal(t,
		"SELECT count() FROM system.mutations "+
			"WHERE database = 'db' AND table = 't' AND NOT is_done",
		BuildPendingMutationQuery("db", "t"),
	)
	assert.Equal(t,
		"SELECT count() FROM system.mutations "+
			"WHERE database = currentDatabase() AND table = 't' AND NOT is_done",
		BuildPendingMutationQuery("", "t"),
	)
}
