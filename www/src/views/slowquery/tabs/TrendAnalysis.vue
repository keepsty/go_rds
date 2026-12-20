<template>
  <div class="trend-analysis">
    <PageTableSection>
      <!-- 筛选表单 -->
      <a-form layout="inline" class="filter-form" @submit.prevent>
        <a-form-item label="库类型">
          <a-select
            v-model:value="filters.db_type"
            :options="dbTypeOptions"
            style="width: 110px"
          />
        </a-form-item>
        <a-form-item v-if="instances.length" label="实例">
          <a-select
            v-model:value="instanceFilter"
            :options="instanceOptions"
            placeholder="全部实例"
            style="width: 160px"
            allowClear
            show-search
            option-filter-prop="label"
          />
        </a-form-item>
        <a-form-item label="时间范围">
          <a-range-picker
            v-model:value="timeRange"
            show-time
            format="YYYY-MM-DD HH:mm:ss"
            :placeholder="['开始时间', '结束时间']"
            :ranges="quickRangePresets"
          />
        </a-form-item>
        <a-form-item label="粒度">
          <a-select
            v-model:value="filters.granularity"
            :options="granularityOptions"
            style="width: 130px"
          />
        </a-form-item>
        <a-form-item>
          <a-space>
            <a-button type="primary" :loading="loading" @click="handleSearch">查询</a-button>
            <a-button @click="handleReset">重置</a-button>
          </a-space>
        </a-form-item>
      </a-form>

      <a-alert
        v-if="granularitySeconds"
        class="granularity-alert"
        type="info"
        show-icon
        :message="`服务端聚合粒度：${describeGranularity(granularitySeconds)}（每柱代表 ${describeGranularity(granularitySeconds)} 内的慢查询）`"
      />

      <!-- 点数过多时仅保留分页明细表，防止 DOM 卡死 -->
      <a-alert
        v-if="!showChart && series.length"
        class="granularity-alert"
        type="warning"
        show-icon
        :message="`时间点过多（${formatNumber(series.length)} 个），柱状图已省略，仅展示数值明细；请缩小时间范围以查看柱状趋势`"
      />

      <a-empty
        v-if="!loading && !series.length"
        description="暂无趋势数据，可前往「采集状态」页签确认采集是否正常"
      />

      <!-- 柱状 count 趋势（纯 CSS 实现；点数超限时降级为仅明细表） -->
      <div v-if="showChart" class="trend-chart">
        <div
          v-for="point in chartPoints"
          :key="point.time"
          class="chart-col"
          :title="`${point.time}
次数：${formatNumber(point.count)}
平均耗时：${formatDuration(point.avg_time_us)}
P95 耗时：${formatDuration(point.p95_time_us)}`"
        >
          <div class="chart-bar-zone">
            <div
              class="chart-bar"
              :style="{ height: point.barPercent + '%' }"
            ></div>
          </div>
          <span class="chart-label">{{ point.label }}</span>
          <span class="chart-count">{{ point.count }}</span>
        </div>
      </div>

      <!-- 数值明细表（量大时兜底查看） -->
      <a-table
        v-if="series.length"
        size="small"
        class="trend-table"
        :columns="trendColumns"
        :row-key="(record) => record.time"
        :data-source="pagedSeries"
        :pagination="trendPagination"
        @change="handleTrendTableChange"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'time'">
            {{ formatTime(record.time) }}
          </template>
          <template v-else-if="column.key === 'count_bar'">
            <div class="mini-bar-cell">
              <div class="mini-track">
                <div
                  class="mini-bar"
                  :style="{ width: countPercent(record) + '%', background: '#1677ff' }"
                ></div>
              </div>
              <span>{{ formatNumber(record.count) }}</span>
            </div>
          </template>
          <template v-else-if="column.key === 'avg_bar'">
            <div class="mini-bar-cell">
              <div class="mini-track">
                <div
                  class="mini-bar"
                  :style="{ width: avgPercent(record) + '%', background: '#52c41a' }"
                ></div>
              </div>
              <span>{{ formatDuration(record.avg_time_us) }}</span>
            </div>
          </template>
          <template v-else-if="column.key === 'p95_bar'">
            <div class="mini-bar-cell">
              <div class="mini-track">
                <div
                  class="mini-bar"
                  :style="{ width: p95Percent(record) + '%', background: '#fa8c16' }"
                ></div>
              </div>
              <span>{{ formatDuration(record.p95_time_us) }}</span>
            </div>
          </template>
        </template>
      </a-table>
    </PageTableSection>
  </div>
</template>

<script setup>
import { message } from 'ant-design-vue'
import dayjs from 'dayjs'
import { computed, onMounted, reactive, ref } from 'vue'
import { GetSlowQueryV2TrendApi } from '@/api/slowquery'
import PageTableSection from '@/components/patterns/PageTableSection.vue'
import {
  MAX_RANGE_DAYS,
  checkRange,
  dbTypeOptions,
  formatDuration,
  formatNumber,
  formatTime,
  quickRanges,
} from '../format'

defineOptions({ name: 'SlowQueryV2TrendAnalysis' })

const props = defineProps({
  // 集群详情嵌入时的实例过滤（数组，非空时请求携带 instance_ids）
  instanceIds: {
    type: Array,
    default: null,
  },
  // 集群详情嵌入时的实例下拉数据源 [{ id, hostname }]
  instances: {
    type: Array,
    default: () => [],
  },
})

const instanceFilter = ref(null)

const instanceOptions = computed(() =>
  props.instances.map((item) => ({ value: item.id, label: item.hostname || `#${item.id}` })),
)

const effectiveInstanceIds = computed(() => {
  if (instanceFilter.value) return [instanceFilter.value]
  return props.instanceIds || []
})

// 柱状图点数上限：超过则不渲染柱状图（DOM 数量过多会卡页面），仅保留分页明细表
const TREND_CHART_MAX_POINTS = 400

const granularityOptions = [
  { value: 'auto', label: '自动' },
  { value: '60', label: '按分钟' },
  { value: '3600', label: '按小时' },
  { value: '86400', label: '按天' },
]

const quickRangePresets = quickRanges.reduce((acc, item) => {
  acc[item.label] = () => [dayjs().subtract(item.minutes, 'minute'), dayjs()]
  return acc
}, {})

const trendColumns = [
  { title: '时间', key: 'time', width: 170 },
  { title: '次数', key: 'count_bar', width: 220 },
  { title: '平均耗时', key: 'avg_bar', width: 220 },
  { title: 'P95 耗时', key: 'p95_bar', width: 220 },
]

const trendPagination = reactive({
  current: 1,
  pageSize: 10,
  total: 0,
  pageSizeOptions: ['10', '20', '50'],
  showSizeChanger: true,
  showTotal: (total) => `共 ${total} 个时间点`,
})

const loading = ref(false)
const filters = reactive({
  db_type: 'mysql',
  granularity: 'auto',
})
const timeRange = ref([dayjs().subtract(1, 'hour'), dayjs()])
const series = ref([])
const granularitySeconds = ref(null)

const describeGranularity = (seconds) => {
  const s = Number(seconds)
  if (s <= 60) return `${s} 秒`
  if (s < 3600) return `${Math.round(s / 60)} 分钟`
  if (s < 86400) return `${Math.round(s / 3600)} 小时`
  return `${Math.round(s / 86400)} 天`
}

// 点数超限时降级：只渲染数值明细表（已分页），并提示缩小时间范围
const showChart = computed(() => series.value.length > 0 && series.value.length <= TREND_CHART_MAX_POINTS)

// 柱状图数据：count 高度归一化，时间标签按粒度截短
const chartPoints = computed(() => {
  const max = Math.max(...series.value.map((p) => p.count), 1)
  return series.value.map((p) => ({
    ...p,
    barPercent: Math.max(Math.round((p.count / max) * 100), 2),
    label: shortTime(p.time),
  }))
})

const shortTime = (t) => {
  const d = dayjs(t)
  const s = Number(granularitySeconds.value)
  if (s && s <= 60) return d.format('HH:mm')
  if (s && s < 86400) return d.format('MM-DD HH:00')
  return d.format('MM-DD')
}

const pagedSeries = computed(
  () =>
    series.value.slice(
      (trendPagination.current - 1) * trendPagination.pageSize,
      trendPagination.current * trendPagination.pageSize,
    ),
)

const maxCount = () => Math.max(...series.value.map((p) => p.count), 1)
const maxAvg = () => Math.max(...series.value.map((p) => p.avg_time_us || 0), 1)
const maxP95 = () => Math.max(...series.value.map((p) => p.p95_time_us || 0), 1)

const countPercent = (record) => ((record.count / maxCount()) * 100).toFixed(1)
const avgPercent = (record) => (((record.avg_time_us || 0) / maxAvg()) * 100).toFixed(1)
const p95Percent = (record) => (((record.p95_time_us || 0) / maxP95()) * 100).toFixed(1)

const buildParams = () => {
  const params = {
    db_type: filters.db_type,
    granularity: filters.granularity,
  }
  if (effectiveInstanceIds.value.length) {
    params.instance_ids = effectiveInstanceIds.value.join(',')
  }
  if (timeRange.value && timeRange.value.length === 2) {
    params.start = dayjs(timeRange.value[0]).format('YYYY-MM-DD HH:mm:ss')
    params.end = dayjs(timeRange.value[1]).format('YYYY-MM-DD HH:mm:ss')
  }
  return params
}

const fetchData = async () => {
  const c = checkRange(timeRange.value)
  if (c.empty) {
    message.warning('请选择时间范围')
    return
  }
  if (!c.ok) {
    message.error(`时间范围最长 ${MAX_RANGE_DAYS} 天`)
    return
  }
  loading.value = true
  const res = await GetSlowQueryV2TrendApi(buildParams()).catch(() => {})
  if (res && res.data) {
    series.value = res.data.series || []
    granularitySeconds.value = res.data.granularity_seconds || null
  } else {
    series.value = []
    granularitySeconds.value = null
  }
  trendPagination.current = 1
  trendPagination.total = series.value.length
  loading.value = false
}

const handleSearch = () => fetchData()

const handleReset = () => {
  filters.granularity = 'auto'
  instanceFilter.value = null
  timeRange.value = [dayjs().subtract(1, 'hour'), dayjs()]
  fetchData()
}

const handleTrendTableChange = (pager) => {
  trendPagination.current = pager.current
  trendPagination.pageSize = pager.pageSize
}

onMounted(() => {
  fetchData()
})
</script>

<style scoped>
.filter-form {
  margin-bottom: 16px;
  row-gap: 8px;
}

.granularity-alert {
  margin-bottom: 12px;
}

.trend-chart {
  display: flex;
  align-items: flex-end;
  gap: 2px;
  height: 180px;
  margin-bottom: 16px;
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
  align-items: flex-end;
  width: 100%;
  height: 110px;
}

.chart-bar {
  width: 100%;
  background: #1677ff;
  border-radius: 2px 2px 0 0;
  min-height: 2px;
}

.chart-label {
  color: #64748b;
  font-size: 0.625rem;
  white-space: nowrap;
}

.chart-count {
  color: #1e293b;
  font-size: 0.625rem;
  font-weight: 500;
}

.trend-table {
  margin-top: 8px;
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
</style>
