<template>
  <div class="digest-rank">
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
        <a-form-item label="指标">
          <a-select
            v-model:value="filters.metric"
            :options="metricOptions"
            style="width: 140px"
          />
        </a-form-item>
        <a-form-item label="TopN">
          <a-select
            v-model:value="filters.limit"
            :options="limitOptions"
            style="width: 90px"
          />
        </a-form-item>
        <a-form-item label="最小次数">
          <a-input-number
            v-model:value="filters.min_count"
            :min="1"
            placeholder="次数"
            style="width: 110px"
            allowClear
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
        v-if="summary.total_time_of_range || summary.excluded_count"
        class="summary-alert"
        type="info"
        show-icon
        :message="summaryMessage"
      />

      <a-table
        size="middle"
        :columns="columns"
        :row-key="(record) => record.rank"
        :data-source="tableData"
        :pagination="false"
        :loading="loading"
        :scroll="{ x: 1100 }"
        :expand-row-by-click="true"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'rank'">
            <a-tag :color="rankColor(record.rank)">{{ record.rank }}</a-tag>
          </template>
          <template v-else-if="column.key === 'normalized_query'">
            <a-tooltip :title="record.normalized_query" placement="topLeft">
              <span class="normalized-cell">{{ record.normalized_query }}</span>
            </a-tooltip>
          </template>
          <template v-else-if="column.key === 'total_time'">
            {{ formatDuration(record.total_time_us) }}
          </template>
          <template v-else-if="column.key === 'avg_time'">
            {{ formatDuration(record.avg_time_us) }}
          </template>
          <template v-else-if="column.key === 'max_time'">
            <span class="duration-tag" :class="getDurationClass(record.max_time_us)">
              {{ formatDuration(record.max_time_us) }}
            </span>
          </template>
          <template v-else-if="column.key === 'time_share'">
            <div class="share-cell">
              <div class="share-track">
                <div class="share-bar" :style="{ width: sharePercent(record) + '%' }"></div>
              </div>
              <span class="share-text">{{ sharePercent(record).toFixed(1) }}%</span>
            </div>
          </template>
        </template>
        <template #expandedRowRender="{ record }">
          <div class="expand-block">
            <pre class="normalized-full">{{ record.normalized_query }}</pre>
            <a-button type="link" size="small" @click="goDetail(record)">
              查看明细
              <ExportOutlined />
            </a-button>
          </div>
        </template>
      </a-table>
    </PageTableSection>
  </div>
</template>

<script setup>
import { ExportOutlined } from '@ant-design/icons-vue'
import { message } from 'ant-design-vue'
import dayjs from 'dayjs'
import { computed, onMounted, reactive, ref } from 'vue'
import { GetSlowQueryV2TopDigestsApi } from '@/api/slowquery'
import PageTableSection from '@/components/patterns/PageTableSection.vue'
import {
  MAX_RANGE_DAYS,
  checkRange,
  dbTypeOptions,
  formatDuration,
  formatNumber,
  getDurationClass,
  quickRanges,
} from '../format'

defineOptions({ name: 'SlowQueryV2DigestRank' })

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

const emit = defineEmits(['view-detail'])

const instanceFilter = ref(null)

const instanceOptions = computed(() =>
  props.instances.map((item) => ({
    value: item.id,
    label:
      item.linked === false
        ? `${item.hostname || `#${item.id}`}（未接入）`
        : item.hostname || `#${item.id}`,
    disabled: item.linked === false,
  }))
)

const effectiveInstanceIds = computed(() => {
  if (instanceFilter.value) return [instanceFilter.value]
  return props.instanceIds || []
})

const columns = [
  { title: '排名', dataIndex: 'rank', key: 'rank', width: 70 },
  { title: '归一化 SQL', dataIndex: 'normalized_query', key: 'normalized_query', ellipsis: true },
  { title: '次数', dataIndex: 'count', key: 'count', width: 90 },
  { title: '总耗时', key: 'total_time', width: 110 },
  { title: '平均耗时', key: 'avg_time', width: 110 },
  { title: '最大耗时', key: 'max_time', width: 110 },
  { title: '耗时占比', key: 'time_share', width: 200 },
]

const metricOptions = [
  { value: 'total_time', label: '总耗时' },
  { value: 'count', label: '执行次数' },
  { value: 'avg_time', label: '平均耗时' },
  { value: 'max_time', label: '最大耗时' },
]

const limitOptions = [10, 20, 50, 100].map((n) => ({ value: n, label: `Top ${n}` }))

const quickRangePresets = quickRanges.reduce((acc, item) => {
  acc[item.label] = () => [dayjs().subtract(item.minutes, 'minute'), dayjs()]
  return acc
}, {})

const loading = ref(false)
const filters = reactive({
  db_type: 'mysql',
  metric: 'total_time',
  limit: 20,
  min_count: null,
})
const timeRange = ref([dayjs().subtract(1, 'hour'), dayjs()])
const tableData = ref([])
const summary = reactive({
  total_time_of_range: 0,
  excluded_count: 0,
})

const rankColor = (rank) => {
  if (rank <= 3) return 'volcano'
  if (rank <= 10) return 'orange'
  return 'default'
}

// 摘要信息：总耗时 + 排除的无 Digest 记录数
const summaryMessage = computed(() => {
  const parts = []
  if (summary.total_time_of_range) {
    parts.push(`范围内慢查询总耗时 ${formatDuration(summary.total_time_of_range)}`)
  }
  if (summary.excluded_count) {
    parts.push(`已排除 ${formatNumber(summary.excluded_count)} 条无 Digest 记录`)
  }
  return parts.join('；')
})

// 占比条形：以最大 time_share 归一化
const maxShare = () => Math.max(...tableData.value.map((r) => r.time_share || 0), 0.01)
const sharePercent = (record) => {
  const share = Number(record.time_share) || 0
  return Math.min((share / maxShare()) * 100, 100)
}

const buildParams = () => {
  const params = {
    db_type: filters.db_type,
    metric: filters.metric,
    limit: filters.limit,
  }
  if (effectiveInstanceIds.value.length) {
    params.instance_ids = effectiveInstanceIds.value.join(',')
  }
  if (timeRange.value && timeRange.value.length === 2) {
    params.start = dayjs(timeRange.value[0]).format('YYYY-MM-DD HH:mm:ss')
    params.end = dayjs(timeRange.value[1]).format('YYYY-MM-DD HH:mm:ss')
  }
  if (filters.min_count) params.min_count = filters.min_count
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
  const res = await GetSlowQueryV2TopDigestsApi(buildParams()).catch(() => {})
  if (res && res.data) {
    tableData.value = res.data.items || []
    summary.total_time_of_range = res.data.total_time_of_range || 0
    summary.excluded_count = res.data.excluded_count || 0
  } else {
    tableData.value = []
    summary.total_time_of_range = 0
    summary.excluded_count = 0
  }
  loading.value = false
}

const handleSearch = () => fetchData()

const handleReset = () => {
  filters.metric = 'total_time'
  filters.limit = 20
  filters.min_count = null
  instanceFilter.value = null
  timeRange.value = [dayjs().subtract(1, 'hour'), dayjs()]
  fetchData()
}

// 跳转明细页签并预填 digest + 时间范围 + 实例筛选；
// instanceFilter 透传给 DetailQuery preset，保持"看到的范围 = 跳转后的范围"
const goDetail = (record) => {
  if (!timeRange.value || timeRange.value.length !== 2) return
  emit('view-detail', {
    digest: record.digest,
    start: dayjs(timeRange.value[0]).format('YYYY-MM-DD HH:mm:ss'),
    end: dayjs(timeRange.value[1]).format('YYYY-MM-DD HH:mm:ss'),
    instanceFilter: instanceFilter.value,
  })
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

.summary-alert {
  margin-bottom: 12px;
}

.normalized-cell {
  display: inline-block;
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  vertical-align: bottom;
  font-family: 'Monaco', 'Menlo', monospace;
}

.duration-tag {
  display: inline-flex;
  align-items: center;
  padding: 0.25rem 0.5rem;
  border-radius: 0.375rem;
  font-size: 0.75rem;
  font-weight: 500;
}

.duration-tag.medium {
  background: #fffbeb;
  color: #92400e;
}

.duration-tag.slow {
  background: #fef2f2;
  color: #991b1b;
}

.share-cell {
  display: flex;
  align-items: center;
  gap: 8px;
}

.share-track {
  flex: 1;
  height: 12px;
  background: #f1f5f9;
  border-radius: 4px;
  overflow: hidden;
}

.share-bar {
  height: 100%;
  background: #fa8c16;
  border-radius: 4px;
  min-width: 2px;
}

.share-text {
  width: 56px;
  flex-shrink: 0;
  text-align: right;
  color: #1e293b;
  font-size: 0.8125rem;
}

.expand-block {
  padding: 4px 0;
}

.normalized-full {
  margin: 0 0 8px;
  padding: 8px;
  background: #f8fafc;
  border: 1px solid #e2e8f0;
  border-radius: 4px;
  font-family: 'Monaco', 'Menlo', monospace;
  font-size: 0.75rem;
  white-space: pre-wrap;
  word-break: break-all;
}
</style>
