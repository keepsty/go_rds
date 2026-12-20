<template>
  <a-spin v-if="loading" />
  <div v-else-if="error" class="instances-error">
    <a-alert type="error" show-icon :message="message" :description="description" />
    <a-button type="primary" @click="emit('retry')">重试</a-button>
  </div>
  <!-- 加载成功：渲染依赖集群实例清单的页签内容 -->
  <slot v-else></slot>
</template>

<script setup>
defineOptions({ name: 'InstanceGate' })

// 集群实例清单加载门控（慢查询/高可用拓扑/集群状态检测三个页签共用）：
// loading → spin；失败 → 错误提示 + 重试；成功 → 默认插槽
defineProps({
  loading: {
    type: Boolean,
    default: false,
  },
  error: {
    type: Boolean,
    default: false,
  },
  message: {
    type: String,
    default: '集群实例加载失败',
  },
  description: {
    type: String,
    default: '',
  },
})

const emit = defineEmits(['retry'])
</script>

<style scoped>
.instances-error {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 12px;
}
</style>
