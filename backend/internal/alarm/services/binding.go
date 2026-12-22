package services

import (
	"errors"
	"fmt"

	"github.com/keepsty/go_rds/internal/alarm/forms"
	"github.com/keepsty/go_rds/internal/alarm/models"
	clusterMysql "github.com/keepsty/go_rds/internal/cluster/dao/mysql"
)

// 服务模板绑定管理（2 号文档 3.2、5.2/5.3、7.2）
// 绑定变化由对账 Worker 周期兜底补齐/清理实例规则（不引入即时事件推送）

var (
	ErrBindingExists   = errors.New("该服务和模板已绑定")
	ErrBindingNotFound = errors.New("绑定关系不存在")
)

// GetServiceBindings 查询服务已绑定的模板（联模板表带名称）
type ServiceBindingItem struct {
	models.AlarmServiceTemplate
	TemplateName  string `json:"template_name"`
	Severity      string `json:"severity"`
	InstanceCount int64  `json:"instance_count"`
}

func GetServiceBindings(pl *forms.ParamServiceBinding) (int64, []ServiceBindingItem, error) {
	var total int64
	if err := db().Model(&models.AlarmServiceTemplate{}).
		Where("service_id = ?", pl.ServiceID).Count(&total).Error; err != nil {
		return 0, nil, err
	}
	rows := make([]*models.AlarmServiceTemplate, 0, pl.Size)
	query := db().Where("service_id = ?", pl.ServiceID).Order("id desc")
	if pl.Size > 0 {
		query = query.Offset((pl.Page - 1) * pl.Size).Limit(pl.Size)
	}
	if err := query.Find(&rows).Error; err != nil {
		return 0, nil, err
	}
	list := make([]ServiceBindingItem, 0, len(rows))
	for _, b := range rows {
		item := ServiceBindingItem{AlarmServiceTemplate: *b}
		if t, err := GetTemplateByID(b.TemplateID); err == nil {
			item.TemplateName = t.TemplateName
			item.Severity = t.Severity
		}
		// 服务下实例数量（含 offline，供前端展示规模）
		if cnt, err := clusterMysql.CountInstancesByServiceGroup(int64(pl.ServiceID)); err == nil {
			item.InstanceCount = cnt
		}
		list = append(list, item)
	}
	return total, list, nil
}

// CreateServiceBinding 新增绑定（校验环境与 db_type 一致性，2 号文档 7.2）
func CreateServiceBinding(f *forms.CreateServiceBindingForm, username string) error {
	t, err := GetTemplateByID(f.TemplateID)
	if err != nil {
		return err
	}
	meta, err := clusterMysql.GetServiceGroupMeta(int64(f.ServiceID))
	if err != nil {
		return err
	}
	// 服务环境/数据库类型必须与模板一致
	if models.EnvFromCluster(meta.Environment) != t.Env {
		return errors.New("服务环境与模板环境不一致")
	}
	if meta.DBType != t.ServiceType {
		return fmt.Errorf("集群数据库类型(%s)与模板类型(%s)不一致", meta.DBType, t.ServiceType)
	}
	enabled := int8(1)
	if f.IsEnabled != nil {
		enabled = *f.IsEnabled
	}
	b := models.AlarmServiceTemplate{
		ServiceID:   f.ServiceID,
		ServiceType: meta.DBType,
		Env:         t.Env,
		TemplateID:  f.TemplateID,
		IsEnabled:   enabled,
		CreatedBy:   username,
	}
	if err := db().Create(&b).Error; err != nil {
		if isDuplicateEntry(err) {
			return ErrBindingExists
		}
		return err
	}
	return nil
}

// UpdateServiceBinding 更新绑定启用状态（禁用后不生成有效规则，不修改实例自定义快照）
func UpdateServiceBinding(id uint64, f *forms.UpdateServiceBindingForm) error {
	res := db().Model(&models.AlarmServiceTemplate{}).Where("id = ?", id).
		Update("is_enabled", f.IsEnabled)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrBindingNotFound
	}
	return nil
}

// DeleteServiceBinding 解除绑定（不直接删除实例规则，交由对账 Worker 兜底清理）
func DeleteServiceBinding(id uint64) error {
	res := db().Delete(&models.AlarmServiceTemplate{}, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrBindingNotFound
	}
	return nil
}
