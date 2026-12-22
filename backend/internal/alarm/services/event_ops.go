package services

import (
	"errors"

	"github.com/keepsty/go_rds/internal/alarm/forms"
	"github.com/keepsty/go_rds/internal/alarm/models"
	"github.com/keepsty/go_rds/internal/global"

	"gorm.io/gorm"
)

// 告警事件查询与人工处理（plan/alarm_platform 4 号文档 §10、5 号文档 §8）
//
// 生命周期（FIRING/RESOLVED）与人工处理状态（PENDING/.../PROCESSED）独立；
// RESOLVED 不自动改变处理状态；重开需权限并记录原因。

var (
	ErrProcessStateInvalid = errors.New("当前处理状态不允许该操作")
)

// GetEvents 事件列表查询
func GetEvents(pl *forms.ParamEventList) (int64, []*models.AlarmEvent, error) {
	tx := db().Model(&models.AlarmEvent{})
	if pl.Env != "" {
		tx = tx.Where("env = ?", pl.Env)
	}
	if pl.ServiceID > 0 {
		tx = tx.Where("service_id = ?", pl.ServiceID)
	}
	if pl.InstanceID > 0 {
		tx = tx.Where("instance_id = ?", pl.InstanceID)
	}
	if pl.AlarmKey != "" {
		tx = tx.Where("alarm_key = ?", pl.AlarmKey)
	}
	if pl.Severity != "" {
		tx = tx.Where("severity = ?", pl.Severity)
	}
	if pl.Status != "" {
		tx = tx.Where("status = ?", pl.Status)
	}
	if pl.ProcessStatus != "" {
		tx = tx.Where("process_status = ?", pl.ProcessStatus)
	}
	// 默认优先展示 FIRING 未处理（6 号文档 4.1）
	if pl.Status == "" && pl.ProcessStatus == "" {
		tx = tx.Where("status = ?", models.EventStatusFiring)
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		return 0, nil, err
	}
	list := make([]*models.AlarmEvent, 0, pl.Size)
	if pl.Size > 0 {
		tx = tx.Offset((pl.Page - 1) * pl.Size).Limit(pl.Size)
	}
	if err := tx.Order("last_trigger_time desc, id desc").Find(&list).Error; err != nil {
		return 0, nil, err
	}
	return total, list, nil
}

// GetEventByID 事件详情
func GetEventByID(id uint64) (*models.AlarmEvent, error) {
	var e models.AlarmEvent
	if err := db().First(&e, id).Error; err != nil {
		return nil, ErrEventNotFound
	}
	return &e, nil
}

// GetEventNotifications 事件通知记录
func GetEventNotifications(eventID uint64) ([]*models.AlarmNotifyLog, error) {
	list := make([]*models.AlarmNotifyLog, 0, 8)
	if err := db().Where("event_id = ?", eventID).
		Order("id desc").Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

// GetEventHistory 事件处理历史
func GetEventHistory(eventID uint64) ([]*models.AlarmEventProcessLog, error) {
	list := make([]*models.AlarmEventProcessLog, 0, 8)
	if err := db().Where("event_id = ?", eventID).
		Order("id asc").Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

// transitionEvent 人工处理状态流转（条件更新 + 同事务日志，8.3）
// transition: ack → ACKNOWLEDGED / process → PROCESSING / complete → PROCESSED / reopen → PENDING
func transitionEvent(eventID uint64, action, username, comment string) error {
	var target string
	var allowed map[string]struct{}
	switch action {
	case "ack":
		target = models.ProcessAcknowledged
		allowed = map[string]struct{}{models.ProcessPending: {}}
	case "process":
		target = models.ProcessProcessing
		allowed = map[string]struct{}{models.ProcessPending: {}, models.ProcessAcknowledged: {}}
	case "complete":
		target = models.ProcessProcessed
		allowed = map[string]struct{}{models.ProcessAcknowledged: {}, models.ProcessProcessing: {}}
	case "reopen":
		target = models.ProcessPending
		allowed = map[string]struct{}{models.ProcessProcessed: {}}
	default:
		return errors.New("未知操作: " + action)
	}

	return db().Transaction(func(tx *gorm.DB) error {
		var event models.AlarmEvent
		if err := tx.First(&event, eventID).Error; err != nil {
			return ErrEventNotFound
		}
		if _, ok := allowed[event.ProcessStatus]; !ok {
			return ErrProcessStateInvalid
		}
		// 条件更新防并发覆盖（8.3）
		res := tx.Model(&models.AlarmEvent{}).
			Where("id = ? and process_status = ?", eventID, event.ProcessStatus).
			Update("process_status", target)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrProcessStateInvalid
		}
		return RecordProcessLog(tx, eventID, username, action, event.ProcessStatus, target, comment)
	})
}

// AckEvent 确认告警
func AckEvent(eventID uint64, username, comment string) error {
	return transitionEvent(eventID, "ack", username, comment)
}

// ProcessEvent 标记处理中
func ProcessEvent(eventID uint64, username, comment string) error {
	return transitionEvent(eventID, "process", username, comment)
}

// CompleteEvent 标记处理完成
func CompleteEvent(eventID uint64, username, comment string) error {
	return transitionEvent(eventID, "complete", username, comment)
}

// ReopenEvent 重新打开
func ReopenEvent(eventID uint64, username, comment string) error {
	if comment == "" {
		return errors.New("重新打开必须填写原因")
	}
	if err := transitionEvent(eventID, "reopen", username, comment); err != nil {
		return err
	}
	global.App.Log.Info("alarm event reopened:", eventID, username)
	return nil
}

// RetryNotify 人工重试通知（FAILED → PENDING，重试计数清零）
func RetryNotify(notifyID uint64, username string) error {
	res := db().Model(&models.AlarmNotifyLog{}).
		Where("id = ? and status = ?", notifyID, models.NotifyFailed).
		Updates(map[string]any{
			"status":      models.NotifyPending,
			"retry_count": 0,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errors.New("通知任务不存在或状态不允许重试")
	}
	global.App.Log.Info("notify retried by:", username, notifyID)
	return nil
}
