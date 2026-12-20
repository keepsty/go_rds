// 巡检执行接线（GORDS 阶段 E / E4a）：手动触发与定时调度共用的单实例
// 执行链 + 全量轮询 runner。
//
// 职责：
//   - 组装生产引擎（rules.DefaultRegistry + 模块内适配器 Registry +
//     models.SaveResult 落库闭包）；
//   - 单实例一轮巡检的后处理链：finding 拆平（override 有效级别）→
//     告警评估与落库 → Prometheus critical 推送（失败仅告警日志，
//     绝不阻塞巡检）；
//   - 全量轮询（cron 入口）：Redis SetNX 锁互斥、有界并发 2、失败退避
//     跳过（参考方案 scheduler/redis_slowlog 模式）；
//   - 手动触发的进程内防重入（409）与冷却（429）。
//
// 业务状态持久化口径（用户指令修正）：告警记录与推送状态一律落 MySQL
// （inspection_alerts / prometheus_push_state），本文件内存仅保留
// cooldown/重入标记两类进程级限流状态（防重复告警与防并发重入的机制
// 本身合法，不是业务记录）。
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/keepsty/go_rds/internal/config"
	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/database/clickhouse"
	"github.com/keepsty/go_rds/internal/database/doris"
	"github.com/keepsty/go_rds/internal/database/redis"
	"github.com/keepsty/go_rds/internal/database/tidb"
	"github.com/keepsty/go_rds/internal/inspection/alert"
	"github.com/keepsty/go_rds/internal/inspection/engine"
	"github.com/keepsty/go_rds/internal/inspection/governance"
	"github.com/keepsty/go_rds/internal/inspection/models"
	"github.com/keepsty/go_rds/internal/inspection/prom"
	"github.com/keepsty/go_rds/internal/inspection/rules"
	"github.com/keepsty/go_rds/pkg/utils"

	commonModels "github.com/keepsty/go_rds/internal/common/models"

	"gorm.io/gorm"
)

// ---------- 适配器注册中心（模块内懒初始化，对齐 das/services 口径） ----------

var (
	adapterOnce sync.Once
	adapterReg  *database.Registry
)

// getAdapterRegistry 巡检专用适配器 Registry：包内懒初始化，注册巡检
// 覆盖的全部类型（MySQL/TiDB/ClickHouse/Doris/Redis）。能力门控由
// engine.Run 内 RequireCapability(CapMetadata) 完成。
func getAdapterRegistry() *database.Registry {
	adapterOnce.Do(func() {
		reg := database.NewRegistry()
		reg.Register(tidb.NewMySQL())
		reg.Register(tidb.New())
		reg.Register(clickhouse.New())
		reg.Register(doris.New())
		reg.Register(redis.New())
		adapterReg = reg
	})
	return adapterReg
}

// ---------- 告警引擎单例（E4 质量审查修正） ----------

var (
	alerterOnce sync.Once
	alerter     *alert.Alerter
)

// getAlerter 告警引擎包级单例：cooldown map 必须跨轮/跨请求存活——若每次
// 新建 Alerter，冷却永不命中，config.inspection.alert_rules 的
// cooldown_minutes 成为死配置（同一 critical 每轮必告警）。生产通知渠道
// 为 inspectionNotify；测试注入独立实例（不走单例）。
func getAlerter() *alert.Alerter {
	alerterOnce.Do(func() {
		alerter = alert.NewAlerter(inspectionNotify)
	})
	return alerter
}

// ---------- Runner seam 与依赖 ----------

// InstanceRunner 单实例巡检执行 seam：*engine.Engine 天然满足；
// 测试注入 mock 验证调度逻辑（mock engine 离线测试要求）。
type InstanceRunner interface {
	Run(ctx context.Context, cfg database.ConnectionConfig, dbType database.DatabaseType) (models.InspectionResult, error)
}

// LogFunc 日志 seam：生产接线 global.App.Log，测试注入收集器。
type LogFunc func(format string, args ...interface{})

// nopLog 默认空日志（测试未注入时兜底，避免 nil 调用 panic）。
func nopLog(format string, args ...interface{}) {}

// DecryptFunc 密码解密 seam：生产接线 pkg/utils.Decrypt，测试注入透传。
type DecryptFunc func(cipherBase64 string) (string, error)

// InstanceDeps 单实例执行链依赖（生产由 buildDeps 组装，测试注入 mock）。
type InstanceDeps struct {
	DB         *gorm.DB
	Runner     InstanceRunner
	Alerter    *alert.Alerter
	Pusher     *prom.Pusher
	AlertRules []alert.Rule
	Decrypt    DecryptFunc
	Log        LogFunc
}

// InstanceRunSummary 单实例一轮执行的摘要（手动触发响应体）。
type InstanceRunSummary struct {
	InstanceID uint   `json:"instance_id"`
	DBType     string `json:"db_type"`
	Status     string `json:"status"`
	Score      int    `json:"score"`
	RuleCount  int    `json:"rule_count"`
	// AlertCount 本轮命中并落库的告警条数。
	AlertCount int `json:"alert_count"`
	// Pushed Prometheus 推送是否执行（URL 未配置时为 false）。
	Pushed  bool   `json:"pushed"`
	Message string `json:"message,omitempty"`
}

// buildRunner 组装生产引擎（落库闭包绑定平台库连接）。
func buildRunner(db *gorm.DB) InstanceRunner {
	return engine.NewEngine(rules.DefaultRegistry(), getAdapterRegistry(),
		func(ctx context.Context, r *models.InspectionResult) error {
			return models.SaveResult(ctx, db, r)
		})
}

// buildInstanceDeps 生产依赖组装（手动触发/调度共用）。Alerter 取包级
// 单例：手动触发与定时调度共用同一 cooldown（跨轮/跨请求生效）。
func buildInstanceDeps(db *gorm.DB, cfg config.Inspection) *InstanceDeps {
	return &InstanceDeps{
		DB:         db,
		Runner:     buildRunner(db),
		Alerter:    getAlerter(),
		Pusher:     prom.NewPusher(cfg.Prometheus.PushgatewayURL, cfg.Prometheus.JobName),
		AlertRules: alertRulesFromConfig(cfg),
		Decrypt:    utils.Decrypt,
		Log:        productionLog,
	}
}

// productionLog 生产日志接线。
func productionLog(format string, args ...interface{}) {
	// global.App.Log 由 bootstrap.InitializeLog 保证非 nil；防御 nil
	//（单测/极端场景）静默降级。
	if globalLog != nil {
		globalLog(fmt.Sprintf(format, args...))
	}
}

// alertRulesFromConfig 配置告警规则 → 运行时规则；空配置启用默认一条
// critical 全分类（默认口径）。
func alertRulesFromConfig(cfg config.Inspection) []alert.Rule {
	if len(cfg.AlertRules) == 0 {
		return []alert.Rule{{Category: "*", MinSeverity: models.SeverityCritical}}
	}
	out := make([]alert.Rule, 0, len(cfg.AlertRules))
	for _, r := range cfg.AlertRules {
		out = append(out, alert.Rule{
			Category:        r.Category,
			MinSeverity:     r.MinSeverity,
			CooldownMinutes: r.CooldownMinutes,
		})
	}
	return out
}

// ---------- 单实例执行链 ----------

// loadInstance 按平台 ID 加载实例配置。
func loadInstance(db *gorm.DB, instanceID uint) (*commonModels.InsightInstances, error) {
	var inst commonModels.InsightInstances
	if err := db.Take(&inst, instanceID).Error; err != nil {
		return nil, fmt.Errorf("加载实例 %d 失败: %w", instanceID, err)
	}
	return &inst, nil
}

// runInstanceOnce 对单实例执行一轮巡检并完成告警/推送后处理（手动触发
// 与调度共用；结果落库由 Runner 内部闭包完成）。
//
// 失败语义：巡检执行错误原样返回（调度层按"失败退避跳过"处理，手动
// 触发直接报错）；告警/推送失败仅记日志不阻塞（返回的 summary 仍有效）。
func runInstanceOnce(ctx context.Context, deps *InstanceDeps, inst *commonModels.InsightInstances) (InstanceRunSummary, error) {
	log := deps.Log
	if log == nil {
		log = nopLog
	}
	summary := InstanceRunSummary{InstanceID: uint(inst.ID)}

	dbType := database.DatabaseType(inst.DbType)
	summary.DBType = string(dbType)

	plainPassword, err := deps.Decrypt(inst.Password)
	if err != nil {
		return summary, fmt.Errorf("解密实例 %d 密码失败: %w", inst.ID, err)
	}
	cfg := database.ConnectionConfig{
		InstanceID: uint(inst.ID),
		Host:       inst.Hostname,
		Port:       inst.Port,
		User:       inst.User,
		Password:   plainPassword,
	}

	res, err := deps.Runner.Run(ctx, cfg, dbType)
	if err != nil {
		return summary, fmt.Errorf("实例 %d 巡检执行失败: %w", inst.ID, err)
	}
	summary.Status = res.Status
	summary.Score = res.Score
	summary.Message = res.ErrorMsg

	// 后处理链：finding 拆平（有效级别）→ 告警 → Prometheus 推送。
	findings, riskFindings, err := extractActiveFindings(ctx, deps.DB, res, string(dbType))
	if err != nil {
		// 拆平失败不影响巡检结果本身（结果已落库），仅后处理降级。
		log("实例 %d finding 拆平失败: %v", inst.ID, err)
		return summary, nil
	}

	if deps.Alerter != nil && len(findings) > 0 {
		// 两步时序：Evaluate 只读匹配 → SaveAlerts 落库 → 成功后 Commit
		// （登记冷却 + 通知）。落库失败不 Commit：冷却未登记，下一轮评估
		// 仍命中（落库失败不吞告警，可重发）。
		fired := deps.Alerter.Evaluate(deps.AlertRules, uint(inst.ID), string(dbType), findings)
		if len(fired) > 0 {
			if err := alert.SaveAlerts(ctx, deps.DB, fired); err != nil {
				log("实例 %d 告警落库失败（冷却未登记，下轮重发）: %v", inst.ID, err)
			} else {
				summary.AlertCount = len(fired)
				deps.Alerter.Commit(deps.AlertRules, fired)
			}
		}
	}

	if deps.Pusher != nil {
		summary.Pushed = !deps.Pusher.Disabled()
		if summary.Pushed {
			// 推送失败仅 warning 不阻塞巡检（参考方案 §7.9 口径）。
			if err := prom.PushRiskFindings(ctx, deps.DB, deps.Pusher,
				uint(inst.ID), inst.Hostname, string(dbType), riskFindings); err != nil {
				log("实例 %d Prometheus 推送失败: %v", inst.ID, err)
			}
		}
	}

	summary.RuleCount = countItems(res)
	return summary, nil
}

// countItems 统计本轮巡检项数（ItemsJSON 解析失败返回 0——不影响主流程）。
func countItems(res models.InspectionResult) int {
	items, err := parseItems(res)
	if err != nil {
		return 0
	}
	return len(items)
}

// parseItems 反序列化 ItemsJSON 为巡检项数组（services/runner 共用）。
func parseItems(res models.InspectionResult) ([]models.ItemResult, error) {
	items := make([]models.ItemResult, 0)
	if res.ItemsJSON == "" {
		return items, nil
	}
	if err := json.Unmarshal([]byte(res.ItemsJSON), &items); err != nil {
		return nil, err
	}
	return items, nil
}

// extractActiveFindings 从一轮巡检结果拆平活跃 finding（治理口径）：
//
//   - FindingKey 为空 / unknown / not_applicable 不产出（§17.1 口径，
//     与 governance.ExtractFindings 一致）；
//   - severity 为治理口径三级（governance.GovernanceSeverity 映射），
//     再按 finding_status 的 override 计算有效级别（EffectiveSeverity
//     语义：override 非空合法即生效，绝不改原始 severity）；
//   - 有效级别 == critical 的条目同时产出 Prometheus 推送集合。
//
// override 批量读取（governance.BatchGetByFingerprints），单实例一轮
// finding 数 = 规则数（15 上限），无分页压力。
func extractActiveFindings(ctx context.Context, db *gorm.DB, res models.InspectionResult, dbType string) ([]alert.Finding, []prom.RiskFinding, error) {
	items, err := parseItems(res)
	if err != nil {
		return nil, nil, fmt.Errorf("解析 ItemsJSON 失败: %w", err)
	}

	type candidate struct {
		item models.ItemResult
		// fp 引擎派生指纹（缺失时按统一编码兜底，三处一致原则 §17.1）。
		fp string
	}
	candidates := make([]candidate, 0)
	keys := make([]governance.FingerprintKey, 0)
	for _, item := range items {
		if item.FindingKey == "" {
			continue
		}
		// unknown/not_applicable 不产出（不可信数据/规则不适用，与
		// governance.ExtractFindings 口径一致）。
		if governance.GovernanceSeverity(item.Severity) == "" {
			continue
		}
		fp := item.Fingerprint
		if fp == "" {
			// 引擎派生字段缺失时按统一编码兜底（三处一致原则 §17.1）。
			fp = governance.Fingerprint(item.FindingKey)
		}
		candidates = append(candidates, candidate{item: item, fp: fp})
		keys = append(keys, governance.FingerprintKey{
			InstanceID:  res.InstanceID,
			Category:    item.Category,
			Fingerprint: fp,
		})
	}
	if len(candidates) == 0 {
		return []alert.Finding{}, []prom.RiskFinding{}, nil
	}

	statusMap, err := governance.BatchGetByFingerprints(ctx, db, keys)
	if err != nil {
		return nil, nil, fmt.Errorf("批量读取 finding 状态失败: %w", err)
	}

	findings := make([]alert.Finding, 0, len(candidates))
	risk := make([]prom.RiskFinding, 0)
	for _, cand := range candidates {
		item := cand.item
		key := governance.FingerprintKey{InstanceID: res.InstanceID, Category: item.Category, Fingerprint: cand.fp}
		override := ""
		if st, ok := statusMap[key]; ok {
			override = st.SeverityOverride
		}

		// 有效级别：直调 governance.EffectiveSeverity（E4 质量审查修正，
		// 消除就地重实现与包内语义的漂移）。入参为五态原始值 item.Severity
		// ——ok→info 映射、override 非空合法即生效、unknown/not_applicable
		// 透传均由包内承担。
		effective := governance.EffectiveSeverity(item.Severity, override)

		findings = append(findings, alert.Finding{
			RuleID:   item.RuleID,
			Category: item.Category,
			Severity: effective,
			Detail:   item.Detail,
		})
		if effective == models.SeverityCritical {
			risk = append(risk, prom.RiskFinding{
				Component:   dbType,
				Category:    item.Category,
				Fingerprint: cand.fp,
				Name:        item.RuleID,
				Severity:    models.SeverityCritical,
			})
		}
	}
	return findings, risk, nil
}

// ---------- 全量轮询（cron 入口） ----------

// RoundLock 轮询互斥锁 seam：*redis.Client 天然满足；测试注入假实现。
type RoundLock interface {
	SetNX(ctx context.Context, key string, value interface{}, expiration time.Duration) (bool, error)
	Del(ctx context.Context, keys ...string) error
}

// RoundDeps 全量轮询依赖（生产由 RunInspectionRound 组装，测试注入）。
type RoundDeps struct {
	DB     *gorm.DB
	Lock   RoundLock // nil = 无锁（测试/Redis 未配置场景，直接执行）
	Cfg    config.Inspection
	Runner InstanceRunner
	// Decrypt 生产接线 utils.Decrypt；测试注入透传。
	Decrypt DecryptFunc
	// Alerter/Pusher 单实例后处理复用。
	Alerter *alert.Alerter
	Pusher  *prom.Pusher
	Log     LogFunc
	Now     func() time.Time
}

// roundLockKey 轮询互斥锁键。
const roundLockKey = "inspection:round:lock"

// DefaultCron 调度表达式默认值（config.inspection.cron 为空时取用；
// robfig/cron 五段标准语法，默认每 12 小时一轮）。
const DefaultCron = "0 */12 * * *"

// roundLockTTL 锁 TTL：一轮巡检为秒级（15 规则/实例 + 10s 规则超时上限），
// TTL 取 30 分钟兜底异常进程残留（到期自动释放，下一轮恢复）。
const roundLockTTL = 30 * time.Minute

// roundConcurrency 全量轮询有界并发数。
const roundConcurrency = 2

// RoundSummary 一轮轮询的执行摘要（日志输出）。
type RoundSummary struct {
	Total    int    `json:"total"`
	OK       int    `json:"ok"`
	Failed   int    `json:"failed"`
	Alerts   int    `json:"alerts"`
	Skipped  bool   `json:"skipped"`
	Duration string `json:"duration"`
}

// RunInspectionRound 生产入口（bootstrap/cron 注册调用）：
// config.inspection.enabled=false 时 no-op；Redis SetNX 互斥；遍历全部
// 实例有界并发执行，完成后输出摘要日志。
func RunInspectionRound() {
	cfg := globalAppConfig()
	if !cfg.Enabled {
		return // 整体开关：false 时不执行（bootstrap 侧同样不注册任务）
	}
	db := globalDB()
	deps := RoundDeps{
		DB:      db,
		Lock:    globalRedis(),
		Cfg:     cfg,
		Runner:  buildRunner(db),
		Decrypt: utils.Decrypt,
		Alerter: getAlerter(), // 包级单例：调度与手动触发共用 cooldown
		Pusher:  prom.NewPusher(cfg.Prometheus.PushgatewayURL, cfg.Prometheus.JobName),
		Log:     productionLog,
		Now:     time.Now,
	}
	summary := runRound(context.Background(), deps)
	productionLog("巡检轮询完成: total=%d ok=%d failed=%d alerts=%d skipped=%v 耗时=%s",
		summary.Total, summary.OK, summary.Failed, summary.Alerts, summary.Skipped, summary.Duration)
}

// runRound 轮询核心（离线可测）：锁互斥 → 实例清单 → 有界并发逐实例
// runInstanceOnce → 摘要。
//
// 失败退避：单实例失败记日志继续下一实例（本轮跳过，下轮自然重试）——
// 不重试不熔断（12h 周期下重试意义有限，参考方案 redis_slowlog 的
// "上一轮没扫完跳过本轮"语义由锁互斥承担）。
func runRound(ctx context.Context, deps RoundDeps) RoundSummary {
	log := deps.Log
	if log == nil {
		log = nopLog
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	summary := RoundSummary{}
	start := now()

	// 锁互斥：上一轮未结束跳过本轮（SetNX 失败即获取失败）。
	if deps.Lock != nil {
		ok, err := deps.Lock.SetNX(ctx, roundLockKey, "1", roundLockTTL)
		if err != nil {
			log("巡检轮询锁获取失败（本轮跳过）: %v", err)
			summary.Skipped = true
			summary.Duration = now().Sub(start).String()
			return summary
		}
		if !ok {
			log("上一轮巡检未结束，本轮跳过（锁: %s）", roundLockKey)
			summary.Skipped = true
			summary.Duration = now().Sub(start).String()
			return summary
		}
		defer func() {
			_ = deps.Lock.Del(ctx, roundLockKey)
		}()
	}

	// 实例清单：全部受管实例（巡检对象为全量，无 opt-in 过滤）。
	instances := make([]commonModels.InsightInstances, 0)
	if err := deps.DB.WithContext(ctx).Find(&instances).Error; err != nil {
		log("巡检轮询读取实例清单失败: %v", err)
		summary.Duration = now().Sub(start).String()
		return summary
	}
	summary.Total = len(instances)

	// 有界并发 worker pool。
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, roundConcurrency)
	for i := range instances {
		wg.Add(1)
		go func(inst commonModels.InsightInstances) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			instanceDeps := &InstanceDeps{
				DB:         deps.DB,
				Runner:     deps.Runner,
				Alerter:    deps.Alerter,
				Pusher:     deps.Pusher,
				AlertRules: alertRulesFromConfig(deps.Cfg),
				Decrypt:    deps.Decrypt,
				Log:        log,
			}
			s, err := runInstanceOnce(ctx, instanceDeps, &inst)

			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				summary.Failed++
				log("巡检实例 %d 失败（退避跳过）: %v", inst.ID, err)
				return
			}
			summary.OK++
			summary.Alerts += s.AlertCount
		}(instances[i])
	}
	wg.Wait()

	summary.Duration = now().Sub(start).String()
	return summary
}

// ---------- 手动触发的进程级限流（409/429） ----------

// manualCooldown 手动触发同实例冷却间隔。
const manualCooldown = 60 * time.Second

var (
	runStateMu       sync.Mutex
	runningInstances = map[uint]struct{}{}
	lastManualRun    = map[uint]time.Time{}
)

// tryAcquireRun 尝试获取单实例手动执行权：防重入 + 冷却。
// 返回 (ok, isReentry)：ok=false 时 isReentry 区分 409（重入）与 429（冷却）。
func tryAcquireRun(instanceID uint, now time.Time) (bool, bool) {
	runStateMu.Lock()
	defer runStateMu.Unlock()

	if _, ok := runningInstances[instanceID]; ok {
		return false, true
	}
	if last, ok := lastManualRun[instanceID]; ok && now.Sub(last) < manualCooldown {
		return false, false
	}
	runningInstances[instanceID] = struct{}{}
	return true, false
}

// releaseRun 释放执行权并记录冷却起点。
func releaseRun(instanceID uint, now time.Time) {
	runStateMu.Lock()
	defer runStateMu.Unlock()
	delete(runningInstances, instanceID)
	lastManualRun[instanceID] = now
}
