package services

import (
	"errors"

	"github.com/keepsty/go_rds/internal/alarm/forms"
	"github.com/keepsty/go_rds/internal/alarm/models"
)

// alarm-key 管理（2 号文档 3.4、6 节）
// D021：同一环境内 alarm-key 全局唯一；service_type 仅作归属与筛选用途

var (
	ErrKeyNotFound  = errors.New("alarm-key 不存在")
	ErrKeyDuplicate = errors.New("同一环境下 alarm-key 已存在")
)

// validateKeyInput alarm-key 校验
func validateKeyInput(env string) error {
	if !models.ValidEnv(env) {
		return errors.New("非法环境: " + env)
	}
	return nil
}

// GetKeys 分页查询 alarm-key
func GetKeys(pl *forms.ParamKeyList) (int64, []*models.AlarmKeyConfig, error) {
	tx := db().Model(&models.AlarmKeyConfig{})
	if pl.Env != "" {
		tx = tx.Where("env = ?", pl.Env)
	}
	if pl.ServiceType != "" {
		tx = tx.Where("service_type = ?", pl.ServiceType)
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		return 0, nil, err
	}
	list := make([]*models.AlarmKeyConfig, 0, pl.Size)
	if pl.Size > 0 {
		tx = tx.Offset((pl.Page - 1) * pl.Size).Limit(pl.Size)
	}
	if err := tx.Order("id desc").Find(&list).Error; err != nil {
		return 0, nil, err
	}
	return total, list, nil
}

// CreateKey 创建 alarm-key
func CreateKey(f *forms.CreateKeyForm) error {
	if err := validateKeyInput(f.Env); err != nil {
		return err
	}
	enabled := int8(1)
	if f.IsEnabled != nil {
		enabled = *f.IsEnabled
	}
	k := models.AlarmKeyConfig{
		Env:         f.Env,
		ServiceType: f.ServiceType,
		AlarmKey:    f.AlarmKey,
		AlarmName:   f.AlarmName,
		Description: f.Description,
		IsEnabled:   enabled,
	}
	if err := db().Create(&k).Error; err != nil {
		if isDuplicateEntry(err) {
			return ErrKeyDuplicate
		}
		return err
	}
	return nil
}

// UpdateKey 更新 alarm-key（env/alarm_key 不可变更；禁用后禁止新规则发布使用，已有事件保留）
func UpdateKey(id uint64, f *forms.UpdateKeyForm) error {
	updates := map[string]any{
		"service_type": f.ServiceType,
		"alarm_name":   f.AlarmName,
		"description":  f.Description,
	}
	if f.IsEnabled != nil {
		updates["is_enabled"] = *f.IsEnabled
	}
	res := db().Model(&models.AlarmKeyConfig{}).Where("id = ?", id).Updates(updates)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrKeyNotFound
	}
	return nil
}

// DeleteKey 删除 alarm-key（已被模板引用时拒绝）
func DeleteKey(id uint64) error {
	var k models.AlarmKeyConfig
	if err := db().First(&k, id).Error; err != nil {
		return ErrKeyNotFound
	}
	var cnt int64
	if err := db().Model(&models.AlarmRuleTemplate{}).
		Where("env = ? and alarm_key = ?", k.Env, k.AlarmKey).
		Count(&cnt).Error; err != nil {
		return err
	}
	if cnt > 0 {
		return ErrKeyReferenced
	}
	return db().Delete(&models.AlarmKeyConfig{}, id).Error
}
