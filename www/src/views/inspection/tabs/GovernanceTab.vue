<template>
  <div class="governance-tab">
    <!-- 治理汇总横幅 -->
    <div class="summary-banner">
      <div v-for="card in summaryCards" :key="card.key" class="summary-card" :class="card.cls">
        <div class="summary-value">{{ summary[card.key] ?? 0 }}</div>
        <div class="summary-label">{{ card.label }}</div>
      </div>
    </div>

    <PageTableSection>
      <!-- 筛选表单 -->
      <a-form layout="inline" class="filter-form" @submit.prevent>
        <a-form-item label="实例ID">
          <a-input-number
            v-model:value="filters.instance_id"
            :min="1"
            placeholder="实例 ID"
            style="width: 130px"
          />
        </a-form-item>
        <a-form-item label="分类">
          <a-input
            v-model:value="filters.category"
            placeholder="分类，如 config"
            style="width: 150px"
            allowClear
          />
        </a-form-item>
        <a-form-item label="有效级别">
          <a-select
            v-model:value="filters.severity"
            :options="severityFilterOptions"
            placeholder="全部"
            style="width: 130px"
            allowClear
          />
        </a-form-item>
        <a-form-item label="处理状态">
          <a-select
            v-model:value="filters.status"
            :options="findingStatusOptions"
            placeholder="全部"
            style="width: 130px"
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

      <!-- findings 列表 -->
      <a-table
        size="middle"
        :columns="columns"
        :row-key="rowKey"
        :data-source="tableData"
        :loading="loading"
        :pagination="{ pageSize: 20, showSizeChanger: true, showTotal: (t) => `共 ${t} 条` }"
        :scroll="{ x: 1300 }"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'instance_id'">
            {{ record.instance_id ?? '-' }}
          </template>
          <template v-else-if="column.key === 'original_severity'">
            <SeverityBadge :severity="record.severity" />
          </template>
          <template v-else-if="column.key === 'effective_severity'">
            <a-space :size="4">
              <SeverityBadge :severity="record.effective_severity" />
              <a-tag v-if="isOverridden(record)" color="purple">已覆盖</a-tag>
            </a-space>
          </template>
          <template v-else-if="column.key === 'finding_key'">
            <a-tooltip :title="record.finding_key" placement="topLeft">
              <span class="mono key-cell">{{ record.finding_key || '-' }}</span>
            </a-tooltip>
          </template>
          <template v-else-if="column.key === 'value'">
            {{ formatText(record.value) }}
          </template>
          <template v-else-if="column.key === 'threshold'">
            {{ formatText(record.threshold) }}
          </template>
          <template v-else-if="column.key === 'detail'">
            <a-tooltip :title="record.detail" placement="topLeft">
              <span class="detail-cell">{{ record.detail || '-' }}</span>
            </a-tooltip>
          </template>
          <template v-else-if="column.key === 'date'">
            {{ formatTime(record.date) }}
          </template>
          <template v-else-if="column.key === 'status'">
            <a-select
              v-if="isAdmin"
              size="small"
              :value="record.status || 'open'"
              :options="findingStatusOptions"
              style="width: 100px"
              @change="(val) => handleUpdateStatus(record, val)"
            />
            <a-tag v-else :color="findingStatusMeta[record.status]?.color || 'default'">
              {{ findingStatusMeta[record.status]?.label || record.status || '-' }}
            </a-tag>
          </template>
          <template v-else-if="column.key === 'severity_action'">
            <a-tooltip v-if="!isAdmin" title="级别调整需要管理员权限">
              <a-select
                size="small"
                :value="record.severity_overridden ? (record.effective_severity || '') : undefined"
                :options="severityAdjustOptions"
                :disabled="true"
                placeholder="默认"
                style="width: 120px"
              />
            </a-tooltip>
            <a-select
              v-else
              size="small"
              :value="record.severity_overridden ? (record.effective_severity || '') : undefined"
              :options="severityAdjustOptions"
              placeholder="默认"
              style="width: 120px"
              @change="(val) => handleUpdateSeverity(record, val)"
            />
          </template>
        </template>
      </a-table>
    </PageTableSection>
  </div>
</template>

<script setup>
import { message } from 'ant-design-vue'
import { computed, onMounted, reactive, ref } from 'vue'
import {
  GetFindingsApi,
  GetGovernanceSummaryApi,
  UpdateFindingSeverityApi,
  UpdateFindingStatusApi,
} from '@/api/inspection'
import { useUserStore } from '@/store/user'
import PageTableSection from '@/components/patterns/PageTableSection.vue'
import SeverityBadge from '../components/SeverityBadge.vue'
import {
  findingStatusMeta,
  findingStatusOptions,
  formatText,
  formatTime,
  severityAdjustOptions,
} from '../format'

defineOptions({ name: 'InspectionGovernanceTab' })

const userStore = useUserStore()
const isAdmin = computed(() => userStore.is_superuser === true)

const columns = [
  { title: '实例ID', dataIndex: 'instance_id', key: 'instance_id', width: 90 },
  { title: '分类', dataIndex: 'category', key: 'category', width: 110, ellipsis: true },
  { title: '检查项', dataIndex: 'finding_key', key: 'finding_key', width: 180, ellipsis: true },
  { title: '原始级别', key: 'original_severity', width: 100 },
  { title: '有效级别', key: 'effective_severity', width: 150 },
  { title: '处理状态', dataIndex: 'status', key: 'status', width: 120 },
  { title: '当前值', dataIndex: 'value', key: 'value', width: 100 },
  { title: '阈值', dataIndex: 'threshold', key: 'threshold', width: 100 },
  { title: '说明', dataIndex: 'detail', key: 'detail', ellipsis: true },
  { title: '日期', dataIndex: 'date', key: 'date', width: 110 },
  { title: '调整级别', key: 'severity_action', width: 130 },
]

const severityFilterOptions = [
  { label: '严重 critical', value: 'critical' },
  { label: '警告 warning', value: 'warning' },
  { label: '提示 info', value: 'info' },
]

const summaryCards = [
  { key: 'open', label: '待处理', cls: 'card-open' },
  { key: 'processing', label: '处理中', cls: 'card-processing' },
  { key: 'resolved', label: '已修复', cls: 'card-resolved' },
  { key: 'dismissed', label: '已忽略（误报+复核）', cls: 'card-dismissed' },
  { key: 'new_count', label: '新增', cls: 'card-new' },
  { key: 'fixed_count', label: '近期修复', cls: 'card-fixed' },
]

const loading = ref(false)

const filters = reactive({
  instance_id: null,
  category: '',
  severity: null,
  status: null,
})

const tableData = ref([])
const summary = ref({})

const buildParams = () => {
  const params = {}
  if (filters.instance_id) params.instance_id = filters.instance_id
  if (filters.category) params.category = filters.category
  if (filters.severity) params.severity = filters.severity
  if (filters.status) params.status = filters.status
  return params
}

const fetchSummary = async () => {
  const params = buildParams()
  delete params.severity
  delete params.status
  const res = await GetGovernanceSummaryApi(params).catch(() => {})
  if (res && res.data) {
    summary.value = res.data
  } else {
    summary.value = {}
  }
}

const fetchData = async () => {
  loading.value = true
  const res = await GetFindingsApi(buildParams()).catch(() => {})
  if (res && res.data) {
    tableData.value = res.data.items || []
  } else {
    tableData.value = []
  }
  loading.value = false
}

const refreshAll = () => {
  fetchSummary()
  fetchData()
}

const handleSearch = () => {
  refreshAll()
}

const handleReset = () => {
  filters.instance_id = null
  filters.category = ''
  filters.severity = null
  filters.status = null
  refreshAll()
}

const rowKey = (record, index) =>
  `${record.instance_id}-${record.category}-${record.fingerprint}-${index}`

// 是否被覆盖：以后端返回的 severity_overridden 标记为准
// （原始 severity 为五态、effective_severity 为治理三级，口径不同不可直接比较）
const isOverridden = (record) => Boolean(record.severity_overridden)

// 更新处理状态（管理员），成功后同步刷新汇总
const handleUpdateStatus = async (record, status) => {
  const res = await UpdateFindingStatusApi({
    instance_id: record.instance_id,
    category: record.category,
    fingerprint: record.fingerprint,
    status,
  }).catch(() => {})
  if (res) {
    message.success('处理状态已更新')
    record.status = status
    fetchSummary()
  }
}

// 调整告警级别（管理员；空 = 清除覆盖），成功后本地同步覆盖标记与有效级别
const handleUpdateSeverity = async (record, severity) => {
  const res = await UpdateFindingSeverityApi({
    instance_id: record.instance_id,
    category: record.category,
    fingerprint: record.fingerprint,
    severity,
  }).catch(() => {})
  if (res) {
    message.success(severity ? '告警级别已覆盖' : '告警级别覆盖已清除')
    // 覆盖清除后后端 severity_overridden=false，有效级别回落为原始级别
    record.severity_overridden = Boolean(severity)
    record.effective_severity = severity || record.severity
    fetchSummary()
  }
}

onMounted(() => {
  refreshAll()
})
</script>

<style scoped>
.summary-banner {
  display: grid;
  grid-template-columns: repeat(6, 1fr);
  gap: 12px;
  margin-bottom: 16px;
}

.summary-card {
  padding: 12px 16px;
  border-radius: 8px;
  background: #fff;
  border: 1px solid #e2e8f0;
  text-align: center;
}

.summary-value {
  font-size: 1.5rem;
  font-weight: 700;
  line-height: 1.4;
}

.summary-label {
  font-size: 0.75rem;
  color: #64748b;
}

.card-open .summary-value {
  color: #d97706;
}

.card-processing .summary-value {
  color: #2563eb;
}

.card-resolved .summary-value,
.card-fixed .summary-value {
  color: #16a34a;
}

.card-dismissed .summary-value {
  color: #64748b;
}

.card-new .summary-value {
  color: #dc2626;
}

.filter-form {
  margin-bottom: 16px;
  row-gap: 8px;
}

.mono {
  font-family: 'Monaco', 'Menlo', monospace;
}

.key-cell {
  cursor: default;
  word-break: break-all;
}

.detail-cell {
  display: inline-block;
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  vertical-align: bottom;
}
</style>
