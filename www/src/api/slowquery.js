import { get } from "@/utils/request"

export const GetSlowQueryRecordsApi = (params) => get('/api/v1/slowquery/records', params)
export const GetSlowQuerySummaryApi = (params) => get('/api/v1/slowquery/summary', params)
