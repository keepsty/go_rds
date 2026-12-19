// Package engine 实现巡检执行引擎（GORDS 阶段 E / E1）：
// 按实例 db_type 过滤规则、做 metadata.read 能力门控、逐规则执行
// （超时/panic/error 全部收敛为 unknown），汇总整体状态并经注入的
// 存储闭包落库。
//
// 失败关闭语义（巡检版，plan 9.2 红线）：任何采集失败（规则 error、
// panic、超时、返回非法 severity）一律记 unknown，绝不允许失败被
// 记作 ok——巡检的价值在于如实反映不可观测，"看起来健康"比
// "明确失败"更危险。
//
// 评分留白：engine 只产出五态 ItemResult 与整体 Status（completed/
// partial），健康评分（Score）与通知属 E4 接线任务，本包不计算。
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/governance"
	"github.com/keepsty/go_rds/internal/inspection/models"
	"github.com/keepsty/go_rds/internal/inspection/registry"
)

// defaultRuleTimeout 单规则默认执行超时。规则实现必须尊重 ctx
// （B 阶段各适配器 Query 均透传 ctx 取消，超时可在适配器层真实生效）；
// 对不尊重 ctx 的规则实现，超时无法强制打断（同步执行 + recover 的
// 取舍见 runRule 注释），只能依赖适配器自身的语句级超时兜底。
const defaultRuleTimeout = 10 * time.Second

// capabilityRuleID 能力门控未通过时产生的引擎级伪巡检项 ID
// （非真实规则，前缀 ENGINE- 以示区别）。
const capabilityRuleID = "ENGINE-CAPABILITY"

// maxErrorMsgLen InspectionResult.ErrorMsg 列宽（size:255）对应的
// 写入前截断长度。
const maxErrorMsgLen = 255

// SaveFunc 巡检结果存储闭包。生产接线为 models.SaveResult 绑定平台库
// *gorm.DB（E4 完成）；测试注入内存闭包。
type SaveFunc func(ctx context.Context, result *models.InspectionResult) error

// Engine 巡检执行引擎。
type Engine struct {
	rules    *registry.Registry
	adapters *database.Registry
	save     SaveFunc

	// ruleTimeout 单规则超时（WithRuleTimeout 覆盖，测试用小值）。
	ruleTimeout time.Duration
	// now 时间源 seam：测试注入确定性时钟。
	now func() time.Time
}

// Option Engine 可选项。
type Option func(*Engine)

// WithRuleTimeout 覆盖单规则执行超时（<=0 忽略，保持默认）。
func WithRuleTimeout(d time.Duration) Option {
	return func(e *Engine) {
		if d > 0 {
			e.ruleTimeout = d
		}
	}
}

// NewEngine 创建引擎。rules/adapters/save 任一为 nil 直接 panic
// （启动期 fail-fast：无规则集/无适配器路由/无存储的引擎不可用）。
func NewEngine(rules *registry.Registry, adapters *database.Registry, save SaveFunc, opts ...Option) *Engine {
	if rules == nil {
		panic("inspection: engine 规则注册中心不能为 nil")
	}
	if adapters == nil {
		panic("inspection: engine 适配器注册中心不能为 nil")
	}
	if save == nil {
		panic("inspection: engine 结果存储闭包不能为 nil")
	}

	e := &Engine{
		rules:       rules,
		adapters:    adapters,
		save:        save,
		ruleTimeout: defaultRuleTimeout,
		now:         time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

// Run 对单实例执行一轮巡检。
//
// 参数 dbType：实例数据库类型。database.ConnectionConfig 本身不携带
// 类型信息（与慢查询 orchestr 的 Instance.DbType 同构），且
// database.Registry 按 DatabaseType 路由适配器，故类型须由调用方显式
// 传入——调用方（E4 接线）从 insight_instances.db_type 取值。
//
// 状态语义（评分属 E4，本方法只汇总）：
//
//   - completed 所有规则得出确定结论（ok/warning/critical/
//     not_applicable）——含发现问题（critical）的情形；
//   - partial   存在 unknown 项（采集失败/超时/panic/非法 severity），
//     结果不完整，评分可信度降级；
//   - failed    整次巡检未能执行（ctx 已取消），不落库（Run 返回
//     error 由调用方记账；落库一条 failed 会与调度重试语义纠缠）。
//
// 能力门控：实例类型未注册适配器或未声明 metadata.read 能力
// （见 internal/database 各适配器 Capabilities()；Redis adapter 现已
// 声明 CapMetadata，巡检依赖 INFO 命令元数据，可正常进入规则执行）时，
// 产出单条 not_applicable 巡检项并以 completed 状态落库返回——
// "不可巡检"是事实结论而非错误，不应触发调度层重试/告警。
func (e *Engine) Run(ctx context.Context, cfg database.ConnectionConfig, dbType database.DatabaseType) (models.InspectionResult, error) {
	started := e.now()

	if err := ctx.Err(); err != nil {
		res := models.InspectionResult{
			InstanceID:  cfg.InstanceID,
			DBType:      string(dbType),
			Status:      models.StatusFailed,
			StartedAt:   started,
			FinishedAt:  e.now(),
			RuleVersion: e.rules.Version(),
			ErrorMsg:    truncate("巡检未能开始: "+err.Error(), maxErrorMsgLen),
		}
		return res, fmt.Errorf("inspection: 巡检未能开始 (instance=%d): %w", cfg.InstanceID, err)
	}

	// 能力门控：未注册 / 未声明 metadata.read → not_applicable 而非 error。
	if err := e.adapters.RequireCapability(dbType, database.CapMetadata); err != nil {
		res := e.newResult(cfg, dbType, started, []models.ItemResult{{
			RuleID:   capabilityRuleID,
			Severity: models.SeverityNotApplicable,
			Detail:   fmt.Sprintf("实例类型 %s 不支持巡检（%s），已跳过全部规则", dbType, err),
		}})
		return e.persist(ctx, res)
	}

	adapter, err := e.adapters.Get(dbType)
	if err != nil {
		// RequireCapability 已通过则 Get 理论不失败，此处纯防御。
		res := e.newResult(cfg, dbType, started, []models.ItemResult{{
			RuleID:   capabilityRuleID,
			Severity: models.SeverityUnknown,
			Detail:   "获取适配器失败: " + err.Error(),
		}})
		res.Status = models.StatusPartial
		return e.persist(ctx, res)
	}

	rules := e.rules.ByType(dbType)
	items := make([]models.ItemResult, 0, len(rules))
	hasUnknown := false
	for _, rule := range rules {
		item := e.runRule(ctx, cfg, adapter, rule)
		if item.Severity == models.SeverityUnknown {
			hasUnknown = true
		}
		items = append(items, item)
	}

	res := e.newResult(cfg, dbType, started, items)
	if hasUnknown {
		res.Status = models.StatusPartial
	}
	return e.persist(ctx, res)
}

// newResult 组装汇总记录（ItemsJSON 序列化失败时兜底为标记性 JSON，
// 序列化纯静态结构不应失败，防御性处理避免吞掉整轮结果）。
//
// E2a 治理接线（产出侧，不写 finding_status——状态变更是治理操作，
// 由 API 驱动）：
//   - 空 Category 统一归一为 models.GeneralCategory（治理统计按分类
//     聚合不出现空分组）；
//   - FindingKey 非空时经 governance.Fingerprint 计算指纹填入
//     Fingerprint（编码单一来源，三处一致原则 §17.1）；空 FindingKey
//     不计算——该 finding 不参与治理统计。
func (e *Engine) newResult(cfg database.ConnectionConfig, dbType database.DatabaseType,
	started time.Time, items []models.ItemResult,
) models.InspectionResult {
	if items == nil {
		items = []models.ItemResult{}
	}
	for i := range items {
		if items[i].Category == "" {
			items[i].Category = models.GeneralCategory
		}
		if items[i].FindingKey != "" {
			items[i].Fingerprint = governance.Fingerprint(items[i].FindingKey)
		}
	}
	itemsJSON, err := json.Marshal(items)
	if err != nil {
		// 编译器保证 fallbackItemsJSON 的输入结构（全 string 字段）可
		// 序列化，本分支实际不可达；即便如此也不把 err 细节拼进手写
		// JSON 字面量（转义风险），统一走 Marshal 构造合法 JSON。
		itemsJSON = fallbackItemsJSON(err)
	}

	return models.InspectionResult{
		InstanceID:  cfg.InstanceID,
		DBType:      string(dbType),
		Status:      models.StatusCompleted,
		Score:       0, // 评分留白：E4 计算，engine 不赋值
		StartedAt:   started,
		FinishedAt:  e.now(),
		ItemsJSON:   string(itemsJSON),
		RuleVersion: e.rules.Version(),
	}
}

// persist 经注入的存储闭包落库；落库失败时结果仍返回（调用方手上有
// 本轮数据），错误原样透传。落库失败不改写 Status/ErrorMsg——ErrorMsg
// 语义仅针对巡检执行本身。
func (e *Engine) persist(ctx context.Context, res models.InspectionResult) (models.InspectionResult, error) {
	if err := e.save(ctx, &res); err != nil {
		return res, fmt.Errorf("inspection: 巡检结果落库失败 (instance=%d): %w", res.InstanceID, err)
	}
	return res, nil
}

// runRule 执行单条规则：超时、panic、error、非法 severity 全部收敛为
// unknown（失败关闭语义）。
//
// 超时实现取舍：采用同步执行 + context.WithTimeout 派生，而非
// goroutine + select 硬超时——后者无法对逃逸 goroutine recover panic
// （panic 会击穿进程），且泄漏的 goroutine 生命周期不可控。规则契约
// 要求尊重 ctx，B 阶段适配器 Query 均透传取消，派生 ctx 超时可真实
// 生效；对无视 ctx 的实现由适配器语句级超时兜底。
func (e *Engine) runRule(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter, rule registry.Rule) (res models.ItemResult) {
	defer func() {
		if p := recover(); p != nil {
			res = unknownItem(rule.ID(), fmt.Sprintf("规则执行 panic: %v", p))
		}
	}()

	rctx, cancel := context.WithTimeout(ctx, e.ruleTimeout)
	defer cancel()

	item, err := rule.Check(rctx, cfg, adapter)
	if err != nil {
		// 规则返回部分结果 + error 时以 error 为准（不可信）。
		return unknownItem(rule.ID(), "规则执行失败: "+err.Error())
	}

	// 防御收敛：实现契约要求 RuleID 由 ID() 标识，RuleID 为空回填；
	// severity 非五态一律收敛 unknown（不得被评分逻辑当作健康项）。
	if item.RuleID == "" {
		item.RuleID = rule.ID()
	}
	if !models.ValidSeverity(item.Severity) {
		// 非法 severity 说明实现未守契约，其伴随数据（Value/Threshold/
		// Detail 等）整体不可信——全部丢弃，只保留规则标识与收敛说明
		// （失败关闭：不保留任何可能被下游误读的字段）。
		return models.ItemResult{
			RuleID:   item.RuleID,
			Severity: models.SeverityUnknown,
			Detail:   fmt.Sprintf("规则返回非法 severity %q，伴随数据不可信已丢弃，收敛为 unknown", item.Severity),
		}
	}
	return item
}

// jsonRuleID 序列化兜底伪巡检项 ID（引擎级，区别于规则 ID）。
const jsonRuleID = "ENGINE-JSON"

// fallbackItemsJSON 构造序列化失败兜底 JSON：经 json.Marshal 产出
// （而非手写字面量拼接），编译器保证结构合法。
func fallbackItemsJSON(cause error) []byte {
	fallback, mErr := json.Marshal([]models.ItemResult{{
		RuleID:   jsonRuleID,
		Severity: models.SeverityUnknown,
		Detail:   "巡检项序列化失败: " + cause.Error(),
	}})
	if mErr != nil {
		// 双重保险：静态结构 Marshal 失败理论不可达；退化为无 detail
		// 的最小标记项。
		return []byte(`[{"rule_id":"ENGINE-JSON","severity":"unknown","detail":"巡检项序列化失败"}]`)
	}
	return fallback
}

// unknownItem 构造 unknown 巡检项。
func unknownItem(ruleID, detail string) models.ItemResult {
	return models.ItemResult{
		RuleID:   ruleID,
		Severity: models.SeverityUnknown,
		Detail:   detail,
	}
}

// truncate 按 UTF-8 字符安全截断到 max 字节（ErrorMsg 列宽兜底，
// 与 slowquery models.TruncateUTF8 同型实现，不跨包复用避免引入
// 反向依赖）。max <= 0 时返回空串。
func truncate(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := s[:max]
	// 最多回退 3 字节即可回到 rune 边界（UTF-8 最长 4 字节）。
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}
