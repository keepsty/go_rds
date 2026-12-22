package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/keepsty/go_rds/internal/alarm/forms"
	"github.com/keepsty/go_rds/internal/alarm/models"
	"github.com/keepsty/go_rds/internal/global"

	"gorm.io/gorm"
)

// 模板管理服务（plan/alarm_platform 2 号文档 6.1/6.2、7.1 校验约束）

var (
	ErrTemplateNotFound   = errors.New("模板不存在")
	ErrTemplateNameExists = errors.New("同一环境、数据库类型下模板名称已存在")
	ErrKeyNotValid        = errors.New("alarm-key 不存在或未启用")
	ErrKeyReferenced      = errors.New("alarm-key 已被模板引用，需先解除关联")
	ErrTemplateReferenced = errors.New("模板已被服务绑定，需先解除绑定")
)

// db 获取全局 GORM 连接
func db() *gorm.DB {
	return global.App.DB
}

// validateTemplateInput 模板业务校验（2 号文档 7.1）
func validateTemplateInput(env, serviceType, alarmKey, severity string) error {
	if !models.ValidEnv(env) {
		return fmt.Errorf("非法环境: %s", env)
	}
	if strings.TrimSpace(serviceType) == "" {
		return errors.New("数据库类型不能为空")
	}
	if !models.ValidSeverity(severity) {
		return fmt.Errorf("非法告警等级: %s", severity)
	}
	if strings.TrimSpace(alarmKey) == "" {
		return errors.New("alarm-key 不能为空")
	}
	// alarm_key 必须属于相同环境（D021 环境内全局唯一）
	var cnt int64
	if err := db().Model(&models.AlarmKeyConfig{}).
		Where("env = ? and alarm_key = ?", env, alarmKey).
		Count(&cnt).Error; err != nil {
		return err
	}
	if cnt == 0 {
		return ErrKeyNotValid
	}
	return nil
}

// marshalMap map → JSON 字符串（labels/annotations 存储）
func marshalMap(m map[string]any) (string, error) {
	if len(m) == 0 {
		return "", nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("序列化失败: %w", err)
	}
	return string(b), nil
}

// GetTemplates 分页查询模板
func GetTemplates(pl *forms.ParamTemplateList) (int64, []*models.AlarmRuleTemplate, error) {
	tx := db().Model(&models.AlarmRuleTemplate{})
	if pl.Env != "" {
		tx = tx.Where("env = ?", pl.Env)
	}
	if pl.ServiceType != "" {
		tx = tx.Where("service_type = ?", pl.ServiceType)
	}
	if pl.Severity != "" {
		tx = tx.Where("severity = ?", pl.Severity)
	}
	if pl.AlarmKey != "" {
		tx = tx.Where("alarm_key = ?", pl.AlarmKey)
	}
	if pl.IsEnabled != nil {
		tx = tx.Where("is_enabled = ?", *pl.IsEnabled)
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		return 0, nil, err
	}
	list := make([]*models.AlarmRuleTemplate, 0, pl.Size)
	if pl.Size > 0 {
		tx = tx.Offset((pl.Page - 1) * pl.Size).Limit(pl.Size)
	}
	if err := tx.Order("id desc").Find(&list).Error; err != nil {
		return 0, nil, err
	}
	return total, list, nil
}

// GetTemplateByID 查询单个模板
func GetTemplateByID(id uint64) (*models.AlarmRuleTemplate, error) {
	var t models.AlarmRuleTemplate
	if err := db().First(&t, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrTemplateNotFound
		}
		return nil, err
	}
	return &t, nil
}

// CreateTemplate 创建模板（含校验与唯一约束检查）
func CreateTemplate(f *forms.CreateTemplateForm, username string) error {
	if err := validateTemplateInput(f.Env, f.ServiceType, f.AlarmKey, f.Severity); err != nil {
		return err
	}
	labels, err := marshalMap(f.Labels)
	if err != nil {
		return err
	}
	annotations, err := marshalMap(f.Annotations)
	if err != nil {
		return err
	}
	enabled := int8(1)
	if f.IsEnabled != nil {
		enabled = *f.IsEnabled
	}
	t := models.AlarmRuleTemplate{
		TemplateName: f.TemplateName,
		ServiceType:  f.ServiceType,
		Env:          f.Env,
		AlarmKey:     f.AlarmKey,
		Severity:     f.Severity,
		QueryExpr:    f.QueryExpr,
		Duration:     f.Duration,
		Summary:      f.Summary,
		Description:  f.Description,
		Labels:       datatypesJSON(labels),
		Annotations:  datatypesJSON(annotations),
		IsEnabled:    enabled,
		CreatedBy:    username,
		UpdatedBy:    username,
	}
	if err := db().Create(&t).Error; err != nil {
		if isDuplicateEntry(err) {
			return ErrTemplateNameExists
		}
		return err
	}
	return nil
}

// UpdateTemplate 更新模板（继承模板的实例自动读取最新内容，自定义实例不受影响）
func UpdateTemplate(id uint64, f *forms.UpdateTemplateForm, username string) error {
	if err := validateTemplateInput(f.Env, f.ServiceType, f.AlarmKey, f.Severity); err != nil {
		return err
	}
	labels, err := marshalMap(f.Labels)
	if err != nil {
		return err
	}
	annotations, err := marshalMap(f.Annotations)
	if err != nil {
		return err
	}
	updates := map[string]any{
		"template_name": f.TemplateName,
		"service_type":  f.ServiceType,
		"env":           f.Env,
		"alarm_key":     f.AlarmKey,
		"severity":      f.Severity,
		"query_expr":    f.QueryExpr,
		"duration":      f.Duration,
		"summary":       f.Summary,
		"description":   f.Description,
		"labels":        labels,
		"annotations":   annotations,
		"updated_by":    username,
	}
	if f.IsEnabled != nil {
		updates["is_enabled"] = *f.IsEnabled
	}
	res := db().Model(&models.AlarmRuleTemplate{}).Where("id = ?", id).Updates(updates)
	if res.Error != nil {
		if isDuplicateEntry(res.Error) {
			return ErrTemplateNameExists
		}
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrTemplateNotFound
	}
	return nil
}

// DeleteTemplate 删除模板（先检查服务绑定引用，不能级联删除有效规则）
func DeleteTemplate(id uint64) error {
	var cnt int64
	if err := db().Model(&models.AlarmServiceTemplate{}).
		Where("template_id = ?", id).Count(&cnt).Error; err != nil {
		return err
	}
	if cnt > 0 {
		return ErrTemplateReferenced
	}
	res := db().Delete(&models.AlarmRuleTemplate{}, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrTemplateNotFound
	}
	return nil
}

// EnableTemplate 启用/禁用模板（禁用不影响已有绑定关系，仅不参与有效规则生成）
func EnableTemplate(id uint64, enabled int8, username string) error {
	res := db().Model(&models.AlarmRuleTemplate{}).Where("id = ?", id).
		Updates(map[string]any{"is_enabled": enabled, "updated_by": username})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrTemplateNotFound
	}
	return nil
}
