package models

import (
	"github.com/keepsty/go_rds/internal/common/models"

	"gorm.io/datatypes"
)

// 告警事件与通知（plan/alarm_platform 4 号文档）

// 生命周期状态（与人工处理状态独立，4.2）
const (
	EventStatusFiring   = "FIRING"
	EventStatusResolved = "RESOLVED"
)

// 人工处理状态
const (
	ProcessPending      = "PENDING"
	ProcessAcknowledged = "ACKNOWLEDGED"
	ProcessProcessing   = "PROCESSING"
	ProcessProcessed    = "PROCESSED"
)

// 通知类型
const (
	NotifyTypeFiring   = "FIRING"
	NotifyTypeResolved = "RESOLVED"
)

// 通知任务状态
const (
	NotifyPending = "PENDING"
	NotifySending = "SENDING"
	NotifySuccess = "SUCCESS"
	NotifyFailed  = "FAILED"
	NotifySkipped = "SKIPPED"
)

// AlarmEvent 告警事件。
// 活动生命周期唯一约束（4.5 具体实现）：is_active=1 表示活动生命周期，
// 事件关闭（RESOLVED）后置 NULL——MySQL 唯一索引不约束 NULL，同一
// fingerprint 只能存在一条活动记录，历史生命周期互不冲突。
type AlarmEvent struct {
	*models.Model
	Fingerprint      string         `gorm:"type:varchar(80);not null;default:'';comment:Alertmanager 告警指纹;index:idx_event_fingerprint" json:"fingerprint"`
	IsActive         *int8          `gorm:"type:tinyint(1);null;comment:活动生命周期 1:活动 NULL:已关闭;uniqueIndex:uniq_active_event" json:"is_active"`
	Env              string         `gorm:"type:varchar(32);not null;default:'';comment:环境;index:idx_event_env_status" json:"env"`
	ServiceID        uint64         `gorm:"type:bigint unsigned;not null;default:0;comment:集群ID;index:idx_event_service" json:"service_id"`
	InstanceID       uint64         `gorm:"type:bigint unsigned;not null;default:0;comment:实例ID" json:"instance_id"`
	AlarmKey         string         `gorm:"type:varchar(128);not null;default:'';comment:告警分类;index:idx_event_key" json:"alarm_key"`
	Severity         string         `gorm:"type:varchar(32);not null;default:'';comment:告警等级" json:"severity"`
	AlertName        string         `gorm:"type:varchar(128);not null;default:'';comment:Prometheus 告警名称" json:"alert_name"`
	Content          string         `gorm:"type:text;null;comment:告警内容" json:"content"`
	Labels           datatypes.JSON `gorm:"type:json;null;comment:原始标签" json:"labels"`
	Annotations      datatypes.JSON `gorm:"type:json;null;comment:原始描述" json:"annotations"`
	Status           string         `gorm:"type:varchar(16);not null;default:'FIRING';comment:生命周期 FIRING/RESOLVED;index:idx_event_env_status" json:"status"`
	ProcessStatus    string         `gorm:"type:varchar(16);not null;default:'PENDING';comment:人工处理状态 PENDING/ACKNOWLEDGED/PROCESSING/PROCESSED;index:idx_event_process" json:"process_status"`
	FirstTriggerTime *LocalTime     `gorm:"type:datetime;null;comment:首次触发时间" json:"first_trigger_time"`
	LastTriggerTime  *LocalTime     `gorm:"type:datetime;null;comment:最近触发时间" json:"last_trigger_time"`
	RecoveryTime     *LocalTime     `gorm:"type:datetime;null;comment:恢复时间" json:"recovery_time"`
	RepeatCount      int            `gorm:"type:int;not null;default:1;comment:重复触发次数" json:"repeat_count"`
}

func (AlarmEvent) TableName() string { return "alarm_event" }

// AlarmNotifyLog 通知记录（4 号文档 7.1）。
// 唯一约束 (lifecycle_id, receiver_id, notification_type)——同一生命周期向
// 同一接收组同类型只有一条记录；持续 FIRING 的重复提醒复用本记录（7.1：
// Worker 到期再发送并更新 send_time/repeat_send_count，不新建任务）。
type AlarmNotifyLog struct {
	*models.Model
	EventID          uint64     `gorm:"type:bigint unsigned;not null;default:0;comment:告警事件ID;index:idx_notify_event" json:"event_id"`
	LifecycleID      uint64     `gorm:"type:bigint unsigned;not null;default:0;comment:生命周期ID（=活动事件ID）;uniqueIndex:uniq_notify" json:"lifecycle_id"`
	ReceiverID       uint64     `gorm:"type:bigint unsigned;not null;default:0;comment:接收组ID;uniqueIndex:uniq_notify" json:"receiver_id"`
	NotificationType string     `gorm:"type:varchar(16);not null;default:'FIRING';comment:通知类型 FIRING/RESOLVED;uniqueIndex:uniq_notify" json:"notification_type"`
	Channel          string     `gorm:"type:varchar(32);not null;default:'';comment:通知渠道" json:"channel"`
	Content          string     `gorm:"type:text;null;comment:实际发送内容" json:"content"`
	Status           string     `gorm:"type:varchar(16);not null;default:'PENDING';comment:PENDING/SENDING/SUCCESS/FAILED/SKIPPED" json:"status"`
	RetryCount       int        `gorm:"type:int;not null;default:0;comment:重试次数" json:"retry_count"`
	NextRetryTime    *LocalTime `gorm:"type:datetime;null;comment:下次重试时间" json:"next_retry_time"`
	SendTime         *LocalTime `gorm:"type:datetime;null;comment:最近一次实际发送时间" json:"send_time"`
	RepeatSendCount  int        `gorm:"type:int;not null;default:0;comment:重复提醒次数" json:"repeat_send_count"`
	ErrorMessage     string     `gorm:"type:varchar(512);not null;default:'';comment:失败原因" json:"error_message"`
	SilenceIDs       string     `gorm:"type:varchar(256);not null;default:'';comment:命中的静默规则ID（SKIPPED 时记录）" json:"silence_ids"`
}

func (AlarmNotifyLog) TableName() string { return "alarm_notify_log" }
