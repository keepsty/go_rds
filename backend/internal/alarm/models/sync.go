package models

import (
	"github.com/keepsty/go_rds/internal/common/models"
)

// 规则同步状态与批次日志（plan/alarm_platform 3 号文档 §8，基线 D024）

// AlarmRuleSyncState 规则同步状态——按 (env, target_id) 单行维护（D024）。
// desired_hash/applied_hash 均为 target 级整体快照摘要：
//
//	desired_hash 由 Rule Sync API 每次查询时计算并 UPSERT；
//	applied_hash 仅在 CLI 回写 result=SUCCESS 时更新（发布失败不得更新）。
//
// 规则级变更明细由同步日志承载，不做规则级状态行。
type AlarmRuleSyncState struct {
	*models.Model
	Env          string     `gorm:"type:varchar(32);not null;default:'prod';comment:环境;uniqueIndex:uniq_sync_state" json:"env"`
	TargetID     string     `gorm:"type:varchar(128);not null;default:'';comment:Prometheus target;uniqueIndex:uniq_sync_state" json:"target_id"`
	DesiredHash  string     `gorm:"type:varchar(80);not null;default:'';comment:当前期望规则摘要" json:"desired_hash"`
	AppliedHash  string     `gorm:"type:varchar(80);not null;default:'';comment:最近一次成功应用摘要" json:"applied_hash"`
	SyncStatus   string     `gorm:"type:varchar(32);not null;default:'PENDING';comment:同步状态 PENDING/SUCCESS/FAILED" json:"sync_status"`
	LastSyncTime *LocalTime `gorm:"type:datetime;null;comment:最近同步时间" json:"last_sync_time"`
	LastError    string     `gorm:"type:varchar(1024);not null;default:'';comment:最近错误信息" json:"last_error"`
}

func (AlarmRuleSyncState) TableName() string { return "alarm_rule_sync_state" }

// AlarmRuleSyncLog 同步批次执行记录（排障与审计，不承担当前状态存储）
type AlarmRuleSyncLog struct {
	*models.Model
	BatchID        string     `gorm:"type:char(36);not null;default:'';comment:批次标识;uniqueIndex:uniq_sync_batch" json:"batch_id"`
	Env            string     `gorm:"type:varchar(32);not null;default:'';comment:环境" json:"env"`
	TargetID       string     `gorm:"type:varchar(128);not null;default:'';comment:Prometheus target" json:"target_id"`
	OperationType  string     `gorm:"type:varchar(32);not null;default:'';comment:操作类型 sync/rollback" json:"operation_type"`
	TotalRules     int        `gorm:"type:int;not null;default:0;comment:规则总数" json:"total_rules"`
	AddedCount     int        `gorm:"type:int;not null;default:0;comment:新增数" json:"added_count"`
	UpdatedCount   int        `gorm:"type:int;not null;default:0;comment:修改数" json:"updated_count"`
	DeletedCount   int        `gorm:"type:int;not null;default:0;comment:删除数" json:"deleted_count"`
	Result         string     `gorm:"type:varchar(32);not null;default:'';comment:结果 SUCCESS/FAILED/ROLLED_BACK" json:"result"`
	ErrorMessage   string     `gorm:"type:varchar(1024);not null;default:'';comment:错误信息" json:"error_message"`
	RollbackResult string     `gorm:"type:varchar(32);not null;default:'';comment:回滚结果" json:"rollback_result"`
	StartedAt      *LocalTime `gorm:"type:datetime;null;comment:开始时间" json:"started_at"`
	FinishedAt     *LocalTime `gorm:"type:datetime;null;comment:结束时间" json:"finished_at"`
}

func (AlarmRuleSyncLog) TableName() string { return "alarm_rule_sync_log" }
