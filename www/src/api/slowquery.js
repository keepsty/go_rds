import { get, getBlob } from "@/utils/request"

// ---------- Redis 链路（阶段 D，保留） ----------
export const GetSlowQueryRecordsApi = (params) => get('/api/v1/slowquery/records', params)
export const GetSlowQuerySummaryApi = (params) => get('/api/v1/slowquery/summary', params)

// ---------- v2 链路（clicktail 采集，MySQL/Doris/TiDB） ----------
export const GetSlowQueryV2RecordsApi = (params) => get('/api/v1/slowquery/v2/records', params)
export const GetSlowQueryV2DetailApi = (params) => get('/api/v1/slowquery/v2/detail', params)
export const GetSlowQueryV2TopDigestsApi = (params) => get('/api/v1/slowquery/v2/top-digests', params)
export const GetSlowQueryV2TrendApi = (params) => get('/api/v1/slowquery/v2/trend', params)
export const GetSlowQueryV2CollectStatusApi = (params) => get('/api/v1/slowquery/v2/collect-status', params)
export const ExportSlowQueryV2Api = (params) => getBlob('/api/v1/slowquery/v2/export', params)
