<template>
  <div>
    <a-card title="告警接收组">
      <template #extra>
        <a-button type="primary" @click="openModal()"><PlusOutlined />新增接收组</a-button>
      </template>
      <a-table :dataSource="list" :columns="columns" :loading="loading" rowKey="id" size="middle"
        :pagination="{ current: page, pageSize: size, total, showTotal: (t)=>`共 ${t} 条`, onChange: fetchList }">
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'channel'"><a-tag color="blue">{{ record.channel }}</a-tag></template>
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

    <a-modal v-model:open="modalOpen" :title="isEdit?'编辑接收组':'新增接收组'" width="560px"
      :confirm-loading="submitting" @ok="handleSubmit" destroyOnClose>
      <a-form layout="vertical">
        <a-row :gutter="12">
          <a-col :span="12">
            <a-form-item label="环境" required>
              <a-select v-model:value="form.env" :options="envOptions" :disabled="isEdit" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="通知渠道" required>
              <a-select v-model:value="form.channel" :options="channelOptions" />
            </a-form-item>
          </a-col>
        </a-row>
        <a-form-item label="接收组名称" required><a-input v-model:value="form.receiver_name" :disabled="isEdit" /></a-form-item>
        <a-form-item :label="isEdit?'Webhook 地址（留空保持不变）':'Webhook 地址'" :required="!isEdit">
          <a-textarea v-model:value="form.webhook_url" :rows="2" placeholder="机器人 webhook 地址，保存后加密存储、不再回显" />
        </a-form-item>
        <a-form-item :label="isEdit?'加签密钥（留空保持不变）':'加签密钥'">
          <a-input-password v-model:value="form.secret" placeholder="钉钉加签 secret（可选）" />
        </a-form-item>
        <a-form-item label="描述"><a-textarea v-model:value="form.description" :rows="2" /></a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>

<script setup>
import { ref, onMounted } from 'vue'
import { message, Modal } from 'ant-design-vue'
import { PlusOutlined } from '@ant-design/icons-vue'
import { GetAlarmReceiversApi, CreateAlarmReceiverApi, UpdateAlarmReceiverApi, DeleteAlarmReceiverApi } from '@/api/alarm'

const envOptions = [
  { value: 'prod', label: 'prod' }, { value: 'rc', label: 'rc' },
  { value: 'k8s', label: 'k8s' }, { value: 'press', label: 'press' },
]
const channelOptions = [
  { value: 'dingtalk', label: '钉钉机器人' }, { value: 'wechat', label: '企业微信机器人' }, { value: 'email', label: '邮件（一期未启用）' },
]

const list = ref([]); const loading = ref(false)
const page = ref(1); const size = ref(20); const total = ref(0)
const modalOpen = ref(false); const isEdit = ref(false); const submitting = ref(false)
const form = ref({})

const columns = [
  { title: '环境', dataIndex: 'env', width: 90 },
  { title: '接收组名称', dataIndex: 'receiver_name', width: 180 },
  { title: '渠道', key: 'channel', width: 140 },
  { title: '描述', dataIndex: 'description', ellipsis: true },
  { title: '状态', key: 'is_enabled', width: 80 },
  { title: '创建人', dataIndex: 'created_by', width: 110 },
  { title: '操作', key: 'action', width: 130, fixed: 'right' },
]

const fetchList = async (p) => {
  if (typeof p === 'number') page.value = p
  loading.value = true
  try {
    const { data } = await GetAlarmReceiversApi({ page: page.value, size: size.value })
    list.value = data.data || []; total.value = data.total || 0
  } finally { loading.value = false }
}

const openModal = (record) => {
  isEdit.value = !!record
  form.value = record
    ? { id: record.id, env: record.env, receiver_name: record.receiver_name, channel: record.channel,
        webhook_url: '', secret: '', description: record.description || '' }
    : { env: 'prod', receiver_name: '', channel: 'dingtalk', webhook_url: '', secret: '', description: '' }
  modalOpen.value = true
}

const handleSubmit = async () => {
  submitting.value = true
  try {
    if (isEdit.value) {
      await UpdateAlarmReceiverApi(form.value.id, form.value)
    } else {
      await CreateAlarmReceiverApi(form.value)
    }
    message.success('保存成功')
    modalOpen.value = false
    await fetchList()
  } finally { submitting.value = false }
}

const handleDelete = (record) => {
  Modal.confirm({
    title: '删除接收组',
    content: '已被路由引用的接收组无法删除。确认删除？',
    onOk: async () => {
      await DeleteAlarmReceiverApi(record.id)
      message.success('删除成功')
      await fetchList()
    },
  })
}

onMounted(fetchList)
</script>
