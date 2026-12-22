<template>
  <div class="gi-page-shell cluster-list-page">
    <a-card class="cluster-list-card" title="集群列表">
      <div class="gi-page-toolbar toolbar">
        <div class="toolbar-left">
          <a-button type="primary" @click="handleCreate">创建集群</a-button>
        </div>
        <a-input-search
          v-model:value="queryInfo.query"
          placeholder="请输入集群名称搜索"
          allowClear
          class="toolbar-search"
          @search="getClusterList"
        />
      </div>

      <div class="table-wrapper">
        <a-table
          size="middle"
          :columns="columns"
          :row-key="(record) => record.id"
          :data-source="clusterList"
          :pagination="pagination"
          :loading="loading"
          @change="handleTableChange"
          :scroll="{ x: 1000 }"
        >
          <template #bodyCell="{ column, record }">
            <template v-if="column.key === 'name'">
              <router-link class="name-link" :to="{ name: 'cluster.detail', params: { sg_id: record.id } }">
                {{ record.name }}
              </router-link>
            </template>
            <template v-if="column.key === 'environment'">
              <a-tag :color="envColorMap[record.environment] || 'default'">
                {{ envMap[record.environment] || record.environment }}
              </a-tag>
            </template>
            <template v-if="column.key === 'ha_type'">
              {{ haTypeMap[record.ha_type] || record.ha_type }}
            </template>
            <template v-if="column.key === 'middleware'">
              {{ middlewareMap[record.middleware] || record.middleware }}
            </template>
            <template v-if="column.key === 'action'">
              <a-button type="link" size="small" @click="handleEdit(record)">
                编辑
              </a-button>
              <a-popconfirm title="确定删除该集群吗？" @confirm="handleDelete(record.id)" ok-text="确定" cancel-text="取消">
                <a-button type="link" size="small" danger>删除</a-button>
              </a-popconfirm>
            </template>
          </template>
        </a-table>
      </div>
    </a-card>

    <!-- 创建/编辑弹窗 -->
    <a-modal
      v-model:open="modalVisible"
      :title="isEdit ? '编辑集群' : '创建集群'"
      :confirm-loading="modalLoading"
      @ok="handleModalOk"
      @cancel="handleModalCancel"
      ok-text="确定"
      cancel-text="取消"
      width="700px"
    >
      <a-form ref="formRef" :model="formData" :rules="formRules" layout="vertical">
        <a-row :gutter="16">
          <a-col :span="12">
            <a-form-item label="集群名称" name="name">
              <a-input v-model:value="formData.name" placeholder="请输入集群名称" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="产品线" name="prod_id">
              <a-select v-model:value="formData.prod_id" placeholder="请选择产品线">
                <a-select-option :value="1">电商平台</a-select-option>
                <a-select-option :value="2">支付系统</a-select-option>
                <a-select-option :value="3">数据平台</a-select-option>
              </a-select>
            </a-form-item>
          </a-col>
        </a-row>
        <a-row :gutter="16">
          <a-col :span="12">
            <a-form-item label="负责DBA" name="dba_user">
              <a-input v-model:value="formData.dba_user" placeholder="请输入负责人" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="业务负责人" name="rd_owner">
              <a-input v-model:value="formData.rd_owner" placeholder="请输入业务负责人" />
            </a-form-item>
          </a-col>
        </a-row>
        <a-row :gutter="16">
          <a-col :span="8">
            <a-form-item label="环境" name="environment">
              <a-select v-model:value="formData.environment">
                <a-select-option :value="0">prod</a-select-option>
                <a-select-option :value="1">rc</a-select-option>
                <a-select-option :value="2">k8s</a-select-option>
                <a-select-option :value="3">press</a-select-option>
              </a-select>
            </a-form-item>
          </a-col>
          <a-col :span="8">
            <a-form-item label="HA类型" name="ha_type">
              <a-select v-model:value="formData.ha_type">
                <a-select-option :value="0">MHA</a-select-option>
                <a-select-option :value="1">ORC</a-select-option>
                <a-select-option :value="2">MGR</a-select-option>
              </a-select>
            </a-form-item>
          </a-col>
          <a-col :span="8">
            <a-form-item label="中间件" name="middleware">
              <a-select v-model:value="formData.middleware">
                <a-select-option :value="0">ProxySQL</a-select-option>
                <a-select-option :value="1">Zebra</a-select-option>
                <a-select-option :value="2">MGW</a-select-option>
              </a-select>
            </a-form-item>
          </a-col>
        </a-row>
        <a-row :gutter="16">
          <a-col :span="12">
            <a-form-item label="DNS名称" name="dns_name">
              <a-input v-model:value="formData.dns_name" placeholder="例如: core.xxx.com" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="VIP地址" name="vip">
              <a-input v-model:value="formData.vip" placeholder="例如: 10.0.1.100" />
            </a-form-item>
          </a-col>
        </a-row>
        <a-row :gutter="16">
          <a-col :span="12">
            <a-form-item label="高峰期" name="peak_time">
              <a-input v-model:value="formData.peak_time" placeholder="例如: 20:00-22:00" />
            </a-form-item>
          </a-col>
        </a-row>
        <a-form-item label="集群描述" name="cluster_description">
          <a-textarea v-model:value="formData.cluster_description" :rows="3" placeholder="请输入集群描述" />
        </a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>

<script setup>
defineOptions({ name: 'ClusterListView' })

import { ref, reactive, computed, onMounted } from 'vue'
import { GetClustersApi, CreateClusterApi, UpdateClusterApi, DeleteClusterApi } from '@/api/cluster'

const clusterList = ref([])
const loading = ref(false)
const total = ref(0)

const queryInfo = reactive({
  page: 1,
  size: 10,
  query: '',
})

const columns = [
  { title: '#', key: 'index', width: 60, customRender: ({ index }) => index + 1 },
  { title: '集群名', key: 'name', width: 180 },
  { title: '环境', key: 'environment', width: 80 },
  { title: '产品线', key: 'prod_name', width: 120 },
  { title: '中间件', key: 'middleware', width: 90 },
  { title: 'HA类型', key: 'ha_type', width: 80 },
  { title: '高峰期', key: 'peak_time', width: 110 },
  { title: '创建时间', key: 'create_time', width: 180 },
  { title: '负责DBA', key: 'dba_user', width: 100 },
  { title: '操作', key: 'action', width: 150, fixed: 'right' },
]

const envMap = { 0: 'prod', 1: 'rc', 2: 'k8s', 3: 'press' }
const envColorMap = { 0: 'red', 1: 'orange', 2: 'blue', 3: 'purple' }
const haTypeMap = { 0: 'MHA', 1: 'ORC', 2: 'MGR' }
const middlewareMap = { 0: 'ProxySQL', 1: 'Zebra', 2: 'MGW' }

const pagination = computed(() => ({
  current: queryInfo.page,
  pageSize: queryInfo.size,
  total: total.value,
  showSizeChanger: true,
  pageSizeOptions: ['10', '20', '50', '100'],
  showTotal: (total) => `共 ${total} 条`,
}))

async function getClusterList() {
  loading.value = true
  try {
    const res = await GetClustersApi({
      page: queryInfo.page,
      size: queryInfo.size,
    })
    clusterList.value = res.data?.clusters || []
    total.value = res.data?.total || 0
  } catch {
    clusterList.value = []
  } finally {
    loading.value = false
  }
}

function handleTableChange(pagination) {
  queryInfo.page = pagination.current
  queryInfo.size = pagination.pageSize
  getClusterList()
}

// ---- 创建/编辑弹窗 ----
const formRef = ref(null)
const modalVisible = ref(false)
const modalLoading = ref(false)
const isEdit = ref(false)
const editingId = ref(null)

const defaultForm = {
  name: '',
  prod_id: undefined,
  dba_user: '',
  rd_owner: '',
  service_level: 0,
  environment: 0,
  ha_type: 0,
  middleware: 0,
  dns_name: '',
  vip: '',
  cluster_description: '',
  peak_time: '',
}

const formData = reactive({ ...defaultForm })

const formRules = {
  name: [{ required: true, message: '请输入集群名称', trigger: 'blur' }],
  prod_id: [{ required: true, message: '请选择产品线', trigger: 'change' }],
  dba_user: [{ required: true, message: '请输入负责DBA', trigger: 'blur' }],
  rd_owner: [{ required: true, message: '请输入业务负责人', trigger: 'blur' }],
}

function resetForm() {
  Object.assign(formData, defaultForm)
  editingId.value = null
}

function handleCreate() {
  isEdit.value = false
  resetForm()
  modalVisible.value = true
}

function handleEdit(record) {
  isEdit.value = true
  editingId.value = record.id
  Object.assign(formData, {
    name: record.name,
    prod_id: undefined,
    dba_user: record.dba_user,
    rd_owner: record.rd_owner,
    service_level: record.service_level || 0,
    environment: record.environment ?? 0,
    ha_type: record.ha_type ?? 0,
    middleware: record.middleware ?? 0,
    dns_name: record.dns_name || '',
    vip: record.vip || '',
    cluster_description: record.cluster_description || '',
    peak_time: record.peak_time || '',
  })
  // 从 prod_name 反推 prod_id (硬编码映射)
  const prodMap = { '电商平台': 1, '支付系统': 2, '数据平台': 3 }
  formData.prod_id = prodMap[record.prod_name] || undefined
  modalVisible.value = true
}

async function handleModalOk() {
  try {
    await formRef.value?.validate()
  } catch {
    return
  }
  modalLoading.value = true
  try {
    if (isEdit.value) {
      await UpdateClusterApi(editingId.value, { ...formData })
    } else {
      await CreateClusterApi({ ...formData })
    }
    modalVisible.value = false
    getClusterList()
  } finally {
    modalLoading.value = false
  }
}

function handleModalCancel() {
  modalVisible.value = false
}

async function handleDelete(id) {
  try {
    await DeleteClusterApi(id)
    getClusterList()
  } catch {
    // error already handled by request interceptor
  }
}

onMounted(() => {
  getClusterList()
})
</script>

<style scoped>
.cluster-list-card {
  border-radius: 12px;
  border: 1px solid var(--ant-colorBorderSecondary, #f0f0f0);
  box-shadow: 0 2px 8px rgb(0 0 0 / 5%);
}

.toolbar {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 16px;
  flex-wrap: wrap;
  gap: 8px;
}

.toolbar-left {
  display: flex;
  align-items: center;
  gap: 12px;
}

.toolbar-search {
  width: 300px;
}

.table-wrapper {
  margin-top: 8px;
}

.name-link {
  font-weight: 500;
}
</style>