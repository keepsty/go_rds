<template>
  <div>
    <a-card title="告警规则模板">
      <template #extra>
        <a-button type="primary" @click="openModal()"><PlusOutlined />新增模板</a-button>
      </template>
      <a-table :dataSource="list" :columns="columns" :loading="loading" rowKey="id" size="middle"
        :pagination="{ current: page, pageSize: size, total, showTotal: (t)=>`共 ${t} 条`, onChange: fetchList }">
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'service_type'"><a-tag color="blue">{{ record.service_type }}</a-tag></template>
          <template v-if="column.key === 'severity'">
            <a-tag :color="{critical:'red',warning:'orange',info:'blue'}[record.severity]">{{ record.severity }}</a-tag>
          </template>
          <template v-if="column.key === 'is_enabled'">
            <a-tag :color="record.is_enabled===1?'green':'default'">{{ record.is_enabled===1?'启用':'禁用' }}</a-tag>
          </template>
          <template v-if="column.key === 'action'">
            <a-button type="link" size="small" @click="openModal(record)">编辑</a-button>
            <a-button type="link" size="small" @click="toggleEnable(record)">{{ record.is_enabled===1?'禁用':'启用' }}</a-button>
            <a-button type="link" size="small" danger @click="handleDelete(record)">删除</a-button>
          </template>
        </template>
      </a-table>
    </a-card>

    <a-modal v-model:open="modalOpen" :title="isEdit?'编辑模板':'新增模板'" width="760px" :confirm-loading="submitting" @ok="handleSubmit" destroyOnClose>
      <a-form layout="vertical">
        <a-row :gutter="12">
          <a-col :span="12"><a-form-item label="模板名称" required><a-input v-model:value="form.template_name" /></a-form-item></a-col>
          <a-col :span="6"><a-form-item label="数据库类型" required>
            <a-select v-model:value="form.service_type" :options="typeOptions" /></a-form-item></a-col>
          <a-col :span="6"><a-form-item label="环境" required>
            <a-select v-model:value="form.env" :options="envOptions" /></a-form-item></a-col>
          <a-col :span="12"><a-form-item label="alarm-key" required>
            <a-select v-model:value="form.alarm_key" show-search :options="keyOptions" placeholder="选择 alarm-key" /></a-form-item></a-col>
          <a-col :span="6"><a-form-item label="等级" required>
            <a-select v-model:value="form.severity" :options="severityOptions" /></a-form-item></a-col>
          <a-col :span="6"><a-form-item label="持续时间（for）">
            <a-input v-model:value="form.duration" placeholder="如 5m" /></a-form-item></a-col>
        </a-row>
        <a-form-item label="PromQL 表达式" required>
          <a-textarea v-model:value="form.query_expr" :rows="4" style="font-family:monospace" />
        </a-form-item>
        <a-form-item label="告警摘要"><a-input v-model:value="form.summary" /></a-form-item>
        <a-form-item label="告警描述"><a-textarea v-model:value="form.description" :rows="2" /></a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>

<script setup>
import { ref, onMounted } from 'vue'
import { message, Modal } from 'ant-design-vue'
import { PlusOutlined } from '@ant-design/icons-vue'
import {
  GetAlarmTemplatesApi, CreateAlarmTemplateApi, UpdateAlarmTemplateApi,
  DeleteAlarmTemplateApi, EnableAlarmTemplateApi, GetAlarmKeysApi,
} from '@/api/alarm'

const typeOptions = [
  { value: 'mysql', label: 'MySQL' }, { value: 'tidb', label: 'TiDB' },
  { value: 'doris', label: 'Doris' }, { value: 'clickhouse', label: 'ClickHouse' },
]
const envOptions = [
  { value: 'prod', label: 'prod' }, { value: 'rc', label: 'rc' },
  { value: 'k8s', label: 'k8s' }, { value: 'press', label: 'press' },
]
const severityOptions = [
  { value: 'critical', label: 'critical' }, { value: 'warning', label: 'warning' }, { value: 'info', label: 'info' },
]

const list = ref([]); const loading = ref(false)
const page = ref(1); const size = ref(20); const total = ref(0)
const modalOpen = ref(false); const isEdit = ref(false); const submitting = ref(false)
const keyOptions = ref([])
const emptyForm = { template_name: '', service_type: 'mysql', env: 'prod', alarm_key: undefined,
  severity: 'warning', query_expr: '', duration: '', summary: '', description: '' }
const form = ref({ ...emptyForm })

const columns = [
  { title: '模板名称', dataIndex: 'template_name', width: 200 },
  { title: '类型', key: 'service_type', width: 100 },
  { title: '环境', dataIndex: 'env', width: 80 },
  { title: 'alarm-key', dataIndex: 'alarm_key', width: 150, ellipsis: true },
  { title: '等级', key: 'severity', width: 90 },
  { title: '表达式', dataIndex: 'query_expr', ellipsis: true },
  { title: '状态', key: 'is_enabled', width: 80 },
  { title: '操作', key: 'action', width: 170, fixed: 'right' },
]

const fetchList = async (p) => {
  if (typeof p === 'number') page.value = p
  loading.value = true
  try {
    const { data } = await GetAlarmTemplatesApi({ page: page.value, size: size.value })
    list.value = data.data || []; total.value = data.total || 0
  } finally { loading.value = false }
}

const fetchKeys = async () => {
  const { data } = await GetAlarmKeysApi({ page: 1, size: 100 })
  keyOptions.value = (data.data || []).map((k) => ({ value: k.alarm_key, label: `${k.alarm_key}（${k.env}）` }))
}

const openModal = (record) => {
  isEdit.value = !!record
  form.value = record ? { ...record } : { ...emptyForm }
  modalOpen.value = true
}

const handleSubmit = async () => {
  submitting.value = true
  try {
    if (isEdit.value && form.value.id) {
      await UpdateAlarmTemplateApi(form.value.id, form.value)
    } else {
      await CreateAlarmTemplateApi(form.value)
    }
    message.success('保存成功')
    modalOpen.value = false
    await fetchList()
  } finally { submitting.value = false }
}

const toggleEnable = async (record) => {
  await EnableAlarmTemplateApi(record.id, { is_enabled: record.is_enabled === 1 ? 0 : 1 })
  message.success('操作成功')
  await fetchList()
}

const handleDelete = (record) => {
  Modal.confirm({
    title: '删除模板',
    content: '已被服务绑定的模板无法删除。确认删除？',
    onOk: async () => {
      await DeleteAlarmTemplateApi(record.id)
      message.success('删除成功')
      await fetchList()
    },
  })
}

onMounted(() => { fetchList(); fetchKeys() })
</script>
