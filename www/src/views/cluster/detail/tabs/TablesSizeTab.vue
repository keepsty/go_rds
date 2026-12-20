<template>
  <div class="tables-size-tab">
    <!-- 工具栏：趋势回溯天数 + 刷新 -->
    <div class="toolbar-actions">
      <span class="toolbar-label">趋势范围</span>
      <a-select v-model:value="days" :options="daysOptions" style="width: 120px" @change="fetchData" />
      <a-button size="small" :loading="loading" @click="fetchData">刷新</a-button>
      <span v-if="snapshotDate" class="snapshot-date">快照日期：{{ snapshotDate }}</span>
    </div>

    <a-spin :spinning="loading">
      <!-- 无任何快照数据（采集未启用/未到首轮采集）；加载失败时仅显示错误告警 -->
      <a-empty
        v-if="!loading && !error && !hasData"
        description="暂无快照数据：库表数据量每日快照未启用或尚未采集，启用 tables_size 采集后次日可查看"
      />

      <template v-else>
        <!-- 当前量按库 -->
        <div class="section">
          <div class="section-title">
            当前库数据量
            <span v-if="totalBytes" class="section-sub">共 {{ currentList.length }} 个库，总计 {{ formatBytes(totalBytes) }}</span>
          </div>
          <a-table
            size="small"
            :columns="currentColumns"
            :row-key="(record) => record.schema"
            :data-source="pagedCurrent"
            :pagination="currentPagination"
            @change="handleCurrentChange"
          >
            <template #bodyCell="{ column, record }">
              <template v-if="column.key === 'size_bar'">
                <div class="mini-bar-cell">
                  <div class="mini-track">
                    <div
                      class="mini-bar"
                      :style="{ width: sizePercent(record.total_bytes) + '%', background: '#1677ff' }"
                    ></div>
                  </div>
                  <span>{{ formatBytes(record.total_bytes) }}</span>
                </div>
              </template>
              <template v-else-if="column.key === 'total_rows'">
                {{ formatNumber(record.total_rows) }}
              </template>
            </template>
          </a-table>
        </div>

        <!-- 每日趋势（总字节，纯 CSS 柱状） -->
        <div v-if="trend.length" class="section">
          <div class="section-title">每日趋势（集群总数据量）</div>
          <div class="trend-chart">
            <div
              v-for="point in trendPoints"
              :key="point.date"
              class="chart-col"
              :title="`${point.date}
总大小：${formatBytes(point.total_bytes)}`"
            >
              <div class="chart-bar-zone">
                <div class="chart-bar" :style="{ height: point.barPercent + '%' }"></div>
              </div>
              <span class="chart-label">{{ shortDate(point.date) }}</span>
            </div>
          </div>
        </div>

        <!-- 按库拆分序列（Top 库堆叠柱） -->
        <div v-if="topSchemas.length" class="section">
          <div class="section-title">
            按库拆分趋势
            <span class="section-sub">Top {{ topSchemas.length }} 库（堆叠，其余归入「其他」）</span>
          </div>
          <div class="series-legend">
            <span
              v-for="s in legendItems"
              :key="s.name"
              class="legend-item"
            >
              <span class="legend-dot" :style="{ background: s.color }"></span>
              {{ s.name }}
            </span>
          </div>
          <div class="trend-chart">
            <div
              v-for="col in stackedColumns"
              :key="col.date"
              class="chart-col"
              :title="col.title"
            >
              <div class="chart-bar-zone">
                <div
                  v-for="seg in col.segments"
                  :key="seg.schema"
                  class="chart-seg"
                  :style="{ height: seg.percent + '%', background: seg.color }"
                ></div>
              </div>
              <span class="chart-label">{{ shortDate(col.date) }}</span>
            </div>
          </div>
        </div>
      </template>
    </a-spin>

    <!-- 加载失败 -->
    <a-alert
      v-if="error"
      class="error-alert"
      type="error"
      show-icon
      message="库表数据量加载失败"
      :description="error"
    />
  </div>
</template>

<script setup>
defineOptions({ name: 'TablesSizeTab' })

import { computed, onMounted, reactive, ref } from 'vue'
import { GetClusterTablesSizeApi } from '@/api/cluster'
import { barPercent, formatBytes, formatNumber } from '../format'

const props = defineProps({
  sgId: { type: Number, required: true },
})

// 堆叠柱配色（Top 库固定色，超出走「其他」灰）
const SCHEMA_COLORS = ['#1677ff', '#52c41a', '#fa8c16', '#722ed1', '#13c2c2']
const OTHER_COLOR = '#94a3b8'

const daysOptions = [
  { value: 7, label: '近 7 天' },
  { value: 30, label: '近 30 天' },
  { value: 90, label: '近 90 天' },
]

const days = ref(7)
const loading = ref(false)
const error = ref('')
const snapshotDate = ref('')
const currentList = ref([])
const trend = ref([])
const series = ref([])

const currentColumns = [
  { title: '库名', key: 'schema', width: 200 },
  { title: '总大小', key: 'size_bar', width: 260 },
  { title: '行数', key: 'total_rows', width: 140 },
  { title: '表数', key: 'table_count', width: 100 },
]

const currentPagination = reactive({
  current: 1,
  pageSize: 10,
  total: 0,
  showSizeChanger: true,
  showTotal: (total) => `共 ${total} 个库`,
})

const hasData = computed(() => currentList.value.length > 0 || trend.value.length > 0)

const totalBytes = computed(() =>
  currentList.value.reduce((sum, item) => sum + (Number(item.total_bytes) || 0), 0),
)

const pagedCurrent = computed(() =>
  currentList.value.slice(
    (currentPagination.current - 1) * currentPagination.pageSize,
    currentPagination.current * currentPagination.pageSize,
  ),
)

const trendPoints = computed(() => {
  const max = Math.max(...trend.value.map((p) => Number(p.total_bytes) || 0), 1)
  return trend.value.map((p) => ({
    ...p,
    bytes: Number(p.total_bytes) || 0,
    barPercent: barPercent(Number(p.total_bytes) || 0, max),
  }))
})

// Top 库：按窗口内每库最大日总量（历史峰值口径）降序取前 5
const topSchemas = computed(() => {
  const peakBytes = new Map()
  for (const row of series.value) {
    const bytes = Number(row.total_bytes) || 0
    if (bytes > (peakBytes.get(row.schema) || 0)) {
      peakBytes.set(row.schema, bytes)
    }
  }
  return [...peakBytes.entries()]
    .sort((a, b) => b[1] - a[1])
    .slice(0, 5)
    .map(([name]) => name)
})

const legendItems = computed(() => {
  const items = topSchemas.value.map((name, idx) => ({ name, color: SCHEMA_COLORS[idx] }))
  items.push({ name: '其他', color: OTHER_COLOR })
  return items
})

// 日期 → 集群日总量（趋势口径，用于「其他」段计算与 tooltip 总计）
const trendByDate = computed(() => {
  const map = {}
  for (const p of trend.value) map[p.date] = Number(p.total_bytes) || 0
  return map
})

// 堆叠柱：按日聚合 Top 库 + 其他，段高相对全期最大日总量归一化
const stackedColumns = computed(() => {
  const maxTotal = Math.max(
    ...trend.value.map((p) => Number(p.total_bytes) || 0),
    1,
  )
  const byDate = new Map()
  for (const row of series.value) {
    if (!byDate.has(row.date)) byDate.set(row.date, new Map())
    byDate.get(row.date).set(row.schema, Number(row.total_bytes) || 0)
  }
  return [...byDate.entries()]
    .sort((a, b) => (a[0] < b[0] ? -1 : 1))
    .map(([date, schemaMap]) => {
      const segments = topSchemas.value.map((schema, idx) => ({
        schema,
        color: SCHEMA_COLORS[idx],
        percent: barPercent(schemaMap.get(schema) || 0, maxTotal),
      }))
      const topTotal = topSchemas.value.reduce((sum, s) => sum + (schemaMap.get(s) || 0), 0)
      // 「其他」= 当日集群总量（趋势口径）− Top 库之和，可能为 0
      const dayTotal = Number(trendByDate.value[date]) || 0
      const otherBytes = Math.max(dayTotal - topTotal, 0)
      if (otherBytes > 0) {
        segments.push({ schema: '其他', color: OTHER_COLOR, percent: barPercent(otherBytes, maxTotal) })
      }
      const total = trend.value.find((p) => p.date === date)
      const title =
        `${date}\n` +
        topSchemas.value.map((s) => `${s}：${formatBytes(schemaMap.get(s) || 0)}`).join('\n')
      return {
        date,
        segments,
        title: total ? `${title}\n总计：${formatBytes(total.total_bytes)}` : title,
      }
    })
})

const sizePercent = (bytes) => {
  const max = Math.max(...currentList.value.map((item) => Number(item.total_bytes) || 0), 1)
  return barPercent(bytes, max)
}

const shortDate = (date) => (date || '').slice(5)

async function fetchData() {
  loading.value = true
  error.value = ''
  try {
    const res = await GetClusterTablesSizeApi(props.sgId, days.value)
    const data = res?.data || {}
    snapshotDate.value = data.snapshot_date || ''
    currentList.value = [...(data.current || [])].sort(
      (a, b) => (Number(b.total_bytes) || 0) - (Number(a.total_bytes) || 0),
    )
    trend.value = data.trend || []
    series.value = data.series || []
  } catch (err) {
    snapshotDate.value = ''
    currentList.value = []
    trend.value = []
    series.value = []
    error.value = err?.data?.message || err?.message || '请求失败，请稍后重试'
  } finally {
    loading.value = false
  }
  currentPagination.total = currentList.value.length
  currentPagination.current = 1
}

const handleCurrentChange = (pager) => {
  currentPagination.current = pager.current
  currentPagination.pageSize = pager.pageSize
}

onMounted(() => {
  fetchData()
})
</script>

<style scoped>
.toolbar-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 12px;
}

.toolbar-label {
  color: #64748b;
  font-size: 0.8125rem;
}

.snapshot-date {
  margin-left: auto;
  color: #64748b;
  font-size: 0.8125rem;
}

.section {
  margin-bottom: 24px;
}

.section-title {
  font-weight: 600;
  margin-bottom: 10px;
}

.section-sub {
  margin-left: 8px;
  color: #64748b;
  font-weight: 400;
  font-size: 0.8125rem;
}

.mini-bar-cell {
  display: flex;
  align-items: center;
  gap: 8px;
}

.mini-track {
  flex: 1;
  height: 10px;
  background: #f1f5f9;
  border-radius: 4px;
  overflow: hidden;
}

.mini-bar {
  height: 100%;
  border-radius: 4px;
  min-width: 2px;
}

.trend-chart {
  display: flex;
  align-items: flex-end;
  gap: 2px;
  height: 180px;
  padding: 8px 4px 0;
  overflow-x: auto;
}

.chart-col {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: flex-end;
  min-width: 18px;
  flex: 1;
  gap: 2px;
}

.chart-bar-zone {
  display: flex;
  flex-direction: column;
  justify-content: flex-end;
  width: 100%;
  height: 110px;
}

.chart-bar {
  width: 100%;
  background: #1677ff;
  border-radius: 2px 2px 0 0;
  min-height: 2px;
}

.chart-seg {
  width: 100%;
  min-height: 0;
}

.chart-label {
  color: #64748b;
  font-size: 0.625rem;
  white-space: nowrap;
}

.series-legend {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  margin-bottom: 8px;
}

.legend-item {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  color: #475569;
  font-size: 0.75rem;
}

.legend-dot {
  width: 10px;
  height: 10px;
  border-radius: 2px;
  flex-shrink: 0;
}

.error-alert {
  margin-top: 12px;
}
</style>
