package services

import (
	"errors"
	"fmt"

	"github.com/keepsty/go_rds/internal/alarm/forms"
	"github.com/keepsty/go_rds/internal/alarm/models"
)

// 通知路由管理（2 号文档 3.6、7.4 校验约束）
// env + alarm_key + severity → 多个接收组；notify_enabled=0 仅记录事件不通知

var (
	ErrRouteNotFound   = errors.New("路由不存在")
	ErrRouteConflict   = errors.New("notify_enabled 与接收组配置冲突")
	ErrReceiverInvalid = errors.New("接收组不存在、未启用或环境不匹配")
)

// buildReceiverKey 规范化 receiver_key（唯一约束辅助字段）
func buildReceiverKey(receiverID uint64, notifyEnabled int8) string {
	if notifyEnabled == 0 {
		return "none"
	}
	return fmt.Sprintf("%d", receiverID)
}

// validateRouteInput 路由校验（7.4）
func validateRouteInput(env, alarmKey, severity string, receiverID uint64, notifyEnabled int8) error {
	if !models.ValidEnv(env) {
		return errors.New("非法环境: " + env)
	}
	if !models.ValidSeverity(severity) {
		return errors.New("非法告警等级: " + severity)
	}
	// alarm-key 必须存在于同环境
	var cnt int64
	if err := db().Model(&models.AlarmKeyConfig{}).
		Where("env = ? and alarm_key = ?", env, alarmKey).Count(&cnt).Error; err != nil {
		return err
	}
	if cnt == 0 {
		return ErrKeyNotValid
	}
	// notify_enabled=1 必须有有效接收组；=0 不得配置接收组（同环境校验）
	if notifyEnabled == 0 {
		if receiverID != 0 {
			return ErrRouteConflict
		}
		return nil
	}
	if receiverID == 0 {
		return ErrRouteConflict
	}
	var r models.AlarmReceiver
	if err := db().First(&r, receiverID).Error; err != nil {
		return ErrReceiverInvalid
	}
	if r.Env != env || r.IsEnabled != 1 {
		return ErrReceiverInvalid
	}
	return nil
}

// GetRoutes 分页查询路由（联表带接收组名称便于前端展示）
type RouteItem struct {
	models.AlarmKeyRoute
	ReceiverName string `json:"receiver_name"`
}

func GetRoutes(pl *forms.ParamRouteList) (int64, []RouteItem, error) {
	tx := db().Model(&models.AlarmKeyRoute{})
	if pl.Env != "" {
		tx = tx.Where("env = ?", pl.Env)
	}
	if pl.Severity != "" {
		tx = tx.Where("severity = ?", pl.Severity)
	}
	if pl.AlarmKey != "" {
		tx = tx.Where("alarm_key = ?", pl.AlarmKey)
	}
	if pl.ServiceType != "" {
		_ = pl.ServiceType
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		return 0, nil, err
	}
	list := make([]RouteItem, 0, pl.Size)
	query := tx.Order("id desc")
	if pl.Size > 0 {
		query = query.Offset((pl.Page - 1) * pl.Size).Limit(pl.Size)
	}
	rows := make([]*models.AlarmKeyRoute, 0, pl.Size)
	if err := query.Find(&rows).Error; err != nil {
		return 0, nil, err
	}
	// 接收组名称批量填充
	ids := make([]uint64, 0, len(rows))
	for _, r := range rows {
		if r.ReceiverID != nil {
			ids = append(ids, *r.ReceiverID)
		}
	}
	nameMap := map[uint64]string{}
	if len(ids) > 0 {
		recs := make([]*models.AlarmReceiver, 0, len(ids))
		if err := db().Where("id in ?", ids).Find(&recs).Error; err != nil {
			return 0, nil, err
		}
		for _, r := range recs {
			nameMap[r.ID] = r.ReceiverName
		}
	}
	for _, r := range rows {
		item := RouteItem{AlarmKeyRoute: *r}
		if r.ReceiverID != nil {
			item.ReceiverName = nameMap[*r.ReceiverID]
		}
		list = append(list, item)
	}
	return total, list, nil
}

// CreateRoute 创建路由
func CreateRoute(f *forms.CreateRouteForm) error {
	if err := validateRouteInput(f.Env, f.AlarmKey, f.Severity, f.ReceiverID, f.NotifyEnabled); err != nil {
		return err
	}
	enabled := int8(1)
	if f.IsEnabled != nil {
		enabled = *f.IsEnabled
	}
	var receiverID *uint64
	if f.NotifyEnabled == 1 {
		id := f.ReceiverID
		receiverID = &id
	}
	r := models.AlarmKeyRoute{
		Env:           f.Env,
		AlarmKey:      f.AlarmKey,
		Severity:      f.Severity,
		ReceiverID:    receiverID,
		ReceiverKey:   buildReceiverKey(f.ReceiverID, f.NotifyEnabled),
		NotifyEnabled: f.NotifyEnabled,
		IsEnabled:     enabled,
	}
	if err := db().Create(&r).Error; err != nil {
		if isDuplicateEntry(err) {
			return errors.New("同环境、alarm-key、等级下的该接收组路由已存在")
		}
		return err
	}
	return nil
}

// UpdateRoute 更新路由
func UpdateRoute(id uint64, f *forms.UpdateRouteForm) error {
	var r models.AlarmKeyRoute
	if err := db().First(&r, id).Error; err != nil {
		return ErrRouteNotFound
	}
	if err := validateRouteInput(r.Env, r.AlarmKey, r.Severity, f.ReceiverID, f.NotifyEnabled); err != nil {
		return err
	}
	updates := map[string]any{
		"notify_enabled": f.NotifyEnabled,
		"receiver_key":   buildReceiverKey(f.ReceiverID, f.NotifyEnabled),
	}
	if f.NotifyEnabled == 1 {
		rid := f.ReceiverID
		updates["receiver_id"] = &rid
	} else {
		updates["receiver_id"] = nil
	}
	if f.IsEnabled != nil {
		updates["is_enabled"] = *f.IsEnabled
	}
	return db().Model(&models.AlarmKeyRoute{}).Where("id = ?", id).Updates(updates).Error
}

// DeleteRoute 删除路由
func DeleteRoute(id uint64) error {
	res := db().Delete(&models.AlarmKeyRoute{}, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrRouteNotFound
	}
	return nil
}

// ResolveRoutes 事件模块消费：按 env+alarm_key+severity 解析有效路由（4 号文档 6.1）
// 返回 notify_enabled=1 的接收组 ID 列表；无匹配路由返回空列表（保留事件不丢失）
func ResolveRoutes(env, alarmKey, severity string) ([]uint64, error) {
	var routes []*models.AlarmKeyRoute
	if err := db().Where(
		"env = ? and alarm_key = ? and severity = ? and is_enabled = 1 and notify_enabled = 1",
		env, alarmKey, severity,
	).Find(&routes).Error; err != nil {
		return nil, err
	}
	ids := make([]uint64, 0, len(routes))
	for _, r := range routes {
		if r.ReceiverID != nil {
			ids = append(ids, *r.ReceiverID)
		}
	}
	return ids, nil
}
