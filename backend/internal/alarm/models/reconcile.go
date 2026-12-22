package models

import (
	"github.com/keepsty/go_rds/internal/common/models"
)

// AlarmDeletePending 对账兜底删除保护状态（plan/alarm_platform 3 号文档 4.1）。
//
// 资产（实例/集群）记录消失后不立即清理告警规则关系：
// 首次消失入本表（DELETE_PENDING），对账二次确认仍不存在且满足保护期后，
// 才允许清理 alarm_instance_rule / alarm_service_template。
// 资产重新出现时删除本表记录（DELETE_PENDING → ACTIVE）。
// alarm_instance_rule 不增加状态字段（基线 4.1 约束），独立建表承载。
type AlarmDeletePending struct {
	*models.Model
	// Scope 删除对象类型：instance / service
	Scope string `gorm:"type:varchar(16);not null;default:'instance';comment:删除对象类型 instance/service;uniqueIndex:uniq_pending" json:"scope"`
	// ServiceID 集群 ID
	ServiceID uint64 `gorm:"type:bigint unsigned;not null;default:0;comment:集群ID;uniqueIndex:uniq_pending" json:"service_id"`
	// InstanceID 实例 ID（scope=service 时为 0）
	InstanceID uint64 `gorm:"type:bigint unsigned;not null;default:0;comment:实例ID（scope=instance 时有效）;uniqueIndex:uniq_pending" json:"instance_id"`
	// FirstMissingAt 首次发现消失时间
	FirstMissingAt LocalTime `gorm:"type:datetime;comment:首次发现消失时间" json:"first_missing_at"`
	// ConfirmCount 完整对账确认次数（≥2 且超保护期才清理）
	ConfirmCount int `gorm:"type:int;not null;default:1;comment:对账确认次数" json:"confirm_count"`
}

func (AlarmDeletePending) TableName() string { return "alarm_delete_pending" }

// LocalTime 复用 common 的时间类型（避免跨包循环引用，这里直接引入）
type LocalTime = models.LocalTime
