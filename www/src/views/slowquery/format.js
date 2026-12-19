import dayjs from 'dayjs'

// v2 链路支持的库类型
export const V2_DB_TYPES = ['mysql', 'doris', 'tidb']

export const dbTypeOptions = V2_DB_TYPES.map((t) => ({ value: t, label: t.toUpperCase() }))

export const dbTypeColorMap = {
  mysql: 'blue',
  doris: 'orange',
  tidb: 'red',
}

// 时间范围快捷选项（小时）
export const quickRanges = [
  { label: '近15分钟', minutes: 15 },
  { label: '近1小时', minutes: 60 },
  { label: '近6小时', minutes: 360 },
  { label: '近24小时', minutes: 1440 },
  { label: '近7天', minutes: 10080 },
]

export const MAX_RANGE_DAYS = 90
export const KEYWORD_MAX_HOURS = 24

// 耗时 us -> ms/s 分级展示（对齐现有实现）
export const formatDuration = (us) => {
  if (us === null || us === undefined || us === '') return '-'
  const n = Number(us)
  if (Number.isNaN(n)) return '-'
  if (n >= 1e6) return `${(n / 1e6).toFixed(2)} s`
  if (n >= 1000) return `${(n / 1000).toFixed(2)} ms`
  return `${n} μs`
}

// 耗时分级配色
export const getDurationClass = (us) => {
  if (us === null || us === undefined || us === '') return ''
  const n = Number(us)
  if (Number.isNaN(n)) return ''
  if (n >= 1e6) return 'slow'
  if (n >= 1e5) return 'medium'
  return 'fast'
}

export const formatNumber = (n) => {
  if (n === null || n === undefined || n === '') return '-'
  const num = Number(n)
  if (Number.isNaN(num)) return '-'
  return num.toLocaleString()
}

export const formatTime = (t) => (t ? dayjs(t).format('YYYY-MM-DD HH:mm:ss') : '-')

// 时间范围字符串
export const fmtRange = (val) => dayjs(val).format('YYYY-MM-DD HH:mm:ss')

// 校验时间范围跨度（明细/Digest/趋势三组件共用）
// 返回 { empty: 未选范围, ok: 是否 ≤ MAX_RANGE_DAYS, days: 跨度天数 }
export const checkRange = (range) => {
  if (!range || range.length !== 2) return { ok: false, days: 0, empty: true }
  const ms = dayjs(range[1]).valueOf() - dayjs(range[0]).valueOf()
  const days = ms / 86400000
  return { ok: days <= MAX_RANGE_DAYS, days, empty: false }
}
