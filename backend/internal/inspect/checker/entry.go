package checker

import (
	"context"
	"net/http/httptest"

	"github.com/keepsty/go_rds/internal/inspect/controllers"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// 风险等级常量（plan.md 5.3）。审核引擎规则级别共三级：INFO/WARN（checker/
// level.go，现有规则）与 ERROR（controllers/hint.go，C2 起 SELECT 风险检查器
// SEL-003/SEL-004 产生），分别映射 L1/L2/L3；L4 仅作未知级别兜底（见
// levelToRisk）。
const (
	RiskLevelL1 = "L1" // 低风险
	RiskLevelL2 = "L2" // 一般
	RiskLevelL3 = "L3" // 高风险（ERROR 命中）
	RiskLevelL4 = "L4" // 禁止（未知级别兜底）
)

// AuditRequest 统一审核请求
type AuditRequest struct {
	// DBType 与 insight_instances.db_type 一致：MySQL/TiDB/ClickHouse。
	// 本阶段不做方言分发（ClickHouse 是否审核由调用方决定——C5 统一口径），
	// 该字段当前仅透传记录，不参与审核逻辑。
	DBType string

	SQL string
	// Schema 为目标库名；Operator 为操作人；RequestID 为请求ID。
	//
	// RequestID 与 kv cache 命名空间的统一逻辑：req.C 非空时，命名空间取
	// requestid.Get(C)（即请求中间件写入响应头 "X-Request-ID" 的值，与
	// RequestID 字段同源）；req.C 为空时（定时任务/异步审批等无 HTTP 请求
	// 场景），context() 兜底会把 RequestID 注入测试上下文的 "X-Request-ID"
	// 响应头，保证 requestid.Get 与本字段一致。两处来源统一为同一请求ID。
	Schema    string
	Operator  string
	RequestID string

	// 以下字段为构造 SyntaxInspectService（check.go）所需的最小连接信息，
	// 属任务规格中请求结构的必要补充（调用方负责读取实例配置并解密密码）。
	InstanceID uuid.UUID
	DbUser     string
	DbPassword string // 已解密明文
	DbHost     string
	DbPort     int

	// C 为调用方 gin.Context。SyntaxInspectService.Run 内部通过
	// requestid.Get(C) 获取请求ID作为 kv cache 命名空间；为空时入口内
	// 创建兜底上下文并把 RequestID 注入其 "X-Request-ID" 响应头（见
	// context()），使命名空间与 RequestID 字段一致，不影响审核结果。
	C *gin.Context
}

// RuleHit 单条规则命中
type RuleHit struct {
	RuleID string // 规则编号（SEL-00X 格式）；现有规则无编号，留空
	Level  string // 复用现有 checker 的 INFO/WARN 级别（checker/level.go）及 ERROR（hint.go）
	Object string // 命中对象（表/列/语句摘要）
	Reason string
	Advice string
}

// AuditResult 统一审核结果
type AuditResult struct {
	Hits      []RuleHit
	RiskLevel string // L1 低风险/L2 一般/L3 高风险/L4 禁止；由最高命中级别推导
	Pass      bool   // 是否允许进入后续流程（现语义：存在非 INFO 命中即不通过）
}

// Audit 统一审核入口：内部构造并调用 SyntaxInspectService.Run()，将现有
// ReturnData 映射为 AuditResult。本阶段不做方言分发（ClickHouse 现状保持：
// 由调用方决定是否审核——C5 统一口径）。C2 起 SELECT 语句接入风险检查器
// （checker/select.go，SEL-001~SEL-004）替代原"不允许审核"短路；其余规则集
// 与 IsBreak 短路机制保持不变。
//
// 参数 ctx 为预留参数，当前不参与审核的执行/取消（SyntaxInspectService.Run
// 无 context 感知能力），待审核引擎支持 context 透传后启用。
func Audit(ctx context.Context, req AuditRequest) (AuditResult, error) {
	result, _, err := auditWithReturnData(ctx, req)
	return result, err
}

// AuditDetail 统一审核入口，除 AuditResult 外同时返回引擎原始 ReturnData。
// 用于【语法检查】接口（orders/services/syntax.go）：其响应体需保留
// finger_id/query/type/affected_rows/summary 等字段渲染旧版前端审核表格
// （www/ 本阶段禁止改动），C 阶段后续前端改造完成后可移除该变体。
func AuditDetail(ctx context.Context, req AuditRequest) (AuditResult, []ReturnData, error) {
	return auditWithReturnData(ctx, req)
}

func auditWithReturnData(ctx context.Context, req AuditRequest) (AuditResult, []ReturnData, error) {
	svc := newSyntaxInspectService(req)
	returnData, err := svc.Run()
	if err != nil {
		return AuditResult{}, nil, err
	}
	return mapReturnData(returnData), returnData, nil
}

// newSyntaxInspectService 将 AuditRequest 透传为 SyntaxInspectService 对应字段：
// SQL→SqlText、Schema→DBSchema、Operator→Username，其余为实例连接信息。
func newSyntaxInspectService(req AuditRequest) *SyntaxInspectService {
	return &SyntaxInspectService{
		C:          req.context(),
		InstanceID: req.InstanceID,
		DbUser:     req.DbUser,
		DbPassword: req.DbPassword,
		DbHost:     req.DbHost,
		DbPort:     req.DbPort,
		DBSchema:   req.Schema,
		Username:   req.Operator,
		SqlText:    req.SQL,
	}
}

// context 返回请求上下文：req.C 为空时构造空 gin.Context 兜底。
// SyntaxInspectService.Run 中 requestid.Get(C) 会读取 C.Writer.Header()，
// 对 nil Context/nil Writer 直接取值会 panic，故必须提供非 nil 的 Context。
//
// 兜底上下文同时把 req.RequestID 注入响应头 "X-Request-ID"
// （requestid 包默认 header 名，api/api.go 使用 requestid.New() 默认配置）：
// requestid.Get 读取的正是该响应头，从而保证无 C 的调用场景（定时任务/
// 异步审批）下 kv cache 命名空间与 AuditRequest.RequestID 一致（详见
// AuditRequest.RequestID 注释）。
func (req AuditRequest) context() *gin.Context {
	if req.C != nil {
		return req.C
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Writer.Header().Set("X-Request-ID", req.RequestID)
	return c
}

// mapReturnData 将 SyntaxInspectService.Run 的返回值映射为统一 AuditResult。
// 字段映射：
//
//	SummaryItem.Level   → RuleHit.Level（INFO/WARN/ERROR）
//	SummaryItem.Message → RuleHit.Reason
//	SummaryItem.RuleID  → RuleHit.RuleID（C2 起仅 SELECT 风险检查器
//	                      （checker/select.go，SEL-00X）填充；现有规则命中点
//	                      无独立规则编号，RuleID 留空，属预期行为不回填）
//	SummaryItem.Advice  → RuleHit.Advice（同上，仅 SELECT 新规则填充）
//	ReturnData.Query    → RuleHit.Object（命中的原始语句；mergeAlters
//	                      汇总行无语句文本，Object 为空）
//
// RiskLevel 推导规则（见 levelToRisk）：
//
//	存在 ERROR 命中 → L3（高风险，C2 起 SELECT 检查器会产生）
//	存在 WARN 命中  → L2（一般）
//	全部 INFO/无命中 → L1（低风险）
//	兜底：未知级别   → L4（禁止）
//
// Pass 判定与调用方现状（orders/services/commit.go / syntax.go）完全等价：
// 存在任意非 INFO 命中即不通过。
func mapReturnData(returnData []ReturnData) AuditResult {
	result := AuditResult{Hits: make([]RuleHit, 0), RiskLevel: RiskLevelL1, Pass: true}

	for _, row := range returnData {
		for _, sum := range row.Summary {
			hit := RuleHit{
				RuleID: sum.RuleID,
				Level:  sum.Level,
				Object: row.Query,
				Reason: sum.Message,
				Advice: sum.Advice,
			}
			result.Hits = append(result.Hits, hit)

			if sum.Level != controllers.LevelInfo {
				result.Pass = false
			}
			if riskRank(levelToRisk(sum.Level)) > riskRank(result.RiskLevel) {
				result.RiskLevel = levelToRisk(sum.Level)
			}
		}
	}
	return result
}

// levelToRisk 将规则命中级别映射为风险等级（RiskLevel）：
//
//	INFO  → L1（低风险）
//	WARN  → L2（一般）
//	ERROR → L3（高风险；C2 起 SELECT 风险检查器（SEL-003 系统库表访问、
//	        SEL-004 注释混淆/多语句分片）产生 ERROR 级别命中）
//	其他  → L4（禁止）——L4 触发条件：命中级别不属于 INFO/WARN/ERROR 任一
//	        已知级别（未定义级别的防御性兜底），视为最严重，配合 Pass=false
//	        保证调用方拒绝
func levelToRisk(level string) string {
	switch level {
	case controllers.LevelInfo:
		return RiskLevelL1
	case controllers.LevelWarn:
		return RiskLevelL2
	case controllers.LevelError:
		return RiskLevelL3
	default:
		return RiskLevelL4
	}
}

// riskRank 返回风险等级的严重程度序（越大越严重），用于取最高命中级别。
func riskRank(risk string) int {
	switch risk {
	case RiskLevelL1:
		return 1
	case RiskLevelL2:
		return 2
	case RiskLevelL3:
		return 3
	case RiskLevelL4:
		return 4
	default:
		return 0
	}
}
