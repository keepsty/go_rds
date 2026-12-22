package services

import (
	"errors"
	"fmt"
	"time"

	"github.com/keepsty/go_rds/internal/alarm/models"
	"github.com/keepsty/go_rds/internal/global"

	"gorm.io/gorm"
)

// 静默服务（plan/alarm_platform 5 号文档）
//
// 一期 MySQL 直查（D017：不引入 Redis 缓存及缓存补偿/降级复杂度）；
// 命中判断只依赖时间窗口与解除状态，不依赖 status 字段翻转（4.1——
// status 由 Scheduler 派生维护，仅展示与统计用途）。

var (
	ErrSilenceNotFound    = errors.New("静默记录不存在")
	ErrSilenceCancelled   = errors.New("静默已解除")
	ErrSilenceTimeInvalid = errors.New("静默时间非法（end_time 必须大于 start_time）")
)

// SilenceCheckResult 静默判断结果（Alarm Worker 消费，4.3 契约）
type SilenceCheckResult struct {
	Silenced     bool     `json:"silenced"`
	Reason       string   `json:"reason"`
	SilenceIDs   []uint64 `json:"silence_ids"`
	SilenceUntil string   `json:"silence_until"`
}

// SilenceCheckInput 静默匹配输入
type SilenceCheckInput struct {
	Env        string
	ServiceID  uint64
	InstanceID uint64
	AlarmKey   string
	Severity   string
}

// CheckSilence 统一静默判断（进程内函数调用；多规则 OR 命中，记录全部命中 ID）
// 匹配条件（4.1）：未解除 + 当前时间在 [start_time, end_time) + 范围匹配
func CheckSilence(in *SilenceCheckInput) (*SilenceCheckResult, error) {
	now := time.Now()
	// 候选规则：同环境 + 未解除 + 时间窗覆盖；范围过滤在 SQL 内做粗筛（OR 组合）
	// severity 匹配：规则 severity 为空表示全部等级，否则需精确相等
	var rules []*models.AlarmSilence
	q := db().Where(
		"env = ? and status != ? and start_time <= ? and end_time > ?",
		in.Env, models.SilenceStatusCancelled, now, now,
	).Where(
		// SERVICE / INSTANCE / ALARM_KEY 三种范围的粗筛（OR）
		db().Where(
			"silence_type = ? and service_id = ?", models.SilenceTypeService, in.ServiceID,
		).Or(
			"silence_type = ? and service_id = ? and instance_id = ?", models.SilenceTypeInstance, in.ServiceID, in.InstanceID,
		).Or(
			"silence_type = ? and alarm_key = ?", models.SilenceTypeAlarmKey, in.AlarmKey,
		),
	)
	if err := q.Find(&rules).Error; err != nil {
		return nil, err
	}

	res := &SilenceCheckResult{}
	// severity 精确匹配（规则 severity 为空 → 全等级）
	var earliestEnd time.Time
	for _, r := range rules {
		if r.Severity != "" && r.Severity != in.Severity {
			continue
		}
		res.Silenced = true
		res.SilenceIDs = append(res.SilenceIDs, r.ID)
		end := time.Time(r.EndTime)
		if earliestEnd.IsZero() || end.Before(earliestEnd) {
			earliestEnd = end
		}
	}
	if res.Silenced {
		res.Reason = fmt.Sprintf("命中静默规则 %v", res.SilenceIDs)
		res.SilenceUntil = earliestEnd.Format("2006-01-02 15:04:05")
	}
	return res, nil
}

// CreateSilence 创建静默
func CreateSilence(s *models.AlarmSilence, username string) error {
	if !models.ValidEnv(s.Env) {
		return errors.New("非法环境: " + s.Env)
	}
	start := time.Time(s.StartTime)
	end := time.Time(s.EndTime)
	if !end.After(start) {
		return ErrSilenceTimeInvalid
	}
	// 范围必填字段校验（5 号文档 3.2）
	switch s.SilenceType {
	case models.SilenceTypeService:
		if s.ServiceID == 0 {
			return errors.New("SERVICE 静默必须指定集群")
		}
		s.InstanceID = 0
	case models.SilenceTypeInstance:
		if s.ServiceID == 0 || s.InstanceID == 0 {
			return errors.New("INSTANCE 静默必须指定集群与实例")
		}
	case models.SilenceTypeAlarmKey:
		if s.AlarmKey == "" {
			return errors.New("ALARM_KEY 静默必须指定 alarm-key")
		}
		s.ServiceID = 0
		s.InstanceID = 0
	default:
		return errors.New("非法静默范围: " + s.SilenceType)
	}
	if s.Severity != "" && !models.ValidSeverity(s.Severity) {
		return errors.New("非法告警等级: " + s.Severity)
	}
	// 创建时按时间初始化展示状态（end_time 已过 → EXPIRED）
	now := time.Now()
	switch {
	case now.Before(start):
		s.Status = models.SilenceStatusPending
	case now.Before(end):
		s.Status = models.SilenceStatusActive
	default:
		s.Status = models.SilenceStatusExpired
	}
	s.CreatedBy = username
	return db().Create(s).Error
}

// CancelSilence 提前解除（条件更新保证并发解除只成功一次，5.3）
func CancelSilence(id uint64, username string) error {
	now := models.LocalTime(time.Now())
	res := db().Model(&models.AlarmSilence{}).
		Where("id = ? and status != ?", id, models.SilenceStatusCancelled).
		Updates(map[string]any{
			"status":       models.SilenceStatusCancelled,
			"cancelled_by": username,
			"cancelled_at": &now,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrSilenceCancelled
	}
	return nil
}

// GetSilences 查询静默列表
func GetSilences(env, silenceType, status string, page, size int) (int64, []*models.AlarmSilence, error) {
	tx := db().Model(&models.AlarmSilence{})
	if env != "" {
		tx = tx.Where("env = ?", env)
	}
	if silenceType != "" {
		tx = tx.Where("silence_type = ?", silenceType)
	}
	if status != "" {
		tx = tx.Where("status = ?", status)
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		return 0, nil, err
	}
	list := make([]*models.AlarmSilence, 0, size)
	if size > 0 {
		tx = tx.Offset((page - 1) * size).Limit(size)
	}
	if err := tx.Order("id desc").Find(&list).Error; err != nil {
		return 0, nil, err
	}
	return total, list, nil
}

// RunSilenceScheduler 状态派生维护（每分钟；status 仅展示用途，见 6.2）
func RunSilenceScheduler() {
	log := global.App.Log
	now := time.Now()
	// PENDING → ACTIVE
	if err := db().Model(&models.AlarmSilence{}).
		Where("status = ? and start_time <= ? and end_time > ?",
			models.SilenceStatusPending, now, now).
		Update("status", models.SilenceStatusActive).Error; err != nil {
		log.Error("silence scheduler: PENDING→ACTIVE 失败:", err.Error())
	}
	// ACTIVE → EXPIRED
	if err := db().Model(&models.AlarmSilence{}).
		Where("status = ? and end_time <= ?", models.SilenceStatusActive, now).
		Update("status", models.SilenceStatusExpired).Error; err != nil {
		log.Error("silence scheduler: ACTIVE→EXPIRED 失败:", err.Error())
	}
}

// RecordProcessLog 记录人工处理历史（5 号文档 8.2；状态变更与日志同事务由事件模块承担）
func RecordProcessLog(tx *gorm.DB, eventID uint64, operator, action, oldStatus, newStatus, comment string) error {
	return tx.Create(&models.AlarmEventProcessLog{
		EventID:   eventID,
		Operator:  operator,
		Action:    action,
		OldStatus: oldStatus,
		NewStatus: newStatus,
		Comment:   comment,
	}).Error
}
