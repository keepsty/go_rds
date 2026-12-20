import axios from 'axios'
import { useUserStore } from '@/store/user'
import { get, put } from "@/utils/request"

// 触发巡检（409 运行中 / 429 冷却中）：
// 单独走 axios 拿完整 error.response.status，供前端区分 409/429 给专门文案
export const RunInspectionApi = (data) => {
  const userStore = useUserStore()
  return axios.post('/api/v1/inspection/run', data, {
    headers: userStore?.token ? { Authorization: `JWT ${userStore.token}` } : {},
  })
}

// 巡检结果列表
export const GetInspectionResultsApi = (params) => get('/api/v1/inspection/results', params)

// 巡检结果详情（含 items 与 findings_status）
export const GetInspectionResultDetailApi = (id) => get(`/api/v1/inspection/results/${id}`)

// 更新 finding 处理状态（管理员）
export const UpdateFindingStatusApi = (data) => put('/api/v1/inspection/findings/status', data)

// 调整 finding 告警级别（管理员；severity 空=清除覆盖）
export const UpdateFindingSeverityApi = (data) => put('/api/v1/inspection/findings/severity', data)

// findings 列表（风险治理；instance_ids 逗号分隔可按集群实例集合过滤）
export const GetFindingsApi = (params) => get('/api/v1/inspection/findings', params)

// 每日巡检报告（date 缺省今天；404 = 报告尚未生成，每日 04:00 生成）：
// 单独走 axios（同 RunInspectionApi 口径，携带 token）绕过 request.js
// 全局拦截器——首次查询"报告未生成"是常态，由组件空态引导而非全局
// 404 toast；400（非法日期）等错误由组件按 response.status 自行提示。
export const GetInspectionReportApi = (params) => {
  const userStore = useUserStore()
  return axios.get('/api/v1/inspection/report', {
    params,
    headers: userStore?.token ? { Authorization: `JWT ${userStore.token}` } : {},
  })
}

// 治理汇总计数
export const GetGovernanceSummaryApi = (params) => get('/api/v1/inspection/governance/summary', params)

// 巡检告警列表
export const GetInspectionAlertsApi = (params) => get('/api/v1/inspection/alerts', params)
