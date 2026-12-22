package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/keepsty/go_rds/internal/alarm/forms"
	"github.com/keepsty/go_rds/internal/alarm/models"
	clusterMysql "github.com/keepsty/go_rds/internal/cluster/dao/mysql"
)

// 实例规则管理（2 号文档 3.3、4.2/4.3、5.4/5.5、7.3）
// 自定义保存完整快照；恢复默认 is_custom=0/data=NULL；offline 屏蔽由有效规则生成承担（D027）

var (
	ErrInstanceRuleNotFound = errors.New("实例规则不存在")
	ErrInstanceNotFound     = errors.New("实例不存在或不属于指定集群")
)

// instanceRuleEffective 实例规则最终生效内容（供查询接口与 Rule Sync 消费）
// 继承实例取模板当前配置；自定义实例取 data 快照
func instanceRuleEffective(rule *models.AlarmInstanceRule, tpl *models.AlarmRuleTemplate) map[string]any {
	if rule.IsCustom == 1 && len(rule.Data) > 0 {
		m := map[string]any{}
		_ = json.Unmarshal(rule.Data, &m)
		return m
	}
	return map[string]any{
		"query_expr":  tpl.QueryExpr,
		"duration":    tpl.Duration,
		"severity":    tpl.Severity,
		"alarm_key":   tpl.AlarmKey,
		"summary":     tpl.Summary,
		"description": tpl.Description,
		"labels":      json.RawMessage(stringOr(tpl.Labels, "{}")),
		"annotations": json.RawMessage(stringOr(tpl.Annotations, "{}")),
	}
}

func stringOr(b []byte, fallback string) string {
	if len(b) == 0 {
		return fallback
	}
	return string(b)
}

// InstanceRuleItem 实例规则展示项
type InstanceRuleItem struct {
	models.AlarmInstanceRule
	TemplateName     string         `json:"template_name"`
	TemplateEnv      string         `json:"template_env"`
	TemplateUpdated  string         `json:"template_updated_at"`
	InstanceStatus   int            `json:"instance_status"`
	InstanceHostName string         `json:"instance_host_name"`
	InstanceIP       string         `json:"instance_ip"`
	InstancePort     int            `json:"instance_port"`
	EffectiveRule    map[string]any `json:"effective_rule"`
}

// GetInstanceRules 查询实例规则列表（联元数据显示实例状态与名称）
func GetInstanceRules(pl *forms.ParamInstanceRuleList) (int64, []InstanceRuleItem, error) {
	tx := db().Model(&models.AlarmInstanceRule{}).Where("service_id = ?", pl.ServiceID)
	if pl.InstanceID > 0 {
		tx = tx.Where("instance_id = ?", pl.InstanceID)
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		return 0, nil, err
	}
	rows := make([]*models.AlarmInstanceRule, 0, pl.Size)
	query := tx.Order("instance_id asc, template_id asc")
	if pl.Size > 0 {
		query = query.Offset((pl.Page - 1) * pl.Size).Limit(pl.Size)
	}
	if err := query.Find(&rows).Error; err != nil {
		return 0, nil, err
	}
	// 实例元数据（同库 join，经 cluster DAO）
	instMap := map[int64]clusterMysql.InstanceMeta{}
	if insts, err := clusterMysql.ListInstancesByServiceGroup(int64(pl.ServiceID)); err == nil {
		for _, ins := range insts {
			instMap[ins.ID] = ins
		}
	}
	list := make([]InstanceRuleItem, 0, len(rows))
	for _, r := range rows {
		item := InstanceRuleItem{AlarmInstanceRule: *r}
		if t, err := GetTemplateByID(r.TemplateID); err == nil {
			item.TemplateName = t.TemplateName
			item.TemplateEnv = t.Env
			item.TemplateUpdated = time.Time(t.UpdatedAt).Format("2006-01-02 15:04:05")
			item.EffectiveRule = instanceRuleEffective(r, t)
		}
		if ins, ok := instMap[int64(r.InstanceID)]; ok {
			item.InstanceStatus = ins.Status
			item.InstanceHostName = ins.HostName
			item.InstanceIP = ins.IP
			item.InstancePort = ins.Port
		}
		list = append(list, item)
	}
	return total, list, nil
}

// validateInstanceOwnership 校验实例属于指定集群
func validateInstanceOwnership(serviceID, instanceID uint64) error {
	insts, err := clusterMysql.ListInstancesByServiceGroup(int64(serviceID))
	if err != nil {
		return err
	}
	for _, ins := range insts {
		if uint64(ins.ID) == instanceID {
			return nil
		}
	}
	return ErrInstanceNotFound
}

// UpdateInstanceRule 实例规则更新（自定义/恢复启用/禁用）
// 自定义时快照必须完整：以模板当前配置为基础合并用户提交字段（2 号文档 4.2）
func UpdateInstanceRule(id uint64, f *forms.UpdateInstanceRuleForm, username string) error {
	var rule models.AlarmInstanceRule
	if err := db().First(&rule, id).Error; err != nil {
		return ErrInstanceRuleNotFound
	}
	if err := validateInstanceOwnership(rule.ServiceID, rule.InstanceID); err != nil {
		return err
	}
	tpl, err := GetTemplateByID(rule.TemplateID)
	if err != nil {
		return err
	}

	updates := map[string]any{"updated_by": username}
	if f.IsEnabled != nil {
		updates["is_enabled"] = *f.IsEnabled
	}
	if f.IsCustom != nil && *f.IsCustom == 1 {
		if f.Data == nil {
			return errors.New("自定义规则必须提交完整 data 快照")
		}
		// 以模板为底、用户字段覆盖，保证快照完整（禁止修改身份标签由生成侧拦截）
		base := instanceRuleEffective(&models.AlarmInstanceRule{IsCustom: 0}, tpl)
		for k, v := range f.Data {
			base[k] = v
		}
		// 自定义不能修改服务和实例身份标签
		for _, forbidden := range []string{"service_id", "instance_id", "env", "servicegroup_id"} {
			if _, exists := base[fmt.Sprintf("labels.%s", forbidden)]; exists {
				delete(base, fmt.Sprintf("labels.%s", forbidden))
			}
		}
		b, merr := json.Marshal(base)
		if merr != nil {
			return formatErr("序列化自定义快照失败", merr)
		}
		updates["is_custom"] = 1
		updates["data"] = string(b)
	}
	if f.IsCustom != nil && *f.IsCustom == 0 {
		// 恢复默认
		updates["is_custom"] = 0
		updates["data"] = nil
	}
	res := db().Model(&models.AlarmInstanceRule{}).Where("id = ?", id).Updates(updates)
	if res.Error != nil {
		return res.Error
	}
	return nil
}
