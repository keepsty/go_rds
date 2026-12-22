package forms

// 告警中心规则管理请求结构（plan/alarm_platform 2 号文档 6 节）

// ---- 通用查询 ----

// ParamEnvType 环境 + 数据库类型通用查询参数
type ParamEnvType struct {
	Env         string `json:"env" form:"env"`
	ServiceType string `json:"service_type" form:"service_type"`
}

// ParamPage 分页参数
type ParamPage struct {
	Page int `json:"page" form:"page"`
	Size int `json:"size" form:"size"`
}

// ---- 模板 ----

// ParamTemplateList 模板列表查询
type ParamTemplateList struct {
	ParamEnvType
	Severity  string `json:"severity" form:"severity"`
	AlarmKey  string `json:"alarm_key" form:"alarm_key"`
	IsEnabled *int8  `json:"is_enabled" form:"is_enabled"`
	ParamPage
}

// CreateTemplateForm 创建模板
type CreateTemplateForm struct {
	TemplateName string         `json:"template_name" binding:"required,min=1,max=128"`
	ServiceType  string         `json:"service_type" binding:"required,max=64"`
	Env          string         `json:"env" binding:"required,max=32"`
	AlarmKey     string         `json:"alarm_key" binding:"required,max=128"`
	Severity     string         `json:"severity" binding:"required,max=32"`
	QueryExpr    string         `json:"query_expr" binding:"required"`
	Duration     string         `json:"duration" binding:"max=32"`
	Summary      string         `json:"summary" binding:"max=512"`
	Description  string         `json:"description"`
	Labels       map[string]any `json:"labels"`
	Annotations  map[string]any `json:"annotations"`
	IsEnabled    *int8          `json:"is_enabled"`
}

// UpdateTemplateForm 更新模板（全量更新，与创建字段一致）
type UpdateTemplateForm struct {
	TemplateName string         `json:"template_name" binding:"required,min=1,max=128"`
	ServiceType  string         `json:"service_type" binding:"required,max=64"`
	Env          string         `json:"env" binding:"required,max=32"`
	AlarmKey     string         `json:"alarm_key" binding:"required,max=128"`
	Severity     string         `json:"severity" binding:"required,max=32"`
	QueryExpr    string         `json:"query_expr" binding:"required"`
	Duration     string         `json:"duration" binding:"max=32"`
	Summary      string         `json:"summary" binding:"max=512"`
	Description  string         `json:"description"`
	Labels       map[string]any `json:"labels"`
	Annotations  map[string]any `json:"annotations"`
	IsEnabled    *int8          `json:"is_enabled"`
}

// EnableForm 启用/禁用
type EnableForm struct {
	IsEnabled int8 `json:"is_enabled" binding:"oneof=0 1"`
}

// ---- 服务模板绑定 ----

// ParamServiceBinding 服务绑定查询
type ParamServiceBinding struct {
	ServiceID uint64 `json:"service_id" form:"service_id" binding:"required"`
	ParamPage
}

// CreateServiceBindingForm 新增服务模板绑定
type CreateServiceBindingForm struct {
	ServiceID  uint64 `json:"service_id" binding:"required"`
	TemplateID uint64 `json:"template_id" binding:"required"`
	IsEnabled  *int8  `json:"is_enabled"`
}

// UpdateServiceBindingForm 更新绑定启用状态
type UpdateServiceBindingForm struct {
	IsEnabled int8 `json:"is_enabled" binding:"oneof=0 1"`
}

// ---- 实例规则 ----

// ParamInstanceRuleList 实例规则查询
type ParamInstanceRuleList struct {
	ServiceID  uint64 `json:"service_id" form:"service_id" binding:"required"`
	InstanceID uint64 `json:"instance_id" form:"instance_id"`
	ParamPage
}

// UpdateInstanceRuleForm 实例规则自定义/启用状态更新
type UpdateInstanceRuleForm struct {
	IsCustom  *int8 `json:"is_custom" binding:"omitempty,oneof=0 1"`
	IsEnabled *int8 `json:"is_enabled" binding:"omitempty,oneof=0 1"`
	// 自定义完整快照（is_custom=1 时必填），结构同模板：query_expr/duration/severity/alarm_key/summary/description/labels/annotations
	Data map[string]any `json:"data"`
}

// ---- alarm-key ----

// ParamKeyList alarm-key 查询
type ParamKeyList struct {
	ParamEnvType
	ParamPage
}

// CreateKeyForm 创建 alarm-key
type CreateKeyForm struct {
	Env         string `json:"env" binding:"required,max=32"`
	ServiceType string `json:"service_type" binding:"required,max=64"`
	AlarmKey    string `json:"alarm_key" binding:"required,min=1,max=128"`
	AlarmName   string `json:"alarm_name" binding:"required,max=128"`
	Description string `json:"description" binding:"max=512"`
	IsEnabled   *int8  `json:"is_enabled"`
}

// UpdateKeyForm 更新 alarm-key
type UpdateKeyForm struct {
	ServiceType string `json:"service_type" binding:"required,max=64"`
	AlarmName   string `json:"alarm_name" binding:"required,max=128"`
	Description string `json:"description" binding:"max=512"`
	IsEnabled   *int8  `json:"is_enabled"`
}

// ---- 接收组 ----

// ParamReceiverList 接收组查询
type ParamReceiverList struct {
	ParamEnvType
	ParamPage
}

// CreateReceiverForm 创建接收组（webhook/secret 服务层加密）
type CreateReceiverForm struct {
	Env          string `json:"env" binding:"required,max=32"`
	ReceiverName string `json:"receiver_name" binding:"required,min=1,max=128"`
	Channel      string `json:"channel" binding:"required,max=32"`
	WebhookURL   string `json:"webhook_url" binding:"omitempty,max=2048"`
	Secret       string `json:"secret" binding:"omitempty,max=2048"`
	Description  string `json:"description" binding:"max=512"`
	IsEnabled    *int8  `json:"is_enabled"`
}

// UpdateReceiverForm 更新接收组（凭证为空表示不修改，编辑时不回显原始凭证）
type UpdateReceiverForm struct {
	Channel     string `json:"channel" binding:"required,max=32"`
	Description string `json:"description" binding:"max=512"`
	WebhookURL  string `json:"webhook_url" binding:"omitempty,max=2048"`
	Secret      string `json:"secret" binding:"omitempty,max=2048"`
	IsEnabled   *int8  `json:"is_enabled"`
}

// ---- 路由 ----

// ParamRouteList 路由查询
type ParamRouteList struct {
	ParamEnvType
	Severity string `json:"severity" form:"severity"`
	AlarmKey string `json:"alarm_key" form:"alarm_key"`
	ParamPage
}

// CreateRouteForm 创建路由
type CreateRouteForm struct {
	Env           string `json:"env" binding:"required,max=32"`
	AlarmKey      string `json:"alarm_key" binding:"required,max=128"`
	Severity      string `json:"severity" binding:"required,max=32"`
	ReceiverID    uint64 `json:"receiver_id"`
	NotifyEnabled int8   `json:"notify_enabled" binding:"oneof=0 1"`
	IsEnabled     *int8  `json:"is_enabled"`
}

// UpdateRouteForm 更新路由
type UpdateRouteForm struct {
	ReceiverID    uint64 `json:"receiver_id"`
	NotifyEnabled int8   `json:"notify_enabled" binding:"oneof=0 1"`
	IsEnabled     *int8  `json:"is_enabled"`
}

// ---- 静默 ----

// ParamSilenceList 静默查询
type ParamSilenceList struct {
	Env         string `json:"env" form:"env"`
	SilenceType string `json:"silence_type" form:"silence_type"`
	Status      string `json:"status" form:"status"`
	ParamPage
}

// CreateSilenceForm 创建静默
type CreateSilenceForm struct {
	Env         string `json:"env" binding:"required,max=32"`
	SilenceType string `json:"silence_type" binding:"required,oneof=SERVICE INSTANCE ALARM_KEY"`
	ServiceID   uint64 `json:"service_id"`
	InstanceID  uint64 `json:"instance_id"`
	AlarmKey    string `json:"alarm_key" binding:"omitempty,max=128"`
	Severity    string `json:"severity" binding:"omitempty,max=32"`
	StartTime   string `json:"start_time" binding:"required"`
	EndTime     string `json:"end_time" binding:"required"`
	Reason      string `json:"reason" binding:"max=512"`
}

// ---- 告警事件 ----

// ParamEventList 事件查询
type ParamEventList struct {
	Env           string `json:"env" form:"env"`
	ServiceID     uint64 `json:"service_id" form:"service_id"`
	InstanceID    uint64 `json:"instance_id" form:"instance_id"`
	AlarmKey      string `json:"alarm_key" form:"alarm_key"`
	Severity      string `json:"severity" form:"severity"`
	Status        string `json:"status" form:"status"`
	ProcessStatus string `json:"process_status" form:"process_status"`
	ParamPage
}

// EventActionForm 事件处理操作
type EventActionForm struct {
	Comment string `json:"comment" binding:"max=512"`
}
