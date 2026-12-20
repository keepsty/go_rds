import { get, post, put, del } from "@/utils/request"

// 集群管理
export const GetClustersApi = (params) => get('/api/v1/cluster/clusters', params)
export const GetClusterDetailApi = (id) => get(`/api/v1/cluster/clusters/${id}`)
export const GetClusterInstancesApi = (id) => get(`/api/v1/cluster/clusters/instances/${id}`)
export const GetClusterDatabasesApi = (id) => get(`/api/v1/cluster/clusters/databases/${id}`)
export const GetClusterDatabaseDetailApi = (id) => get(`/api/v1/cluster/clusters/database-detail/${id}`)
export const GetClusterProxyListApi = (id) => get(`/api/v1/cluster/clusters/proxysql/${id}`)
export const SetInstanceStatusApi = (data) => post('/api/v1/cluster/clusters/instances/status', data)

// 集群库表数据量与每日趋势（days：趋势回溯天数，默认 7、上限 90）
export const GetClusterTablesSizeApi = (id, days) =>
  get(`/api/v1/cluster/clusters/tables-size/${id}`, { days })

// 集群监控（Grafana）跳转地址（未配置时 data.grafana_url 为空串）
export const GetClusterMonitorApi = (id) => get(`/api/v1/cluster/clusters/monitor/${id}`)

// 集群 CRUD
export const CreateClusterApi = (data) => post('/api/v1/cluster/clusters', data)
export const UpdateClusterApi = (id, data) => put(`/api/v1/cluster/clusters/${id}`, data)
export const DeleteClusterApi = (id) => del(`/api/v1/cluster/clusters/${id}`)

// 数据库树形选项与表
export const GetDBOptionsApi = (username) => get(`/api/v1/cluster/clusters/dboptions/${username}`)
export const GetDBTablesApi = (sgId, dbId) => get(`/api/v1/cluster/clusters/dbtables/${sgId}/${dbId}`)
export const GetDBsApi = (id) => get(`/api/v1/cluster/databases/${id}`)

// SQL 查询与数据字典
export const ExecuteQueryApi = (data) => post('/api/v1/cluster/clusters/db/query/execute', data)
export const GetDataDictApi = (data) => post('/api/v1/cluster/clusters/db/query/datadict', data)
export const GetTableInfoApi = (params) => get('/api/v1/cluster/clusters/db/query/tableinfo', params)
export const GetQueryHistoryApi = (params) => get('/api/v1/cluster/clusters/db/query/history', params)

// 备份管理
export const GetBackupConfigsApi = (params) => get('/api/v1/cluster/backup/configs', params)
export const CreateBackupConfigApi = (data) => post('/api/v1/cluster/backup/configs', data)
export const UpdateBackupConfigApi = (id, data) => put(`/api/v1/cluster/backup/configs/${id}`, data)
export const DeleteBackupConfigApi = (id) => del(`/api/v1/cluster/backup/configs/${id}`)
export const GetBackupTasksApi = (params) => get('/api/v1/cluster/backup/tasks', params)
export const CreateBackupTaskApi = (data) => post('/api/v1/cluster/backup/tasks', data)
export const UpdateBackupTaskStatusApi = (id, data) => put(`/api/v1/cluster/backup/tasks/${id}/status`, data)
export const GetBackupRecordsApi = (params) => get('/api/v1/cluster/backup/records', params)
export const UpdateBackupTaskEnabledApi = (id, data) => put(`/api/v1/cluster/backup/tasks/${id}/enabled`, data)
export const DeleteBackupTaskApi = (id) => del(`/api/v1/cluster/backup/tasks/${id}`)
export const DeleteBackupRecordApi = (id) => del(`/api/v1/cluster/backup/records/${id}`)

// 备份模板管理
export const GetBackupTemplatesApi = (params) => get('/api/v1/cluster/backup/templates', params)
export const CreateBackupTemplateApi = (data) => post('/api/v1/cluster/backup/templates', data)
export const UpdateBackupTemplateApi = (id, data) => put(`/api/v1/cluster/backup/templates/${id}`, data)
export const DeleteBackupTemplateApi = (id) => del(`/api/v1/cluster/backup/templates/${id}`)

// 恢复工单（阶段 F4）：仅管理员可达（后端路由挂 HasAdminPermission），
// 创建后走现有工单审批流（plan.md 10.4 恢复安全）
export const CreateRestoreOrderApi = (data) => post('/api/v1/orders/restore', data)
