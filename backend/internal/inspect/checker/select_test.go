package checker

import (
	"strings"
	"testing"

	"github.com/keepsty/go_rds/internal/inspect/controllers"
	"github.com/keepsty/go_rds/internal/inspect/controllers/parser"

	"github.com/pingcap/tidb/pkg/parser/ast"
)

// mustParse 解析 SQL 并返回 Audit 与首条语句，解析失败直接 Fatal。
func mustParse(t *testing.T, sql string) (*parser.Audit, ast.StmtNode) {
	t.Helper()
	audit, _, err := parser.NewParse(sql, "", "")
	if err != nil {
		t.Fatalf("解析 %q 失败: %v", sql, err)
	}
	if len(audit.TiStmt) == 0 {
		t.Fatalf("解析 %q 无语句结果", sql)
	}
	return audit, audit.TiStmt[0]
}

// ---------- 绕过测试（关键验收） ----------

// TestSelectRisk_ObfuscationBypassForms 注释混淆绕过形态全部命中 SEL-004
// 直接拒绝（ERROR 级别、Advice 非空）：
//
//	可执行注释 /*!NNNN ...*/、注释紧贴 select/*x*/1、注释尾缀
//	select 1 /*x*/、分号后注释尾缀 select 1; -- note
func TestSelectRisk_ObfuscationBypassForms(t *testing.T) {
	cases := []struct {
		name string
		sql  string
	}{
		{"可执行注释", "SELECT /*!12345 id FROM t*/"},
		{"可执行注释包裹常量", "select /*!40001 1*/"},
		{"注释紧贴", "select/*x*/1"},
		{"注释尾缀", "select 1 /* tail */"},
		{"分号后注释尾缀", "select * from t where id=1; -- note"},
	}
	for _, c := range cases {
		audit, stmt := mustParse(t, c.sql)
		sel, ok := stmt.(*ast.SelectStmt)
		if !ok {
			t.Fatalf("%s: 应解析为 SelectStmt，实际 %T", c.name, stmt)
		}
		hits := selectRiskChecks(sel, audit.Query, len(audit.TiStmt), "db_test")
		if len(hits) != 1 {
			t.Errorf("%s: 期望1条命中，实际 %d 条（%v）", c.name, len(hits), hits)
			continue
		}
		hit := hits[0]
		if hit.RuleID != RuleIDSelectObfuscation {
			t.Errorf("%s: 期望 RuleID=%s，实际 %s", c.name, RuleIDSelectObfuscation, hit.RuleID)
		}
		if hit.Level != controllers.LevelError {
			t.Errorf("%s: 期望 Level=%s，实际 %s", c.name, controllers.LevelError, hit.Level)
		}
		if hit.Advice == "" {
			t.Errorf("%s: Advice 应填充修复建议", c.name)
		}
	}
}

// TestSelectRisk_MultiStatementShards 多语句分片：请求内多条语句时每条
// SELECT 均命中 SEL-004 拒绝。
func TestSelectRisk_MultiStatementShards(t *testing.T) {
	sql := "select * from t where id=1; select * from t2 where id=2"
	audit, _, err := parser.NewParse(sql, "", "")
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(audit.TiStmt) != 2 {
		t.Fatalf("期望2条语句，实际 %d", len(audit.TiStmt))
	}
	for i, stmt := range audit.TiStmt {
		sel := stmt.(*ast.SelectStmt)
		hits := selectRiskChecks(sel, audit.Query, len(audit.TiStmt), "db_test")
		if len(hits) != 1 {
			t.Errorf("语句%d: 期望1条命中，实际 %d", i, len(hits))
			continue
		}
		if hits[0].RuleID != RuleIDSelectObfuscation {
			t.Errorf("语句%d: 期望 RuleID=%s，实际 %s", i, RuleIDSelectObfuscation, hits[0].RuleID)
		}
		if hits[0].Level != controllers.LevelError {
			t.Errorf("语句%d: 期望 Level=%s，实际 %s", i, controllers.LevelError, hits[0].Level)
		}
	}
}

// ---------- 常规规则 ----------

// TestSelectRisk_FullScan 无 WHERE 的全表扫 SELECT → SEL-001（WARN）。
func TestSelectRisk_FullScan(t *testing.T) {
	audit, stmt := mustParse(t, "select * from t")
	sel := stmt.(*ast.SelectStmt)
	hits := selectRiskChecks(sel, audit.Query, len(audit.TiStmt), "db_test")

	if len(hits) != 1 {
		t.Fatalf("期望1条命中，实际 %d 条（%v）", len(hits), hits)
	}
	hit := hits[0]
	if hit.RuleID != RuleIDSelectFullScan {
		t.Errorf("期望 RuleID=%s，实际 %s", RuleIDSelectFullScan, hit.RuleID)
	}
	if hit.Level != controllers.LevelWarn {
		t.Errorf("期望 Level=%s，实际 %s", controllers.LevelWarn, hit.Level)
	}
	if hit.Advice == "" {
		t.Errorf("Advice 应填充修复建议")
	}
}

// TestSelectRisk_SystemTable 系统库表访问 information_schema.tables →
// SEL-003（ERROR，短路返回，不再叠加 SEL-001）。
func TestSelectRisk_SystemTable(t *testing.T) {
	audit, stmt := mustParse(t, "select * from information_schema.tables")
	sel := stmt.(*ast.SelectStmt)
	hits := selectRiskChecks(sel, audit.Query, len(audit.TiStmt), "db_test")

	if len(hits) != 1 {
		t.Fatalf("期望1条命中（SEL-003 短路），实际 %d 条（%v）", len(hits), hits)
	}
	hit := hits[0]
	if hit.RuleID != RuleIDSelectSystemTable {
		t.Errorf("期望 RuleID=%s，实际 %s", RuleIDSelectSystemTable, hit.RuleID)
	}
	if hit.Level != controllers.LevelError {
		t.Errorf("期望 Level=%s，实际 %s", controllers.LevelError, hit.Level)
	}
}

// TestSelectRisk_MysqlSystemTable mysql 库表同样命中 SEL-003。
func TestSelectRisk_MysqlSystemTable(t *testing.T) {
	audit, stmt := mustParse(t, "select user from mysql.user where host='%'")
	sel := stmt.(*ast.SelectStmt)
	hits := selectRiskChecks(sel, audit.Query, len(audit.TiStmt), "db_test")

	if len(hits) != 1 || hits[0].RuleID != RuleIDSelectSystemTable {
		t.Fatalf("期望命中 SEL-003，实际 %v", hits)
	}
}

// TestSelectRisk_CrossSchema 跨库访问非当前 Schema → SEL-002（WARN）。
func TestSelectRisk_CrossSchema(t *testing.T) {
	audit, stmt := mustParse(t, "select * from other_db.t where id=1")
	sel := stmt.(*ast.SelectStmt)
	hits := selectRiskChecks(sel, audit.Query, len(audit.TiStmt), "db_test")

	if len(hits) != 1 {
		t.Fatalf("期望1条命中，实际 %d 条（%v）", len(hits), hits)
	}
	hit := hits[0]
	if hit.RuleID != RuleIDSelectCrossSchema {
		t.Errorf("期望 RuleID=%s，实际 %s", RuleIDSelectCrossSchema, hit.RuleID)
	}
	if hit.Level != controllers.LevelWarn {
		t.Errorf("期望 Level=%s，实际 %s", controllers.LevelWarn, hit.Level)
	}
	if hit.Message == "" || !strings.Contains(hit.Message, "other_db") {
		t.Errorf("Message 应包含跨库表名，实际 %q", hit.Message)
	}
}

// TestSelectRisk_CrossSchemaAndFullScan 跨库且无 WHERE → SEL-002 + SEL-001
// 两条命中（WARN 级别均不短路）。
func TestSelectRisk_CrossSchemaAndFullScan(t *testing.T) {
	audit, stmt := mustParse(t, "select * from other_db.t")
	sel := stmt.(*ast.SelectStmt)
	hits := selectRiskChecks(sel, audit.Query, len(audit.TiStmt), "db_test")

	if len(hits) != 2 {
		t.Fatalf("期望2条命中，实际 %d 条（%v）", len(hits), hits)
	}
	if hits[0].RuleID != RuleIDSelectCrossSchema || hits[1].RuleID != RuleIDSelectFullScan {
		t.Errorf("期望 SEL-002 + SEL-001，实际 %s + %s", hits[0].RuleID, hits[1].RuleID)
	}
}

// TestSelectRisk_NormalQuery 正常带 WHERE 的单表查询 → 无命中（Pass）。
func TestSelectRisk_NormalQuery(t *testing.T) {
	audit, stmt := mustParse(t, "select id from t where id=1")
	sel := stmt.(*ast.SelectStmt)
	hits := selectRiskChecks(sel, audit.Query, len(audit.TiStmt), "db_test")

	if len(hits) != 0 {
		t.Errorf("正常查询不应命中规则，实际 %v", hits)
	}
}

// TestSelectRisk_AllowedForms 放行形态：
//
//	纯前导注释（-- 说明）、优化器 hint（/*+ ...*/）、字符串字面量中的
//	注释样文本（不误报）。
func TestSelectRisk_AllowedForms(t *testing.T) {
	cases := []struct {
		name string
		sql  string
	}{
		{"纯前导行注释", "-- 查询活跃用户\nselect id from t where id=1"},
		{"纯前导块注释", "/* 说明 */ select id from t where id=1"},
		{"优化器hint", "select /*+ max_execution_time(1000) */ id from t where id=1"},
		{"字符串含注释样文本", "select * from t where name = 'a -- b' and id = 1"},
		{"字符串含块注释样文本", "select * from t where name = 'x /* y */ z' and id = 1"},
	}
	for _, c := range cases {
		audit, stmt := mustParse(t, c.sql)
		sel, ok := stmt.(*ast.SelectStmt)
		if !ok {
			t.Fatalf("%s: 应解析为 SelectStmt，实际 %T", c.name, stmt)
		}
		hits := selectRiskChecks(sel, audit.Query, len(audit.TiStmt), "db_test")
		if len(hits) != 0 {
			t.Errorf("%s: 不应命中规则，实际 %v", c.name, hits)
		}
	}
}

// TestSelectRisk_UnionSystemTable UNION 查询访问系统库表 → SEL-003
// （UNION 属 SELECT 族，das 触发集合 {SELECT, UNION}，不得绕过 SEL 审核）。
func TestSelectRisk_UnionSystemTable(t *testing.T) {
	audit, stmt := mustParse(t, "select 1 union select * from mysql.user")
	if _, ok := stmt.(*ast.SetOprStmt); !ok {
		t.Fatalf("应解析为 SetOprStmt，实际 %T", stmt)
	}
	hits := selectRiskChecks(stmt, audit.Query, len(audit.TiStmt), "db_test")

	if len(hits) != 1 {
		t.Fatalf("期望1条命中（SEL-003 短路），实际 %d 条（%v）", len(hits), hits)
	}
	hit := hits[0]
	if hit.RuleID != RuleIDSelectSystemTable {
		t.Errorf("期望 RuleID=%s，实际 %s", RuleIDSelectSystemTable, hit.RuleID)
	}
	if hit.Level != controllers.LevelError {
		t.Errorf("期望 Level=%s，实际 %s", controllers.LevelError, hit.Level)
	}
}

// TestSelectRisk_UnionObfuscation UNION 含可执行注释 → SEL-004。
func TestSelectRisk_UnionObfuscation(t *testing.T) {
	audit, stmt := mustParse(t, "select 1 union /*!40001 select * from t*/")
	if _, ok := stmt.(*ast.SetOprStmt); !ok {
		t.Fatalf("应解析为 SetOprStmt，实际 %T", stmt)
	}
	hits := selectRiskChecks(stmt, audit.Query, len(audit.TiStmt), "db_test")

	if len(hits) != 1 {
		t.Fatalf("期望1条命中，实际 %d 条（%v）", len(hits), hits)
	}
	hit := hits[0]
	if hit.RuleID != RuleIDSelectObfuscation {
		t.Errorf("期望 RuleID=%s，实际 %s", RuleIDSelectObfuscation, hit.RuleID)
	}
	if hit.Level != controllers.LevelError {
		t.Errorf("期望 Level=%s，实际 %s", controllers.LevelError, hit.Level)
	}
}

// TestSelectRisk_UnionNormalQuery 正常 UNION（各分支带 WHERE、无系统库表）
// → 无命中（Pass）。
func TestSelectRisk_UnionNormalQuery(t *testing.T) {
	audit, stmt := mustParse(t, "select id from t where id=1 union select id from t2 where id=2")
	hits := selectRiskChecks(stmt, audit.Query, len(audit.TiStmt), "db_test")

	if len(hits) != 0 {
		t.Errorf("正常 UNION 不应命中规则，实际 %v", hits)
	}
}

// TestSelectRisk_UnionFullScan UNION 分支无 WHERE → SEL-001。
func TestSelectRisk_UnionFullScan(t *testing.T) {
	audit, stmt := mustParse(t, "select id from t where id=1 union select * from t2")
	hits := selectRiskChecks(stmt, audit.Query, len(audit.TiStmt), "db_test")

	if len(hits) != 1 || hits[0].RuleID != RuleIDSelectFullScan {
		t.Fatalf("期望命中 SEL-001，实际 %v", hits)
	}
	if hits[0].Level != controllers.LevelWarn {
		t.Errorf("期望 Level=%s，实际 %s", controllers.LevelWarn, hits[0].Level)
	}
}

// ---------- SelectStmt 入口（ReturnData 组装） ----------

// TestSelectStmt_NoHitAddsPassInfo 无命中时注入"语句检查通过"INFO 提示，
// ReturnData.Type 保持 DML、Query 为原始语句文本。
func TestSelectStmt_NoHitAddsPassInfo(t *testing.T) {
	audit, _, err := parser.NewParse("select id from t where id=1", "", "")
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	st := &Stmt{&SyntaxInspectService{DBSchema: "db_test", Audit: audit}}
	data := st.SelectStmt(audit.TiStmt[0], "finger-1")

	if data.Type != "DML" {
		t.Errorf("期望 Type=DML，实际 %s", data.Type)
	}
	if data.FingerId != "finger-1" {
		t.Errorf("FingerId 应透传，实际 %s", data.FingerId)
	}
	if len(data.Summary) != 1 || data.Summary[0].Level != LevelInfo {
		t.Errorf("期望注入语句检查通过 INFO，实际 %v", data.Summary)
	}
}

// TestSelectStmt_HitFillsRuleIDAdvice 命中时 Summary 填充 RuleID 与 Advice，
// 经 mapReturnData 透传到 RuleHit（RuleID/Advice 链路端到端）。
func TestSelectStmt_HitFillsRuleIDAdvice(t *testing.T) {
	audit, _, err := parser.NewParse("select * from t", "", "")
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	st := &Stmt{&SyntaxInspectService{DBSchema: "db_test", Audit: audit}}
	data := st.SelectStmt(audit.TiStmt[0], "finger-1")

	if len(data.Summary) != 1 {
		t.Fatalf("期望1条摘要，实际 %d", len(data.Summary))
	}
	sum := data.Summary[0]
	if sum.RuleID != RuleIDSelectFullScan || sum.Advice == "" {
		t.Errorf("期望 RuleID=%s 且 Advice 非空，实际 RuleID=%s Advice=%q",
			RuleIDSelectFullScan, sum.RuleID, sum.Advice)
	}

	result := mapReturnData([]ReturnData{data})
	if len(result.Hits) != 1 {
		t.Fatalf("期望1条命中，实际 %d", len(result.Hits))
	}
	hit := result.Hits[0]
	if hit.RuleID != RuleIDSelectFullScan {
		t.Errorf("RuleID 应从 SummaryItem 透传，实际 %q", hit.RuleID)
	}
	if hit.Advice != sum.Advice {
		t.Errorf("Advice 应从 SummaryItem 透传，实际 %q", hit.Advice)
	}
	if result.Pass {
		t.Errorf("存在 WARN 命中期望 Pass=false，实际 true")
	}
	if result.RiskLevel != RiskLevelL2 {
		t.Errorf("期望 RiskLevel=%s，实际 %s", RiskLevelL2, result.RiskLevel)
	}
}

// TestHasObfuscationComment 词法检测直测：可解析性之外的危险形态
// （未闭合块注释无法通过 parser，仅在词法层兜底）。
func TestHasObfuscationComment(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want bool
	}{
		{"未闭合块注释", "select 1 /*", true},
		{"可执行注释变体", "/*! select 1 */", true},
		{"纯前导多行注释", "/* a */ /* b */\nselect 1", false},
		{"无注释", "select 1", false},
		{"减号运算符非注释", "select 1--1", false},
	}
	for _, c := range cases {
		if got := hasObfuscationComment(c.sql); got != c.want {
			t.Errorf("%s: hasObfuscationComment(%q)=%v，期望 %v", c.name, c.sql, got, c.want)
		}
	}
}

// ---------- hasObfuscationComment / stripSQLStrings ----------

// TestHasObfuscationComment_StringInteractions 联合词法状态机的引号/注释
// 交互：引号内不识别注释、注释内不识别引号。
//
// 原字符串剥离转义用例（反斜杠转义、成对转义 ”、反引号成对转义“）在此
// 转为"不触发混淆"断言；并覆盖注释内撇号不得污染引号态的两个方向。
func TestHasObfuscationComment_StringInteractions(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want bool
	}{
		// 原 stripSQLStrings 转义用例：字符串内注释样文本不误报
		{"单引号内块注释样文本", "select 'a /* b' from t", false},
		{"单引号反斜杠转义内行注释", "select 'a\\'b -- c' from t", false},
		{"单引号成对转义内行注释", "select 'it''s -- x' from t", false},
		{"双引号内行注释样文本", `select "a -- b" from t`, false},
		{"反引号成对转义内行注释", "select `weird``col -- x` from t", false},
		// 审查补充：注释内撇号不污染引号态（误报方向）
		{"块注释内撇号", "/* don't worry */ select id from t where id=1", false},
		{"行注释内撇号后接可执行注释", "-- it's\nselect /*!40001 1*/", true},
		{"行注释内撇号后接正常查询", "-- don't\nselect id from t where id=1", false},
	}
	for _, c := range cases {
		if got := hasObfuscationComment(c.sql); got != c.want {
			t.Errorf("%s: hasObfuscationComment(%q)=%v，期望 %v", c.name, c.sql, got, c.want)
		}
	}
}
