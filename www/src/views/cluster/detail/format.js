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
