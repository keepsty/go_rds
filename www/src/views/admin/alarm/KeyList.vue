<template>
  <div>
    <a-card title="alarm-key 管理">
      <template #extra>
        <a-button type="primary" @click="openModal()"><PlusOutlined />新增 alarm-key</a-button>
      </template>
      <a-table :dataSource="list" :columns="columns" :loading="loading" rowKey="id" size="middle"
        :pagination="{ current: page, pageSize: size, total, showTotal: (t)=>`共 ${t} 条`, onChange: fetchList }">
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'is_enabled'">
            <a-tag :color="record.is_enabled===1?'green':'default'">{{ record.is_enabled===1?'启用':'禁用' }}</a-tag>
          </template>
          <template v-if="column.key === 'action'">
            <a-button type="link" size="small" @click="openModal(record)">编辑</a-button>
            <a-button type="link" size="small" danger @click="handleDelete(record)">删除</a-button>
          </template>
        </template>
      </a-table>
    </a-card>

    <a-modal v-model:open="modalOpen" :title="isEdit?'编辑 alarm-key':'新增 alarm-key'" width="560px"
      :confirm-loading="submitting" @ok="handleSubmit" destroyOnClose>
      <a-form layout="vertical">
        <a-row :gutter="12">
          <a-col :span="12">
            <a-form-item label="环境" required>
              <a-select v-model:value="form.env" :options="envOptions" :disabled="isEdit" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="归属数据库类型" required>
              <a-select v-model:value="form.service_type" :options="typeOptions" />
            </a-form-item>
          </a-col>
        </a-row>
        <a-form-item label="alarm-key" required help="同一环境内全局唯一；被模板引用后不可删除">
          <a-input v-model:value="form.alarm_key" :disabled="isEdit" placeholder="如 mysql_connection" />
        </a-form-item>
        <a-form-item label="告警名称" required><a-input v-model:value="form.alarm_name" /></a-form-item>
        <a-form-item label="描述"><a-textarea v-model:value="form.description" :rows="2" /></a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>

<script setup>
import { ref, onMounted } from 'vue'
import { message, Modal } from 'ant-design-vue'
import { PlusOutlined } from '@ant-design/icons-vue'
import { GetAlarmKeysApi, CreateAlarmKeyApi, UpdateAlarmKeyApi, DeleteAlarmKeyApi } from '@/api/alarm'

const envOptions = [
  { value: 'prod', label: 'prod' }, { value: 'rc', label: 'rc' },
  { value: 'k8s', label: 'k8s' }, { value: 'press', label: 'press' },
]
const typeOptions = [
  { value: 'mysql', label: 'MySQL' }, { value: 'tidb', label: 'TiDB' },
  { value: 'doris', label: 'Doris' }, { value: 'clickhouse', label: 'ClickHouse' },
]

const list = ref([]); const loading = ref(false)
const page = ref(1); const size = ref(20); const total = ref(0)
const modalOpen = ref(false); const isEdit = ref(false); const submitting = ref(false)
const form = ref({})

const columns = [
  { title: '环境', dataIndex: 'env', width: 90 },
  { title: 'alarm-key', dataIndex: 'alarm_key', width: 180 },
  { title: '名称', dataIndex: 'alarm_name', width: 180 },
  { title: '归属类型', dataIndex: 'service_type', width: 110 },
  { title: '描述', dataIndex: 'description', ellipsis: true },
  { title: '状态', key: 'is_enabled', width: 80 },
  { title: '操作', key: 'action', width: 130, fixed: 'right' },
]

const fetchList = async (p) => {
  if (typeof p === 'number') page.value = p
  loading.value = true
  try {
    const { data } = await GetAlarmKeysApi({ page: page.value, size: size.value })
    list.value = data.data || []; total.value = data.total || 0
  } finally { loading.value = false }
}

const openModal = (record) => {
  isEdit.value = !!record
  form.value = record ? { ...record } : { env: 'prod', service_type: 'mysql', alarm_key: '', alarm_name: '', description: '' }
  modalOpen.value = true
}

const handleSubmit = async () => {
  submitting.value = true
  try {
    if (isEdit.value && form.value.id) {
      await UpdateAlarmKeyApi(form.value.id, form.value)
    } else {
      await CreateAlarmKeyApi(form.value)
    }
    message.success('保存成功')
    modalOpen.value = false
    await fetchList()
  } finally { submitting.value = false }
}

const handleDelete = (record) => {
  Modal.confirm({
    title: '删除 alarm-key',
    content: '已被模板引用的 alarm-key 无法删除。确认删除？',
    onOk: async () => {
      await DeleteAlarmKeyApi(record.id)
      message.success('删除成功')
      await fetchList()
    },
  })
}

onMounted(fetchList)
</script>
