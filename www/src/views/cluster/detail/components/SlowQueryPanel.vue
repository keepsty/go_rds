<template>
  <div class="slow-query-panel">
    <!-- 未接入平台实例的集群实例：单独标注，不进入子组件下拉数据源 -->
    <a-alert
      v-if="unlinkedInstances.length"
      class="unlinked-alert"
      type="warning"
      show-icon
      :message="unlinkedMessage"
    />
    <template v-if="instanceIds && instanceIds.length">
      <a-tabs v-model:active-key="activeTab" class="slowquery-tabs">
        <!-- 明细查询（默认） -->
        <a-tab-pane key="detail" tab="明细查询">
          <DetailQuery :preset="detailPreset" :instance-ids="instanceIds" :instances="linkedInstances" />
        </a-tab-pane>

        <!-- Digest 排行 -->
        <a-tab-pane key="digest" tab="Digest 排行">
          <DigestRank :instance-ids="instanceIds" :instances="linkedInstances" @view-detail="handleViewDetail" />
        </a-tab-pane>

        <!-- 趋势分析 -->
        <a-tab-pane key="trend" tab="趋势分析">
          <TrendAnalysis :instance-ids="instanceIds" :instances="linkedInstances" />
        </a-tab-pane>

        <!-- 采集状态 -->
        <a-tab-pane key="collect" tab="采集状态">
          <CollectStatus :instance-ids="instanceIds" :instances="linkedInstances" />
        </a-tab-pane>
      </a-tabs>
    </template>

    <!-- 集群暂无（已接入的）实例时无法按实例过滤，给出明确提示 -->
    <a-empty v-else description="该集群暂无实例，无法查看慢查询数据" />
  </div>
</template>

<script setup>
defineOptions({ name: 'ClusterSlowQueryPanel' })

import { computed, ref } from 'vue'
import CollectStatus from '@/views/slowquery/tabs/CollectStatus.vue'
import DetailQuery from '@/views/slowquery/tabs/DetailQuery.vue'
import DigestRank from '@/views/slowquery/tabs/DigestRank.vue'
import TrendAnalysis from '@/views/slowquery/tabs/TrendAnalysis.vue'

const props = defineProps({
  // 当前集群的实例 ID 集合（insight_instances.id 域，全部 v2 请求携带 instance_ids）
  instanceIds: {
    type: Array,
    default: () => [],
  },
  // 当前集群的实例清单 [{ id, hostname, port, linked }]，同一 ID 域；
  // linked=false 表示未接入平台实例（id=0），不进入子组件下拉数据源
  instances: {
    type: Array,
    default: () => [],
  },
})

// 下拉数据源仅保留已接入平台实例的行（id>0），保证与 instance_ids 同 ID 域；
// 未接入的行在面板顶部统一标注
const linkedInstances = computed(() => props.instances.filter((item) => item.id > 0))
const unlinkedInstances = computed(() => props.instances.filter((item) => !(item.id > 0)))

const unlinkedMessage = computed(() => {
  const names = unlinkedInstances.value
    .map((item) => `${item.hostname || `#${item.id}`}${item.port ? `:${item.port}` : ''}`)
    .join('、')
  return `集群实例 ${names} 未接入平台实例（insight_instances），慢查询数据不覆盖这些实例`
})

const activeTab = ref('detail')

// Digest 排行 -> 明细查询 的跳转预填
const detailPreset = ref(null)

const handleViewDetail = (payload) => {
  detailPreset.value = { ...payload, ts: Date.now() }
  activeTab.value = 'detail'
}

</script>

<style scoped>
.unlinked-alert {
  margin-bottom: 12px;
}

.slowquery-tabs {
  height: 100%;
}

.slowquery-tabs :deep(.ant-tabs-content) {
  height: 100%;
}
</style>
