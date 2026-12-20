<template>
  <div class="ha-topology-tab">
    <a-spin :spinning="loading">
      <a-empty v-if="!loading && !hasTopology" description="该集群暂无实例，无法渲染拓扑" />

      <template v-else>
        <!-- 集群元信息 -->
        <div class="meta-line">
          <a-tag>{{ middlewareLabel }}</a-tag>
          <a-tag color="blue">{{ haTypeLabel }}</a-tag>
          <span v-if="dnsName" class="meta-item">DNS：{{ dnsName }}</span>
          <span v-if="vip" class="meta-item">VIP：{{ vip }}</span>
        </div>

        <!-- 第 1 层：中间件（无 ProxySQL 时隐藏该层） -->
        <div v-if="proxyList.length" class="topo-layer">
          <div class="layer-label">中间件层</div>
          <div class="layer-nodes">
            <div v-for="proxy in proxyList" :key="proxy.hostname" class="topo-node node-proxy">
              <div class="node-title">{{ proxy.hostname }}</div>
              <div class="node-desc">应用端口 {{ proxy.app_port }} / 管理端口 {{ proxy.admin_port }}</div>
              <div class="node-desc">权重 {{ proxy.proxy_weight }}</div>
            </div>
          </div>
        </div>

        <!-- 层间连接线（仅中间件层存在时渲染，避免悬空线） -->
        <div v-if="proxyList.length" class="layer-connector"></div>

        <!-- 第 2 层：主库 -->
        <div class="topo-layer">
          <div class="layer-label">主库</div>
          <div class="layer-nodes">
            <div
              v-for="inst in masterInstances"
              :key="inst.id"
              class="topo-node node-master"
              :title="`点击复制 ${inst.hostname || inst.ip}`"
              @click="copyText(inst.hostname || inst.ip)"
            >
              <div class="node-title">
                {{ inst.hostname || inst.ip }}:{{ inst.port }}
                <a-badge :status="inst.status === 1 ? 'success' : 'default'" />
              </div>
              <div class="node-desc">{{ inst.mysql_version || '版本未知' }} · {{ inst.purpose || '未标注用途' }}</div>
            </div>
            <a-empty v-if="!masterInstances.length" description="无主库实例" />
          </div>
        </div>

        <!-- 层间连接线 -->
        <div v-if="slaveInstances.length" class="layer-connector"></div>

        <!-- 第 3 层：从库 -->
        <div v-if="slaveInstances.length" class="topo-layer">
          <div class="layer-label">从库（{{ slaveInstances.length }}）</div>
          <div class="layer-nodes">
            <div
              v-for="inst in slaveInstances"
              :key="inst.id"
              class="topo-node node-slave"
              :title="`点击复制 ${inst.hostname || inst.ip}`"
              @click="copyText(inst.hostname || inst.ip)"
            >
              <div class="node-title">
                {{ inst.hostname || inst.ip }}:{{ inst.port }}
                <a-badge :status="inst.status === 1 ? 'success' : 'default'" />
              </div>
              <div class="node-desc">{{ inst.mysql_version || '版本未知' }} · {{ inst.purpose || '未标注用途' }}</div>
            </div>
          </div>
        </div>
      </template>
    </a-spin>
  </div>
</template>

<script setup>
defineOptions({ name: 'HATopologyTab' })

import { computed, onMounted, ref } from 'vue'
import { GetClusterProxyListApi } from '@/api/cluster'
import { copyText } from '../format'

const props = defineProps({
  sgId: { type: Number, required: true },
  // 集群实例清单（父组件已拉取的 clusterInstances 原始行）
  instances: {
    type: Array,
    default: () => [],
  },
  // 集群详情（middleware/ha_type/dns_name/vip 标签展示）
  clusterDetail: {
    type: Object,
    default: () => ({}),
  },
})

const MIDDLEWARE_MAP = { 0: 'ProxySQL', 1: 'Zebra', 2: 'MGW' }
const HA_TYPE_MAP = { 0: 'MHA', 1: 'ORC', 2: 'MGR' }

const loading = ref(false)
const proxyList = ref([])

const middlewareLabel = computed(
  () => MIDDLEWARE_MAP[props.clusterDetail.middleware] || props.clusterDetail.middleware || '未知',
)
const haTypeLabel = computed(
  () => HA_TYPE_MAP[props.clusterDetail.ha_type] || props.clusterDetail.ha_type || '未知',
)
const dnsName = computed(() => props.clusterDetail.dns_name || '')
const vip = computed(() => props.clusterDetail.vip || '')

// role=1 主库，其余从库（与实例列表页签的角色口径一致）
const masterInstances = computed(() => props.instances.filter((item) => item.role === 1))
const slaveInstances = computed(() => props.instances.filter((item) => item.role !== 1))

const hasTopology = computed(() => props.instances.length > 0)

async function getProxyList() {
  loading.value = true
  try {
    const res = await GetClusterProxyListApi(props.sgId)
    proxyList.value = res.data || []
  } catch {
    proxyList.value = []
  } finally {
    loading.value = false
  }
}

onMounted(() => {
  getProxyList()
})
</script>

<style scoped>
.meta-line {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 20px;
}

.meta-item {
  color: #64748b;
  font-size: 0.8125rem;
}

.topo-layer {
  margin-bottom: 4px;
}

.layer-label {
  display: inline-block;
  padding: 2px 10px;
  margin-bottom: 8px;
  background: #f1f5f9;
  border-radius: 9999px;
  color: #475569;
  font-size: 0.75rem;
}

.layer-nodes {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
}

.topo-node {
  min-width: 200px;
  padding: 10px 14px;
  border: 1px solid #e2e8f0;
  border-radius: 8px;
  background: #fff;
  cursor: default;
}

.topo-node.node-master {
  cursor: pointer;
  border-color: #91caff;
  background: #e6f4ff;
}

.topo-node.node-slave {
  cursor: pointer;
  border-color: #b7eb8f;
  background: #f6ffed;
}

.topo-node.node-proxy {
  border-color: #d9d9d9;
  background: #fafafa;
}

.node-title {
  font-weight: 600;
  display: flex;
  align-items: center;
  gap: 6px;
}

.node-desc {
  margin-top: 4px;
  color: #64748b;
  font-size: 0.75rem;
}

/* 层间垂直连接线（示意，不做图形化） */
.layer-connector {
  width: 2px;
  height: 20px;
  margin: 0 0 12px 48px;
  background: #cbd5e1;
}
</style>
