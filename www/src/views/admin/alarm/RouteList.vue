<template>
  <div>
    <a-card title="告警路由">
      <template #extra>
        <a-button type="primary" @click="openModal()"><PlusOutlined />新增路由</a-button>
      </template>
      <a-table :dataSource="list" :columns="columns" :loading="loading" rowKey="id" size="middle"
        :pagination="{ current: page, pageSize: size, total, showTotal: (t)=>`共 ${t} 条`, onChange: fetchList }">
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'severity'">
            <a-tag :color="{critical:'red',warning:'orange',info:'blue'}[record.severity]">{{ record.severity }}</a-tag>
          </template>
          <template v-if="column.key === 'notify'">
            <a-tag v-if="record.notify_enabled===1" color="green">通知 {{ record.receiver_name || record.receiver_id }}</a-tag>
            <a-tag v-else color="default">仅记录事件</a-tag>
          </template>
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

    <a-modal v-model:open="modalOpen" :title="isEdit?'编辑路由':'新增路由'" width="560px"
      :confirm-loading="submitting" @ok="handleSubmit" destroyOnClose>
      <a-form layout="vertical">
        <a-row :gutter="12">
          <a-col :span="12">
            <a-form-item label="环境" required>
              <a-select v-model:value="form.env" :options="envOptions" :disabled="isEdit" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="alarm-key" required>
              <a-select v-model:value="form.alarm_key" show-search :options="keyOptions" :disabled="isEdit" />
            </a-form-item>
          </a-col>
        </a-row>
        <a-form-item label="告警等级" required>
          <a-select v-model:value="form.severity" :options="severityOptions" :disabled="isEdit" />
        </a-form-item>
        <a-form-item label="通知方式" required>
          <a-radio-group v-model:value="form.notify_enabled">
            <a-radio :value="1">发送通知</a-radio>
            <a-radio :value="0">仅记录事件（不通知）</a-radio>
          </a-radio-group>
        </a-form-item>
        <a-form-item v-if="form.notify_enabled===1" label="接收组" required>
          <a-select v-model:value="form.receiver_id" :options="receiverOptions" placeholder="选择接收组" />
        </a-form-item>
        <a-form-item label="路由启用">
          <a-switch v-model:checked="enabledSwitch" />
        </a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>

<script setup>
import { ref, onMounted, computed } from 'vue'
import { message, Modal } from 'ant-design-vue'
import { PlusOutlined } from '@ant-design/icons-vue'
import {
  GetAlarmRoutesApi, CreateAlarmRouteApi, UpdateAlarmRouteApi, DeleteAlarmRouteApi,
  GetAlarmKeysApi, GetAlarmReceiversApi,
} from '@/api/alarm'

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
const keyOptions = ref([]); const receiverOptions = ref([])
const form = ref({})

const enabledSwitch = computed({
  get: () => form.value.is_enabled === 1,
  set: (v) => { form.value.is_enabled = v ? 1 : 0 },
})

const columns = [
  { title: '环境', dataIndex: 'env', width: 80 },
  { title: 'alarm-key', dataIndex: 'alarm_key', width: 160, ellipsis: true },
  { title: '等级', key: 'severity', width: 100 },
  { title: '通知', key: 'notify', width: 180 },
  { title: '状态', key: 'is_enabled', width: 80 },
  { title: '操作', key: 'action', width: 130, fixed: 'right' },
]

const fetchList = async (p) => {
  if (typeof p === 'number') page.value = p
  loading.value = true
  try {
    const { data } = await GetAlarmRoutesApi({ page: page.value, size: size.value })
    list.value = data.data || []; total.value = data.total || 0
  } finally { loading.value = false }
}

const fetchDeps = async () => {
  const [keys, receivers] = await Promise.all([
    GetAlarmKeysApi({ page: 1, size: 100 }),
    GetAlarmReceiversApi({ page: 1, size: 100 }),
  ])
  keyOptions.value = (keys.data.data || []).map((k) => ({ value: k.alarm_key, label: `${k.alarm_key}（${k.env}）` }))
  receiverOptions.value = (receivers.data.data || []).map((r) => ({ value: r.id, label: `${r.receiver_name}（${r.env}）` }))
}

const openModal = (record) => {
  isEdit.value = !!record
  form.value = record
    ? { ...record, receiver_id: record.receiver_id || undefined, is_enabled: record.is_enabled }
    : { env: 'prod', alarm_key: undefined, severity: 'critical', notify_enabled: 1,
        receiver_id: undefined, is_enabled: 1 }
  modalOpen.value = true
}

const handleSubmit = async () => {
  submitting.value = true
  try {
    if (isEdit.value) {
      await UpdateAlarmRouteApi(form.value.id, form.value)
    } else {
      await CreateAlarmRouteApi(form.value)
    }
    message.success('保存成功')
    modalOpen.value = false
    await fetchList()
  } finally { submitting.value = false }
}

const handleDelete = (record) => {
  Modal.confirm({
    title: '删除路由',
    content: `删除后 ${record.env}/${record.alarm_key}/${record.severity} 的告警将无路由（事件仍保留）。确认？`,
    onOk: async () => {
      await DeleteAlarmRouteApi(record.id)
      message.success('删除成功')
      await fetchList()
    },
  })
}

onMounted(() => { fetchList(); fetchDeps() })
</script>
