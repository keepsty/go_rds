<template>
  <div class="alerts-tab">
    <PageTableSection>
      <div class="toolbar">
        <a-button :loading="loading" @click="fetchData">刷新</a-button>
      </div>

      <a-table
        size="middle"
        :columns="columns"
        :row-key="rowKey"
        :data-source="tableData"
        :loading="loading"
        :pagination="{ pageSize: 20, showSizeChanger: true, showTotal: (t) => `共 ${t} 条` }"
        :scroll="{ x: 1100 }"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'time'">
            {{ formatTime(record.time) }}
          </template>
          <template v-else-if="column.key === 'instance_id'">
            {{ record.instance_id ?? '-' }}
          </template>
          <template v-else-if="column.key === 'db_type'">
            <a-tag :color="dbTypeColorMap[record.db_type] || 'default'">{{ record.db_type || '-' }}</a-tag>
          </template>
          <template v-else-if="column.key === 'category'">
            {{ record.category || '-' }}
          </template>
          <template v-else-if="column.key === 'rule_id'">
            <span class="mono">{{ record.rule_id || '-' }}</span>
          </template>
          <template v-else-if="column.key === 'severity'">
            <SeverityBadge :severity="record.severity" />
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
import { onMounted, ref } from 'vue'
import { GetInspectionAlertsApi } from '@/api/inspection'
import PageTableSection from '@/components/patterns/PageTableSection.vue'
import SeverityBadge from '../components/SeverityBadge.vue'
import { dbTypeColorMap, formatTime } from '../format'

defineOptions({ name: 'InspectionAlertsTab' })

const columns = [
  { title: '时间', dataIndex: 'time', key: 'time', width: 160 },
  { title: '实例ID', dataIndex: 'instance_id', key: 'instance_id', width: 90 },
  { title: '库类型', dataIndex: 'db_type', key: 'db_type', width: 100 },
  { title: '分类', dataIndex: 'category', key: 'category', width: 120, ellipsis: true },
  { title: '规则', dataIndex: 'rule_id', key: 'rule_id', width: 160, ellipsis: true },
  { title: '级别', dataIndex: 'severity', key: 'severity', width: 100 },
  { title: '告警内容', dataIndex: 'message', key: 'message', ellipsis: true },
]

const loading = ref(false)
const tableData = ref([])

const fetchData = async () => {
  loading.value = true
  const res = await GetInspectionAlertsApi().catch(() => {})
  if (res && res.data) {
    tableData.value = res.data.items || []
  } else {
    tableData.value = []
  }
  loading.value = false
}

const rowKey = (record, index) =>
  `${record.time}-${record.instance_id}-${record.rule_id}-${index}`

onMounted(() => {
  fetchData()
})
</script>

<style scoped>
.toolbar {
  margin-bottom: 16px;
}

.mono {
  font-family: 'Monaco', 'Menlo', monospace;
}

.message-cell {
  display: inline-block;
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  vertical-align: bottom;
}
</style>
