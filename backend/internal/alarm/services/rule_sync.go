package services

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/keepsty/go_rds/internal/alarm/models"
	clusterMysql "github.com/keepsty/go_rds/internal/cluster/dao/mysql"
	"github.com/keepsty/go_rds/internal/global"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Rule Sync API 服务（plan/alarm_platform 3 号文档 §5）
//
// CLI 不访问数据库、不理解模板继承：本服务返回"Prometheus 可直接使用的
// 完整有效规则"——解析模板继承与实例自定义快照、过滤禁用规则与
// offline/mantain 实例（D027）、注入系统身份标签、计算 target 级 desired_hash。

// SyncRule 单条有效规则（API 返回结构与 Prometheus Rule 字段一一对应）
type SyncRule struct {
	ServiceID    uint64         `json:"service_id"`
	InstanceID   uint64         `json:"instance_id"`
	InstanceName string         `json:"instance_name"`
	TemplateID   uint64         `json:"template_id"`
	AlarmKey     string         `json:"alarm_key"`
	Severity     string         `json:"severity"`
	Alert        string         `json:"alert"`
	Expr         string         `json:"expr"`
	For          string         `json:"for"`
	Labels       map[string]any `json:"labels"`
	Annotations  map[string]any `json:"annotations"`
}

// RulesResponse GET /internal/alarm/rules 响应
type RulesResponse struct {
	Env         string     `json:"env"`
	TargetID    string     `json:"target_id"`
	DesiredHash string     `json:"desired_hash"`
	Rules       []SyncRule `json:"rules"`
}

// instanceStatusBlocked offline/mantain 屏蔽判断（元数据 status：0:offline 1:online 2:mantain 3:problem）
func instanceStatusBlocked(status int) bool {
	return status == 0 || status == 2
}

// BuildEffectiveRules 计算 env 下全部有效规则（完整、稳定排序）
func BuildEffectiveRules(env string) ([]SyncRule, error) {
	sgs, err := clusterMysql.ListAllServiceGroups()
	if err != nil {
		return nil, err
	}
	rules := make([]SyncRule, 0, 256)
	for i := range sgs {
		sg := &sgs[i]
		// 集群环境过滤（environment 数值 → env 字符串）
		if models.EnvFromCluster(sg.Environment) != env {
			continue
		}
		insts, err := clusterMysql.ListInstancesByServiceGroup(sg.ID)
		if err != nil {
			return nil, err
		}
		// 该集群已启用绑定
		var bindings []*models.AlarmServiceTemplate
		if err := db().Where("service_id = ? and is_enabled = 1", sg.ID).
			Find(&bindings).Error; err != nil {
			return nil, err
		}
		if len(bindings) == 0 || len(insts) == 0 {
			continue
		}
		// 模板批量加载（绑定对应的、且启用的模板）
		tplIDs := make([]uint64, 0, len(bindings))
		for _, b := range bindings {
			tplIDs = append(tplIDs, b.TemplateID)
		}
		var templates []*models.AlarmRuleTemplate
		if err := db().Where("id in ? and is_enabled = 1", tplIDs).
			Find(&templates).Error; err != nil {
			return nil, err
		}
		tplMap := map[uint64]*models.AlarmRuleTemplate{}
		for _, t := range templates {
			tplMap[t.ID] = t
		}
		// 实例级自定义/禁用覆盖查询（按 instance+template 维度）
		var instRules []*models.AlarmInstanceRule
		if err := db().Where("service_id = ?", sg.ID).Find(&instRules).Error; err != nil {
			return nil, err
		}
		cover := map[uint64]map[uint64]*models.AlarmInstanceRule{}
		for _, ir := range instRules {
			if cover[ir.InstanceID] == nil {
				cover[ir.InstanceID] = map[uint64]*models.AlarmInstanceRule{}
			}
			cover[ir.InstanceID][ir.TemplateID] = ir
		}

		for _, b := range bindings {
			tpl, ok := tplMap[b.TemplateID]
			if !ok {
				continue // 模板已删除或禁用
			}
			for _, ins := range insts {
				// offline/mantain 屏蔽（D027：不产生有效规则，不删数据）
				if instanceStatusBlocked(ins.Status) {
					continue
				}
				// 实例级覆盖：显式禁用 → 跳过；自定义快照 → 覆盖表达式
				enabled := true
				expr := tpl.QueryExpr
				duration := tpl.Duration
				summary := tpl.Summary
				description := tpl.Description
				var customLabels, customAnnotations map[string]any
				if ir, ok := cover[uint64(ins.ID)][b.TemplateID]; ok {
					if ir.IsEnabled == 0 {
						continue
					}
					if ir.IsCustom == 1 && len(ir.Data) > 0 {
						m := map[string]any{}
						if json.Unmarshal(ir.Data, &m) == nil {
							if v, ok := m["query_expr"].(string); ok && v != "" {
								expr = v
							}
							if v, ok := m["duration"].(string); ok {
								duration = v
							}
							if v, ok := m["summary"].(string); ok && v != "" {
								summary = v
							}
							if v, ok := m["description"].(string); ok {
								description = v
							}
							if v, ok := m["labels"].(map[string]any); ok {
								customLabels = v
							}
							if v, ok := m["annotations"].(map[string]any); ok {
								customAnnotations = v
							}
						}
					}
				}
				if expr == "" {
					continue
				}
				enabled = true
				_ = enabled
				rules = append(rules, buildSyncRule(sg, ins, tpl, expr, duration, summary, description, customLabels, customAnnotations))
			}
		}
	}

	// 稳定排序（Hash 计算前提，3 号文档 6.4）
	sort.Slice(rules, func(a, b int) bool {
		return rules[a].Alert < rules[b].Alert ||
			(rules[a].Alert == rules[b].Alert && rules[a].InstanceID < rules[b].InstanceID)
	})
	return rules, nil
}

// buildSyncRule 组装单条规则：稳定 Alert 名称 + 系统身份标签注入
// Alert 名称 = ALARM_<ALARMKEY 大写下划线化>_<TEMPLATE_ID>（稳定且唯一）
func buildSyncRule(sg *clusterMysql.ServiceGroupMeta, ins clusterMysql.InstanceMeta,
	tpl *models.AlarmRuleTemplate, expr, duration, summary, description string,
	customLabels, customAnnotations map[string]any) SyncRule {

	alertName := normalizeAlertName(tpl.AlarmKey) + "_" + fmt.Sprintf("%d", tpl.ID)
	instanceName := fmt.Sprintf("%s:%d", ins.IP, ins.Port)
	if ins.IP == "" {
		instanceName = fmt.Sprintf("%s:%d", ins.HostName, ins.Port)
	}

	labels := map[string]any{
		"env":           models.EnvFromCluster(sg.Environment),
		"service_id":    fmt.Sprintf("%d", sg.ID),
		"service_name":  sg.Name,
		"instance_id":   fmt.Sprintf("%d", ins.ID),
		"instance_name": instanceName,
		"alarm_key":     tpl.AlarmKey,
		"severity":      tpl.Severity,
		"template_id":   fmt.Sprintf("%d", tpl.ID),
	}
	// 模板附加标签（不允许覆盖系统身份标签，基线 3.1）
	mergeLabelsRaw(tpl.Labels, labels)
	mergeLabels(customLabels, labels)

	annotations := map[string]any{
		"summary":     summary,
		"description": description,
	}
	mergeAnnotations(jsonRawToMap(tpl.Annotations), annotations)
	mergeAnnotations(customAnnotations, annotations)

	return SyncRule{
		ServiceID:    uint64(sg.ID),
		InstanceID:   uint64(ins.ID),
		InstanceName: instanceName,
		TemplateID:   tpl.ID,
		AlarmKey:     tpl.AlarmKey,
		Severity:     tpl.Severity,
		Alert:        alertName,
		Expr:         expr,
		For:          duration,
		Labels:       labels,
		Annotations:  annotations,
	}
}

// jsonRawToMap JSON 列转 map（模板 labels/annotations）
func jsonRawToMap(raw datatypes.JSON) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	m := map[string]any{}
	if json.Unmarshal(raw, &m) == nil {
		return m
	}
	return nil
}

// normalizeAlertName alarm-key → 大写下划线 Alert 名片段
func normalizeAlertName(alarmKey string) string {
	out := make([]byte, 0, len(alarmKey))
	for i := 0; i < len(alarmKey); i++ {
		ch := alarmKey[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
			out = append(out, ch-32) // 大写
		} else if ch >= 'A' && ch <= 'Z' {
			out = append(out, ch)
		} else {
			out = append(out, '_')
		}
	}
	if len(out) == 0 {
		return "UNKNOWN"
	}
	return string(out)
}

// mergeLabelsRaw 模板 JSON 标签合并（系统标签优先，不可覆盖）
func mergeLabelsRaw(raw datatypes.JSON, target map[string]any) {
	if len(raw) == 0 {
		return
	}
	m := map[string]any{}
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	mergeLabels(m, target)
}

// mergeLabels 自定义标签合并（系统标签优先，不可覆盖）
func mergeLabels(m map[string]any, target map[string]any) {
	for k, v := range m {
		if _, isSystem := target[k]; !isSystem {
			target[k] = v
		}
	}
}

// mergeAnnotations 自定义 annotations 合并（非系统字段可覆盖）
func mergeAnnotations(m map[string]any, target map[string]any) {
	for k, v := range m {
		if k == "summary" || k == "description" {
			target[k] = v // 允许自定义覆盖描述
			continue
		}
		target[k] = v
	}
}

// ComputeDesiredHash 规则集合规范化 SHA256（3 号文档 6.4：排序 + 规范化 + 排除非规则字段）
func ComputeDesiredHash(rules []SyncRule) string {
	b, _ := json.Marshal(rules)
	sum := sha256.Sum256(b)
	return fmt.Sprintf("sha256:%x", sum)
}

// UpsertDesiredHash 查询规则时刷新 desired_hash（不改 applied_hash/sync_status）
func UpsertDesiredHash(env, targetID, desiredHash string) error {
	var state models.AlarmRuleSyncState
	err := db().Where("env = ? and target_id = ?", env, targetID).First(&state).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return db().Create(&models.AlarmRuleSyncState{
				Env:         env,
				TargetID:    targetID,
				DesiredHash: desiredHash,
				SyncStatus:  "PENDING",
			}).Error
		}
		return err
	}
	return db().Model(&models.AlarmRuleSyncState{}).Where("id = ?", state.ID).
		Update("desired_hash", desiredHash).Error
}

// BuildRulesResponse 组装 GET /internal/alarm/rules 响应并刷新 desired_hash
func BuildRulesResponse(env, targetID string) (*RulesResponse, error) {
	rules, err := BuildEffectiveRules(env)
	if err != nil {
		return nil, err
	}
	hash := ComputeDesiredHash(rules)
	if err := UpsertDesiredHash(env, targetID, hash); err != nil {
		global.App.Log.Error("upsert desired_hash failed:", err.Error())
		// 哈希落库失败不阻断查询（CLI 仍可发布），仅记录
	}
	return &RulesResponse{
		Env:         env,
		TargetID:    targetID,
		DesiredHash: hash,
		Rules:       rules,
	}, nil
}

// SyncResultRequest POST /internal/alarm/sync-result 请求（3 号文档 5.4）
type SyncResultRequest struct {
	BatchID        string `json:"batch_id"`
	Env            string `json:"env"`
	TargetID       string `json:"target_id"`
	Result         string `json:"result"`
	AppliedHash    string `json:"applied_hash"`
	TotalRules     int    `json:"total_rules"`
	AddedCount     int    `json:"added_count"`
	UpdatedCount   int    `json:"updated_count"`
	DeletedCount   int    `json:"deleted_count"`
	ErrorMessage   string `json:"error_message"`
	RollbackResult string `json:"rollback_result"`
	StartedAt      string `json:"started_at"`
	FinishedAt     string `json:"finished_at"`
}

// RecordSyncResult 回写同步结果（按 batch_id 幂等；仅 SUCCESS 更新 applied_hash）
func RecordSyncResult(req *SyncResultRequest) error {
	if req.BatchID == "" || req.Env == "" || req.TargetID == "" || req.Result == "" {
		return fmt.Errorf("回写字段不完整: batch_id/env/target_id/result 必填")
	}
	// 幂等：批次已存在直接返回
	var cnt int64
	if err := db().Model(&models.AlarmRuleSyncLog{}).
		Where("batch_id = ?", req.BatchID).Count(&cnt).Error; err != nil {
		return err
	}
	if cnt > 0 {
		return nil
	}

	started := parseTimePtr(req.StartedAt)
	finished := parseTimePtr(req.FinishedAt)
	logRow := models.AlarmRuleSyncLog{
		BatchID:        req.BatchID,
		Env:            req.Env,
		TargetID:       req.TargetID,
		OperationType:  "sync",
		TotalRules:     req.TotalRules,
		AddedCount:     req.AddedCount,
		UpdatedCount:   req.UpdatedCount,
		DeletedCount:   req.DeletedCount,
		Result:         req.Result,
		ErrorMessage:   req.ErrorMessage,
		RollbackResult: req.RollbackResult,
		StartedAt:      started,
		FinishedAt:     finished,
	}

	return db().Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&logRow).Error; err != nil {
			return err
		}
		// 状态行更新：仅 SUCCESS 允许更新 applied_hash（3 号文档 8.3）
		updates := map[string]any{
			"sync_status": req.Result,
			"last_error":  req.ErrorMessage,
		}
		if finished != nil {
			updates["last_sync_time"] = *finished
		}
		if req.Result == "SUCCESS" && req.AppliedHash != "" {
			updates["applied_hash"] = req.AppliedHash
		}
		var state models.AlarmRuleSyncState
		err := tx.Where("env = ? and target_id = ?", req.Env, req.TargetID).First(&state).Error
		if err != nil {
			if err == gorm.ErrRecordNotFound {
				row := models.AlarmRuleSyncState{
					Env:          req.Env,
					TargetID:     req.TargetID,
					SyncStatus:   req.Result,
					LastError:    req.ErrorMessage,
					LastSyncTime: finished,
				}
				if req.Result == "SUCCESS" && req.AppliedHash != "" {
					row.AppliedHash = req.AppliedHash
				}
				return tx.Create(&row).Error
			}
			return err
		}
		return tx.Model(&models.AlarmRuleSyncState{}).Where("id = ?", state.ID).Updates(updates).Error
	})
}

// parseTimePtr RFC3339 时间解析（CLI 回写时间字段）
func parseTimePtr(s string) *models.LocalTime {
	if s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil
	}
	lt := models.LocalTime(t)
	return &lt
}
