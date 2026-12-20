<template>
  <div class="collect-status">
    <PageTableSection>
      <!-- 筛选栏 -->
      <a-form layout="inline" class="filter-form" @submit.prevent>
        <a-form-item label="状态">
          <a-select
            v-model:value="statusFilter"
            :options="statusOptions"
            placeholder="全部"
            style="width: 160px"
            allowClear
          />
        </a-form-item>
        <a-form-item>
          <a-space>
            <a-button type="primary" :loading="loading" @click="fetchData">刷新</a-button>
            <span class="summary-text">共 {{ formatNumber(filteredItems.length) }} 个实例</span>
          </a-space>
        </a-form-item>
      </a-form>

      <a-empty
        v-if="!loading && !filteredItems.length"
        :description="statusFilter ? '所选状态下无实例' : '暂无采集实例数据'"
      />

      <a-table
        v-else
        size="middle"
        :columns="tableColumns"
        :row-key="(record) => `${record.instance_id}-${record.db_type}`"
        :data-source="filteredItems"
        :pagination="false"
        :loading="loading"
        :scroll="{ x: 1100 }"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'instance_id'">
            {{ record.instance_id }}
            <span v-if="hostnameMap[record.instance_id]" class="hostname-text">
              （{{ hostnameMap[record.instance_id] }}）
            </span>
          </template>
          <template v-else-if="column.key === 'db_type'">
            <a-tag :color="dbTypeColorMap[record.db_type] || 'default'">{{ record.db_type }}</a-tag>
          </template>
          <template v-else-if="column.key === 'status'">
            <a-tag :color="statusColorMap[record.status] || 'default'">
              {{ statusTextMap[record.status] || record.status }}
            </a-tag>
          </template>
          <template v-else-if="column.key === 'last_write_time'">
            {{ formatTime(record.last_write_time) }}
          </template>
          <template v-else-if="column.key === 'last_event_time'">
            {{ formatTime(record.last_event_time) }}
          </template>
          <template v-else-if="column.key === 'rows'">
            {{ formatNumber(record.rows) }}
          </template>
          <template v-else-if="column.key === 'message'">
            <a-tooltip :title="record.message" placement="topLeft">
              <span class="message-cell">{{ record.message || '-' }}</span>
            </a-tooltip>
          </template>
        </template>
      </a-table>
    </PageTableSection>
  </div>
</template>

<script setup>
import { computed, onMounted, ref } from 'vue'
import { GetSlowQueryV2CollectStatusApi } from '@/api/slowquery'
import PageTableSection from '@/components/patterns/PageTableSection.vue'
import { dbTypeColorMap, formatNumber, formatTime } from '../format'

defineOptions({ name: 'SlowQueryV2CollectStatus' })

const props = defineProps({
  // 集群详情嵌入时的实例过滤（数组，非空时请求携带 instance_ids）
  instanceIds: {
    type: Array,
    default: null,
  },
  // 集群详情嵌入时的实例数据源 [{ id, hostname }]，用于展示实例主机名
  instances: {
    type: Array,
    default: () => [],
  },
})

const baseColumns = [
  { title: '实例ID', dataIndex: 'instance_id', key: 'instance_id', width: 90 },
  { title: '库类型', dataIndex: 'db_type', key: 'db_type', width: 100 },
  { title: '状态', dataIndex: 'status', key: 'status', width: 120 },
  { title: '最近写入时间', dataIndex: 'last_write_time', key: 'last_write_time', width: 170 },
  { title: '最近事件时间', dataIndex: 'last_event_time', key: 'last_event_time', width: 170 },
  { title: '行数', dataIndex: 'rows', key: 'rows', width: 110 },
  { title: '说明', dataIndex: 'message', key: 'message', ellipsis: true },
]

// 嵌入集群详情且提供实例数据时，实例ID列宽放开以容纳主机名
const tableColumns = computed(() => {
  if (!props.instances.length) return baseColumns
  return baseColumns.map((col) =>
    col.key === 'instance_id' ? { ...col, width: 220 } : col,
  )
})

// instance_id -> hostname 映射
const hostnameMap = computed(() => {
  const map = {}
  for (const item of props.instances) {
    map[item.id] = item.hostname
  }
  return map
})

const statusOptions = [
  { value: 'ok', label: '正常' },
  { value: 'delayed', label: '延迟' },
  { value: 'interrupted', label: '中断' },
]

const statusColorMap = {
  ok: 'green',
  delayed: 'orange',
  interrupted: 'red',
}

const statusTextMap = {
  ok: '正常',
  delayed: '延迟',
  interrupted: '中断',
}

const loading = ref(false)
const statusFilter = ref(null)
const items = ref([])

const filteredItems = computed(() =>
  statusFilter.value ? items.value.filter((r) => r.status === statusFilter.value) : items.value,
)

const fetchData = async () => {
  loading.value = true
  const params = {}
  if (props.instanceIds && props.instanceIds.length) {
    params.instance_ids = props.instanceIds.join(',')
  }
  const res = await GetSlowQueryV2CollectStatusApi(params).catch(() => {})
  if (res && res.data) {
    items.value = res.data.items || []
  } else {
    items.value = []
  }
  loading.value = false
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

.summary-text {
  color: #6b7280;
  font-size: 0.875rem;
}

.message-cell {
  display: inline-block;
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  vertical-align: bottom;
}

.hostname-text {
  color: #6b7280;
  font-size: 0.75rem;
}
</style>
