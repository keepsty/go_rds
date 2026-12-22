package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/keepsty/go_rds/internal/alarm/models"
	"github.com/keepsty/go_rds/internal/global"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// 告警事件服务（plan/alarm_platform 4 号文档 §3~§5）
//
// fingerprint 幂等与生命周期：活动事件由 (env, fingerprint, is_active=1)
// 唯一约束保证；FIRING 幂等更新活动事件；RESOLVED 关闭生命周期
// （is_active 置 NULL）；恢复后再次 FIRING 创建新生命周期。

// AMAlert Alertmanager Webhook 单条告警（标准格式子集）
type AMAlert struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     string            `json:"startsAt"`
	EndsAt       string            `json:"endsAt"`
	Fingerprint  string            `json:"fingerprint"`
	GeneratorURL string            `json:"generatorURL"`
}

// AMWebhookPayload Alertmanager Webhook 标准格式
type AMWebhookPayload struct {
	Version      string            `json:"version"`
	GroupKey     string            `json:"groupKey"`
	Status       string            `json:"status"`
	Receiver     string            `json:"receiver"`
	Alerts       []AMAlert         `json:"alerts"`
	CommonLabels map[string]string `json:"commonLabels"`
}

var (
	ErrEventNotFound = errors.New("告警事件不存在")
	ErrInvalidEvent  = errors.New("告警数据非法")
)

// ProcessAlertmanagerWebhook 处理 AM Webhook（逐条处理，快速返回；
// 单条非法不阻断整批，异常计数由调用方返回）
func ProcessAlertmanagerWebhook(payload *AMWebhookPayload) (accepted, rejected int) {
	for i := range payload.Alerts {
		if err := processOneAlert(&payload.Alerts[i]); err != nil {
			global.App.Log.Error("webhook 告警处理失败:",
				payload.Alerts[i].Fingerprint, err.Error())
			rejected++
			continue
		}
		accepted++
	}
	return
}

// extractLabel 提取标签（空值容忍）
func extractLabel(labels map[string]string, key string) string {
	if labels == nil {
		return ""
	}
	return labels[key]
}

// parseAMTime 解析 AM 时间戳
func parseAMTime(s string) *models.LocalTime {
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

func jsonFromMap(m map[string]string) datatypes.JSON {
	if len(m) == 0 {
		return nil
	}
	b, _ := json.Marshal(m)
	return datatypes.JSON(b)
}

// processOneAlert 单条告警生命周期处理（事务内完成事件更新 + 通知任务创建，7.3）
func processOneAlert(a *AMAlert) error {
	fingerprint := a.Fingerprint
	env := extractLabel(a.Labels, "env")
	if fingerprint == "" || env == "" || extractLabel(a.Labels, "alarm_key") == "" {
		return ErrInvalidEvent
	}
	alarmKey := extractLabel(a.Labels, "alarm_key")
	severity := extractLabel(a.Labels, "severity")
	alertName := extractLabel(a.Labels, "alertname")
	serviceID := parseUint64(extractLabel(a.Labels, "service_id"))
	instanceID := parseUint64(extractLabel(a.Labels, "instance_id"))
	startsAt := parseAMTime(a.StartsAt)
	now := models.LocalTime(time.Now())
	content := buildEventContent(a)

	return db().Transaction(func(tx *gorm.DB) error {
		// 活动事件查找（is_active=1）
		var active models.AlarmEvent
		err := tx.Where("env = ? and fingerprint = ? and is_active = 1", env, fingerprint).
			First(&active).Error

		switch strings.ToLower(a.Status) {
		case "firing":
			if err == nil {
				// 幂等更新活动事件（5.2）
				updates := map[string]any{
					"status":            models.EventStatusFiring,
					"last_trigger_time": &now,
					"repeat_count":      gorm.Expr("repeat_count + 1"),
					"content":           content,
					"labels":            jsonFromMap(a.Labels),
					"annotations":       jsonFromMap(a.Annotations),
				}
				if err := tx.Model(&models.AlarmEvent{}).Where("id = ?", active.ID).
					Updates(updates).Error; err != nil {
					return err
				}
				return ensureFiringNotify(tx, &active, alarmKey, severity, env)
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			// 新生命周期（5.2/5.4：恢复后再次触发新建，历史保留）
			activeFlag := int8(1)
			ev := models.AlarmEvent{
				Fingerprint:      fingerprint,
				IsActive:         &activeFlag,
				Env:              env,
				ServiceID:        serviceID,
				InstanceID:       instanceID,
				AlarmKey:         alarmKey,
				Severity:         severity,
				AlertName:        alertName,
				Content:          content,
				Labels:           jsonFromMap(a.Labels),
				Annotations:      jsonFromMap(a.Annotations),
				Status:           models.EventStatusFiring,
				ProcessStatus:    models.ProcessPending,
				FirstTriggerTime: startsAt,
				LastTriggerTime:  &now,
				RepeatCount:      1,
			}
			if err := tx.Create(&ev).Error; err != nil {
				// 并发下唯一约束兜底：另一实例已创建活动事件，跳过建任务
				//（其事务内会走 ensureFiringNotify，无需重复）
				if isDuplicateEntry(err) {
					return nil
				}
				return err
			}
			return ensureFiringNotify(tx, &ev, alarmKey, severity, env)

		case "resolved":
			if err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					// 5.3：找不到活动事件记录异常，不创建虚假恢复
					global.App.Log.Error("webhook RESOLVED 无活动事件:",
						env, fingerprint)
					return nil
				}
				return err
			}
			updates := map[string]any{
				"status":        models.EventStatusResolved,
				"is_active":     nil,
				"recovery_time": parseAMTime(a.EndsAt),
			}
			if err := tx.Model(&models.AlarmEvent{}).Where("id = ?", active.ID).
				Updates(updates).Error; err != nil {
				return err
			}
			// 恢复通知任务（保留原人工处理状态，4.2）
			return ensureNotifyTask(tx, &active, models.NotifyTypeResolved)
		default:
			return fmt.Errorf("%w: status=%s", ErrInvalidEvent, a.Status)
		}
	})
}

// parseUint64 标签字符串转 uint64（失败返回 0）
func parseUint64(s string) uint64 {
	var v uint64
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0
		}
		v = v*10 + uint64(s[i]-'0')
	}
	return v
}

// buildEventContent 组装告警内容（6.3 消息要素）
func buildEventContent(a *AMAlert) string {
	var sb strings.Builder
	sb.WriteString("[")
	sb.WriteString(strings.ToUpper(extractLabel(a.Labels, "severity")))
	sb.WriteString("] ")
	sb.WriteString(extractLabel(a.Labels, "env"))
	sb.WriteString(" ")
	sb.WriteString(extractLabel(a.Labels, "service_name"))
	sb.WriteString(" / ")
	sb.WriteString(extractLabel(a.Labels, "instance_name"))
	sb.WriteString("\n")
	sb.WriteString(extractLabel(a.Annotations, "summary"))
	if desc := extractLabel(a.Annotations, "description"); desc != "" {
		sb.WriteString("\n")
		sb.WriteString(desc)
	}
	return sb.String()
}

// ensureFiringNotify FIRING 通知任务：首条 FIRING 建任务（幂等唯一约束），
// 持续 FIRING 的重复提醒由 Worker 冷却到期后复用该记录，不重复创建（7.1）
func ensureFiringNotify(tx *gorm.DB, ev *models.AlarmEvent, alarmKey, severity, env string) error {
	// 路由解析（6.1）：env + alarm_key + severity → 接收组列表
	receiverIDs, err := ResolveRoutes(env, alarmKey, severity)
	if err != nil {
		return err
	}
	for _, rid := range receiverIDs {
		if err := ensureNotifyTaskFor(tx, ev.ID, rid, models.NotifyTypeFiring); err != nil {
			return err
		}
	}
	return nil
}

// ensureNotifyTask 恢复通知任务（按事件当时的路由配置）
func ensureNotifyTask(tx *gorm.DB, ev *models.AlarmEvent, notifyType string) error {
	receiverIDs, err := ResolveRoutes(ev.Env, ev.AlarmKey, ev.Severity)
	if err != nil {
		return err
	}
	for _, rid := range receiverIDs {
		if err := ensureNotifyTaskFor(tx, ev.ID, rid, notifyType); err != nil {
			return err
		}
	}
	return nil
}

// ensureNotifyTaskFor 幂等创建单条通知任务（唯一约束兜底重复 Webhook）
func ensureNotifyTaskFor(tx *gorm.DB, eventID, receiverID uint64, notifyType string) error {
	var cnt int64
	if err := tx.Model(&models.AlarmNotifyLog{}).
		Where("lifecycle_id = ? and receiver_id = ? and notification_type = ?",
			eventID, receiverID, notifyType).
		Count(&cnt).Error; err != nil {
		return err
	}
	if cnt > 0 {
		return nil
	}
	var receiver models.AlarmReceiver
	if err := tx.First(&receiver, receiverID).Error; err != nil {
		return nil // 接收组已删除：跳过（路由校验时已过滤，防御性）
	}
	if receiver.IsEnabled != 1 {
		return nil // 禁用接收组跳过并留痕（6.2 路由结果）
	}
	return tx.Create(&models.AlarmNotifyLog{
		EventID:          eventID,
		LifecycleID:      eventID,
		ReceiverID:       receiverID,
		NotificationType: notifyType,
		Channel:          receiver.Channel,
		Status:           models.NotifyPending,
	}).Error
}
