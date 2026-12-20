<template>
  <div class="risk-list-tab">
    <!-- 页签头部：按集群实例 db_type 定制的分类导航（点击过滤） -->
    <div class="category-nav" v-if="navCategories.length">
      <span class="nav-label">风险分类</span>
      <a-tag
        v-for="cat in navCategories"
        :key="cat.key"
        class="nav-chip"
        :color="activeCategory === cat.key ? 'blue' : 'default'"
        @click="toggleCategory(cat.key)"
      >
        {{ cat.label }}
      </a-tag>
      <a-tag v-if="activeCategory" class="nav-chip" closable @close="clearCategory" color="blue">
        已筛选：{{ CATEGORY_LABELS[activeCategory] || activeCategory }}
      </a-tag>
    </div>

    <!-- 工具栏：状态筛选 + 仅看未处理 -->
    <div class="toolbar">
      <a-select
        v-model:value="statusFilter"
        :options="findingStatusOptions"
        placeholder="处理状态"
        style="width: 140px"
        allowClear
      />
      <span class="only-open">
        <a-switch v-model:checked="onlyOpen" size="small" />
        仅看未处理
      </span>
      <a-button size="small" :loading="loading" @click="fetchData">刷新</a-button>
      <span class="window-hint">统计窗口：近 30 天</span>
    </div>

    <a-spin :spinning="loading">
      <a-empty
        v-if="!loading && !tableData.length"
        description="巡检未发现风险，或集群实例尚未产生巡检数据"
      />

      <!-- 按风险等级排序分组（有效级别口径：critical → warning → info，
           组内按 repeat_days 降序） -->
      <div v-for="group in severityGroups" :key="group.severity" class="risk-section">
        <div class="section-title">
          <a-tag :color="RISK_SEVERITY_SECTION[group.severity].color">
            {{ RISK_SEVERITY_SECTION[group.severity].title }}
          </a-tag>
          <span>{{ group.rows.length }} 项</span>
        </div>
        <a-table
          size="small"
          :columns="columns"
          :row-key="rowKey"
          :data-source="group.rows"
          :pagination="false"
        >
          <template #bodyCell="{ column, record }">
            <template v-if="column.key === 'severity'">
              <a-space :size="4">
                <SeverityBadge :severity="record.effective_severity" />
                <a-tag v-if="record.severity_overridden" color="purple">已覆盖</a-tag>
              </a-space>
            </template>
            <template v-else-if="column.key === 'instance'">
              {{ hostnameMap[record.instance_id] || `#${record.instance_id}` }}
            </template>
            <template v-else-if="column.key === 'category'">
              {{ CATEGORY_LABELS[record.category] || record.category }}
            </template>
            <template v-else-if="column.key === 'fingerprint'">
              <a-tooltip :title="record.fingerprint" placement="topLeft">
                <span class="mono">{{ shortFingerprint(record.fingerprint) }}</span>
              </a-tooltip>
            </template>
            <template v-else-if="column.key === 'repeat_days'">
              {{ record.repeat_days }} 天
            </template>
            <template v-else-if="column.key === 'status'">
              <a-select
                v-if="isAdmin"
                size="small"
                :value="record.status || 'open'"
                :options="findingStatusOptions"
                style="width: 110px"
                @change="(val) => handleUpdateStatus(record, val)"
              />
              <a-tag v-else :color="findingStatusMeta[record.status]?.color || 'default'">
                {{ findingStatusMeta[record.status]?.label || record.status || '待处理' }}
              </a-tag>
            </template>
            <template v-else-if="column.key === 'detail'">
              <a-tooltip :title="record.detail" placement="topLeft">
                <span class="ellipsis">{{ record.detail || '-' }}</span>
              </a-tooltip>
            </template>
            <template v-else-if="column.key === 'advice'">
              <a-tooltip :title="record.advice" placement="topLeft">
                <span class="ellipsis">{{ record.advice || '-' }}</span>
              </a-tooltip>
            </template>
          </template>
        </a-table>
      </div>

      <!-- 无分组数据但有总数据：全部被过滤掉 -->
      <a-empty
        v-if="!loading && tableData.length && !filteredRows.length"
        description="当前筛选条件下无风险记录"
      />
    </a-spin>
  </div>
</template>

<script setup>
defineOptions({ name: 'ClusterRiskListTab' })

import { computed, onMounted, ref } from 'vue'
import { message } from 'ant-design-vue'
import { GetFindingsApi, UpdateFindingStatusApi } from '@/api/inspection'
import { useUserStore } from '@/store/user'
import SeverityBadge from '@/views/inspection/components/SeverityBadge.vue'
import {
  findingStatusMeta,
  findingStatusOptions,
} from '@/views/inspection/format'
import {
  CATEGORY_LABELS,
  DB_TYPE_CATEGORIES,
  RISK_SEVERITY_ORDER,
  RISK_SEVERITY_SECTION,
} from '../format'

const props = defineProps({
  // 当前集群已接入平台实例的 ID 集合（insight_instances.id 域）
  instanceIds: { type: Array, default: () => [] },
  // 实例清单 [{ id, hostname, port, linked }]（ID 域同 instanceIds）
  instances: { type: Array, default: () => [] },
})

const userStore = useUserStore()
const isAdmin = computed(() => userStore.is_superuser === true)

const loading = ref(false)
const tableData = ref([])
const statusFilter = ref(null)
const onlyOpen = ref(false)
const activeCategory = ref(null)

// findings 窗口 30 天（集群页签口径）
const FINDINGS_DAYS = 30

const columns = [
  { title: '有效级别', key: 'severity', width: 110 },
  { title: '实例', key: 'instance', width: 160 },
  { title: '分类', key: 'category', width: 100 },
  { title: '指纹', key: 'fingerprint', width: 120 },
  { title: '重复天数', key: 'repeat_days', width: 90 },
  { title: '处理状态', key: 'status', width: 120 },
  { title: '说明', key: 'detail', ellipsis: true },
  { title: '建议', key: 'advice', ellipsis: true },
]

// 主机名映射（集群实例 id → hostname:port，ID 域同 instanceIds）
const hostnameMap = computed(() => {
  const map = {}
  for (const inst of props.instances) {
    if (!(inst.id > 0)) continue
    map[inst.id] = `${inst.hostname || `#${inst.id}`}${inst.port ? ':' + inst.port : ''}`
  }
  return map
})

// 分类导航：按集群实例 db_type 定制（DB_TYPE_CATEGORIES 映射）+ 数据中
// 实际出现的分类兜底（如映射未覆盖的 general）
const navCategories = computed(() => {
  const dbTypes = [...new Set(tableData.value.map((row) => row.db_type).filter(Boolean))]
  const expected = new Set(dbTypes.flatMap((t) => DB_TYPE_CATEGORIES[t] || []))
  const present = new Set(tableData.value.map((row) => row.category))
  const chips = []
  for (const key of Object.keys(CATEGORY_LABELS)) {
    if (expected.has(key) || present.has(key)) {
      chips.push({ key, label: CATEGORY_LABELS[key] })
    }
  }
  // 数据中出现但映射表未登记的分类兜底展示
  for (const cat of present) {
    if (!CATEGORY_LABELS[cat]) chips.push({ key: cat, label: cat })
  }
  return chips
})

// 状态 + 分类过滤后的行（severity 分组共用）
const filteredRows = computed(() =>
  tableData.value.filter((row) => {
    if (activeCategory.value && row.category !== activeCategory.value) return false
    if (statusFilter.value && (row.status || 'open') !== statusFilter.value) return false
    if (onlyOpen.value && (row.status || 'open') !== 'open') return false
    return true
  }),
)

// 按风险等级排序分组（有效级别 critical → warning → info，组内
// repeat_days 降序，同分按实例/分类/指纹稳定排序）
const severityGroups = computed(() => {
  const groups = []
  for (const severity of RISK_SEVERITY_ORDER) {
    const rows = filteredRows.value
      .filter((row) => row.effective_severity === severity)
      .sort((a, b) => {
        if (b.repeat_days !== a.repeat_days) return b.repeat_days - a.repeat_days
        if (a.instance_id !== b.instance_id) return a.instance_id - b.instance_id
        if (a.category !== b.category) return a.category < b.category ? -1 : 1
        return a.fingerprint < b.fingerprint ? -1 : 1
      })
    if (rows.length) groups.push({ severity, rows })
  }
  return groups
})

const toggleCategory = (key) => {
  activeCategory.value = activeCategory.value === key ? null : key
}

const clearCategory = () => {
  activeCategory.value = null
}

const shortFingerprint = (fp) => (fp ? `${fp.slice(0, 8)}…` : '-')

const rowKey = (record, index) =>
  `${record.instance_id}-${record.category}-${record.fingerprint}-${index}`

async function fetchData() {
  if (!props.instanceIds.length) {
    tableData.value = []
    return
  }
  loading.value = true
  try {
    const res = await GetFindingsApi({
      instance_ids: props.instanceIds.join(','),
      days: FINDINGS_DAYS,
    })
    tableData.value = res?.data || []
  } catch {
    tableData.value = []
  } finally {
    loading.value = false
  }
}

// 管理员行内状态更新（复用 inspection 现有 PUT 端点）
async function handleUpdateStatus(record, status) {
  const res = await UpdateFindingStatusApi({
    instance_id: record.instance_id,
    category: record.category,
    fingerprint: record.fingerprint,
    status,
  }).catch(() => {})
  if (res) {
    message.success('处理状态已更新')
    record.status = status
  }
}

onMounted(() => {
  fetchData()
})
</script>

<style scoped>
.category-nav {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  margin-bottom: 12px;
}

.nav-label {
  color: #64748b;
  font-size: 0.8125rem;
}

.nav-chip {
  cursor: pointer;
}

.toolbar {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-bottom: 12px;
}

.only-open {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  color: #475569;
  font-size: 0.8125rem;
}

.window-hint {
  margin-left: auto;
  color: #94a3b8;
  font-size: 0.75rem;
}

.risk-section {
  margin-bottom: 20px;
}

.section-title {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 8px;
  font-weight: 600;
}

.mono {
  font-family: 'Monaco', 'Menlo', monospace;
}

.ellipsis {
  display: inline-block;
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  vertical-align: bottom;
}
</style>
