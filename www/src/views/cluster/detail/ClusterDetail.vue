<template>
  <div class="gi-page-shell cluster-detail-page">
    <a-card class="cluster-detail-card" title="集群详情" :loading="loading">
      <template #extra>
        <a-button type="link" @click="goBack">← 返回列表</a-button>
      </template>

      <!-- 描述信息 -->
      <a-descriptions bordered :column="3" size="small">
        <a-descriptions-item label="集群名" :span="1">{{ clusterDetail.sg_name }}</a-descriptions-item>
        <a-descriptions-item label="集群描述" :span="2">{{ clusterDetail.cluster_description }}</a-descriptions-item>
        <a-descriptions-item label="产品线">{{ clusterDetail.prod_name }}</a-descriptions-item>
        <a-descriptions-item label="业务负责人">{{ clusterDetail.rd_owner }}</a-descriptions-item>
        <a-descriptions-item label="负责DBA">{{ clusterDetail.dba_user }}</a-descriptions-item>
        <a-descriptions-item label="集群等级">{{ clusterDetail.service_level }}</a-descriptions-item>
        <a-descriptions-item label="环境">
          <a-tag :color="envColorMap[clusterDetail.environment] || 'default'">
            {{ envMap[clusterDetail.environment] || clusterDetail.environment }}
          </a-tag>
        </a-descriptions-item>
        <a-descriptions-item label="中间件">{{ middlewareMap[clusterDetail.middleware] || clusterDetail.middleware }}</a-descriptions-item>
        <a-descriptions-item label="HA类型">{{ haTypeMap[clusterDetail.ha_type] || clusterDetail.ha_type }}</a-descriptions-item>
        <a-descriptions-item label="创建时间">{{ clusterDetail.create_time }}</a-descriptions-item>
        <a-descriptions-item label="集群高峰期">{{ clusterDetail.peak_time }}</a-descriptions-item>
        <a-descriptions-item label="DNS名称">{{ clusterDetail.dns_name }}</a-descriptions-item>
        <a-descriptions-item label="VIP">{{ clusterDetail.vip }}</a-descriptions-item>
      </a-descriptions>

      <!-- Tabs 切换 -->
      <a-tabs v-model:activeKey="activeTab" class="detail-tabs" :style="{ marginTop: '16px' }">
        <a-tab-pane key="instances" tab="实例列表">
          <InstanceList :sg-id="sgId" />
        </a-tab-pane>
        <a-tab-pane key="slowquery" tab="慢查询">
          <InstanceGate
            :loading="instancesLoading"
            :error="instancesError"
            description="无法建立实例与平台实例的映射，慢查询数据暂不可用。"
            @retry="getClusterInstances"
          >
            <ClusterSlowQueryPanel
              v-if="clusterInstanceIds.length"
              :instance-ids="clusterInstanceIds"
              :instances="panelInstances"
            />
            <!-- 集群有实例但均未接入平台实例（insight_instance_id=0） -->
            <a-empty
              v-else-if="clusterInstances.length"
              description="集群实例均未接入平台实例（insight_instances），暂无法查看慢查询数据"
            />
            <a-empty v-else description="该集群暂无实例" />
          </InstanceGate>
        </a-tab-pane>
        <a-tab-pane key="tables-size" tab="库表数据量">
          <TablesSizeTab :sg-id="sgId" />
        </a-tab-pane>
        <a-tab-pane key="topology" tab="高可用拓扑">
          <InstanceGate
            :loading="instancesLoading"
            :error="instancesError"
            description="无法获取集群实例清单，拓扑渲染暂不可用。"
            @retry="getClusterInstances"
          >
            <HATopologyTab
              :sg-id="sgId"
              :instances="clusterInstances"
              :cluster-detail="clusterDetail"
            />
          </InstanceGate>
        </a-tab-pane>
        <a-tab-pane key="status-check" tab="集群状态检测">
          <InstanceGate
            :loading="instancesLoading"
            :error="instancesError"
            description="无法获取集群实例清单，状态检测暂不可用。"
            @retry="getClusterInstances"
          >
            <StatusCheckTab :instances="clusterInstances" />
          </InstanceGate>
        </a-tab-pane>
        <a-tab-pane key="risk-list" tab="巡检风险">
          <InstanceGate
            :loading="instancesLoading"
            :error="instancesError"
            description="无法获取集群实例清单，巡检风险暂不可用。"
            @retry="getClusterInstances"
          >
            <RiskListTab
              v-if="clusterInstanceIds.length"
              :instance-ids="clusterInstanceIds"
              :instances="panelInstances"
            />
            <!-- 集群有实例但均未接入平台实例（insight_instance_id=0） -->
            <a-empty
              v-else-if="clusterInstances.length"
              description="集群实例均未接入平台实例（insight_instances），暂无法查看巡检风险"
            />
            <a-empty v-else description="该集群暂无实例" />
          </InstanceGate>
        </a-tab-pane>
        <a-tab-pane key="inspection-report" tab="巡检报告">
          <InstanceGate
            :loading="instancesLoading"
            :error="instancesError"
            description="无法获取集群实例清单，巡检报告暂不可用。"
            @retry="getClusterInstances"
          >
            <ReportTab v-if="clusterInstanceIds.length" :instance-ids="clusterInstanceIds" />
            <a-empty
              v-else-if="clusterInstances.length"
              description="集群实例均未接入平台实例（insight_instances），暂无法按集群查看巡检报告"
            />
            <a-empty v-else description="该集群暂无实例" />
          </InstanceGate>
        </a-tab-pane>
        <a-tab-pane key="monitor" tab="集群监控">
          <MonitorTab :sg-id="sgId" />
        </a-tab-pane>
        <a-tab-pane key="databases" tab="库表管理">
          <DatabaseList :sg-id="sgId" />
        </a-tab-pane>
        <a-tab-pane key="proxysql" tab="中间件管理">
          <ProxySQLList :sg-id="sgId" />
        </a-tab-pane>
      </a-tabs>
    </a-card>
  </div>
</template>

<script setup>
defineOptions({ name: 'ClusterDetailView' })

import { ref, computed, onMounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { GetClusterDetailApi, GetClusterInstancesApi } from '@/api/cluster'
import InstanceList from './components/InstanceList.vue'
import DatabaseList from './components/DatabaseList.vue'
import ProxySQLList from './components/ProxySQLList.vue'
import ClusterSlowQueryPanel from './components/SlowQueryPanel.vue'
import InstanceGate from './components/InstanceGate.vue'
import TablesSizeTab from './tabs/TablesSizeTab.vue'
import HATopologyTab from './tabs/HATopologyTab.vue'
import StatusCheckTab from './tabs/StatusCheckTab.vue'
import MonitorTab from './tabs/MonitorTab.vue'
import RiskListTab from './tabs/RiskListTab.vue'
import ReportTab from './tabs/ReportTab.vue'

const route = useRoute()
const router = useRouter()

const sgId = ref(parseInt(route.params.sg_id, 10))
const loading = ref(false)
const activeTab = ref('instances')

const clusterDetail = ref({
  sg_name: '',
  cluster_description: '',
  prod_name: '',
  rd_owner: '',
  dba_user: '',
  service_level: '',
  environment: 0,
  middleware: 0,
  ha_type: 0,
  create_time: '',
  peak_time: '',
  dns_name: '',
  vip: '',
})

const envMap = { 0: 'prod', 1: 'rc', 2: 'k8s', 3: 'press' }
const envColorMap = { 0: 'red', 1: 'orange', 2: 'blue', 3: 'purple' }
const haTypeMap = { 0: 'MHA', 1: 'ORC', 2: 'MGR' }
const middlewareMap = { 0: 'ProxySQL', 1: 'Zebra', 2: 'MGW' }

async function getClusterDetail() {
  loading.value = true
  try {
    const res = await GetClusterDetailApi(sgId.value)
    if (res.data && res.data.length > 0) {
      clusterDetail.value = res.data[0]
    }
  } catch {
    // ignore
  } finally {
    loading.value = false
  }
}

// 集群实例清单：慢查询页签的实例过滤范围与下拉数据源
const clusterInstances = ref([])
const instancesLoading = ref(false)
const instancesError = ref(false)

// ID 域归一：后端已按 hostname/ip + port 映射出 insight_instance_id（0=未接入）。
// instanceIds 与 instances 两个 prop 必须同 ID 域（insight_instances.id），
// 否则下拉选中与请求过滤错位；未接入的行保留在 instances 中（id=0、linked=false）
// 供面板标注"未接入"，但不进入 instanceIds。
const clusterInstanceIds = computed(() =>
  clusterInstances.value
    .filter((item) => item.insight_instance_id > 0)
    .map((item) => item.insight_instance_id)
)

// 面板下拉数据源：统一转换到平台实例 ID 域；未接入行 id=0、linked=false，
// 由面板负责禁用/标注，防止选中一个不存在的 instance_id
const panelInstances = computed(() =>
  clusterInstances.value.map((item) => ({
    id: item.insight_instance_id || 0,
    hostname: item.hostname || item.ip,
    port: item.port,
    linked: Boolean(item.insight_instance_id),
  }))
)

async function getClusterInstances() {
  instancesLoading.value = true
  instancesError.value = false
  try {
    const res = await GetClusterInstancesApi(sgId.value)
    clusterInstances.value = res.data || []
  } catch {
    clusterInstances.value = []
    instancesError.value = true
  } finally {
    instancesLoading.value = false
  }
}

function goBack() {
  router.push({ name: 'cluster.list' })
}

onMounted(() => {
  getClusterDetail()
  getClusterInstances()
})
</script>

<style scoped>
.cluster-detail-card {
  border-radius: 12px;
  border: 1px solid var(--ant-colorBorderSecondary, #f0f0f0);
  box-shadow: 0 2px 8px rgb(0 0 0 / 5%);
}

.detail-tabs :deep(.ant-tabs-nav) {
  margin-bottom: 10px;
}
</style>
