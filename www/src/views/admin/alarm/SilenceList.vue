<template>
  <div>
    <a-card title="告警静默管理">
      <template #extra>
        <a-button type="primary" @click="openModal()"><PlusOutlined />创建静默</a-button>
      </template>
      <a-table :dataSource="list" :columns="columns" :loading="loading" rowKey="id" size="middle"
        :pagination="{ current: page, pageSize: size, total, showTotal: (t)=>`共 ${t} 条`, onChange: fetchList }">
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'silence_type'"><a-tag>{{ typeLabel(record.silence_type) }}</a-tag></template>
          <template v-if="column.key === 'status'">
            <a-tag :color="{ACTIVE:'red',PENDING:'orange',EXPIRED:'default',CANCELLED:'green'}[record.status]">{{ statusLabel(record.status) }}</a-tag>
          </template>
          <template v-if="column.key === 'action'">
            <a-popconfirm title="确认提前解除该静默？" @confirm="handleCancel(record)">
              <a-button type="link" size="small" danger :disabled="record.status==='CANCELLED'||record.status==='EXPIRED'">解除</a-button>
            </a-popconfirm>
          </template>
        </template>
      </a-table>
    </a-card>

    <a-modal v-model:open="modalOpen" title="创建静默" width="640px" :confirm-loading="submitting" @ok="handleSubmit" destroyOnClose>
      <a-form layout="vertical">
        <a-row :gutter="12">
          <a-col :span="8"><a-form-item label="环境" required><a-select v-model:value="form.env" :options="envOptions" /></a-form-item></a-col>
          <a-col :span="8"><a-form-item label="静默范围" required>
            <a-select v-model:value="form.silence_type" :options="typeOptions" @change="form.service_id=undefined;form.instance_id=undefined;form.alarm_key=''" /></a-form-item></a-col>
          <a-col :span="8"><a-form-item label="等级（可选）">
            <a-select v-model:value="form.severity" :options="severityOptions" allowClear placeholder="全部等级" /></a-form-item></a-col>
        </a-row>
        <a-form-item v-if="form.silence_type==='SERVICE'||form.silence_type==='INSTANCE'" label="集群 ID" required>
          <a-input-number v-model:value="form.service_id" style="width:100%" :min="1" placeholder="集群 ID（database_servicegroup.id）" />
        </a-form-item>
        <a-form-item v-if="form.silence_type==='INSTANCE'" label="实例 ID" required>
          <a-input-number v-model:value="form.instance_id" style="width:100%" :min="1" placeholder="实例 ID（database_instance.id）" />
        </a-form-item>
        <a-form-item v-if="form.silence_type==='ALARM_KEY'" label="alarm-key" required>
          <a-select v-model:value="form.alarm_key" show-search :options="keyOptions" />
        </a-form-item>
        <a-row :gutter="12">
          <a-col :span="12"><a-form-item label="开始时间" required>
            <a-input v-model:value="form.start_time" placeholder="2006-01-02 15:04:05" /></a-form-item></a-col>
          <a-col :span="12"><a-form-item label="结束时间" required>
            <a-input v-model:value="form.end_time" placeholder="2006-01-02 18:00:00" /></a-form-item></a-col>
        </a-row>
        <a-form-item label="静默原因"><a-textarea v-model:value="form.reason" :rows="2" /></a-form-item>
        <a-alert type="info" show-icon message="静默仅抑制通知，不停止规则计算，也不删除告警事件。" />
      </a-form>
    </a-modal>
  </div>
</template>

<script setup>
import { ref, onMounted } from 'vue'
import { message } from 'ant-design-vue'
import { PlusOutlined } from '@ant-design/icons-vue'
import { GetAlarmSilencesApi, CreateAlarmSilenceApi, CancelAlarmSilenceApi, GetAlarmKeysApi } from '@/api/alarm'

const envOptions = [
  { value: 'prod', label: 'prod' }, { value: 'rc', label: 'rc' },
  { value: 'k8s', label: 'k8s' }, { value: 'press', label: 'press' },
]
const typeOptions = [
  { value: 'SERVICE', label: '服务级' }, { value: 'INSTANCE', label: '实例级' }, { value: 'ALARM_KEY', label: '告警分类' },
]
const severityOptions = [
  { value: 'critical', label: 'critical' }, { value: 'warning', label: 'warning' }, { value: 'info', label: 'info' },
]

const list = ref([]); const loading = ref(false)
const page = ref(1); const size = ref(20); const total = ref(0)
const modalOpen = ref(false); const submitting = ref(false); const keyOptions = ref([])
const form = ref({})

const typeLabel = (t) => ({SERVICE:'服务级',INSTANCE:'实例级',ALARM_KEY:'告警分类'}[t] || t)
const statusLabel = (s) => ({ACTIVE:'生效中',PENDING:'未生效',EXPIRED:'已到期',CANCELLED:'已解除'}[s] || s)

const columns = [
  { title: '环境', dataIndex: 'env', width: 80 },
  { title: '范围', key: 'silence_type', width: 100 },
  { title: '集群', dataIndex: 'service_id', width: 90 },
  { title: '实例', dataIndex: 'instance_id', width: 90 },
  { title: 'alarm-key', dataIndex: 'alarm_key', width: 140, ellipsis: true },
  { title: '等级', dataIndex: 'severity', width: 90 },
  { title: '开始', dataIndex: 'start_time', width: 160 },
  { title: '结束', dataIndex: 'end_time', width: 160 },
  { title: '状态', key: 'status', width: 100 },
  { title: '原因', dataIndex: 'reason', ellipsis: true },
  { title: '创建人', dataIndex: 'created_by', width: 100 },
  { title: '操作', key: 'action', width: 80, fixed: 'right' },
]

const fetchList = async (p) => {
  if (typeof p === 'number') page.value = p
  loading.value = true
  try {
    const { data } = await GetAlarmSilencesApi({ page: page.value, size: size.value })
    list.value = data.data || []; total.value = data.total || 0
  } finally { loading.value = false }
}

const fetchKeys = async () => {
  const { data } = await GetAlarmKeysApi({ page: 1, size: 100 })
  keyOptions.value = (data.data || []).map((k) => ({ value: k.alarm_key, label: `${k.alarm_key}（${k.env}）` }))
}

const openModal = () => {
  form.value = { env: 'prod', silence_type: 'SERVICE', severity: undefined,
    service_id: undefined, instance_id: undefined, alarm_key: '',
    start_time: '', end_time: '', reason: '' }
  modalOpen.value = true
}

const handleSubmit = async () => {
  submitting.value = true
  try {
    await CreateAlarmSilenceApi(form.value)
    message.success('静默已创建')
    modalOpen.value = false
    await fetchList()
  } finally { submitting.value = false }
}

const handleCancel = async (record) => {
  await CancelAlarmSilenceApi(record.id)
  message.success('静默已解除')
  await fetchList()
}

onMounted(() => { fetchList(); fetchKeys() })
</script>
