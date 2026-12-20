<template>
  <div class="results-tab">
    <PageTableSection>
      <!-- 筛选与触发巡检（后端 results 端点 instance_id 必填） -->
      <a-form layout="inline" class="filter-form" @submit.prevent>
        <a-form-item label="实例ID">
          <a-input-number
            v-model:value="filters.instance_id"
            :min="1"
            placeholder="实例 ID（必填）"
            style="width: 150px"
            @pressEnter="handleSearch"
          />
        </a-form-item>
        <a-form-item>
          <a-space>
            <a-button type="primary" :loading="loading" @click="handleSearch">查询</a-button>
          </a-space>
        </a-form-item>
        <a-form-item label="触发巡检">
          <a-space>
            <a-input-number
              v-model:value="runInstanceId"
              :min="1"
              placeholder="实例 ID"
              style="width: 140px"
              @pressEnter="handleRun"
            />
            <a-button :loading="runLoading" @click="handleRun">立即执行</a-button>
          </a-space>
        </a-form-item>
      </a-form>

      <!-- 结果列表（分页信封：data 为数组、total 在顶层） -->
      <a-table
        size="middle"
        :columns="columns"
        row-key="id"
        :data-source="tableData"
        :pagination="pagination"
        :loading="loading"
        :scroll="{ x: 1100 }"
        :custom-row="customRow"
        @change="handleTableChange"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'db_type'">
            <a-tag :color="dbTypeColorMap[record.db_type] || 'default'">{{ record.db_type || '-' }}</a-tag>
          </template>
          <template v-else-if="column.key === 'status'">
            <a-tag :color="getResultStatusMeta(record.status).color">
              {{ getResultStatusMeta(record.status).label }}
            </a-tag>
          </template>
          <template v-else-if="column.key === 'score'">
            <span v-if="record.score !== null && record.score !== undefined" class="score-badge" :class="getScoreClass(record.score)">
              {{ record.score }}
            </span>
            <span v-else>-</span>
          </template>
          <template v-else-if="column.key === 'started_at'">
            {{ formatTime(record.started_at) }}
          </template>
          <template v-else-if="column.key === 'finished_at'">
            {{ formatTime(record.finished_at) }}
          </template>
          <template v-else-if="column.key === 'error_msg'">
            <a-tooltip v-if="record.error_msg" :title="record.error_msg" placement="topLeft">
              <span class="error-text">{{ record.error_msg }}</span>
            </a-tooltip>
            <span v-else>-</span>
          </template>
        </template>
      </a-table>

      <!-- 空数据提示 -->
      <a-alert
        v-if="!loading && !tableData.length"
        class="empty-hint"
        type="info"
        show-icon
        message="暂无巡检结果"
        description="请先输入实例 ID 后查询；也可在上方输入实例 ID 触发一次巡检，完成后结果将展示在此处。"
      />
    </PageTableSection>

    <!-- 详情抽屉（items 每行内联治理状态：status/severity_override/severity_overridden） -->
    <a-drawer
      v-model:open="detailOpen"
      :title="`巡检详情 #${detailResult.id || ''}`"
      width="860"
      placement="right"
    >
      <a-spin :spinning="detailLoading">
        <a-descriptions :column="2" size="small" bordered class="detail-desc">
          <a-descriptions-item label="实例ID">{{ detailResult.instance_id ?? '-' }}</a-descriptions-item>
          <a-descriptions-item label="库类型">
            <a-tag :color="dbTypeColorMap[detailResult.db_type] || 'default'">{{ detailResult.db_type || '-' }}</a-tag>
          </a-descriptions-item>
          <a-descriptions-item label="状态">
            <a-tag :color="getResultStatusMeta(detailResult.status).color">
              {{ getResultStatusMeta(detailResult.status).label }}
            </a-tag>
          </a-descriptions-item>
          <a-descriptions-item label="得分">
            <span class="score-badge" :class="getScoreClass(detailResult.score)">
              {{ detailResult.score ?? '-' }}
            </span>
          </a-descriptions-item>
          <a-descriptions-item label="开始时间">{{ formatTime(detailResult.started_at) }}</a-descriptions-item>
          <a-descriptions-item label="结束时间">{{ formatTime(detailResult.finished_at) }}</a-descriptions-item>
          <a-descriptions-item label="规则版本">{{ formatText(detailResult.rule_version) }}</a-descriptions-item>
          <a-descriptions-item label="错误信息">
            <span :class="{ 'error-text': detailResult.error_msg }">{{ formatText(detailResult.error_msg) }}</span>
          </a-descriptions-item>
        </a-descriptions>

        <a-table
          size="small"
          class="items-table"
          :columns="itemColumns"
          :row-key="itemRowKey"
          :data-source="detailItems"
          :pagination="false"
          :scroll="{ x: 900 }"
        >
          <template #bodyCell="{ column, record }">
            <template v-if="column.key === 'severity'">
              <SeverityBadge :severity="record.severity" />
            </template>
            <template v-else-if="column.key === 'effective_severity'">
              <a-space :size="4">
                <SeverityBadge :severity="record.effective_severity" />
                <a-tag v-if="record.severity_overridden" color="purple">已覆盖</a-tag>
              </a-space>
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
            <template v-else-if="column.key === 'actions'">
              <template v-if="record.fingerprint">
                <a-tooltip v-if="!isAdmin" title="处理操作需要管理员权限">
                  <a-select
                    size="small"
                    :value="record.status || 'open'"
                    :options="findingStatusOptions"
                    :disabled="true"
                    style="width: 100px"
                  />
                </a-tooltip>
                <a-select
                  v-else
                  size="small"
                  :value="record.status || 'open'"
                  :options="findingStatusOptions"
                  style="width: 100px"
                  @change="(val) => handleUpdateStatus(record, val)"
                />
              </template>
              <span v-else>-</span>
            </template>
            <template v-else-if="column.key === 'severity_action'">
              <template v-if="record.fingerprint">
                <a-tooltip v-if="!isAdmin" title="级别调整需要管理员权限">
                  <a-select
                    size="small"
                    :value="record.severity_overridden ? (record.severity_override || record.effective_severity || '') : undefined"
                    :options="severityAdjustOptions"
                    :disabled="true"
                    placeholder="默认"
                    style="width: 130px"
                  />
                </a-tooltip>
                <a-select
                  v-else
                  size="small"
                  :value="record.severity_overridden ? (record.severity_override || record.effective_severity || '') : undefined"
                  :options="severityAdjustOptions"
                  placeholder="默认"
                  style="width: 130px"
                  @change="(val) => handleUpdateSeverity(record, val)"
                />
              </template>
              <span v-else>-</span>
            </template>
          </template>
        </a-table>
      </a-spin>
    </a-drawer>
  </div>
</template>

<script setup>
import { message } from 'ant-design-vue'
import { computed, reactive, ref } from 'vue'
import {
  GetInspectionResultDetailApi,
  GetInspectionResultsApi,
  RunInspectionApi,
  UpdateFindingSeverityApi,
  UpdateFindingStatusApi,
} from '@/api/inspection'
import { useUserStore } from '@/store/user'
import PageTableSection from '@/components/patterns/PageTableSection.vue'
import SeverityBadge from '../components/SeverityBadge.vue'
import {
  dbTypeColorMap,
  findingStatusOptions,
  formatText,
  formatTime,
  getScoreClass,
  getResultStatusMeta,
  severityAdjustOptions,
} from '../format'

defineOptions({ name: 'InspectionResultsTab' })

const userStore = useUserStore()
const isAdmin = computed(() => userStore.is_superuser === true)

const columns = [
  { title: 'ID', dataIndex: 'id', key: 'id', width: 70 },
  { title: '实例ID', dataIndex: 'instance_id', key: 'instance_id', width: 90 },
  { title: '库类型', dataIndex: 'db_type', key: 'db_type', width: 100 },
  { title: '状态', dataIndex: 'status', key: 'status', width: 100 },
  { title: '得分', dataIndex: 'score', key: 'score', width: 80 },
  { title: '开始时间', dataIndex: 'started_at', key: 'started_at', width: 160 },
  { title: '结束时间', dataIndex: 'finished_at', key: 'finished_at', width: 160 },
  { title: '规则版本', dataIndex: 'rule_version', key: 'rule_version', width: 110 },
  { title: '错误信息', dataIndex: 'error_msg', key: 'error_msg', ellipsis: true },
]

const itemColumns = [
  { title: '级别', dataIndex: 'severity', key: 'severity', width: 90 },
  { title: '有效级别', key: 'effective_severity', width: 150 },
  { title: '规则', dataIndex: 'rule_id', key: 'rule_id', width: 150, ellipsis: true },
  { title: '分类', dataIndex: 'category', key: 'category', width: 110, ellipsis: true },
  { title: '当前值', dataIndex: 'value', key: 'value', width: 110 },
  { title: '阈值', dataIndex: 'threshold', key: 'threshold', width: 110 },
  { title: '说明', dataIndex: 'detail', key: 'detail', ellipsis: true },
  { title: '处理状态', key: 'actions', width: 110 },
  { title: '调整级别', key: 'severity_action', width: 140 },
]

const loading = ref(false)
const runLoading = ref(false)
const detailOpen = ref(false)
const detailLoading = ref(false)

const filters = reactive({
  instance_id: null,
})
const runInstanceId = ref(null)

const tableData = ref([])
const detailResult = ref({})
const detailItems = ref([])

const pagination = reactive({
  current: 1,
  pageSize: 20,
  total: 0,
  pageSizeOptions: ['10', '20', '50', '100'],
  showSizeChanger: true,
})

// 后端 ListResultsForm 的 instance_id 为 binding:required，必须先填实例 ID
const fetchData = async () => {
  if (!filters.instance_id) {
    message.warning('请先输入实例 ID')
    tableData.value = []
    pagination.total = 0
    return
  }
  loading.value = true
  const res = await GetInspectionResultsApi({
    instance_id: filters.instance_id,
    page: pagination.current,
    page_size: pagination.pageSize,
  }).catch(() => {})
  // 分页信封（pkg/response PaginationResponse）：data 直接为数组，total 在顶层
  if (res) {
    pagination.total = res.total || 0
    tableData.value = res.data || []
  } else {
    tableData.value = []
    pagination.total = 0
  }
  loading.value = false
}

const handleSearch = () => {
  pagination.current = 1
  fetchData()
}

const handleTableChange = (pager) => {
  pagination.current = pager.current
  pagination.pageSize = pager.pageSize
  fetchData()
}

// 触发巡检：按 HTTP 状态码区分 409（运行中）/429（冷却）给出专门文案
const handleRun = async () => {
  if (!runInstanceId.value) {
    message.warning('请输入要巡检的实例 ID')
    return
  }
  runLoading.value = true
  try {
    const res = await RunInspectionApi({ instance_id: runInstanceId.value })
    const body = res?.data
    if (body?.code && body.code !== '0000') {
      message.error(body.message || '巡检触发失败')
      return
    }
    const data = body?.data || {}
    message.success(`巡检完成：得分 ${data.score ?? '-'}（共 ${data.item_count ?? 0} 项检查）`)
    // 触发成功后联动查询该实例的最新结果
    filters.instance_id = runInstanceId.value
    pagination.current = 1
    fetchData()
  } catch (error) {
    const status = error?.response?.status
    if (status === 409) {
      message.warning('巡检正在运行中，请稍候')
    } else if (status === 429) {
      message.warning('触发过于频繁，请稍后再试')
    } else {
      message.error(error?.response?.data?.message || '巡检触发失败，请稍后再试')
    }
  } finally {
    runLoading.value = false
  }
}

// 行点击打开详情抽屉
const customRow = (record) => ({
  style: { cursor: 'pointer' },
  onClick: () => showDetail(record),
})

const itemRowKey = (record, index) => `${record.rule_id}-${record.fingerprint || 'nofp'}-${index}`

const showDetail = async (record) => {
  detailResult.value = { ...record }
  detailItems.value = []
  detailOpen.value = true
  detailLoading.value = true
  const res = await GetInspectionResultDetailApi(record.id).catch(() => {})
  // 详情信封：{ result, items }，items 每行内联治理状态字段
  if (res && res.data) {
    detailResult.value = res.data.result || record
    detailItems.value = res.data.items || []
  } else {
    message.warning('详情获取失败')
    detailOpen.value = false
  }
  detailLoading.value = false
}

// 更新 finding 处理状态（管理员）
const handleUpdateStatus = async (item, status) => {
  const res = await UpdateFindingStatusApi({
    instance_id: detailResult.value.instance_id,
    category: item.category,
    fingerprint: item.fingerprint,
    status,
  }).catch(() => {})
  if (res) {
    message.success('处理状态已更新')
    item.status = status
  }
}

// 调整 finding 告警级别（管理员；空 = 清除覆盖），成功后重拉详情取权威有效级别
const handleUpdateSeverity = async (item, severity) => {
  const res = await UpdateFindingSeverityApi({
    instance_id: detailResult.value.instance_id,
    category: item.category,
    fingerprint: item.fingerprint,
    severity_override: severity,
  }).catch(() => {})
  if (res) {
    message.success(severity ? '告警级别已覆盖' : '告警级别覆盖已清除')
    detailLoading.value = true
    const detail = await GetInspectionResultDetailApi(detailResult.value.id).catch(() => {})
    if (detail && detail.data) {
      detailItems.value = detail.data.items || []
    }
    detailLoading.value = false
  }
}
</script>

<style scoped>
.filter-form {
  margin-bottom: 16px;
  row-gap: 8px;
}

.score-badge {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 2.5rem;
  padding: 0.1rem 0.5rem;
  border-radius: 9999px;
  font-size: 0.75rem;
  font-weight: 600;
}

.score-badge.score-good {
  background: #f0fdf4;
  color: #166534;
}

.score-badge.score-warn {
  background: #fffbeb;
  color: #92400e;
}

.score-badge.score-bad {
  background: #fef2f2;
  color: #991b1b;
}

.error-text {
  color: #991b1b;
}

.empty-hint {
  margin-top: 12px;
}

.detail-desc {
  margin-bottom: 16px;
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
