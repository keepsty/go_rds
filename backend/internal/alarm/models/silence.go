package models

import (
	"github.com/keepsty/go_rds/internal/common/models"
)

// 静默与告警人工处理（plan/alarm_platform 5 号文档）

// 静默范围类型
const (
	SilenceTypeService  = "SERVICE"
	SilenceTypeInstance = "INSTANCE"
	SilenceTypeAlarmKey = "ALARM_KEY"
)

// 静默状态（展示/统计用途派生字段；命中判断只看时间窗与解除状态，见 4.1）
const (
	SilenceStatusPending   = "PENDING"
	SilenceStatusActive    = "ACTIVE"
	SilenceStatusExpired   = "EXPIRED"
	SilenceStatusCancelled = "CANCELLED"
)

// AlarmSilence 静默规则（MySQL 唯一事实来源，一期直查不用 Redis 缓存，D017）
type AlarmSilence struct {
	*models.Model
	Env         string     `gorm:"type:varchar(32);not null;default:'prod';comment:环境;index:idx_silence_env" json:"env"`
	SilenceType string     `gorm:"type:varchar(16);not null;default:'SERVICE';comment:静默范围 SERVICE/INSTANCE/ALARM_KEY" json:"silence_type"`
	ServiceID   uint64     `gorm:"type:bigint unsigned;not null;default:0;comment:集群ID（SERVICE/INSTANCE 必填）" json:"service_id"`
	InstanceID  uint64     `gorm:"type:bigint unsigned;not null;default:0;comment:实例ID（INSTANCE 必填）" json:"instance_id"`
	AlarmKey    string     `gorm:"type:varchar(128);not null;default:'';comment:告警分类（ALARM_KEY 必填）" json:"alarm_key"`
	Severity    string     `gorm:"type:varchar(32);not null;default:'';comment:告警等级，空表示全部等级" json:"severity"`
	StartTime   LocalTime  `gorm:"type:datetime;not null;comment:生效时间;index:idx_silence_time" json:"start_time"`
	EndTime     LocalTime  `gorm:"type:datetime;not null;comment:结束时间" json:"end_time"`
	Status      string     `gorm:"type:varchar(16);not null;default:'PENDING';comment:状态 PENDING/ACTIVE/EXPIRED/CANCELLED（展示用派生字段）;index:idx_silence_status" json:"status"`
	Reason      string     `gorm:"type:varchar(512);not null;default:'';comment:静默原因" json:"reason"`
	CreatedBy   string     `gorm:"type:varchar(64);not null;default:'';comment:创建人" json:"created_by"`
	CancelledBy string     `gorm:"type:varchar(64);not null;default:'';comment:解除人" json:"cancelled_by"`
	CancelledAt *LocalTime `gorm:"type:datetime;null;comment:解除时间" json:"cancelled_at"`
}

func (AlarmSilence) TableName() string { return "alarm_silence" }

// AlarmEventProcessLog 告警处理记录（5 号文档 8.2，状态变更历史，不覆盖）
type AlarmEventProcessLog struct {
	*models.Model
	EventID   uint64 `gorm:"type:bigint unsigned;not null;default:0;comment:告警事件ID;index:idx_process_event" json:"event_id"`
	Operator  string `gorm:"type:varchar(64);not null;default:'';comment:操作人" json:"operator"`
	Action    string `gorm:"type:varchar(32);not null;default:'';comment:操作类型 ack/process/complete/reopen" json:"action"`
	OldStatus string `gorm:"type:varchar(32);not null;default:'';comment:原处理状态" json:"old_status"`
	NewStatus string `gorm:"type:varchar(32);not null;default:'';comment:新处理状态" json:"new_status"`
	Comment   string `gorm:"type:varchar(512);not null;default:'';comment:处理备注" json:"comment"`
}

func (AlarmEventProcessLog) TableName() string { return "alarm_event_process_log" }
