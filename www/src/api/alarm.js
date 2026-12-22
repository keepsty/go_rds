import { get, post, put, del } from "@/utils/request"

// 告警中心 API（/api/v1/admin/alarms + /api/v1/alarms/events）

// ---- 告警事件（用户侧） ----
export const GetAlarmEventsApi = (params) => get('/api/v1/alarms/events', params)
export const GetAlarmEventDetailApi = (id) => get(`/api/v1/alarms/events/${id}`)
export const GetAlarmEventNotificationsApi = (id) => get(`/api/v1/alarms/events/${id}/notifications`)
export const GetAlarmEventHistoryApi = (id) => get(`/api/v1/alarms/events/${id}/history`)
export const AckAlarmEventApi = (id, data) => post(`/api/v1/alarms/events/${id}/ack`, data)
export const ProcessAlarmEventApi = (id, data) => post(`/api/v1/alarms/events/${id}/process`, data)
export const CompleteAlarmEventApi = (id, data) => post(`/api/v1/alarms/events/${id}/complete`, data)
export const ReopenAlarmEventApi = (id, data) => post(`/api/v1/alarms/events/${id}/reopen`, data)
export const RetryNotifyApi = (notifyId) => post(`/api/v1/alarms/notifies/${notifyId}/retry`, {})

// ---- 规则模板（管理） ----
export const GetAlarmTemplatesApi = (params) => get('/api/v1/admin/alarms/rule-templates', params)
export const CreateAlarmTemplateApi = (data) => post('/api/v1/admin/alarms/rule-templates', data)
export const UpdateAlarmTemplateApi = (id, data) => put(`/api/v1/admin/alarms/rule-templates/${id}`, data)
export const DeleteAlarmTemplateApi = (id) => del(`/api/v1/admin/alarms/rule-templates/${id}`)
export const EnableAlarmTemplateApi = (id, data) => post(`/api/v1/admin/alarms/rule-templates/${id}/enable`, data)

// ---- 服务模板绑定（管理） ----
export const GetServiceBindingsApi = (serviceId, params) => get(`/api/v1/admin/alarms/services/${serviceId}/templates`, params)
export const CreateServiceBindingApi = (serviceId, data) => post(`/api/v1/admin/alarms/services/${serviceId}/templates`, data)
export const UpdateServiceBindingApi = (id, data) => put(`/api/v1/admin/alarms/service-bindings/${id}`, data)
export const DeleteServiceBindingApi = (id) => del(`/api/v1/admin/alarms/service-bindings/${id}`)

// ---- 实例规则（管理） ----
export const GetInstanceRulesApi = (serviceId, params) => get(`/api/v1/admin/alarms/instances/${serviceId}/rules`, params)
export const UpdateInstanceRuleApi = (id, data) => put(`/api/v1/admin/alarms/instance-rules/${id}`, data)

// ---- alarm-key（管理） ----
export const GetAlarmKeysApi = (params) => get('/api/v1/admin/alarms/keys', params)
export const CreateAlarmKeyApi = (data) => post('/api/v1/admin/alarms/keys', data)
export const UpdateAlarmKeyApi = (id, data) => put(`/api/v1/admin/alarms/keys/${id}`, data)
export const DeleteAlarmKeyApi = (id) => del(`/api/v1/admin/alarms/keys/${id}`)

// ---- 接收组（管理） ----
export const GetAlarmReceiversApi = (params) => get('/api/v1/admin/alarms/receivers', params)
export const CreateAlarmReceiverApi = (data) => post('/api/v1/admin/alarms/receivers', data)
export const UpdateAlarmReceiverApi = (id, data) => put(`/api/v1/admin/alarms/receivers/${id}`, data)
export const DeleteAlarmReceiverApi = (id) => del(`/api/v1/admin/alarms/receivers/${id}`)

// ---- 告警路由（管理） ----
export const GetAlarmRoutesApi = (params) => get('/api/v1/admin/alarms/routes', params)
export const CreateAlarmRouteApi = (data) => post('/api/v1/admin/alarms/routes', data)
export const UpdateAlarmRouteApi = (id, data) => put(`/api/v1/admin/alarms/routes/${id}`, data)
export const DeleteAlarmRouteApi = (id) => del(`/api/v1/admin/alarms/routes/${id}`)

// ---- 静默（管理） ----
export const GetAlarmSilencesApi = (params) => get('/api/v1/admin/alarms/silences', params)
export const CreateAlarmSilenceApi = (data) => post('/api/v1/admin/alarms/silences', data)
export const CancelAlarmSilenceApi = (id) => post(`/api/v1/admin/alarms/silences/${id}/cancel`, {})
