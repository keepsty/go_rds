// 集群详情页共享格式化工具（页签间复用，无组件依赖）

import { message } from 'ant-design-vue'

// 字节数人类可读（1024 进制，保留 1 位小数）
export function formatBytes(bytes) {
  const n = Number(bytes) || 0
  if (n <= 0) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB']
  let value = n
  let i = 0
  while (value >= 1024 && i < units.length - 1) {
    value /= 1024
    i++
  }
  const text = i === 0 ? String(value) : value.toFixed(1)
  return `${text} ${units[i]}`
}

// 数字千分位
export function formatNumber(num) {
  const n = Number(num) || 0
  return n.toLocaleString('en-US')
}

// 趋势柱高度百分比（相对最大值，最小 2% 保证可见）
export function barPercent(value, max) {
  const m = Number(max) || 0
  if (m <= 0 || value <= 0) return 0
  return Math.max(Math.round((value / m) * 100), 2)
}

// 复制文本到剪贴板：clipboard API 不可用（非 HTTPS/旧浏览器）时回退
// execCommand 兜底；两路都失败给出错误提示，成功统一提示
export async function copyText(text) {
  if (navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text)
      message.success('复制成功')
      return
    } catch {
      // 权限拒绝或 API 异常，走降级路径
    }
  }
  try {
    const textarea = document.createElement('textarea')
    textarea.value = text
    textarea.style.position = 'fixed'
    textarea.style.opacity = '0'
    document.body.appendChild(textarea)
    textarea.select()
    const ok = document.execCommand('copy')
    document.body.removeChild(textarea)
    if (ok) {
      message.success('复制成功')
    } else {
      message.error('复制失败，请手动复制')
    }
  } catch {
    message.error('复制失败，请手动复制')
  }
}

// ---------- 巡检页签共享映射（页签间复用，映射表前端定义） ----------

// 巡检分类中文标签（与后端 inspection/rules 各库规则的 Category slug 对齐）
export const CATEGORY_LABELS = {
  connections: '连接',
  slow_queries: '慢查询',
  transactions: '事务',
  locks: '锁',
  memory: '内存',
  performance: '性能',
  disk: '磁盘',
  replication: '复制',
  availability: '可用性',
  ddl: 'DDL',
  mutations: '变更',
  tablets: 'tablet',
  persistence: '持久化',
  general: '通用',
}

// db_type → 该库巡检规则天然产出的分类集合（风险页签头部按集群实例类型
// 显示分类导航；规则天然按库产出，分类集合与 rules/*.go 的 Category 一致）
export const DB_TYPE_CATEGORIES = {
  MySQL: ['connections', 'slow_queries', 'transactions', 'locks'],
  TiDB: ['ddl'],
  Redis: ['memory', 'performance', 'connections', 'persistence'],
  ClickHouse: ['disk', 'mutations', 'replication'],
  Doris: ['availability', 'disk', 'tablets'],
}

// 风险等级分组顺序与标题（有效级别口径：critical → warning → info）
export const RISK_SEVERITY_ORDER = ['critical', 'warning', 'info']

export const RISK_SEVERITY_SECTION = {
  critical: { title: '严重', color: 'red' },
  warning: { title: '警告', color: 'orange' },
  info: { title: '提示', color: 'blue' },
}
