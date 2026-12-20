<template>
  <div class="status-check-tab">
    <!-- 未接入平台实例的集群实例：状态检测/巡检不可用，统一标注 -->
    <a-alert
      v-if="unlinkedInstances.length"
      class="unlinked-alert"
      type="warning"
      show-icon
      :message="unlinkedMessage"
    />

    <div v-if="linkedInstances.length" class="toolbar-actions">
      <span v-if="runAllProgress" class="progress-text">{{ runAllProgress }}</span>
      <a-button
        type="primary"
        size="small"
        :loading="runAllLoading"
        :disabled="runAllLoading"
        @click="handleRunAll"
      >
        全部巡检
      </a-button>
      <a-button size="small" :loading="loading" @click="refreshAll">刷新</a-button>
    </div>

    <a-spin :spinning="loading">
      <a-empty
        v-if="!loading && !linkedInstances.length"
        :description="instances.length ? '集群实例均未接入平台实例（insight_instances），状态检测不可用' : '该集群暂无实例'"
      />

      <div v-else class="instance-cards">
        <div v-for="card in cards" :key="card.insightId" class="instance-card">
          <div class="card-header">
            <span class="card-title">{{ card.hostname }}:{{ card.port }}</span>
            <a-tag :color="card.role === 1 ? 'blue' : 'green'">{{ card.role === 1 ? '主库' : '从库' }}</a-tag>
          </div>

          <!-- 最近巡检结果 -->
          <div class="card-body">
            <template v-if="card.resultError">
              <span class="result-error">最近巡检结果加载失败</span>
            </template>
            <template v-else-if="card.result">
              <div class="result-line">
                <span class="result-label">最近巡检</span>
                <a-tag :color="RESULT_STATUS_COLOR[card.result.status] || 'default'">
                  {{ RESULT_STATUS_LABEL[card.result.status] || card.result.status }}
                </a-tag>
                <span class="result-score">得分 {{ card.result.score ?? '-' }}</span>
              </div>
              <div class="result-line muted">
                {{ formatTime(card.result.finished_at || card.result.started_at) }}
                · 累计 {{ card.runCount }} 次巡检
              </div>
            </template>
            <template v-else>
              <span class="muted">暂无巡检记录</span>
            </template>

            <!-- findings 摘要 -->
            <div class="finding-line">
              <span class="result-label">风险发现</span>
              <a-tag v-if="card.criticalCount" color="red">严重 {{ card.criticalCount }}</a-tag>
              <a-tag v-if="card.warningCount" color="orange">警告 {{ card.warningCount }}</a-tag>
              <a-tag v-if="!card.findingsError && !card.criticalCount && !card.warningCount" color="green">
                无风险
              </a-tag>
              <a-tag v-if="card.findingsError" color="default">加载失败</a-tag>
            </div>
          </div>

          <div class="card-footer">
            <a-button
              size="small"
              type="primary"
              ghost
              :loading="card.running"
              :disabled="runAllLoading"
              @click="handleRunOne(card)"
            >
              巡检
            </a-button>
          </div>
        </div>
      </div>
    </a-spin>
  </div>
</template>

<script setup>
defineOptions({ name: 'StatusCheckTab' })

import { computed, onMounted, reactive, ref } from 'vue'
import { message } from 'ant-design-vue'
import dayjs from 'dayjs'
import { RunInspectionApi, GetInspectionResultsApi, GetFindingsApi } from '@/api/inspection'

const props = defineProps({
  // 集群实例清单（父组件已拉取的 clusterInstances 原始行，
  // insight_instance_id>0 才可巡检）
  instances: {
    type: Array,
    default: () => [],
  },
})

const RESULT_STATUS_LABEL = {
  completed: '完成',
  partial: '部分完成',
  failed: '失败',
}
const RESULT_STATUS_COLOR = {
  completed: 'green',
  partial: 'orange',
  failed: 'red',
}

const loading = ref(false)
const runAllLoading = ref(false)
const runAllProgress = ref('')

// 卡片状态：insightId → { result, runCount, criticalCount, warningCount, ... }
const cardState = reactive({})

const linkedInstances = computed(() =>
  props.instances.filter((item) => item.insight_instance_id > 0),
)
const unlinkedInstances = computed(() =>
  props.instances.filter((item) => !(item.insight_instance_id > 0)),
)

const unlinkedMessage = computed(() => {
  const names = unlinkedInstances.value
    .map((item) => `${item.hostname || item.ip || `#${item.id}`}:${item.port}`)
    .join('、')
  return `集群实例 ${names} 未接入平台实例（insight_instances），状态检测不覆盖这些实例`
})

const cards = computed(() =>
  linkedInstances.value.map((item) => {
    const insightId = item.insight_instance_id
    const state = cardState[insightId] || {}
    return {
      insightId,
      hostname: item.hostname || item.ip,
      port: item.port,
      role: item.role,
      result: state.result || null,
      runCount: state.runCount || 0,
      criticalCount: state.criticalCount || 0,
      warningCount: state.warningCount || 0,
      resultError: Boolean(state.resultError),
      findingsError: Boolean(state.findingsError),
      running: Boolean(state.running),
    }
  }),
)

function ensureState(insightId) {
  if (!cardState[insightId]) {
    cardState[insightId] = {
      result: null,
      runCount: 0,
      criticalCount: 0,
      warningCount: 0,
      resultError: false,
      findingsError: false,
      running: false,
    }
  }
  return cardState[insightId]
}

const formatTime = (t) => (t ? dayjs(t).format('YYYY-MM-DD HH:mm:ss') : '-')

// 拉取单实例：最近一次巡检结果摘要 + findings 计数
async function fetchCard(card) {
  const state = ensureState(card.insight_instance_id)
  state.resultError = false
  state.findingsError = false

  // results 响应契约：data=结果摘要数组，total 在响应顶层（PaginationResponse）
  const resultsRes = await GetInspectionResultsApi({
    instance_id: card.insight_instance_id,
    page: 1,
    page_size: 1,
  }).catch(() => {})
  if (resultsRes && (Array.isArray(resultsRes.data) || Array.isArray(resultsRes?.data?.items))) {
    const items = Array.isArray(resultsRes.data) ? resultsRes.data : resultsRes.data.items
    state.runCount = Number(resultsRes.total) || 0
    state.result = items[0] || null
  } else {
    state.resultError = true
    state.result = null
    state.runCount = 0
  }

  // findings 响应契约：data=FindingRow 数组
  const findingsRes = await GetFindingsApi({ instance_id: card.insight_instance_id }).catch(() => {})
  if (Array.isArray(findingsRes?.data)) {
    state.criticalCount = findingsRes.data.filter((f) => f.effective_severity === 'critical').length
    state.warningCount = findingsRes.data.filter((f) => f.effective_severity === 'warning').length
  } else {
    state.findingsError = true
    state.criticalCount = 0
    state.warningCount = 0
  }
}

async function fetchAll() {
  loading.value = true
  try {
    await Promise.all(linkedInstances.value.map((card) => fetchCard(card)))
  } finally {
    loading.value = false
  }
}

function refreshAll() {
  fetchAll()
}

// 触发单实例巡检：成功后刷新该实例卡片；409/429 给专门文案
async function handleRunOne(card) {
  const state = ensureState(card.insightId)
  state.running = true
  try {
    const res = await RunInspectionApi({ instance_id: card.insightId })
    const body = res?.data
    if (body?.code && body.code !== '0000') {
      message.error(body.message || '巡检触发失败')
      return
    }
    const data = body?.data || {}
    message.success(`${card.hostname}:${card.port} 巡检完成：得分 ${data.score ?? '-'}（共 ${data.rule_count ?? 0} 项检查）`)
    await fetchCard({ insight_instance_id: card.insightId })
  } catch (error) {
    const status = error?.response?.status
    if (status === 409) {
      message.warning(`${card.hostname}:${card.port} 巡检正在运行中，请稍候`)
    } else if (status === 429) {
      message.warning(`${card.hostname}:${card.port} 触发过于频繁，请稍后再试`)
    } else {
      message.error(error?.response?.data?.message || `${card.hostname}:${card.port} 巡检触发失败`)
    }
  } finally {
    state.running = false
  }
}

// 全部巡检：逐实例串行触发，中途失败不阻断后续实例，进度实时提示
async function handleRunAll() {
  const list = cards.value
  if (!list.length) return
  runAllLoading.value = true
  let okCount = 0
  let skipCount = 0
  let failCount = 0
  try {
    for (let i = 0; i < list.length; i++) {
      const card = list[i]
      runAllProgress.value = `巡检进度 ${i + 1}/${list.length}：${card.hostname}:${card.port} 执行中…`
      const state = ensureState(card.insightId)
      state.running = true
      try {
        const res = await RunInspectionApi({ instance_id: card.insightId })
        const body = res?.data
        if (body?.code && body.code !== '0000') {
          failCount++
        } else {
          okCount++
          await fetchCard({ insight_instance_id: card.insightId })
        }
      } catch (error) {
        const status = error?.response?.status
        if (status === 409 || status === 429) {
          skipCount++
        } else {
          failCount++
        }
      } finally {
        state.running = false
      }
    }
    const parts = [`完成 ${okCount}`, `跳过 ${skipCount}`, `失败 ${failCount}`]
    runAllProgress.value = `全部巡检结束：${parts.join('，')}`
    message.success(`全部巡检结束：完成 ${okCount}，跳过 ${skipCount}，失败 ${failCount}`)
  } finally {
    runAllLoading.value = false
    // 保留结束进度文案，5 秒后清除
    setTimeout(() => {
      runAllProgress.value = ''
    }, 5000)
  }
}

onMounted(() => {
  fetchAll()
})
</script>

<style scoped>
.unlinked-alert {
  margin-bottom: 12px;
}

.toolbar-actions {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-bottom: 12px;
}

.progress-text {
  color: #64748b;
  font-size: 0.8125rem;
}

.instance-cards {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(320px, 1fr));
  gap: 12px;
}

.instance-card {
  padding: 12px 16px;
  border: 1px solid var(--ant-colorBorderSecondary, #f0f0f0);
  border-radius: 8px;
  background: #fff;
}

.card-header {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 10px;
}

.card-title {
  font-weight: 600;
}

.card-body {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.result-line {
  display: flex;
  align-items: center;
  gap: 8px;
}

.result-line.muted {
  color: #94a3b8;
  font-size: 0.75rem;
}

.result-label {
  color: #64748b;
  font-size: 0.8125rem;
  width: 60px;
  flex-shrink: 0;
}

.result-score {
  font-weight: 500;
}

.result-error {
  color: #dc2626;
  font-size: 0.8125rem;
}

.finding-line {
  display: flex;
  align-items: center;
  gap: 8px;
}

.muted {
  color: #94a3b8;
  font-size: 0.8125rem;
}

.card-footer {
  margin-top: 10px;
  text-align: right;
}
</style>
