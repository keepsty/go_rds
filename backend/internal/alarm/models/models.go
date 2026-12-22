package models

import (
	"github.com/keepsty/go_rds/internal/common/models"

	"gorm.io/datatypes"
)

// 告警中心规则管理模块（plan/alarm_platform 2 号文档 + 基线 D021/D025/D026）
//
// 术语与约束：
//   env：字符串值 prod/rc/k8s/press，对应集群元数据 environment 枚举（0/1/2/3）
//   service_type：数据库类型，取自 database_servicegroup.db_type（D025）
//   alarm_key：告警分类标识，同一环境内全局唯一（D021）
//   静默状态不进入实例规则表（独立 alarm_silence 表，5 号文档）

// 环境字符串值（与集群元数据 environment 枚举一一对应）
const (
	EnvProd  = "prod"
	EnvRC    = "rc"
	EnvK8s   = "k8s"
	EnvPress = "press"
)

// 告警等级
const (
	SeverityCritical = "critical"
	SeverityWarning  = "warning"
	SeverityInfo     = "info"
)

// EnvFromCluster 集群元数据 environment 数值 → 告警 env 字符串
func EnvFromCluster(environment int8) string {
	switch environment {
	case 1:
		return EnvRC
	case 2:
		return EnvK8s
	case 3:
		return EnvPress
	default:
		return EnvProd
	}
}

// ValidEnv 校验 env 合法性
func ValidEnv(env string) bool {
	switch env {
	case EnvProd, EnvRC, EnvK8s, EnvPress:
		return true
	}
	return false
}

// ValidSeverity 校验告警等级合法性
func ValidSeverity(severity string) bool {
	switch severity {
	case SeverityCritical, SeverityWarning, SeverityInfo:
		return true
	}
	return false
}

// AlarmRuleTemplate 告警规则模板。
// 同一环境、数据库类型下模板名称唯一；模板属于特定环境，不能跨环境混用。
type AlarmRuleTemplate struct {
	*models.Model
	TemplateName string         `gorm:"type:varchar(128);not null;default:'';comment:模板名称;uniqueIndex:uniq_template_name" json:"template_name"`
	ServiceType  string         `gorm:"type:varchar(64);not null;default:'mysql';comment:数据库类型（取自集群元数据 db_type，D025）;uniqueIndex:uniq_template_name" json:"service_type"`
	Env          string         `gorm:"type:varchar(32);not null;default:'prod';comment:环境 prod/rc/k8s/press;uniqueIndex:uniq_template_name" json:"env"`
	AlarmKey     string         `gorm:"type:varchar(128);not null;default:'';comment:告警分类标识" json:"alarm_key"`
	Severity     string         `gorm:"type:varchar(32);not null;default:'warning';comment:告警等级 critical/warning/info" json:"severity"`
	QueryExpr    string         `gorm:"type:text;null;comment:PromQL 查询表达式" json:"query_expr"`
	Duration     string         `gorm:"type:varchar(32);not null;default:'';comment:持续触发时间（Prometheus for）" json:"duration"`
	Summary      string         `gorm:"type:varchar(512);not null;default:'';comment:告警摘要" json:"summary"`
	Description  string         `gorm:"type:text;null;comment:告警描述" json:"description"`
	Labels       datatypes.JSON `gorm:"type:json;null;comment:附加标签" json:"labels"`
	Annotations  datatypes.JSON `gorm:"type:json;null;comment:附加注释" json:"annotations"`
	IsEnabled    int8           `gorm:"type:tinyint(1);not null;default:1;comment:是否启用 1:启用 0:禁用" json:"is_enabled"`
	CreatedBy    string         `gorm:"type:varchar(64);not null;default:'';comment:创建人" json:"created_by"`
	UpdatedBy    string         `gorm:"type:varchar(64);not null;default:'';comment:最后修改人" json:"updated_by"`
}

func (AlarmRuleTemplate) TableName() string { return "alarm_rule_template" }

// AlarmServiceTemplate 服务（集群）与模板绑定关系。
// service_id 对应 database_servicegroup.id（同库映射，基线 D004）。
// CMDB（集群元数据）定义实例集合，本表定义期望规则集合（D026 默认绑定由此表承载）。
type AlarmServiceTemplate struct {
	*models.Model
	ServiceID   uint64 `gorm:"type:bigint unsigned;not null;default:0;comment:集群ID（database_servicegroup.id）;uniqueIndex:uniq_service_template" json:"service_id"`
	ServiceType string `gorm:"type:varchar(64);not null;default:'mysql';comment:数据库类型（冗余集群 db_type）" json:"service_type"`
	Env         string `gorm:"type:varchar(32);not null;default:'prod';comment:环境（冗余集群 environment）" json:"env"`
	TemplateID  uint64 `gorm:"type:bigint unsigned;not null;default:0;comment:模板ID;uniqueIndex:uniq_service_template" json:"template_id"`
	IsEnabled   int8   `gorm:"type:tinyint(1);not null;default:1;comment:是否启用 1:启用 0:禁用" json:"is_enabled"`
	CreatedBy   string `gorm:"type:varchar(64);not null;default:'';comment:创建人" json:"created_by"`
}

func (AlarmServiceTemplate) TableName() string { return "alarm_service_template" }

// AlarmInstanceRule 实例级规则配置（规则管理核心表）。
// 唯一约束 (service_id, instance_id, template_id)。
// is_custom=0 继承模板（data 不作为有效规则来源）；is_custom=1 使用 data 完整快照；
// 不含静默/同步状态/version 字段（基线 4.1 明确约束）。
type AlarmInstanceRule struct {
	*models.Model
	ServiceID  uint64         `gorm:"type:bigint unsigned;not null;default:0;comment:集群ID;uniqueIndex:uniq_instance_rule" json:"service_id"`
	InstanceID uint64         `gorm:"type:bigint unsigned;not null;default:0;comment:实例ID（database_instance.id）;uniqueIndex:uniq_instance_rule" json:"instance_id"`
	Env        string         `gorm:"type:varchar(32);not null;default:'prod';comment:环境（冗余列，须与模板 env 一致）" json:"env"`
	TemplateID uint64         `gorm:"type:bigint unsigned;not null;default:0;comment:模板ID;uniqueIndex:uniq_instance_rule" json:"template_id"`
	IsCustom   int8           `gorm:"type:tinyint(1);not null;default:0;comment:是否自定义 1:自定义快照 0:继承模板" json:"is_custom"`
	Data       datatypes.JSON `gorm:"type:json;null;comment:自定义规则完整快照（is_custom=1 时生效）" json:"data"`
	IsEnabled  int8           `gorm:"type:tinyint(1);not null;default:1;comment:是否启用 1:启用 0:禁用" json:"is_enabled"`
	UpdatedBy  string         `gorm:"type:varchar(64);not null;default:'';comment:最后修改人" json:"updated_by"`
}

func (AlarmInstanceRule) TableName() string { return "alarm_instance_rule" }

// AlarmKeyConfig alarm-key 基础配置。
// 同一环境内 alarm-key 全局唯一（D021）；service_type 仅作归属与筛选用途。
type AlarmKeyConfig struct {
	*models.Model
	Env         string `gorm:"type:varchar(32);not null;default:'prod';comment:环境;uniqueIndex:uniq_alarm_key" json:"env"`
	ServiceType string `gorm:"type:varchar(64);not null;default:'mysql';comment:归属数据库类型（展示/筛选用途）" json:"service_type"`
	AlarmKey    string `gorm:"type:varchar(128);not null;default:'';comment:alarm-key;uniqueIndex:uniq_alarm_key" json:"alarm_key"`
	AlarmName   string `gorm:"type:varchar(128);not null;default:'';comment:告警名称" json:"alarm_name"`
	Description string `gorm:"type:varchar(512);not null;default:'';comment:描述" json:"description"`
	IsEnabled   int8   `gorm:"type:tinyint(1);not null;default:1;comment:是否启用 1:启用 0:禁用" json:"is_enabled"`
}

func (AlarmKeyConfig) TableName() string { return "alarm_key_config" }

// AlarmReceiver 告警接收组与机器人配置。
// Webhook/Secret 由服务层 AES 加密存储（utils.Encrypt），API 只返回脱敏数据。
type AlarmReceiver struct {
	*models.Model
	Env          string `gorm:"type:varchar(32);not null;default:'prod';comment:环境;uniqueIndex:uniq_receiver_name" json:"env"`
	ReceiverName string `gorm:"type:varchar(128);not null;default:'';comment:接收组名称;uniqueIndex:uniq_receiver_name" json:"receiver_name"`
	Channel      string `gorm:"type:varchar(32);not null;default:'dingtalk';comment:通知渠道 dingtalk/wechat/email" json:"channel"`
	WebhookURL   string `gorm:"type:text;null;comment:机器人地址（AES 加密）" json:"-"`
	Secret       string `gorm:"type:text;null;comment:密钥（AES 加密）" json:"-"`
	IsEnabled    int8   `gorm:"type:tinyint(1);not null;default:1;comment:是否启用 1:启用 0:禁用" json:"is_enabled"`
	Description  string `gorm:"type:varchar(512);not null;default:'';comment:描述" json:"description"`
	CreatedBy    string `gorm:"type:varchar(64);not null;default:'';comment:创建人" json:"created_by"`
}

func (AlarmReceiver) TableName() string { return "alarm_receiver" }

// AlarmKeyRoute alarm-key 与接收组的路由关系（通知路由独立拆表，2 号文档 3.6）。
// receiver_key 唯一约束辅助字段规避 MySQL 唯一索引对 NULL 的特殊处理：
//
//	receiver_id 有值时为对应接收组 ID 的规范化字符串；notify_enabled=0 时为固定空值标识 "none"。
type AlarmKeyRoute struct {
	*models.Model
	Env           string  `gorm:"type:varchar(32);not null;default:'prod';comment:环境;uniqueIndex:uniq_key_route" json:"env"`
	AlarmKey      string  `gorm:"type:varchar(128);not null;default:'';comment:alarm-key;uniqueIndex:uniq_key_route" json:"alarm_key"`
	Severity      string  `gorm:"type:varchar(32);not null;default:'critical';comment:告警等级;uniqueIndex:uniq_key_route" json:"severity"`
	ReceiverID    *uint64 `gorm:"type:bigint unsigned;null;comment:接收组 ID（notify_enabled=0 时为空）" json:"receiver_id"`
	ReceiverKey   string  `gorm:"type:varchar(128);not null;default:'';comment:唯一约束辅助字段（接收组 ID 字符串或 none）;uniqueIndex:uniq_key_route" json:"receiver_key"`
	NotifyEnabled int8    `gorm:"type:tinyint(1);not null;default:1;comment:是否发送通知 1:发送 0:仅记录事件" json:"notify_enabled"`
	IsEnabled     int8    `gorm:"type:tinyint(1);not null;default:1;comment:路由是否启用 1:启用 0:禁用" json:"is_enabled"`
}

func (AlarmKeyRoute) TableName() string { return "alarm_key_route" }
