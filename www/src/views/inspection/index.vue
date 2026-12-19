<template>
  <div class="gi-page-shell inspection-page">
    <a-tabs v-model:active-key="activeTab" class="inspection-tabs">
      <!-- 巡检结果（默认） -->
      <a-tab-pane key="results" tab="巡检结果">
        <ResultsTab />
      </a-tab-pane>

      <!-- 风险治理 -->
      <a-tab-pane key="governance" tab="风险治理">
        <GovernanceTab />
      </a-tab-pane>

      <!-- 告警 -->
      <a-tab-pane key="alerts" tab="告警">
        <AlertsTab />
      </a-tab-pane>
    </a-tabs>
  </div>
</template>

<script setup>
import { ref } from 'vue'
import AlertsTab from './tabs/AlertsTab.vue'
import GovernanceTab from './tabs/GovernanceTab.vue'
import ResultsTab from './tabs/ResultsTab.vue'

defineOptions({ name: 'InspectionView' })

const activeTab = ref('results')
</script>

<style scoped>
.inspection-tabs {
  height: 100%;
}

.inspection-tabs :deep(.ant-tabs-content) {
  height: 100%;
}
</style>
