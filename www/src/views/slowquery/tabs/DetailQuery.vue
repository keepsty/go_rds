<template>
  <div class="detail-query">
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
          <a-space direction="vertical" :size="4">
            <a-range-picker
              v-model:value="timeRange"
              show-time
              format="YYYY-MM-DD HH:mm:ss"
              :placeholder="['开始时间', '结束时间']"
              :ranges="quickRangePresets"
            />
            <span class="range-hint">
              默认最近 1 小时；最长 90 天
              <template v-if="filters.keyword">；填写关键字时时间范围不得超过 24 小时</template>
            </span>
          </a-space>
        </a-form-item>
        <a-form-item label="用户">
          <a-input
            v-model:value="filters.user"
            placeholder="执行用户"
            style="width: 130px"
            allowClear
          />
        </a-form-item>
        <a-form-item label="库名">
          <a-input
            v-model:value="filters.db"
            placeholder="库名"
            style="width: 130px"
            allowClear
          />
        </a-form-item>
        <a-form-item label="SQL指纹">
          <a-input
            v-model:value="filters.digest"
            placeholder="精确 digest"
            style="width: 220px"
            allowClear
          />
        </a-form-item>
        <a-form-item label="最小耗时">
          <a-input-number
            v-model:value="filters.min_query_time_us"
            :min="1"
            placeholder="微秒"
            style="width: 140px"
            allowClear
          >
            <template #addonAfter>μs</template>
          </a-input-number>
        </a-form-item>
        <a-form-item label="关键字">
          <a-input-search
            v-model:value="filters.keyword"
            placeholder="SQL 关键字（≤24h）"
            style="width: 200px"
            allowClear
            @search="handleSearch"
          />
        </a-form-item>
        <a-form-item>
          <a-space>
            <a-button type="primary" :loading="loading" @click="handleSearch">查询</a-button>
            <a-button @click="handleReset">重置</a-button>
            <a-button
              :loading="exporting"
              :disabled="!exportParams"
              @click="handleExport"
            >导出 CSV</a-button>
          </a-space>
        </a-form-item>
      </a-form>

      <!-- 记录列表 -->
      <a-table
        size="middle"
        :columns="columns"
        :row-key="rowKey"
        :data-source="tableData"
        :pagination="pagination"
        :loading="loading"
        :scroll="{ x: 1300 }"
        :custom-row="customRow"
        @change="handleTableChange"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'db_type'">
            <a-tag :color="dbTypeColorMap[record.db_type] || 'default'">{{ record.db_type }}</a-tag>
          </template>
          <template v-else-if="column.key === 'query_time'">
            <span class="duration-tag" :class="getDurationClass(record.query_time_us)">
              <ClockCircleOutlined />
              {{ formatDuration(record.query_time_us) }}
            </span>
          </template>
          <template v-else-if="column.key === 'rows'">
            {{ formatNumber(record.scan_rows) }} / {{ formatNumber(record.return_rows) }}
          </template>
          <template v-else-if="column.key === 'digest'">
            <a-tooltip :title="record.digest">
              <span class="mono digest-cell" @click.stop="applyDigest(record.digest)">
                {{ record.digest }}
              </span>
            </a-tooltip>
          </template>
          <template v-else-if="column.key === 'query'">
            <a-tooltip :title="record.query" placement="topLeft">
              <span class="query-cell">{{ record.query }}</span>
            </a-tooltip>
          </template>
          <template v-else-if="column.key === 'event_time'">
            {{ formatTime(record.event_time) }}
          </template>
          <template v-else-if="column.key === 'err'">
            <a-tooltip v-if="record.err_msg" :title="record.err_msg">
              <TagOutlined class="err-icon" />
            </a-tooltip>
            <span v-else>-</span>
          </template>
        </template>
      </a-table>

      <!-- 空数据区分：无慢查询 / 采集异常 -->
      <a-alert
        v-if="!loading && !tableData.length && !hasActiveFilter"
        class="empty-hint"
        type="info"
        show-icon
        message="当前时间范围内未查询到慢查询记录"
        description="若持续无数据，可能为采集异常，请前往「采集状态」页签确认各实例采集是否正常。"
      />
    </PageTableSection>

    <!-- 详情抽屉 -->
    <a-drawer
      v-model:open="detailOpen"
      title="慢查询详情"
      width="720"
      placement="right"
    >
      <a-spin :spinning="detailLoading">
        <a-card title="SQL 原文" size="small" class="detail-card">
          <highlightjs language="sql" :code="detailRecord.query || '（无原文）'" />
        </a-card>
        <a-card v-if="detailRecord.plan" title="执行计划" size="small" class="detail-card">
          <pre class="plan-block">{{ detailRecord.plan }}</pre>
        </a-card>
        <a-card title="记录信息" size="small" class="detail-card">
          <a-descriptions :column="1" size="small" bordered>
            <a-descriptions-item label="事件时间">{{ formatTime(detailRecord.event_time) }}</a-descriptions-item>
            <a-descriptions-item label="实例ID">{{ detailRecord.instance_id ?? '-' }}</a-descriptions-item>
            <a-descriptions-item label="库类型">
              <a-tag :color="dbTypeColorMap[detailRecord.db_type] || 'default'">{{ detailRecord.db_type || '-' }}</a-tag>
            </a-descriptions-item>
            <a-descriptions-item label="库名">{{ detailRecord.db || '-' }}</a-descriptions-item>
            <a-descriptions-item label="用户">{{ detailRecord.user || '-' }}</a-descriptions-item>
            <a-descriptions-item label="耗时">
              <span class="duration-tag" :class="getDurationClass(detailRecord.query_time_us)">
                {{ formatDuration(detailRecord.query_time_us) }}
              </span>
              <span class="mono raw-us">（{{ formatNumber(detailRecord.query_time_us) }} μs）</span>
            </a-descriptions-item>
            <a-descriptions-item label="扫描行数">{{ formatNumber(detailRecord.scan_rows) }}</a-descriptions-item>
            <a-descriptions-item label="返回行数">{{ formatNumber(detailRecord.return_rows) }}</a-descriptions-item>
            <a-descriptions-item label="SQL指纹">
              <span class="mono">{{ detailRecord.digest || '-' }}</span>
            </a-descriptions-item>
            <a-descriptions-item label="错误信息">
              <span :class="{ 'error-text': detailRecord.err_msg }">{{ detailRecord.err_msg || '-' }}</span>
            </a-descriptions-item>
          </a-descriptions>
        </a-card>
      </a-spin>
    </a-drawer>
  </div>
</template>

<script setup>
import { ClockCircleOutlined, TagOutlined } from '@ant-design/icons-vue'
import { Modal, message } from 'ant-design-vue'
import dayjs from 'dayjs'
import { computed, onMounted, reactive, ref, watch } from 'vue'
import {
  ExportSlowQueryV2Api,
  GetSlowQueryV2DetailApi,
  GetSlowQueryV2RecordsApi,
} from '@/api/slowquery'
import PageTableSection from '@/components/patterns/PageTableSection.vue'
import {
  KEYWORD_MAX_HOURS,
  MAX_RANGE_DAYS,
  checkRange,
  dbTypeColorMap,
  dbTypeOptions,
  fmtRange,
  formatDuration,
  formatNumber,
  formatTime,
  getDurationClass,
  quickRanges,
} from '../format'

defineOptions({ name: 'SlowQueryV2DetailQuery' })

const props = defineProps({
  // 来自 Digest 排行页签的跳转预填 { digest, start, end }
  preset: {
    type: Object,
    default: null,
  },
  // 集群详情嵌入时的实例过滤（数组，非空时全部 v2 请求携带 instance_ids）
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

// 独立页面无实例上下文：instanceIds 为空时不携带 instance_ids（全局视图）
const instanceFilter = ref(null)

const instanceOptions = computed(() =>
  props.instances.map((item) => ({ value: item.id, label: item.hostname || `#${item.id}` })),
)

// 生效的实例过滤：指定实例时只看该实例，否则整个集群范围
const effectiveInstanceIds = computed(() => {
  if (instanceFilter.value) return [instanceFilter.value]
  return props.instanceIds || []
})

const columns = [
  { title: '事件时间', dataIndex: 'event_time', key: 'event_time', width: 170 },
  { title: '实例ID', dataIndex: 'instance_id', key: 'instance_id', width: 80 },
  { title: '库类型', dataIndex: 'db_type', key: 'db_type', width: 90 },
  { title: '库名', dataIndex: 'db', key: 'db', width: 120, ellipsis: true },
  { title: '用户', dataIndex: 'user', key: 'user', width: 110, ellipsis: true },
  { title: '耗时', dataIndex: 'query_time_us', key: 'query_time', width: 120 },
  { title: '扫描/返回行数', key: 'rows', width: 140 },
  { title: 'SQL指纹', dataIndex: 'digest', key: 'digest', width: 160, ellipsis: true },
  { title: 'SQL 摘要', dataIndex: 'query', key: 'query', ellipsis: true },
  { title: '错误', key: 'err', width: 60 },
]

const quickRangePresets = quickRanges.reduce((acc, item) => {
  acc[item.label] = () => [dayjs().subtract(item.minutes, 'minute'), dayjs()]
  return acc
}, {})

const loading = ref(false)
const exporting = ref(false)
const detailOpen = ref(false)
const detailLoading = ref(false)

const filters = reactive({
  db_type: 'mysql',
  user: '',
  db: '',
  digest: '',
  min_query_time_us: null,
  keyword: '',
})

const timeRange = ref([dayjs().subtract(1, 'hour'), dayjs()])
const tableData = ref([])
const detailRecord = ref({})
// 最近一次成功查询的导出参数快照（导出与查询所见一致；未查询过则禁用导出）
const exportParams = ref(null)

const pagination = reactive({
  current: 1,
  pageSize: 20,
  total: 0,
  pageSizeOptions: ['10', '20', '50', '100'],
  showSizeChanger: true,
})

const hasActiveFilter = computed(() =>
  Boolean(filters.user || filters.db || filters.digest || filters.min_query_time_us || filters.keyword),
)

const rowKey = (record, index) => `${record.digest}-${record.event_time}-${index}`

// 行点击打开详情抽屉
const customRow = (record) => ({
  style: { cursor: 'pointer' },
  onClick: () => showDetail(record),
})

const buildParams = () => {
  const params = {
    db_type: filters.db_type,
    page_size: pagination.pageSize,
    page: pagination.current,
  }
  if (effectiveInstanceIds.value.length) {
    params.instance_ids = effectiveInstanceIds.value.join(',')
  }
  if (timeRange.value && timeRange.value.length === 2) {
    params.start = fmtRange(timeRange.value[0])
    params.end = fmtRange(timeRange.value[1])
  }
  if (filters.user) params.user = filters.user
  if (filters.db) params.db = filters.db
  if (filters.digest) params.digest = filters.digest
  if (filters.min_query_time_us) params.min_query_time_us = filters.min_query_time_us
  if (filters.keyword) params.keyword = filters.keyword
  return params
}

// 时间范围校验：≤90 天；带 keyword 时 ≤24h
const validateRange = () => {
  const c = checkRange(timeRange.value)
  if (c.empty) {
    message.warning('请选择时间范围')
    return false
  }
  if (!c.ok) {
    message.error(`时间范围最长 ${MAX_RANGE_DAYS} 天，当前约 ${Math.ceil(c.days)} 天`)
    return false
  }
  if (filters.keyword && c.days > KEYWORD_MAX_HOURS / 24) {
    message.error(`使用关键字检索时时间范围不得超过 ${KEYWORD_MAX_HOURS} 小时，请缩小范围后重试`)
    return false
  }
  return true
}

const fetchData = async () => {
  if (!validateRange()) return
  loading.value = true
  const res = await GetSlowQueryV2RecordsApi(buildParams()).catch(() => {})
  if (res && res.data) {
    pagination.total = res.data.total || 0
    tableData.value = res.data.items || []
    // 快照当前筛选作为导出参数（剔除分页）
    const snapshot = buildParams()
    delete snapshot.page
    delete snapshot.page_size
    exportParams.value = snapshot
  } else {
    tableData.value = []
    pagination.total = 0
    exportParams.value = null
  }
  loading.value = false
}

const handleSearch = () => {
  pagination.current = 1
  fetchData()
}

const handleReset = () => {
  filters.user = ''
  filters.db = ''
  filters.digest = ''
  filters.min_query_time_us = null
  filters.keyword = ''
  instanceFilter.value = null
  timeRange.value = [dayjs().subtract(1, 'hour'), dayjs()]
  pagination.current = 1
  fetchData()
}

const handleTableChange = (pager) => {
  pagination.current = pager.current
  pagination.pageSize = pager.pageSize
  fetchData()
}

const applyDigest = (digest) => {
  filters.digest = digest
  pagination.current = 1
  fetchData()
}

const showDetail = async (record) => {
  // 先展示行内已有字段，再补拉完整记录 + plan
  detailRecord.value = { ...record }
  detailOpen.value = true
  detailLoading.value = true
  const params = {
    db_type: record.db_type || filters.db_type,
    event_time: record.event_time,
    digest: record.digest,
  }
  if (record.query_hash) params.query_hash = record.query_hash
  const res = await GetSlowQueryV2DetailApi(params).catch(() => {})
  if (res && res.data) {
    detailRecord.value = { ...record, ...res.data }
  } else {
    message.warning('详情获取失败，仅展示列表字段')
  }
  detailLoading.value = false
}

// 导出 CSV（含敏感信息确认）；使用最近一次成功查询的参数快照
const handleExport = () => {
  if (!exportParams.value) return
  Modal.confirm({
    title: '确认导出慢查询明细？',
    content: '导出的 CSV 包含慢查询 SQL 原文等敏感信息，请妥善保管，避免泄露。',
    okText: '导出',
    cancelText: '取消',
    onOk: doExport,
  })
}

const doExport = async () => {
  exporting.value = true
  try {
    const res = await ExportSlowQueryV2Api({ ...exportParams.value })
    // 防 JSON 错误信封被当 CSV 下载
    const contentType = res?.headers?.['content-type'] || ''
    if (contentType && !contentType.includes('text/csv')) {
      const text = await res.data.text()
      let msg = '导出失败'
      try {
        msg = JSON.parse(text)?.message || msg
      } catch {
        // 非 JSON 响应体，保留默认提示
      }
      message.error(msg)
      return
    }
    const blob = new Blob([res.data], { type: 'text/csv;charset=utf-8' })
    const url = URL.createObjectURL(blob)
    const link = document.createElement('a')
    link.href = url
    link.download = `slowquery_${dayjs().format('YYYYMMDD_HHmmss')}.csv`
    document.body.appendChild(link)
    link.click()
    document.body.removeChild(link)
    setTimeout(() => URL.revokeObjectURL(url), 1000)
    message.success('导出成功')
  } catch {
    // request 拦截器已提示错误
  } finally {
    exporting.value = false
  }
}

// Digest 排行页跳转预填：digest 跳转语义是"只看这个 digest"，
// 因此同时重置 keyword/user/db，避免遗留筛选与预填时间范围组合触发校验冲突。
// immediate: 预填可能在详情页签首次渲染前就位（从排行页签跳转），挂载时即应用。
watch(
  () => props.preset,
  (val) => {
    if (!val) return
    filters.digest = val.digest || ''
    filters.keyword = ''
    filters.user = ''
    filters.db = ''
    filters.min_query_time_us = null
    // Digest 排行透传的实例筛选：跳转后保持与排行页一致的实例范围
    //（选中实例时 instance_ids 收窄为该单实例）
    instanceFilter.value = val.instanceFilter || null
    if (val.start && val.end) {
      timeRange.value = [dayjs(val.start), dayjs(val.end)]
    }
    pagination.current = 1
    fetchData()
  },
  { immediate: true },
)

onMounted(() => {
  // preset 为空时（常规进入页面）由这里发起首次查询；
  // preset 已就位时 immediate watch 已查询，避免重复请求
  if (!props.preset) {
    fetchData()
  }
})
</script>

<style scoped>
.filter-form {
  margin-bottom: 16px;
  row-gap: 8px;
}

.range-hint {
  color: #94a3b8;
  font-size: 0.75rem;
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

.mono {
  font-family: 'Monaco', 'Menlo', monospace;
}

.digest-cell {
  cursor: pointer;
  word-break: break-all;
}

.digest-cell:hover {
  color: #1677ff;
}

.query-cell {
  display: inline-block;
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  vertical-align: bottom;
}

.err-icon {
  color: #991b1b;
}

.raw-us {
  color: #94a3b8;
  font-size: 0.75rem;
}

.plan-block {
  margin: 0;
  padding: 8px;
  background: #0f172a;
  color: #e2e8f0;
  border-radius: 4px;
  font-family: 'Monaco', 'Menlo', monospace;
  font-size: 0.75rem;
  max-height: 320px;
  overflow: auto;
  white-space: pre-wrap;
  word-break: break-all;
}

.detail-card {
  margin-bottom: 12px;
}

.error-text {
  color: #991b1b;
}

.empty-hint {
  margin-top: 12px;
}
</style>
