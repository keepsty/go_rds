package services

import (
	"errors"
	"fmt"
	"time"

	"github.com/keepsty/go_rds/internal/alarm/models"
	"github.com/keepsty/go_rds/internal/global"

	"github.com/keepsty/go_rds/pkg/notifier"

	"gorm.io/gorm"
)

// 通知 Worker（plan/alarm_platform 4 号文档 §7、§8）
//
// cron 周期扫描待发送任务：PENDING/到期 FAILED 任务 → 静默判断 → 冷却判断
// → 发送 → 结果更新；失败指数退避有限重试。发送失败不影响事件持久化。

// NotifyCooldown 通知冷却（8.2 初始策略：持续 FIRING 30 分钟）
const NotifyCooldown = 30 * time.Minute

// NotifyMaxRetry 最大重试次数（超过 FAILED，可人工重试）
const NotifyMaxRetry = 5

var retryBackoffs = []time.Duration{1 * time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute}

// RunNotifyWorker Worker 入口（cron 调用；多实例并发由任务状态条件更新保证）
func RunNotifyWorker() {
	log := global.App.Log
	now := time.Now()

	// 1) 扫描可处理任务：
	//   - PENDING：首发或人工重试
	//   - FAILED：退避到期且未超限
	//   - SUCCESS（FIRING）：冷却到期 → 持续告警重复提醒（8.2，复用同一条记录）
	//   - SKIPPED：静默命中留痕；静默到期（SendTime 空）后重新评估
	var tasks []*models.AlarmNotifyLog
	if err := db().
		Where("(status = ? "+
			"or (status = ? and retry_count < ? and next_retry_time is not null and next_retry_time <= ?) "+
			"or (status = ? and notification_type = ? and send_time is not null and send_time <= ?) "+
			"or (status = ? and send_time is null))",
			models.NotifyPending, models.NotifyFailed, NotifyMaxRetry, now,
			models.NotifySuccess, models.NotifyTypeFiring, now.Add(-NotifyCooldown),
			models.NotifySkipped).
		Order("id asc").Limit(50).Find(&tasks).Error; err != nil {
		log.Error("notify worker: 查询任务失败:", err.Error())
		return
	}

	for _, task := range tasks {
		// 条件更新领取任务（多实例互斥：PENDING/FAILED → SENDING）
		claim := db().Model(&models.AlarmNotifyLog{}).
			Where("id = ? and (status = ? or status = ? or status = ? or (status = ? and send_time <= ?))",
				task.ID, models.NotifyPending, models.NotifyFailed, models.NotifySkipped,
				models.NotifySuccess, now.Add(-NotifyCooldown)).
			Update("status", models.NotifySending)
		if claim.Error != nil {
			log.Error("notify worker: 领取任务失败:", claim.Error.Error())
			continue
		}
		if claim.RowsAffected == 0 {
			continue // 其他实例已领取
		}
		if err := processNotifyTask(task); err != nil {
			log.Error("notify worker: 任务处理异常:", err.Error())
		}
	}
}

// processNotifyTask 单任务处理：静默 → 冷却 → 发送 → 状态更新
func processNotifyTask(task *models.AlarmNotifyLog) error {
	var event models.AlarmEvent
	if err := db().First(&event, task.EventID).Error; err != nil {
		return finishTask(task, models.NotifyFailed, "事件不存在: "+err.Error(), nil)
	}

	// 静默判断（只抑制通知，不影响事件持久化与生命周期；4 号文档 §9）
	silence, err := CheckSilence(&SilenceCheckInput{
		Env:        event.Env,
		ServiceID:  event.ServiceID,
		InstanceID: event.InstanceID,
		AlarmKey:   event.AlarmKey,
		Severity:   event.Severity,
	})
	if err != nil {
		// 静默判断异常 ≠ 无静默：暂缓发送（5 号文档 5.4 同语义）
		return deferTask(task, "静默判断异常，暂缓发送: "+err.Error())
	}
	if silence.Silenced && task.NotificationType == models.NotifyTypeFiring {
		ids := make([]string, 0, len(silence.SilenceIDs))
		for _, id := range silence.SilenceIDs {
			ids = append(ids, fmt.Sprintf("%d", id))
		}
		return finishTask(task, models.NotifySkipped,
			"命中静默: "+silence.Reason, ids)
	}

	// 冷却判断（仅 FIRING；RESOLVED 恢复通知不受冷却限制）
	if task.NotificationType == models.NotifyTypeFiring &&
		task.SendTime != nil && time.Since(time.Time(*task.SendTime)) < NotifyCooldown {
		// 冷却中：恢复原状态（SUCCESS/SKIPPED），下轮到期再评估
		return db().Model(&models.AlarmNotifyLog{}).Where("id = ?", task.ID).
			Updates(map[string]any{"status": task.Status}).Error
	}

	// 发送
	channel, webhook, secret, err := GetReceiverCredential(task.ReceiverID)
	if err != nil {
		// 凭证/配置错误：非临时错误，直接 FAILED 不再重试（7.4）
		return finishTask(task, models.NotifyFailed, "接收组凭证错误: "+err.Error(), nil)
	}
	content := renderNotifyContent(&event, task.NotificationType)
	if err := sendByChannel(channel, webhook, secret, content); err != nil {
		return deferTask(task, "发送失败: "+err.Error())
	}

	// 成功：更新 send_time / 重复提醒计数
	now := models.LocalTime(time.Now())
	updates := map[string]any{
		"status":        models.NotifySuccess,
		"send_time":     &now,
		"error_message": "",
		"content":       content,
	}
	if task.Status == models.NotifySuccess {
		updates["repeat_send_count"] = gorm.Expr("repeat_send_count + 1")
	}
	// 保持 SUCCESS 状态以便下轮冷却复用（持续 FIRING 提醒，7.1）
	return db().Model(&models.AlarmNotifyLog{}).Where("id = ?", task.ID).Updates(updates).Error
}

// deferTask 失败退避（7.4 指数退避；超限 FAILED）
func deferTask(task *models.AlarmNotifyLog, errMsg string) error {
	retry := task.RetryCount + 1
	if retry > NotifyMaxRetry {
		return finishTask(task, models.NotifyFailed, errMsg+"（重试超限）", nil)
	}
	backoff := retryBackoffs[len(retryBackoffs)-1]
	if retry-1 < len(retryBackoffs) {
		backoff = retryBackoffs[retry-1]
	}
	next := models.LocalTime(time.Now().Add(backoff))
	return db().Model(&models.AlarmNotifyLog{}).Where("id = ?", task.ID).
		Updates(map[string]any{
			"status":          models.NotifyFailed,
			"retry_count":     retry,
			"next_retry_time": &next,
			"error_message":   errMsg,
		}).Error
}

// finishTask 终态落库（SKIPPED/FAILED；FAILED 保留人工重试入口）
func finishTask(task *models.AlarmNotifyLog, status, errMsg string, silenceIDs []string) error {
	ids := ""
	if len(silenceIDs) > 0 {
		ids = joinIDs(silenceIDs)
	}
	now := models.LocalTime(time.Now())
	updates := map[string]any{
		"status":        status,
		"error_message": errMsg,
		"silence_ids":   ids,
	}
	if status == models.NotifySkipped {
		// SKIPPED 保留 PENDING 语义的下轮可恢复性：静默到期后 Worker 重新评估
		updates["status"] = models.NotifyPending
		updates["silence_ids"] = ids
		updates["error_message"] = "SKIPPED: " + errMsg
		_ = now
	}
	return db().Model(&models.AlarmNotifyLog{}).Where("id = ?", task.ID).Updates(updates).Error
}

// sendByChannel 按渠道发送（一期复用 pkg/notifier；机器人凭证来自接收组）
func sendByChannel(channel, webhook, secret, content string) error {
	if channel == "" || webhook == "" {
		return errors.New("渠道或 webhook 未配置")
	}
	var n notifier.Notifier
	switch channel {
	case "dingtalk":
		n = notifier.NewDingTalkNotifier(notifier.DingTalkNotifierConfig{Webhook: webhookWithSecret(webhook, secret)})
	case "wechat":
		n = notifier.NewWechatNotifier(notifier.WechatNotifierConfig{Webhook: webhook})
	case "email":
		// 邮件渠道一期经由接收组 webhook 占位（企业告警机器人优先），
		// 完整 SMTP 配置接入延后（2 号文档 3.5：一期优先机器人渠道）
		return errors.New("email 渠道一期未启用")
	default:
		return errors.New("未知渠道: " + channel)
	}
	return n.SendMessage("GoRDS 告警", nil, content)
}

// webhookWithSecret 钉钉加签 URL 拼接（secret 非空时追加 timestamp&sign）
func webhookWithSecret(webhook, secret string) string {
	if secret == "" {
		return webhook
	}
	// 钉钉加签算法：timestamp+"\n"+secret HMAC-SHA256 → base64 → urlencode
	ts := time.Now().UnixMilli()
	stringToSign := fmt.Sprintf("%d\n%s", ts, secret)
	h := hmacSha256([]byte(secret), []byte(stringToSign))
	sign := urlEncode(base64Encode(h))
	return fmt.Sprintf("%s&timestamp=%d&sign=%s", webhook, ts, sign)
}

// renderNotifyContent 通知内容（复用事件 content + 恢复标记）
func renderNotifyContent(event *models.AlarmEvent, notifyType string) string {
	prefix := "【触发】"
	if notifyType == models.NotifyTypeResolved {
		prefix = "【已恢复】"
	}
	link := "\n详情: GoRDS 告警中心 /api/v1/alarms/events/" + fmt.Sprintf("%d", event.ID)
	return prefix + event.Content + link
}

func joinIDs(ids []string) string {
	out := ""
	for i, s := range ids {
		if i > 0 {
			out += ","
		}
		out += s
	}
	return out
}
