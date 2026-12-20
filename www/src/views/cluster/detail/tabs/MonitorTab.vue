<template>
  <div class="monitor-tab">
    <a-spin :spinning="loading">
      <!-- 加载失败 -->
      <a-alert
        v-if="error"
        type="error"
        show-icon
        message="监控地址加载失败"
        :description="error"
      />

      <!-- 未配置 Grafana（grafana_url 为空串） -->
      <a-empty
        v-else-if="!loading && !grafanaUrl"
        description="未配置监控地址（config.monitor.grafana_base_url 为空），请联系管理员配置"
      />

      <template v-else-if="grafanaUrl">
        <div class="monitor-toolbar">
          <span class="monitor-url" :title="grafanaUrl">{{ grafanaUrl }}</span>
          <a-button type="link" @click="openInNewTab">在新窗口打开</a-button>
          <a-button size="small" @click="fetchMonitor">刷新</a-button>
        </div>
        <div class="iframe-wrap">
          <iframe
            :src="grafanaUrl"
            class="grafana-frame"
            frameborder="0"
            allowfullscreen
            referrerpolicy="no-referrer"
          ></iframe>
        </div>
      </template>
    </a-spin>
  </div>
</template>

<script setup>
defineOptions({ name: 'MonitorTab' })

import { onMounted, ref } from 'vue'
import { GetClusterMonitorApi } from '@/api/cluster'

const props = defineProps({
  sgId: { type: Number, required: true },
})

const loading = ref(false)
const error = ref('')
const grafanaUrl = ref('')

async function fetchMonitor() {
  loading.value = true
  error.value = ''
  try {
    const res = await GetClusterMonitorApi(props.sgId)
    grafanaUrl.value = res?.data?.grafana_url || ''
  } catch (err) {
    grafanaUrl.value = ''
    error.value = err?.data?.message || err?.message || '请求失败，请稍后重试'
  } finally {
    loading.value = false
  }
}

function openInNewTab() {
  window.open(grafanaUrl.value, '_blank', 'noopener')
}

onMounted(() => {
  fetchMonitor()
})
</script>

<style scoped>
.monitor-toolbar {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 10px;
}

.monitor-url {
  color: #64748b;
  font-size: 0.8125rem;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.iframe-wrap {
  border: 1px solid var(--ant-colorBorderSecondary, #f0f0f0);
  border-radius: 8px;
  overflow: hidden;
}

.grafana-frame {
  display: block;
  width: 100%;
  height: 600px;
}
</style>
