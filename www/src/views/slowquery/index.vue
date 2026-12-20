<template>
  <div class="gi-page-shell slowquery-page">
    <a-result
      status="info"
      title="慢查询分析已迁移至集群详情"
      sub-title="慢查询视图已按集群维度整合，请从集群详情页的「慢查询」页签查看对应集群的慢查询数据。"
    >
      <template #extra>
        <a-button type="primary" @click="goClusterList">前往集群列表</a-button>
      </template>
    </a-result>
  </div>
</template>

<script setup>
defineOptions({ name: 'SlowQueryView' })

import { useRouter } from 'vue-router'

const router = useRouter()

// 独立慢查询菜单已下线（路由保留兼容旧链接），
// 慢查询视图按集群实例过滤，需从集群详情页进入以获取实例上下文
const goClusterList = () => {
  router.push({ name: 'cluster.list' })
}
</script>
