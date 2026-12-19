<template>
  <div class="gi-page-shell slowquery-page">
    <a-tabs v-model:active-key="activeTab" class="slowquery-tabs">
      <!-- 明细查询（默认） -->
      <a-tab-pane key="detail" tab="明细查询">
        <DetailQuery :preset="detailPreset" />
      </a-tab-pane>

      <!-- Digest 排行 -->
      <a-tab-pane key="digest" tab="Digest 排行">
        <DigestRank @view-detail="handleViewDetail" />
      </a-tab-pane>

      <!-- 趋势分析 -->
      <a-tab-pane key="trend" tab="趋势分析">
        <TrendAnalysis />
      </a-tab-pane>

      <!-- 采集状态 -->
      <a-tab-pane key="collect" tab="采集状态">
        <CollectStatus />
      </a-tab-pane>

      <!-- Redis 慢查询（阶段 D 链路保留） -->
      <a-tab-pane key="redis" tab="Redis 慢查询">
        <RedisLegacy />
      </a-tab-pane>
    </a-tabs>
  </div>
</template>

<script setup>
import { ref } from 'vue'
import CollectStatus from './tabs/CollectStatus.vue'
import DetailQuery from './tabs/DetailQuery.vue'
import DigestRank from './tabs/DigestRank.vue'
import RedisLegacy from './tabs/RedisLegacy.vue'
import TrendAnalysis from './tabs/TrendAnalysis.vue'

defineOptions({ name: 'SlowQueryView' })

const activeTab = ref('detail')

// Digest 排行 -> 明细查询 的跳转预填
const detailPreset = ref(null)

const handleViewDetail = (payload) => {
  detailPreset.value = { ...payload, ts: Date.now() }
  activeTab.value = 'detail'
}
</script>

<style scoped>
.slowquery-tabs {
  height: 100%;
}

.slowquery-tabs :deep(.ant-tabs-content) {
  height: 100%;
}
</style>
