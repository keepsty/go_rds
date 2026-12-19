import dayjs from 'dayjs'

// severity 五态展示映射（本模块内实现，不跨模块 import）
// 治理口径三级 critical/warning/info（ok 归并为 info），info 为蓝色"提示"
export const severityMeta = {
  ok: { label: '健康', color: 'green' },
  warning: { label: '警告', color: 'orange' },
  critical: { label: '严重', color: 'red' },
  info: { label: '提示', color: 'blue' },
  unknown: { label: '未知', color: 'default' },
  not_applicable: { label: '不适用', color: 'default' },
}

export const getSeverityMeta = (severity) => severityMeta[severity] || severityMeta.unknown

// 可调整的告警级别（管理员操作；空字符串 = 清除覆盖恢复默认）
export const severityAdjustOptions = [
  { label: '严重 critical', value: 'critical' },
  { label: '警告 warning', value: 'warning' },
  { label: '提示 info', value: 'info' },
  { label: '清除覆盖（恢复默认）', value: '' },
]

// findings 处理状态（与后端 governance.ValidStatus 五档对齐：
// open/processing/resolved/false_positive/reviewed_safe；dismissed 仅为汇总合并 key）
export const findingStatusMeta = {
  open: { label: '待处理', color: 'orange' },
  processing: { label: '处理中', color: 'blue' },
  resolved: { label: '已完成', color: 'green' },
  false_positive: { label: '误报', color: 'purple' },
  reviewed_safe: { label: '复核无风险', color: 'cyan' },
}

export const findingStatusOptions = Object.entries(findingStatusMeta).map(([value, meta]) => ({
  value,
  label: meta.label,
}))

// 巡检结果状态 tag 配色
export const resultStatusMeta = {
  completed: { label: '已完成', color: 'green' },
  partial: { label: '部分完成', color: 'orange' },
  failed: { label: '失败', color: 'red' },
  running: { label: '运行中', color: 'blue' },
}

export const getResultStatusMeta = (status) => resultStatusMeta[status] || { label: status || '-', color: 'default' }

export const dbTypeColorMap = {
  mysql: 'blue',
  tidb: 'purple',
  redis: 'red',
  clickhouse: 'gold',
  doris: 'cyan',
}

// 分数配色：>=90 绿 / >=70 橙 / 其余红
export const getScoreClass = (score) => {
  if (score === null || score === undefined || score === '') return ''
  if (score >= 90) return 'score-good'
  if (score >= 70) return 'score-warn'
  return 'score-bad'
}

export const formatTime = (t) => (t ? dayjs(t).format('YYYY-MM-DD HH:mm:ss') : '-')

export const formatText = (v) => (v === null || v === undefined || v === '' ? '-' : v)
