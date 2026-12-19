// Package registry 定义巡检规则注册中心与 Rule 契约（GORDS 阶段 E / E1）。
//
// Rule 是 E3 三个并行规则实现（连接/复制/资源类）的统一契约：
//
//   - Check 由 engine 逐条调用，adapter 由 engine 按实例 db_type 提供
//     （能力校验在 engine 完成——RequireCapability(metadata.read)，规则内
//     不必重复校验，直接断言 SQLAdapter 等具体接口使用；断言失败应返回
//     unknown 而非 panic）；
//   - panic 必须由 engine recover——Rule 实现内不需要自行处理；
//   - 规则必须尊重 ctx：单规则超时由 engine 以 context.WithTimeout 施加，
//     超时表现为 Check 收到已取消的 ctx（失败关闭语义：规则应返回
//     error/unknown，不得忽略取消伪装成 ok）。
package registry

import (
	"context"
	"reflect"
	"sort"
	"sync"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/models"
)

// DefaultRuleVersion 规则集版本（规则变更时人工 bump 本常量）。
// 版本随每条 InspectionResult 落库，历史结果可按版本回溯到当时的
// 规则语义——bump 时须保证新规则 ID 不与旧版本冲突或已明确弃用。
const DefaultRuleVersion = "v1"

// Rule 单条巡检规则契约（E3 各规则实现必须与该签名一致）。
type Rule interface {
	// ID 规则唯一标识，如 MYSQL-CONN-001（前缀标数据库族，序号同族内递增）。
	ID() string
	// ApplyTo 适用数据库类型；engine 按 ByType 过滤后执行。
	ApplyTo() []database.DatabaseType
	// Check 执行单条巡检规则；adapter 由 engine 按实例 db_type 提供
	// （能力校验后）。返回 ItemResult（一条规则一个结果；severity 五态）。
	// panic 必须由 engine recover——Rule 实现内不需要自行处理。
	Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error)
}

// Registry 巡检规则注册中心。仅在启动阶段注册，读取并发安全。
// nil/空 ID/空 ApplyTo/重复注册直接 panic（启动期 fail-fast，
// 与 database.Registry 的适配器注册语义一致）。
type Registry struct {
	mu    sync.RWMutex
	rules []Rule // 注册时即按 ID 字典序插入，保证 ByType 输出稳定
}

// NewRegistry 创建空注册中心（规则集版本恒为 DefaultRuleVersion）。
func NewRegistry() *Registry {
	return &Registry{}
}

// Version 返回规则集版本。
func (r *Registry) Version() string { return DefaultRuleVersion }

// Register 注册规则。r 为 nil（含类型化 nil）、ID 为空、ApplyTo 为空
// （含含空元素）、ID 重复时 panic。
func (r *Registry) Register(rule Rule) {
	if isNilRule(rule) {
		panic("inspection: register nil rule")
	}
	if rule.ID() == "" {
		panic("inspection: register rule with empty ID")
	}
	applyTo := rule.ApplyTo()
	if len(applyTo) == 0 {
		panic("inspection: rule " + rule.ID() + " has empty ApplyTo")
	}
	for _, t := range applyTo {
		if t == "" {
			panic("inspection: rule " + rule.ID() + " has empty ApplyTo entry")
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	for _, existing := range r.rules {
		if existing.ID() == rule.ID() {
			panic("inspection: rule already registered: " + rule.ID())
		}
	}

	// 注册期按 ID 字典序插入（编译期排序）：ByType 输出顺序确定，
	// 巡检项结果顺序跨版本稳定，便于结果比对与评分回归。
	idx := sort.Search(len(r.rules), func(i int) bool {
		return r.rules[i].ID() > rule.ID()
	})
	r.rules = append(r.rules, nil)
	copy(r.rules[idx+1:], r.rules[idx:])
	r.rules[idx] = rule
}

// ByType 返回适用指定数据库类型的规则（按 ID 字典序），返回切片为
// 拷贝，调用方可安全修改。无适用规则时返回空切片（非 nil）。
func (r *Registry) ByType(dbType database.DatabaseType) []Rule {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]Rule, 0, len(r.rules))
	for _, rule := range r.rules {
		for _, t := range rule.ApplyTo() {
			if t == dbType {
				out = append(out, rule)
				break
			}
		}
	}
	return out
}

// isNilRule 判断接口值为 nil 或持有 nil 指针（避免类型化 nil 通过 == nil
// 检查，与 database.Registry 的 isNilAdapter 同型实现）。
func isNilRule(rule Rule) bool {
	if rule == nil {
		return true
	}
	v := reflect.ValueOf(rule)
	switch v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func:
		return v.IsNil()
	default:
		return false
	}
}
