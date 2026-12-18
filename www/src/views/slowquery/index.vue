<template>
  <div class="gi-page-shell slowquery-page">
    <PageTableSection>
      <!-- 筛选表单 -->
      <a-form layout="inline" class="filter-form" @submit.prevent>
        <a-form-item label="实例ID">
          <a-input-number
            v-model:value="filters.instance_id"
            :min="1"
            placeholder="实例ID"
            style="width: 120px"
            allowClear
          />
        </a-form-item>
        <a-form-item label="库类型">
          <a-select
            v-model:value="filters.db_type"
            :options="dbTypeOptions"
            placeholder="全部"
            style="width: 140px"
            allowClear
          />
        </a-form-item>
        <a-form-item label="库名">
          <a-input
            v-model:value="filters.db_name"
            placeholder="库名"
            style="width: 140px"
            allowClear
          />
        </a-form-item>
        <a-form-item label="SQL指纹">
          <a-input
            v-model:value="filters.fingerprint"
            placeholder="精确指纹"
            style="width: 220px"
            allowClear
          />
        </a-form-item>
        <a-form-item label="最小耗时">
          <a-input-number
            v-model:value="filters.min_duration_us"
            :min="1"
            placeholder="微秒"
            style="width: 140px"
            allowClear
          >
            <template #addonAfter>μs</template>
          </a-input-number>
        </a-form-item>
        <a-form-item label="时间范围">
          <a-range-picker
            v-model:value="timeRange"
            show-time
            format="YYYY-MM-DD HH:mm:ss"
            :placeholder="['开始时间', '结束时间']"
          />
        </a-form-item>
        <a-form-item>
          <a-space>
            <a-button type="primary" :loading="uiState.loading" @click="handleSearch">查询</a-button>
            <a-button @click="handleReset">重置</a-button>
          </a-space>
        </a-form-item>
      </a-form>

      <!-- 记录列表 -->
      <a-table
        size="middle"
        :columns="columns"
        :row-key="(record) => record.id"
        :data-source="tableData"
        :pagination="pagination"
        :loading="uiState.loading"
        @change="handleTableChange"
        :scroll="{ x: 1200 }"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'db_type'">
            <a-tag :color="dbTypeColorMap[record.db_type] || 'default'">{{ record.db_type }}</a-tag>
          </template>
          <template v-else-if="column.key === 'fingerprint'">
            <a-tooltip :title="record.fingerprint">
              <a-tag class="fingerprint-tag" @click="handleFingerprintClick(record)">
                {{ record.fingerprint }}
              </a-tag>
            </a-tooltip>
          </template>
          <template v-else-if="column.key === 'duration'">
            <span class="duration-tag" :class="getDurationClass(record.duration_us)">
              <ClockCircleOutlined />
              {{ formatDuration(record.duration_us) }}
            </span>
          </template>
          <template v-else-if="column.key === 'rows'">
            {{ formatNumber(record.scan_rows) }} / {{ formatNumber(record.return_rows) }}
          </template>
          <template v-else-if="column.key === 'query_start_ts'">
            {{ formatTime(record.query_start_ts) }}
          </template>
          <template v-else-if="column.key === 'action'">
            <a-button type="link" size="small" @click="showDetail(record)">详情</a-button>
          </template>
        </template>
      </a-table>
    </PageTableSection>

    <!-- 趋势概览 -->
    <a-card title="趋势概览（按天）" class="summary-section">
      <template #extra>
        <a-space>
          <span v-if="summaryData.total_count !== null" class="summary-total">
            共 {{ formatNumber(summaryData.total_count) }} 条 / 总耗时 {{ formatDuration(summaryData.total_duration_us) }}
          </span>
          <a-button size="small" :loading="uiState.summaryLoading" @click="fetchSummary">刷新趋势</a-button>
        </a-space>
      </template>

      <a-empty v-if="!uiState.summaryLoading && !trendBars.length" description="暂无趋势数据" />

      <!-- 简单柱状趋势（无 echarts 依赖，纯 CSS 条形） -->
      <div v-else class="trend-bars">
        <div v-for="bar in trendBars" :key="bar.day" class="trend-row">
          <span class="trend-day">{{ bar.day }}</span>
          <div class="trend-track">
            <div
              class="trend-bar"
              :style="{ width: bar.percent + '%' }"
              :title="`${bar.day}：${bar.count} 条，平均 ${formatDuration(bar.avg_duration_us)}，最大 ${formatDuration(bar.max_duration_us)}`"
            ></div>
          </div>
          <span class="trend-count">{{ bar.count }}</span>
        </div>
      </div>

      <!-- TopN 指纹 -->
      <a-table
        v-if="summaryData.top_fingerprints.length"
        size="small"
        class="top-table"
        :columns="topColumns"
        :row-key="(record) => record.fingerprint"
        :data-source="summaryData.top_fingerprints"
        :pagination="false"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'fingerprint'">
            <a-tooltip :title="record.sample_sql_text">
              <a-tag class="fingerprint-tag" @click="handleFingerprintClick(record)">
                {{ record.fingerprint }}
              </a-tag>
            </a-tooltip>
          </template>
          <template v-else-if="column.key === 'db_type'">
            <a-tag :color="dbTypeColorMap[record.db_type] || 'default'">{{ record.db_type }}</a-tag>
          </template>
          <template v-else-if="column.key === 'avg_duration_us'">
            {{ formatDuration(record.avg_duration_us) }}
          </template>
          <template v-else-if="column.key === 'max_duration_us'">
            {{ formatDuration(record.max_duration_us) }}
          </template>
        </template>
      </a-table>
    </a-card>

    <!-- 详情抽屉 -->
    <a-drawer
      v-model:open="uiState.detailOpen"
      title="慢查询详情"
      width="640"
      placement="right"
    >
      <a-card title="SQL 原文" size="small" class="detail-card">
        <highlightjs language="sql" :code="currentRecord.sql_text || '(无原文）'" />
      </a-card>
      <a-card title="记录信息" size="small" class="detail-card">
        <a-descriptions :column="1" size="small" bordered>
          <a-descriptions-item label="ID">{{ currentRecord.id }}</a-descriptions-item>
          <a-descriptions-item label="实例ID">{{ currentRecord.instance_id }}</a-descriptions-item>
          <a-descriptions-item label="库类型">
            <a-tag :color="dbTypeColorMap[currentRecord.db_type] || 'default'">{{ currentRecord.db_type }}</a-tag>
          </a-descriptions-item>
          <a-descriptions-item label="库名">{{ currentRecord.db_name || '-' }}</a-descriptions-item>
          <a-descriptions-item label="SQL指纹">
            <span class="mono">{{ currentRecord.fingerprint }}</span>
          </a-descriptions-item>
          <a-descriptions-item label="耗时">{{ formatDuration(currentRecord.duration_us) }}</a-descriptions-item>
          <a-descriptions-item label="扫描行数">{{ formatNumber(currentRecord.scan_rows) }}</a-descriptions-item>
          <a-descriptions-item label="返回行数">{{ formatNumber(currentRecord.return_rows) }}</a-descriptions-item>
          <a-descriptions-item label="用户@来源">{{ currentRecord.user_host || '-' }}</a-descriptions-item>
          <a-descriptions-item label="查询开始时间">{{ formatTime(currentRecord.query_start_ts) }}</a-descriptions-item>
          <a-descriptions-item label="错误信息">
            <span :class="{ 'error-text': currentRecord.err_msg }">{{ currentRecord.err_msg || '-' }}</span>
          </a-descriptions-item>
          <a-descriptions-item label="采集来源">{{ currentRecord.source || '-' }}</a-descriptions-item>
          <a-descriptions-item label="源端记录ID">{{ currentRecord.source_id || '-' }}</a-descriptions-item>
          <a-descriptions-item label="采集批次">{{ currentRecord.collect_batch || '-' }}</a-descriptions-item>
          <a-descriptions-item label="首次采集时间">{{ formatTime(currentRecord.created_at) }}</a-descriptions-item>
        </a-descriptions>
      </a-card>
    </a-drawer>
  </div>
</template>

<script setup>
import {
  GetSlowQueryRecordsApi,
  GetSlowQuerySummaryApi,
} from '@/api/slowquery'
import PageTableSection from '@/components/patterns/PageTableSection.vue'
import { ClockCircleOutlined } from '@ant-design/icons-vue'
import dayjs from 'dayjs'
import { computed, onMounted, reactive, ref } from 'vue'

defineOptions({ name: 'SlowQueryView' })

const dbTypeOptions = [
  { value: 'MySQL', label: 'MySQL' },
  { value: 'TiDB', label: 'TiDB' },
  { value: 'ClickHouse', label: 'ClickHouse' },
  { value: 'Doris', label: 'Doris' },
  { value: 'Redis', label: 'Redis' },
]

const dbTypeColorMap = {
  MySQL: 'blue',
  TiDB: 'red',
  ClickHouse: 'yellow',
  Doris: 'orange',
  Redis: 'volcano',
}

const uiState = reactive({
  loading: false,
  summaryLoading: false,
  detailOpen: false,
})

const filters = reactive({
  instance_id: null,
  db_type: null,
  db_name: '',
  fingerprint: '',
  min_duration_us: null,
})

const timeRange = ref([])
const tableData = ref([])

const columns = [
  { title: '实例ID', dataIndex: 'instance_id', key: 'instance_id', width: 80 },
  { title: '库类型', dataIndex: 'db_type', key: 'db_type', width: 110 },
  { title: '库名', dataIndex: 'db_name', key: 'db_name', width: 120 },
  { title: 'SQL指纹', dataIndex: 'fingerprint', key: 'fingerprint', ellipsis: true, width: 260 },
  { title: '耗时', dataIndex: 'duration_us', key: 'duration', width: 120 },
  { title: '扫描/返回行数', key: 'rows', width: 140 },
  { title: '用户@来源', dataIndex: 'user_host', key: 'user_host', ellipsis: true, width: 150 },
  { title: '查询开始时间', dataIndex: 'query_start_ts', key: 'query_start_ts', width: 170 },
  { title: '操作', key: 'action', fixed: 'right', width: 80 },
]

const topColumns = [
  { title: 'SQL指纹', dataIndex: 'fingerprint', key: 'fingerprint', ellipsis: true },
  { title: '库类型', dataIndex: 'db_type', key: 'db_type', width: 110 },
  { title: '出现次数', dataIndex: 'count', key: 'count', width: 100 },
  { title: '平均耗时', dataIndex: 'avg_duration_us', key: 'avg_duration_us', width: 110 },
  { title: '最大耗时', dataIndex: 'max_duration_us', key: 'max_duration_us', width: 110 },
]

const pagination = reactive({
  current: 1,
  pageSize: 10,
  total: 0,
  pageSizeOptions: ['10', '20', '50', '100'],
  showSizeChanger: true,
})

const summaryData = reactive({
  trend: [],
  top_fingerprints: [],
  total_count: null,
  total_duration_us: 0,
})

const currentRecord = ref({})

// 趋势条形数据：按当日条数归一化为百分比宽度
const trendBars = computed(() => {
  const max = Math.max(...summaryData.trend.map((d) => d.count), 1)
  return summaryData.trend.map((d) => ({
    ...d,
    percent: Math.max(Math.round((d.count / max) * 100), 2),
  }))
})

// ---------- 格式化 ----------
const formatDuration = (us) => {
  if (us === null || us === undefined) return '-'
  if (us >= 1e6) return `${(us / 1e6).toFixed(2)} s`
  if (us >= 1000) return `${(us / 1000).toFixed(2)} ms`
  return `${us} μs`
}

const formatNumber = (n) => {
  if (n === null || n === undefined) return '-'
  return Number(n).toLocaleString()
}

const formatTime = (t) => (t ? dayjs(t).format('YYYY-MM-DD HH:mm:ss') : '-')

const getDurationClass = (us) => {
  if (us >= 1e6) return 'slow'
  if (us >= 1e5) return 'medium'
  return 'fast'
}

// ---------- 请求 ----------
const buildParams = () => {
  const params = {
    page_size: pagination.pageSize,
    page: pagination.current,
  }
  if (filters.instance_id) params.instance_id = filters.instance_id
  if (filters.db_type) params.db_type = filters.db_type
  if (filters.db_name) params.db_name = filters.db_name
  if (filters.fingerprint) params.fingerprint = filters.fingerprint
  if (filters.min_duration_us) params.min_duration_us = filters.min_duration_us
  if (timeRange.value && timeRange.value.length === 2) {
    params.start = dayjs(timeRange.value[0]).format('YYYY-MM-DD HH:mm:ss')
    params.end = dayjs(timeRange.value[1]).format('YYYY-MM-DD HH:mm:ss')
  }
  return params
}

const fetchData = async () => {
  uiState.loading = true
  const res = await GetSlowQueryRecordsApi(buildParams()).catch(() => {})
  if (res) {
    pagination.total = res.total
    tableData.value = res.data
  }
  uiState.loading = false
}

const fetchSummary = async () => {
  uiState.summaryLoading = true
  const params = buildParams()
  delete params.page
  delete params.page_size
  delete params.is_page
  const res = await GetSlowQuerySummaryApi(params).catch(() => {})
  if (res) {
    summaryData.trend = res.data.trend || []
    summaryData.top_fingerprints = res.data.top_fingerprints || []
    summaryData.total_count = res.data.total_count
    summaryData.total_duration_us = res.data.total_duration_us
  }
  uiState.summaryLoading = false
}

// ---------- 交互 ----------
const handleSearch = () => {
  pagination.current = 1
  fetchData()
  fetchSummary()
}

const handleReset = () => {
  filters.instance_id = null
  filters.db_type = null
  filters.db_name = ''
  filters.fingerprint = ''
  filters.min_duration_us = null
  timeRange.value = []
  pagination.current = 1
  fetchData()
  fetchSummary()
}

const handleTableChange = (pager) => {
  pagination.current = pager.current
  pagination.pageSize = pager.pageSize
  fetchData()
}

const handleFingerprintClick = (record) => {
  filters.fingerprint = record.fingerprint
  pagination.current = 1
  fetchData()
  fetchSummary()
}

const showDetail = (record) => {
  currentRecord.value = record
  uiState.detailOpen = true
}

onMounted(() => {
  fetchData()
  fetchSummary()
})
</script>

<style scoped>
.filter-form {
  margin-bottom: 16px;
  row-gap: 8px;
}

.summary-section {
  margin-top: 16px;
}

.summary-total {
  color: #6b7280;
  font-size: 0.875rem;
}

.fingerprint-tag {
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  cursor: pointer;
  font-family: 'Monaco', 'Menlo', monospace;
}

.duration-tag {
  display: inline-flex;
  align-items: center;
  gap: 0.25rem;
  padding: 0.25rem 0.5rem;
  border-radius: 0.375rem;
  font-size: 0.75rem;
  font-weight: 500;
}

.duration-tag.fast {
  background: #f0fdf4;
  color: #166534;
}

.duration-tag.medium {
  background: #fffbeb;
  color: #92400e;
}

.duration-tag.slow {
  background: #fef2f2;
  color: #991b1b;
}

.trend-bars {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-bottom: 16px;
}

.trend-row {
  display: flex;
  align-items: center;
  gap: 8px;
}

.trend-day {
  width: 90px;
  flex-shrink: 0;
  color: #475569;
  font-size: 0.8125rem;
}

.trend-track {
  flex: 1;
  height: 14px;
  background: #f1f5f9;
  border-radius: 4px;
  overflow: hidden;
}

.trend-bar {
  height: 100%;
  background: #1677ff;
  border-radius: 4px;
  min-width: 2px;
}

.trend-count {
  width: 64px;
  flex-shrink: 0;
  text-align: right;
  color: #1e293b;
  font-size: 0.8125rem;
}

.top-table {
  margin-top: 8px;
}

.detail-card {
  margin-bottom: 12px;
}

.mono {
  font-family: 'Monaco', 'Menlo', monospace;
  word-break: break-all;
}

.error-text {
  color: #991b1b;
}
</style>
