<template>
  <div class="report-tab">
    <!-- 工具栏：日期选择（缺省今天）+ 刷新 -->
    <div class="toolbar">
      <a-date-picker v-model:value="selectedDate" :allow-clear="false" @change="fetchReport" />
      <a-button size="small" :loading="loading" @click="fetchReport">刷新</a-button>
      <span v-if="clusterScoped" class="scope-hint">已按本集群实例过滤</span>
      <span v-if="report?.generated_at" class="generated-at">
        生成时间：{{ formatTime(report.generated_at) }}
      </span>
    </div>

    <a-spin :spinning="loading">
      <!-- 无报告空态引导（404 明确文案） -->
      <a-alert
        v-if="missing"
        type="info"
        show-icon
        message="报告尚未生成（每日 04:00 生成）"
        description="巡检报告由定时任务每日凌晨 4 点生成当日汇总；启用巡检（config.inspection.enabled）并等待首轮巡检完成后，次日即可查看报告。"
      />
      <a-empty v-else-if="!loading && !report" description="暂无报告数据" />

      <template v-else-if="scopedReport">
        <!-- 全局 Top 待修复风险（open 状态，severity 降序 + repeat_days 降序） -->
        <div class="section">
          <div class="section-title">
            Top 待修复风险
            <span class="section-sub">仅待处理（open），级别优先、重复天数降序</span>
          </div>
          <a-empty v-if="!scopedReport.global_top_risks.length" description="暂无待修复风险" />
          <a-table
            v-else
            size="small"
            :columns="riskColumns"
            :row-key="riskRowKey"
            :data-source="scopedReport.global_top_risks"
            :pagination="false"
          >
            <template #bodyCell="{ column, record }">
              <template v-if="column.key === 'severity'">
                <SeverityBadge :severity="record.severity" />
              </template>
              <template v-else-if="column.key === 'instance'">
                {{ instanceLabel(record.instance_id) }}
              </template>
              <template v-else-if="column.key === 'category'">
                {{ CATEGORY_LABELS[record.category] || record.category }}
              </template>
              <template v-else-if="column.key === 'repeat_days'">
                {{ record.repeat_days }} 天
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

        <!-- 每实例小节 -->
        <div v-for="inst in scopedReport.instances" :key="inst.instance_id" class="section">
          <div class="section-title">
            {{ instanceLabel(inst.instance_id) }}
            <a-tag color="blue">{{ inst.db_type || '-' }}</a-tag>
            <span v-if="inst.score" class="score-tag">评分 {{ inst.score }}</span>
            <span class="count-tags">
              <a-tag :color="inst.critical_count ? 'red' : 'default'">严重 {{ inst.critical_count }}</a-tag>
              <a-tag :color="inst.warning_count ? 'orange' : 'default'">警告 {{ inst.warning_count }}</a-tag>
              <a-tag>提示 {{ inst.info_count }}</a-tag>
            </span>
          </div>
          <a-empty
            v-if="!inst.top_risks.length"
            description="当日无风险"
          />
          <a-table
            v-else
            size="small"
            :columns="riskColumns"
            :row-key="riskRowKey"
            :data-source="inst.top_risks"
            :pagination="false"
          >
            <template #bodyCell="{ column, record }">
              <template v-if="column.key === 'severity'">
                <SeverityBadge :severity="record.severity" />
              </template>
              <template v-else-if="column.key === 'instance'">
                {{ instanceLabel(record.instance_id) }}
              </template>
              <template v-else-if="column.key === 'category'">
                {{ CATEGORY_LABELS[record.category] || record.category }}
              </template>
              <template v-else-if="column.key === 'repeat_days'">
                {{ record.repeat_days }} 天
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
      </template>
    </a-spin>
  </div>
</template>

<script setup>
defineOptions({ name: 'ClusterReportTab' })

import { computed, onMounted, ref } from 'vue'
import dayjs from 'dayjs'
import { GetInspectionReportApi } from '@/api/inspection'
import SeverityBadge from '@/views/inspection/components/SeverityBadge.vue'
import { formatTime } from '@/views/inspection/format'
import { CATEGORY_LABELS } from '../format'

const props = defineProps({
  // 当前集群已接入平台实例的 ID 集合（报告按实例小节过滤展示）
  instanceIds: { type: Array, default: () => [] },
})

const loading = ref(false)
const missing = ref(false)
const report = ref(null)
const selectedDate = ref(dayjs())

const riskColumns = [
  { title: '级别', key: 'severity', width: 100 },
  { title: '实例', key: 'instance', width: 150 },
  { title: '分类', key: 'category', width: 100 },
  { title: '重复天数', key: 'repeat_days', width: 90 },
  { title: '说明', key: 'detail', ellipsis: true },
  { title: '建议', key: 'advice', ellipsis: true },
]

const clusterScoped = computed(() => Boolean(props.instanceIds.length))

// 集群口径过滤：按 instanceIds 过滤实例小节与全局 Top 风险
const scopedReport = computed(() => {
  if (!report.value) return null
  if (!props.instanceIds.length) return report.value
  const ids = new Set(props.instanceIds)
  return {
    ...report.value,
    instances: (report.value.instances || []).filter((inst) => ids.has(inst.instance_id)),
    global_top_risks: (report.value.global_top_risks || []).filter(
      (risk) => ids.has(risk.instance_id),
    ),
  }
})

// 实例标签：报告实例小节带 hostname；全局风险行回退实例 ID
const hostnameById = computed(() => {
  const map = {}
  for (const inst of scopedReport.value?.instances || []) {
    map[inst.instance_id] = `${inst.hostname || `#${inst.instance_id}`}`
  }
  return map
})

const instanceLabel = (instanceID) =>
  hostnameById.value[instanceID] || (instanceID ? `#${instanceID}` : '-')

const riskRowKey = (record, index) => `${record.instance_id}-${record.fingerprint}-${index}`

async function fetchReport() {
  loading.value = true
  missing.value = false
  report.value = null
  try {
    const res = await GetInspectionReportApi({ date: selectedDate.value.format('YYYY-MM-DD') })
    report.value = res?.data || null
    if (!report.value) missing.value = true
  } catch (err) {
    // 404 = 报告尚未生成（后端明确文案），渲染空态引导而非报错。
    // reject 链路：拦截器 reject axios response（.status）→ get() 降为
    // response body（.code=404），两处都兼容判断。
    if (Number(err?.status) === 404 || Number(err?.code) === 404) {
      missing.value = true
    } else {
      missing.value = false
    }
  } finally {
    loading.value = false
  }
}

onMounted(() => {
  fetchReport()
})
</script>

<style scoped>
.toolbar {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-bottom: 12px;
}

.scope-hint {
  color: #64748b;
  font-size: 0.8125rem;
}

.generated-at {
  margin-left: auto;
  color: #94a3b8;
  font-size: 0.75rem;
}

.section {
  margin-bottom: 20px;
}

.section-title {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  margin-bottom: 8px;
  font-weight: 600;
}

.section-sub {
  color: #64748b;
  font-weight: 400;
  font-size: 0.8125rem;
}

.score-tag {
  color: #1677ff;
  font-weight: 400;
  font-size: 0.8125rem;
}

.count-tags {
  display: inline-flex;
  gap: 4px;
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
