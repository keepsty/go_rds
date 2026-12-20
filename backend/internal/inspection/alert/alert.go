// Package alert 实现自动巡检的告警引擎（GORDS 阶段 E / E4a，语义对齐
// 参考方案 inspector/alerter.py §7.7）。
//
// 职责：告警规则匹配（category 通配 + severity 有序匹配）、进程内 cooldown
// 防重复告警、告警记录落库与渠道通知。
//
// 持久化口径（用户指令修正，覆盖原"内存保留最近 200 条"设计）：告警历史
// 一律落 MySQL（inspection_alerts 表，AutoMigrate 由 bootstrap 注册），
// 本包不做任何内存历史保留——内存仅保留 cooldown 时间戳（防重复告警的
// 冷却机制本身合法，不是业务记录）。
//
// 匹配语义：
//   - Category "*" 匹配全部分类，否则精确匹配；
//   - MinSeverity 有序匹配（info < warning < critical）：规则级别 ≤ finding
//     有效级别即命中——规则 warning 会命中 warning 与 critical；
//   - Metric 阈值比较（从 ItemResult.Value 提取数值按 operator/threshold
//     比较）本期不实现，见 config.InspectionAlertRule 注释的扩展点钉住。
//
// 评估时序（两步协作）：Evaluate 只读匹配（不写冷却不通知）→ 调用方
// 落库（SaveAlerts）→ 落库成功后 Commit（登记冷却 + 渠道通知）——
// 落库失败不 Commit，冷却未登记、下轮重发（失败不吞告警）。
package alert

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/keepsty/go_rds/internal/inspection/governance"
	"github.com/keepsty/go_rds/internal/inspection/models"

	"gorm.io/gorm"
)

// ---------- 模型：inspection_alerts ----------

// InspectionAlert 单条告警历史记录（一次规则命中一批 finding 落一条）。
type InspectionAlert struct {
	ID         uint64 `gorm:"primaryKey;autoIncrement" json:"id"`
	InstanceID uint   `gorm:"index:idx_alert_inst_time,priority:1;not null;comment:平台实例ID" json:"instance_id"`
	DBType     string `gorm:"size:16;comment:数据库类型" json:"db_type"`
	Category   string `gorm:"size:64;comment:告警分类" json:"category"`
	// RuleID 命中的告警规则标识（Rule.Key，category|min_severity），区别于
	// 巡检规则 ID（后者在 Message 内逐条列出）。
	RuleID    string    `gorm:"size:64;comment:告警规则标识" json:"rule_id"`
	Severity  string    `gorm:"size:16;comment:告警级别（规则 MinSeverity）" json:"severity"`
	Message   string    `gorm:"size:512;comment:告警内容摘要" json:"message"`
	CreatedAt time.Time `gorm:"index:idx_alert_inst_time,priority:2" json:"created_at"`
}

// TableName 表名。
func (InspectionAlert) TableName() string { return "inspection_alerts" }

// SaveAlerts 批量写入告警历史（db 由调用方提供，通常为平台库连接）。
// alerts 为空直接返回 nil；逐条写入，单条失败立即返回错误（调用方记日志，
// 不影响巡检主流程——与 Prometheus 推送同口径：告警失败绝不阻塞巡检）。
func SaveAlerts(ctx context.Context, db *gorm.DB, alerts []InspectionAlert) error {
	if db == nil {
		return gorm.ErrInvalidDB
	}
	for i := range alerts {
		if err := db.WithContext(ctx).Create(&alerts[i]).Error; err != nil {
			return err
		}
	}
	return nil
}

// ---------- 告警规则 ----------

// Rule 单条告警规则（config.inspection.alert_rules 列表项的运行时形态）。
type Rule struct {
	// Category "*" 或分类 slug。
	Category string
	// MinSeverity critical/warning/info（有序匹配，非法值永不命中）。
	MinSeverity string
	// CooldownMinutes 同 (规则, 实例) 告警冷却分钟数；<=0 取 DefaultCooldown。
	CooldownMinutes int
}

// DefaultCooldown 未配置 cooldown_minutes 时的默认冷却时长（参考方案口径）。
const DefaultCooldown = 30 * time.Minute

// Key 规则标识：cooldown key 组成部分 + InspectionAlert.RuleID 落库值。
func (r Rule) Key() string { return r.Category + "|" + r.MinSeverity }

// Cooldown 规则生效冷却时长（<=0 归一为默认值）。
func (r Rule) Cooldown() time.Duration {
	if r.CooldownMinutes <= 0 {
		return DefaultCooldown
	}
	return time.Duration(r.CooldownMinutes) * time.Minute
}

// severityRank 有效级别有序值（info < warning < critical）。治理口径三级，
// 与 governance.EffectiveSeverity 的输出域一致；五态 ok 已在治理口径映射
// 为 info，unknown/not_applicable 不产出 finding（不会进入本包）。
var severityRank = map[string]int{
	governance.SeverityInfo: 1,
	models.SeverityWarning:  2,
	models.SeverityCritical: 3,
}

// MatchRule 判断单条 finding 是否命中规则（纯函数）。
//
// severity 有序匹配：规则级别 ≤ finding 级别即命中；规则 MinSeverity 非法
// 或 finding 级别非法 → 不命中（fail-closed：坏配置不产生噪声告警）。
func MatchRule(rule Rule, f Finding) bool {
	rank, ok := severityRank[f.Severity]
	if !ok {
		return false
	}
	minRank, ok := severityRank[rule.MinSeverity]
	if !ok {
		return false
	}
	if rank < minRank {
		return false
	}
	if rule.Category == "*" || rule.Category == "" {
		return true
	}
	return rule.Category == f.Category
}

// Finding 告警评估的输入 finding（从巡检结果 ItemsJSON 拆平而来，severity
// 为治理口径有效级别——override 优先，由调用方经 governance 计算后传入）。
type Finding struct {
	// RuleID 产生该 finding 的巡检规则 ID（消息摘要用）。
	RuleID   string
	Category string
	// Severity 有效级别：critical/warning/info。
	Severity string
	Detail   string
}

// ---------- Alerter ----------

// NotifyFunc 告警通知 seam：生产实现走 pkg/notifier 渠道（钉钉/企微，
// 见 api/wiring.go inspectionNotify），测试注入假实现。入参为完整告警
// 记录（Message 内含实例/规则/级别/finding 摘要文本）。
type NotifyFunc func(alert InspectionAlert)

// Alerter 告警引擎：规则 × finding 匹配 + 进程内 cooldown。
//
// cooldown 内存口径说明：key = rule.Key():instanceID，值为冷却到期时刻；
// TTL 过期自动重新告警。条目规模 = 规则数 × 实例数（进程级、量级有限），
// 超过 maxCooldownEntries 时机会性清理过期条目防无界增长。
type Alerter struct {
	mu       sync.Mutex
	cooldown map[string]time.Time
	now      func() time.Time
	notify   NotifyFunc
}

// maxCooldownEntries cooldown map 机会性清理阈值。
const maxCooldownEntries = 10000

// NewAlerter 创建告警引擎。notify 为 nil 时不做渠道通知（仅落库，调用方
// 决定是否需要）。
func NewAlerter(notify NotifyFunc) *Alerter {
	return &Alerter{
		cooldown: make(map[string]time.Time),
		now:      time.Now,
		notify:   notify,
	}
}

// Evaluate 对单实例一轮巡检的 findings 评估全部规则（只读口径）。
//
// 时序契约（E4 质量审查修正）：Evaluate 只做匹配 + 冷却检查（**读**），
// 不写冷却、不通知——返回命中的告警记录（已填 Message/CreatedAt），由
// 调用方落库（SaveAlerts）；落库成功后必须调 Commit 登记冷却并触发渠道
// 通知。落库失败不 Commit：冷却未登记，下一轮评估仍命中（失败重发
// 语义——落库失败不吞告警）。findings 内同规则命中多条 finding 时合并
// 为一条告警记录（Message 逐条摘要，截断到列宽）。
//
// 并发窗口说明：Evaluate 与 Commit 之间同 (规则, 实例) 的并发评估会因
// 冷却未登记而重复命中——调度轮内互斥（SetNX 锁）+ 手动触发单实例防
// 重入（409）已把窗口压缩到"调度与手动同时命中同一实例"的边缘场景；
// 重复代价是多一条告警记录而非丢告警（fail-open 取舍）。
func (a *Alerter) Evaluate(rules []Rule, instanceID uint, dbType string, findings []Finding) []InspectionAlert {
	if len(rules) == 0 || len(findings) == 0 {
		return nil
	}

	now := a.now()
	fired := make([]InspectionAlert, 0)

	a.mu.Lock()
	for _, rule := range rules {
		matched := make([]Finding, 0)
		for _, f := range findings {
			if MatchRule(rule, f) {
				matched = append(matched, f)
			}
		}
		if len(matched) == 0 {
			continue
		}

		key := cooldownKey(rule, instanceID)
		if until, ok := a.cooldown[key]; ok && now.Before(until) {
			continue // 冷却期内，跳过
		}

		alert := InspectionAlert{
			InstanceID: instanceID,
			DBType:     dbType,
			Category:   rule.Category,
			RuleID:     rule.Key(),
			Severity:   rule.MinSeverity,
			Message:    BuildMessage(instanceID, dbType, rule, matched),
			CreatedAt:  now,
		}
		fired = append(fired, alert)
	}
	a.mu.Unlock()
	return fired
}

// Commit 落库成功后的登记（与 Evaluate 两步协作，见其时序契约）：
// 写冷却 + 渠道通知。fired 必须是 Evaluate 返回且已成功落库的告警；
// 冷却时长按 rules 回查（评估与提交之间配置变更的告警按 DefaultCooldown
// 兜底）。未 Commit 的告警冷却未登记，下一轮评估仍命中（重发）。
// 已在冷却期内的告警跳过登记与通知（重复提交幂等，防重复告警）。
// 通知在锁外执行：渠道 webhook 为同步网络调用（10s 级超时），持锁通知
// 会串行化所有实例的评估。
func (a *Alerter) Commit(rules []Rule, fired []InspectionAlert) {
	if len(fired) == 0 {
		return
	}
	now := a.now()
	durations := make(map[string]time.Duration, len(rules))
	for _, r := range rules {
		durations[r.Key()] = r.Cooldown()
	}

	toNotify := make([]InspectionAlert, 0, len(fired))
	a.mu.Lock()
	for _, f := range fired {
		key := cooldownKey(Rule{Category: f.Category, MinSeverity: f.Severity}, f.InstanceID)
		if until, ok := a.cooldown[key]; ok && now.Before(until) {
			continue // 冷却期内：已登记已通知，跳过（幂等）
		}
		duration, ok := durations[f.RuleID]
		if !ok {
			duration = DefaultCooldown
		}
		a.cooldown[key] = now.Add(duration)
		a.maybePruneLocked(now)
		toNotify = append(toNotify, f)
	}
	a.mu.Unlock()

	if a.notify != nil {
		for _, f := range toNotify {
			a.notify(f)
		}
	}
}

// cooldownKey cooldown map 的键（规则标识 + 实例）。
func cooldownKey(rule Rule, instanceID uint) string {
	return fmt.Sprintf("%s:%d", rule.Key(), instanceID)
}

// maybePruneLocked cooldown 条目超阈值时清理已过期条目（调用方须持锁）。
func (a *Alerter) maybePruneLocked(now time.Time) {
	if len(a.cooldown) < maxCooldownEntries {
		return
	}
	for k, until := range a.cooldown {
		if now.After(until) {
			delete(a.cooldown, k)
		}
	}
}

// maxMessageLen InspectionAlert.Message 列宽（size:512）对应的写入前截断
// 长度（留余量防多字节字符边界差异）。
const maxMessageLen = 500

// maxDetailLen 单条 finding Detail 在消息内的摘要截断长度。
const maxDetailLen = 80

// BuildMessage 构造告警消息摘要：实例/分类/规则/级别/Detail 摘要。
// 总长截断到 maxMessageLen（UTF-8 字符安全），通知与落库共用同一文本。
func BuildMessage(instanceID uint, dbType string, rule Rule, findings []Finding) string {
	var b strings.Builder
	fmt.Fprintf(&b, "【GoRDS巡检告警】instance=%d db_type=%s", instanceID, dbType)
	fmt.Fprintf(&b, "\n规则: %s 级别: %s", rule.Key(), rule.MinSeverity)
	fmt.Fprintf(&b, "\n命中 %d 项:", len(findings))

	// 稳定输出顺序：按 RuleID/Category/Detail 字典序（评估输入本身无序）。
	sorted := make([]Finding, len(findings))
	copy(sorted, findings)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].RuleID != sorted[j].RuleID {
			return sorted[i].RuleID < sorted[j].RuleID
		}
		if sorted[i].Category != sorted[j].Category {
			return sorted[i].Category < sorted[j].Category
		}
		return sorted[i].Detail < sorted[j].Detail
	})

	for _, f := range sorted {
		detail := truncate(f.Detail, maxDetailLen)
		fmt.Fprintf(&b, "\n- [%s] %s(%s): %s", f.RuleID, f.Category, f.Severity, detail)
	}
	return truncate(b.String(), maxMessageLen)
}

// truncate 按 UTF-8 字符安全截断到 max 字节（与 engine.truncate 同型实现，
// 不跨包复用避免反向依赖）。max <= 0 返回空串。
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
