package checker

import (
	"context"
	"strings"
	"testing"

	"github.com/keepsty/go_rds/internal/inspect/controllers"

	"github.com/gin-contrib/requestid"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// 映射正确性：全部 INFO 命中 → Pass=true、RiskLevel=L1
func TestMapReturnData_AllInfo(t *testing.T) {
	returnData := []ReturnData{
		{
			FingerId: "finger1",
			Query:    "CREATE TABLE t1(id int)",
			Type:     "DDL",
			Summary: []controllers.SummaryItem{
				{Level: LevelInfo, Message: "表`t1`已存在同名索引"},
			},
		},
	}

	result := mapReturnData(returnData)

	if !result.Pass {
		t.Errorf("期望 Pass=true，实际 %v", result.Pass)
	}
	if result.RiskLevel != RiskLevelL1 {
		t.Errorf("期望 RiskLevel=%s，实际 %s", RiskLevelL1, result.RiskLevel)
	}
	if len(result.Hits) != 1 {
		t.Fatalf("期望 1 条命中，实际 %d", len(result.Hits))
	}
	hit := result.Hits[0]
	if hit.Level != LevelInfo {
		t.Errorf("期望 Level=%s，实际 %s", LevelInfo, hit.Level)
	}
	if hit.Reason != "表`t1`已存在同名索引" {
		t.Errorf("Summary.Message 应映射为 Reason，实际 %q", hit.Reason)
	}
	if hit.Object != "CREATE TABLE t1(id int)" {
		t.Errorf("ReturnData.Query 应映射为 Object，实际 %q", hit.Object)
	}
}

// 映射正确性：存在 WARN 命中 → Pass=false、RiskLevel=L2
func TestMapReturnData_Warn(t *testing.T) {
	returnData := []ReturnData{
		{
			FingerId: "finger1",
			Query:    "ALTER TABLE t1 ADD COLUMN c1 int",
			Type:     "DDL",
			Summary: []controllers.SummaryItem{
				{Level: LevelWarn, Message: "[MySQL数据库]表`t1`的多条ALTER操作，请合并为一条ALTER语句"},
			},
		},
	}

	result := mapReturnData(returnData)

	if result.Pass {
		t.Errorf("存在 WARN 命中期望 Pass=false，实际 true")
	}
	if result.RiskLevel != RiskLevelL2 {
		t.Errorf("期望 RiskLevel=%s，实际 %s", RiskLevelL2, result.RiskLevel)
	}
	if result.Hits[0].Level != LevelWarn {
		t.Errorf("期望 Level=%s，实际 %s", LevelWarn, result.Hits[0].Level)
	}
}

// 映射正确性：多条语句混合 INFO/WARN → 不通过且取最高级别 L2
func TestMapReturnData_Mixed(t *testing.T) {
	returnData := []ReturnData{
		{
			Query:   "CREATE TABLE t1(id int)",
			Summary: []controllers.SummaryItem{{Level: LevelInfo, Message: "提示A"}},
		},
		{
			Query:   "DROP TABLE t2",
			Summary: []controllers.SummaryItem{{Level: LevelWarn, Message: "禁止DROP表"}},
		},
		{
			Query:   "CREATE TABLE t3(id int)",
			Summary: []controllers.SummaryItem{{Level: LevelInfo, Message: "提示B"}},
		},
	}

	result := mapReturnData(returnData)

	if result.Pass {
		t.Errorf("存在 WARN 命中期望 Pass=false，实际 true")
	}
	if result.RiskLevel != RiskLevelL2 {
		t.Errorf("期望 RiskLevel=%s，实际 %s", RiskLevelL2, result.RiskLevel)
	}
	if len(result.Hits) != 3 {
		t.Errorf("期望 3 条命中，实际 %d", len(result.Hits))
	}
}

// 映射正确性：无命中（如纯注释SQL）→ Pass=true、RiskLevel=L1
func TestMapReturnData_Empty(t *testing.T) {
	result := mapReturnData(nil)

	if !result.Pass {
		t.Errorf("无命中期望 Pass=true，实际 false")
	}
	if result.RiskLevel != RiskLevelL1 {
		t.Errorf("期望 RiskLevel=%s，实际 %s", RiskLevelL1, result.RiskLevel)
	}
	if len(result.Hits) != 0 {
		t.Errorf("期望 0 条命中，实际 %d", len(result.Hits))
	}
}

// 映射正确性：ERROR 级别推导为 L3（C2 起 SELECT 检查器会产生 ERROR，
// 此处用合成数据验证推导路径）
func TestMapReturnData_ErrorLevel(t *testing.T) {
	returnData := []ReturnData{
		{
			Query:   "SELECT 1",
			Summary: []controllers.SummaryItem{{Level: "ERROR", Message: "发现SELECT语句"}},
		},
	}

	result := mapReturnData(returnData)

	if result.Pass {
		t.Errorf("存在非 INFO 命中期望 Pass=false，实际 true")
	}
	if result.RiskLevel != RiskLevelL3 {
		t.Errorf("期望 RiskLevel=%s，实际 %s", RiskLevelL3, result.RiskLevel)
	}
}

// AuditRequest 透传：请求字段映射到 SyntaxInspectService 对应字段
func TestNewSyntaxInspectService_Passthrough(t *testing.T) {
	instanceID := uuid.New()
	req := AuditRequest{
		DBType:     "MySQL",
		SQL:        "ALTER TABLE t1 ADD COLUMN c1 int",
		Schema:     "db_test",
		Operator:   "zhangsan",
		RequestID:  "req-123",
		InstanceID: instanceID,
		DbUser:     "root",
		DbPassword: "plain",
		DbHost:     "127.0.0.1",
		DbPort:     3306,
	}

	svc := newSyntaxInspectService(req)

	if svc.SqlText != req.SQL {
		t.Errorf("AuditRequest.SQL 应透传为 SqlText，实际 %q", svc.SqlText)
	}
	if svc.DBSchema != req.Schema {
		t.Errorf("AuditRequest.Schema 应透传为 DBSchema，实际 %q", svc.DBSchema)
	}
	if svc.Username != req.Operator {
		t.Errorf("AuditRequest.Operator 应透传为 Username，实际 %q", svc.Username)
	}
	if svc.InstanceID != instanceID {
		t.Errorf("AuditRequest.InstanceID 应透传为 InstanceID，实际 %v", svc.InstanceID)
	}
	if svc.DbUser != "root" || svc.DbPassword != "plain" || svc.DbHost != "127.0.0.1" || svc.DbPort != 3306 {
		t.Errorf("实例连接信息透传不正确: user=%s host=%s port=%d", svc.DbUser, svc.DbHost, svc.DbPort)
	}
	if svc.C == nil {
		t.Fatalf("透传的 gin.Context 不应为 nil")
	}
}

// req.C 为空时入口应兜底构造非 nil 的 gin.Context（避免 requestid.Get panic）
func TestAuditRequestContext_NilFallback(t *testing.T) {
	req := AuditRequest{}
	c := req.context()

	if c == nil {
		t.Fatalf("兜底构造的 gin.Context 不应为 nil")
	}
	// SyntaxInspectService.Run 内部会调用 requestid.Get(c)，不应 panic
	_ = requestid.Get(c)

	custom := &gin.Context{}
	req2 := AuditRequest{C: custom}
	if req2.context() != custom {
		t.Errorf("req.C 非空时应原样透传")
	}
}

// req.C 为空且 req.RequestID 非空时，RequestID 应注入兜底上下文的
// "X-Request-ID" 响应头（requestid 包默认 header 名，api/api.go 使用
// requestid.New() 默认配置），保证 requestid.Get（即 kv cache 命名空间）
// 与 AuditRequest.RequestID 一致。
//
// 注：requestid.Get 的 header 名由包级变量在 requestid.New() 调用时赋值，
// 测试进程未运行中间件，故直接断言响应头 "X-Request-ID" 的值。
func TestAuditRequestContext_RequestIDInjected(t *testing.T) {
	req := AuditRequest{RequestID: "req-abc-123"}
	c := req.context()

	if got := c.Writer.Header().Get("X-Request-ID"); got != "req-abc-123" {
		t.Errorf("RequestID 应注入兜底上下文 X-Request-ID 响应头，实际 %q", got)
	}

	// RequestID 为空（定时任务等无请求ID场景）时注入空值，不影响审核结果
	req2 := AuditRequest{}
	c2 := req2.context()
	if got := c2.Writer.Header().Get("X-Request-ID"); got != "" {
		t.Errorf("RequestID 为空时响应头应为空，实际 %q", got)
	}
}

// 映射正确性：mergeAlters 汇总行（ReturnData.Query 为空）→ RuleHit.Object
// 为空串（命中对象无语句文本）
func TestMapReturnData_MergeAltersEmptyObject(t *testing.T) {
	returnData := []ReturnData{
		{
			FingerId: "merge-finger",
			Type:     "",
			Summary: []controllers.SummaryItem{
				{Level: LevelWarn, Message: "[MySQL数据库]表`t1`的多条ALTER操作，请合并为一条ALTER语句"},
			},
		},
	}

	result := mapReturnData(returnData)

	if len(result.Hits) != 1 {
		t.Fatalf("期望 1 条命中，实际 %d", len(result.Hits))
	}
	hit := result.Hits[0]
	if hit.Object != "" {
		t.Errorf("mergeAlters 汇总行无语句文本，Object 应为空串，实际 %q", hit.Object)
	}
	if hit.Reason != "[MySQL数据库]表`t1`的多条ALTER操作，请合并为一条ALTER语句" {
		t.Errorf("Message 应映射为 Reason，实际 %q", hit.Reason)
	}
	if result.Pass {
		t.Errorf("存在 WARN 命中期望 Pass=false，实际 true")
	}
}

// 映射正确性：SummaryItem.RuleID/Advice 透传为 RuleHit 对应字段
func TestMapReturnData_RuleIDAdvicePassthrough(t *testing.T) {
	returnData := []ReturnData{
		{
			Query: "select * from t",
			Type:  "DML",
			Summary: []controllers.SummaryItem{
				{Level: LevelWarn, Message: "SELECT语句未包含WHERE条件，将产生全表扫描", RuleID: RuleIDSelectFullScan, Advice: "请为SELECT语句添加WHERE过滤条件"},
			},
		},
	}

	result := mapReturnData(returnData)

	hit := result.Hits[0]
	if hit.RuleID != RuleIDSelectFullScan {
		t.Errorf("RuleID 应透传，实际 %q", hit.RuleID)
	}
	if hit.Advice != "请为SELECT语句添加WHERE过滤条件" {
		t.Errorf("Advice 应透传，实际 %q", hit.Advice)
	}
}

// levelToRisk 级别→风险等级映射：INFO→L1、WARN→L2、ERROR→L3、
// 未知级别→L4 兜底
func TestLevelToRisk(t *testing.T) {
	cases := []struct {
		level string
		want  string
	}{
		{controllers.LevelInfo, RiskLevelL1},
		{controllers.LevelWarn, RiskLevelL2},
		{controllers.LevelError, RiskLevelL3},
		{"UNKNOWN", RiskLevelL4},
		{"", RiskLevelL4},
	}
	for _, c := range cases {
		if got := levelToRisk(c.level); got != c.want {
			t.Errorf("levelToRisk(%q)=%s，期望 %s", c.level, got, c.want)
		}
	}
}

// 映射正确性：RiskLevel 取最高命中级别（INFO 与 ERROR 混合 → L3）
func TestMapReturnData_MixedWithError(t *testing.T) {
	returnData := []ReturnData{
		{
			Query:   "select * from t",
			Summary: []controllers.SummaryItem{{Level: LevelInfo, Message: "语句检查通过"}},
		},
		{
			Query:   "select * from information_schema.tables",
			Summary: []controllers.SummaryItem{{Level: controllers.LevelError, Message: "访问系统库表", RuleID: RuleIDSelectSystemTable}},
		},
	}

	result := mapReturnData(returnData)

	if result.Pass {
		t.Errorf("存在 ERROR 命中期望 Pass=false，实际 true")
	}
	if result.RiskLevel != RiskLevelL3 {
		t.Errorf("期望 RiskLevel=%s（取最高），实际 %s", RiskLevelL3, result.RiskLevel)
	}
}

// ---------- C5 失败关闭与 CH 词法检查 ----------

// TestSyntaxInspectServiceParser_ParseFailureRejected 失败关闭锁定：SQL 解析
// 失败时 SyntaxInspectService.parser() 必须返回错误（check.go Run 收到错误
// 即终止审核，调用方拒绝提交/执行，不放行）。parser() 不依赖 DB，可直测。
func TestSyntaxInspectServiceParser_ParseFailureRejected(t *testing.T) {
	cases := []struct {
		name string
		sql  string
	}{
		{"语法错误", "select from where"},
		{"不完整语句", "alter table"},
		{"二进制垃圾", "\x00\x01\x02 select"},
	}
	for _, c := range cases {
		svc := &SyntaxInspectService{SqlText: c.sql}
		err := svc.parser()
		if err == nil {
			t.Errorf("%s: 解析失败必须返回错误（失败关闭），实际 nil", c.name)
			continue
		}
		if !strings.Contains(err.Error(), "sql解析错误") {
			t.Errorf("%s: 错误文案应含“sql解析错误”，实际 %q", c.name, err.Error())
		}
	}
}

// TestAuditWithReturnData_PanicRecovered 失败关闭锁定：审核引擎内部 panic
// 时统一入口必须 recover 并转为 error 返回（调用方收到错误即拒绝），不允许
// panic 穿透导致未定义状态。本测试在 global.App.Config/DB 未初始化的环境下
// 调用 Audit——引擎读取审核参数时必然 panic（nil gorm.DB 解引用），若 recover
// 缺失本测试进程会直接崩溃。
func TestAuditWithReturnData_PanicRecovered(t *testing.T) {
	result, returnData, err := auditWithReturnData(context.Background(), AuditRequest{
		DBType: "MySQL",
		SQL:    "ALTER TABLE t1 ADD COLUMN c1 int",
	})
	if err == nil {
		t.Fatalf("审核引擎异常必须返回错误（失败关闭），实际 nil")
	}
	if !strings.Contains(err.Error(), "审核引擎异常") {
		t.Errorf("错误文案应含“审核引擎异常”，实际 %q", err.Error())
	}
	if result.Pass {
		t.Errorf("审核引擎异常时 AuditResult 应为零值（Pass=false），实际 Pass=true")
	}
	if returnData != nil {
		t.Errorf("审核引擎异常时不应返回 ReturnData，实际 %+v", returnData)
	}
}

// TestCheckSelectObfuscation SEL-004 纯词法检查（CH 通道启用）：纯前导注释
// 放行；可执行注释/语句中部与尾部注释/未闭合块注释一律拒绝（错误文案含
// SEL-004 编号与 RiskLevel）。不依赖 DBVars/AST/建连。
func TestCheckSelectObfuscation(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want bool // true=应拒绝
	}{
		{"干净SELECT", "select 1", false},
		{"尾分号", "select 1;", false},
		{"纯前导块注释", "/* 说明 */ select 1", false},
		{"纯前导行注释", "-- 说明\nselect 1", false},
		{"纯前导#注释", "# 说明\nselect 1", false},
		{"字符串内注释样文本", "select '*not a comment*' from t", false},
		{"语句中部优化器hint放行", "select /*+ max_execution_time(1000) */ 1", false},
		{"语句尾部优化器hint放行", "select 1 /*+ hint */", false},
		{"可执行注释", "/*!50001 select 1*/", true},
		{"中部块注释", "select /*x*/ 1", true},
		{"尾缀块注释", "select 1 /*x*/", true},
		{"尾缀行注释", "select 1; -- x", true},
		{"未闭合块注释", "select 1 /* 未闭合", true},
	}
	for _, c := range cases {
		err := CheckSelectObfuscation(c.sql)
		if c.want {
			if err == nil {
				t.Errorf("%s: 应拒绝（SEL-004 命中），实际放行", c.name)
				continue
			}
			if !strings.Contains(err.Error(), RuleIDSelectObfuscation) {
				t.Errorf("%s: 错误文案应含规则编号 %s，实际 %q", c.name, RuleIDSelectObfuscation, err.Error())
			}
			if !strings.Contains(err.Error(), RiskLevelL3) {
				t.Errorf("%s: 错误文案应含 RiskLevel %s，实际 %q", c.name, RiskLevelL3, err.Error())
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: 应放行，实际拒绝：%v", c.name, err)
		}
	}
}
