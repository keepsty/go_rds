// Package prom 实现巡检结果向 Prometheus Pushgateway 的推送（GORDS 阶段
// E / E4a，语义对齐参考方案 inspector/prometheus_push.py §7.9 的 critical
// 风险链路，Go 实现裁剪：本期只做 db_inspector_risk_finding 一条链路）。
//
// 持久化口径（用户指令修正，覆盖原"状态文件 risk_last_seen.json"设计）：
// 上轮推送状态一律落 MySQL（prometheus_push_state 表，唯一键
// (instance_id, category, fingerprint)），本包不读写任何文件——"上轮推过
// 本轮消失的推 0 清除"语义改为基于表内 last_seen 集合差实现。
//
// 推送语义：
//   - 指标 db_inspector_risk_finding{instance,component,category,name,
//     severity}，值 1 = 活跃 critical（有效级别口径，override 优先，由
//     调用方经 governance.EffectiveSeverity 计算后传入）；
//   - Pushgateway 按组 PUT（/metrics/job/{job}/instance/{instance}）为
//     整组快照替换语义：组内未出现的序列自动消失，显式补 0 行是参考方案
//     的双保险口径，本实现保留（下游按"值=0"消费不受快照替换影响）；
//   - URL 为空 = 禁用推送（no-op 不报错）；推送失败仅返回 error 由调用方
//     记 warning，绝不阻塞巡检；失败不改写状态表（下轮按原集合差重试）。
//
// 零第三方依赖：标准库 net/http 实现（go.mod 不引入 pushgateway client）。
package prom

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ---------- 模型：prometheus_push_state ----------

// PushState 单个 (实例, 分类, 指纹) 的最近推送状态——替代参考方案的
// risk_last_seen.json 状态文件。
type PushState struct {
	ID         uint64 `gorm:"primaryKey;autoIncrement"`
	InstanceID uint   `gorm:"uniqueIndex:uk_pps,priority:1;not null"`
	Category   string `gorm:"size:64;uniqueIndex:uk_pps,priority:2"`
	// Fingerprint 32-hex（governance.Fingerprint 编码口径，与落库/统计
	// 三处一致 §17.1）。
	Fingerprint string `gorm:"size:32;uniqueIndex:uk_pps,priority:3"`
	// DBType/RuleID 非唯一键数据列：为"消失推 0 清除"行渲染完整 label 集
	// （component/name）而保留——状态行若只存三元组，清除行将无法复现
	// 原序列的完整 label，退化为凭空序列。
	DBType       string `gorm:"size:16;default:''"`
	RuleID       string `gorm:"size:64;default:''"`
	LastSeenAt   time.Time
	LastPushedAt time.Time
	CreatedAt    time.Time
}

// TableName 表名。
func (PushState) TableName() string { return "prometheus_push_state" }

// ---------- 推送数据结构 ----------

// RiskFinding 一条活跃（或需清除的）critical finding 的推送渲染输入。
type RiskFinding struct {
	// Component 组件（数据库类型：MySQL/TiDB/ClickHouse/Doris/Redis）。
	Component string
	Category  string
	// Fingerprint 32-hex 指纹（governance 编码口径）。
	Fingerprint string
	// Name 产生 finding 的巡检规则 ID（label `name`）。
	Name string
	// Severity 固定 critical（本链路只推有效 critical；由调用方填
	// governance 有效级别，非 critical 条目不应进入推送集合）。
	Severity string
}

// key 推送状态集合差的比较键（instance 维度内：category+fingerprint）。
func (f RiskFinding) key() string { return f.Category + "|" + f.Fingerprint }

// ---------- 指标渲染 ----------

// MetricName critical 风险指标名。
const MetricName = "db_inspector_risk_finding"

// escapeLabelValue 转义 Prometheus label 值（\、"、换行）。
func escapeLabelValue(v string) string {
	out := make([]byte, 0, len(v))
	for i := 0; i < len(v); i++ {
		switch c := v[i]; c {
		case '\\':
			out = append(out, '\\', '\\')
		case '"':
			out = append(out, '\\', '"')
		case '\n':
			out = append(out, '\\', 'n')
		default:
			out = append(out, c)
		}
	}
	return string(out)
}

// renderLine 渲染单条指标行（instanceLabel 由渲染上下文统一提供）。
func renderLine(instanceLabel string, f RiskFinding, value int) string {
	return fmt.Sprintf(`%s{instance="%s",component="%s",category="%s",name="%s",severity="%s"} %d`,
		MetricName,
		escapeLabelValue(instanceLabel),
		escapeLabelValue(f.Component),
		escapeLabelValue(f.Category),
		escapeLabelValue(f.Name),
		escapeLabelValue(f.Severity),
		value,
	)
}

// RenderMetrics 渲染推送 body（文本 exposition 格式）：
// active 各行值 1，cleared（上轮推过本轮消失）各行值 0 清除。
// 行按 label 集字典序排序，同输入产出字节级一致的 body（幂等可测）。
func RenderMetrics(instanceLabel string, active, cleared []RiskFinding) string {
	lines := make([]string, 0, len(active)+len(cleared))
	for _, f := range active {
		lines = append(lines, renderLine(instanceLabel, f, 1))
	}
	for _, f := range cleared {
		lines = append(lines, renderLine(instanceLabel, f, 0))
	}
	sort.Strings(lines)

	var b bytes.Buffer
	b.WriteString("# TYPE " + MetricName + " gauge\n")
	for _, l := range lines {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}

// ---------- Pusher ----------

// httpClient 标准库 http.Client 的最小 seam（测试注入假实现）。
type httpClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// Pusher Pushgateway 推送器。
type Pusher struct {
	// URL Pushgateway 基地址（如 http://pushgateway:9091）；空 = 禁用。
	URL string
	// Job job 名；空取 DefaultJob。
	Job string

	// now/client 为 seam：测试注入确定性时钟与假 HTTP 客户端。
	now    func() time.Time
	client httpClient
}

// DefaultJob 未配置 job_name 时的默认 job。
const DefaultJob = "db_inspector"

// pushTimeout 单次推送超时（推送绝不阻塞巡检的硬上限）。
const pushTimeout = 10 * time.Second

// NewPusher 创建推送器（生产接线：client 为 http.Client，超时 pushTimeout）。
func NewPusher(url, job string) *Pusher {
	return &Pusher{
		URL:    url,
		Job:    job,
		now:    time.Now,
		client: &http.Client{Timeout: pushTimeout},
	}
}

// NewPusherWithClient 测试 seam：注入自定义 HTTP 客户端（跨包测试注入
// 假实现验证推送链路）。
func NewPusherWithClient(url, job string, client httpClient) *Pusher {
	return &Pusher{URL: url, Job: job, now: time.Now, client: client}
}

// Disabled 判断推送是否禁用（URL 空）。
func (p *Pusher) Disabled() bool { return p.URL == "" }

// jobName 归一 job 名。
func (p *Pusher) jobName() string {
	if p.Job == "" {
		return DefaultJob
	}
	return p.Job
}

// PushRiskFindings 对单实例执行一轮 critical 风险推送（巡检落库后调用）。
//
// instanceID 为平台实例 ID（状态表唯一键首列）；instanceLabel 为 pushgateway
// instance label（通常传实例 hostname）；dbType 为该实例类型（清除行状态
// 缺 DBType 时的回退值）；active 为本轮活跃 critical finding 集合（有效
// 级别口径，severity 非 critical 的条目由调用方过滤后再传入）。
//
// 流程：
//  1. 禁用（URL 空）→ no-op 返回 nil；
//  2. 读 prometheus_push_state 该实例全部状态行 → 集合差得 cleared
//     （表内有、本轮活跃集没有）；
//  3. 渲染 body（active=1 + cleared=0）→ PUT 整组快照；
//  4. PUT 成功（2xx）后才写状态：活跃行 UPSERT last_seen/last_pushed，
//     cleared 行删除；PUT 失败不动状态（下轮按原集合差重试）。
//
// 返回 error 时调用方仅记 warning，不阻塞巡检主流程。
func PushRiskFindings(ctx context.Context, db *gorm.DB, p *Pusher,
	instanceID uint, instanceLabel, dbType string, active []RiskFinding,
) error {
	if db == nil {
		return gorm.ErrInvalidDB
	}
	if p == nil || p.Disabled() {
		return nil
	}
	if active == nil {
		active = []RiskFinding{}
	}

	// 读状态行 → 集合差。
	var states []PushState
	if err := db.WithContext(ctx).
		Where("instance_id = ?", instanceID).
		Find(&states).Error; err != nil {
		return fmt.Errorf("prom: 读取推送状态失败: %w", err)
	}
	stateKeys := make(map[string]PushState, len(states))
	for _, s := range states {
		stateKeys[s.Category+"|"+s.Fingerprint] = s
	}

	activeKeys := make(map[string]struct{}, len(active))
	for _, f := range active {
		activeKeys[f.key()] = struct{}{}
	}
	cleared := make([]RiskFinding, 0, len(states))
	for k, s := range stateKeys {
		if _, ok := activeKeys[k]; !ok {
			component := s.DBType
			if component == "" {
				component = dbType
			}
			cleared = append(cleared, RiskFinding{
				Component:   component,
				Category:    s.Category,
				Fingerprint: s.Fingerprint,
				Name:        s.RuleID,
				Severity:    severityValue(),
			})
		}
	}

	body := RenderMetrics(instanceLabel, active, cleared)
	if err := p.push(ctx, instanceLabel, body); err != nil {
		return err
	}

	// PUT 成功后维护状态：活跃行 UPSERT，消失行删除。
	now := p.now()
	for i := range active {
		row := PushState{
			InstanceID:   instanceID,
			Category:     active[i].Category,
			Fingerprint:  active[i].Fingerprint,
			DBType:       active[i].Component,
			RuleID:       active[i].Name,
			LastSeenAt:   now,
			LastPushedAt: now,
			CreatedAt:    now,
		}
		if err := db.WithContext(ctx).
			Clauses(clause.OnConflict{
				Columns: []clause.Column{
					{Name: "instance_id"},
					{Name: "category"},
					{Name: "fingerprint"},
				},
				DoUpdates: clause.AssignmentColumns([]string{
					"db_type", "rule_id", "last_seen_at", "last_pushed_at",
				}),
			}).
			Create(&row).Error; err != nil {
			return fmt.Errorf("prom: 写入推送状态失败: %w", err)
		}
	}
	for _, f := range cleared {
		if err := db.WithContext(ctx).
			Where("instance_id = ? AND category = ? AND fingerprint = ?",
				instanceID, f.Category, f.Fingerprint).
			Delete(&PushState{}).Error; err != nil {
			return fmt.Errorf("prom: 删除消失推送状态失败: %w", err)
		}
	}
	return nil
}

// severityValue 本链路固定推送的 severity label 值。
func severityValue() string { return "critical" }

// push 执行 PUT 整组快照（/metrics/job/{job}/instance/{label}）。
// 2xx 视为成功；其余状态码读有限 body 拼入错误。
func (p *Pusher) push(ctx context.Context, instanceLabel, body string) error {
	endpoint := fmt.Sprintf("%s/metrics/job/%s/instance/%s",
		trimRightSlash(p.URL), url.PathEscape(p.jobName()), url.PathEscape(instanceLabel))

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader([]byte(body)))
	if err != nil {
		return fmt.Errorf("prom: 构造推送请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "text/plain; version=0.0.4")

	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("prom: pushgateway 推送失败: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("prom: pushgateway 返回非 2xx 状态 %d", resp.StatusCode)
	}
	return nil
}

// trimRightSlash 去掉 URL 尾部斜杠（拼接路径前归一）。
func trimRightSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}
