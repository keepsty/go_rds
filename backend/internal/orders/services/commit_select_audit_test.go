package services

import (
	"testing"

	"github.com/keepsty/go_rds/internal/common/models"
	"github.com/keepsty/go_rds/internal/inspect/checker"
	"github.com/keepsty/go_rds/internal/orders/forms"
	"github.com/keepsty/go_rds/pkg/parser"
)

// 工单路径 SELECT 族语句保持原拒绝语义（质量审查裁定）：C2 仅在 das 工作台
// 放开 SELECT 风险审核，工单路径（DDL/DML）SELECT/UNION 仍不允许，文案与
// 原 check.go 全局拒绝分支一致。inspectSQL 在调用审核引擎前即兜底拒绝。
func TestInspectSQL_RejectSelectStatement(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"单条SELECT", "select * from t where id=1"},
		{"多语句含SELECT", "select * from t where id=1; select * from t2 where id=2"},
		{"UNION访问系统库", "select 1 union select * from mysql.user"},
	}
	for _, c := range cases {
		svc := &CreateOrderService{
			CreateOrderForm: &forms.CreateOrderForm{
				Content: c.content,
				SQLType: models.EnumType("DML"),
				DBType:  models.EnumType("MySQL"),
			},
		}
		result, err := svc.inspectSQL(models.InsightInstances{})
		if err != nil {
			t.Errorf("%s: 兜底拒绝不应返回错误，实际 %v", c.name, err)
			continue
		}
		if result.Pass {
			t.Errorf("%s: 工单路径 SELECT 族语句应拒绝（Pass=false），实际 true", c.name)
			continue
		}
		if len(result.Hits) != 1 {
			t.Errorf("%s: 期望1条命中，实际 %d", c.name, len(result.Hits))
			continue
		}
		hit := result.Hits[0]
		if hit.Reason != "发现SELECT语句，请删除SELECT语句后重新审核" {
			t.Errorf("%s: 应保持原拒绝文案，实际 %q", c.name, hit.Reason)
		}
		if hit.Level != checker.LevelWarn {
			t.Errorf("%s: 期望 Level=%s（原分支为 WARN），实际 %s", c.name, checker.LevelWarn, hit.Level)
		}
		if result.RiskLevel != checker.RiskLevelL2 {
			t.Errorf("%s: 期望 RiskLevel=%s，实际 %s", c.name, checker.RiskLevelL2, result.RiskLevel)
		}
	}
}

// 语法检查接口同口径：SELECT 族语句拒绝且 ReturnData 携带原拒绝文案摘要，
// 供旧版前端审核表格渲染。
func TestInspectSQLSyntax_RejectSelectStatement(t *testing.T) {
	svc := &InspectOrderSyntaxService{
		InspectOrderSyntaxForm: &forms.InspectOrderSyntaxForm{
			Content: "select * from t where id=1",
			SQLType: models.EnumType("DML"),
			DBType:  models.EnumType("MySQL"),
		},
	}
	result, returnData, err := svc.inspectSQL(models.InsightInstances{})
	if err != nil {
		t.Fatalf("兜底拒绝不应返回错误，实际 %v", err)
	}
	if result.Pass {
		t.Fatalf("工单路径 SELECT 应拒绝（Pass=false），实际 true")
	}
	if len(returnData) != 1 || len(returnData[0].Summary) != 1 {
		t.Fatalf("ReturnData 应携带1条摘要供前端渲染，实际 %+v", returnData)
	}
	if returnData[0].Summary[0].Message != "发现SELECT语句，请删除SELECT语句后重新审核" {
		t.Errorf("应保持原拒绝文案，实际 %q", returnData[0].Summary[0].Message)
	}
}

// hasSelectStatement 口径：SELECT/UNION（含嵌套、多语句混入）均命中；
// DML/DDL 语句与解析失败不命中（解析失败交由后续审核链路处理）。
func TestHasSelectStatement(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want bool
	}{
		{"单条SELECT", "select * from t where id=1", true},
		{"UNION", "select 1 union select * from mysql.user", true},
		{"括号嵌套UNION", "(select 1) union (select 2)", true},
		{"多语句混入SELECT", "update t set a=1 where id=1; select * from t", true},
		{"纯DML", "update t set a=1 where id=1", false},
		{"纯DDL", "create table t(id int)", false},
		{"解析失败", "select from where", false},
		{"空SQL", "", false},
	}
	for _, c := range cases {
		if got := hasSelectStatement(c.sql); got != c.want {
			t.Errorf("%s: hasSelectStatement(%q)=%v，期望 %v", c.name, c.sql, got, c.want)
		}
	}
}

// ---------- C5 失败关闭锁定 ----------

// TestCheckSqlType_ParseFailureRejected 失败关闭锁定（提交链第一道门）：
// commit.Run/syntax.Run 入口的 CheckSqlType 解析失败必须返回错误拒绝提交，
// 解析失败的 SQL 根本到不了 hasSelectStatement/审核引擎。
func TestCheckSqlType_ParseFailureRejected(t *testing.T) {
	cases := []struct {
		name    string
		sql     string
		sqlType string
	}{
		{"DML工单语法错误", "select from where", "DML"},
		{"DDL工单语法错误", "create table", "DDL"},
		{"EXPORT工单语法错误", "select * from where", "EXPORT"},
	}
	for _, c := range cases {
		if err := parser.CheckSqlType(c.sql, c.sqlType); err == nil {
			t.Errorf("%s: 解析失败必须拒绝（失败关闭），实际放行", c.name)
		}
	}
}

// TestInspectSQL_ParseFailureFallsThroughToAudit 失败关闭锁定（纵深防御）：
// hasSelectStatement 对解析失败返回 false 后，inspectSQL 不返回 SELECT 兜底
// 结果而是继续进入审核链路（本测试环境实例密码未配置/密钥未初始化，Decrypt
// 必然报错终止）——证明解析失败不会被 SELECT 兜底分支"放过"，最终必然拒绝。
func TestInspectSQL_ParseFailureFallsThroughToAudit(t *testing.T) {
	svc := &CreateOrderService{
		CreateOrderForm: &forms.CreateOrderForm{
			Content: "select from where", // 解析失败
			SQLType: models.EnumType("DML"),
			DBType:  models.EnumType("MySQL"),
		},
	}
	result, err := svc.inspectSQL(models.InsightInstances{})
	if err == nil {
		t.Fatalf("解析失败 SQL 应继续进入审核链路并被拒绝（失败关闭），实际无错误且返回 %+v", result)
	}
	if len(result.Hits) > 0 && result.Hits[0].Reason == "发现SELECT语句，请删除SELECT语句后重新审核" {
		t.Errorf("解析失败 SQL 不应命中 SELECT 兜底拒绝分支（该分支仅用于已解析成功的 SELECT 族语句）")
	}
}
