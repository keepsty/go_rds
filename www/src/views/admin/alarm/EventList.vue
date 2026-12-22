<template>
  <div>
    <a-card title="告警事件">
      <template #extra>
        <a-space>
          <a-select v-model:value="filters.severity" placeholder="等级" allowClear style="width:120px"
            :options="[{value:'critical',label:'Critical'},{value:'warning',label:'Warning'},{value:'info',label:'Info'}]" />
          <a-select v-model:value="filters.status" placeholder="生命周期" allowClear style="width:130px"
            :options="[{value:'FIRING',label:'FIRING'},{value:'RESOLVED',label:'RESOLVED'}]" />
          <a-select v-model:value="filters.process_status" placeholder="处理状态" allowClear style="width:140px"
            :options="[{value:'PENDING',label:'待处理'},{value:'ACKNOWLEDGED',label:'已确认'},{value:'PROCESSING',label:'处理中'},{value:'PROCESSED',label:'已处理'}]" />
          <a-input v-model:value="filters.alarm_key" placeholder="alarm-key" allowClear style="width:150px" />
          <a-button type="primary" @click="fetchList(1)"><ReloadOutlined />查询</a-button>
        </a-space>
      </template>
      <a-table :dataSource="list" :columns="columns" :loading="loading" rowKey="id" size="middle"
        :pagination="{ current: page, pageSize: size, total, showTotal: (t)=>`共 ${t} 条`, onChange: fetchList }">
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'severity'">
            <a-tag :color="{critical:'red',warning:'orange',info:'blue'}[record.severity]">{{ record.severity }}</a-tag>
          </template>
          <template v-if="column.key === 'status'">
            <a-tag :color="record.status==='FIRING'?'red':'green'">{{ record.status }}</a-tag>
          </template>
          <template v-if="column.key === 'process_status'">
            <a-tag :color="{PENDING:'orange',ACKNOWLEDGED:'blue',PROCESSING:'purple',PROCESSED:'green'}[record.process_status]">{{ processLabel(record.process_status) }}</a-tag>
          </template>
          <template v-if="column.key === 'action'">
            <a-button type="link" size="small" @click="openDetail(record)">详情</a-button>
          </template>
        </template>
      </a-table>
    </a-card>

    <!-- 详情抽屉 -->
    <a-drawer v-model:open="detailOpen" title="告警详情" width="680">
      <a-descriptions v-if="detail" :column="2" size="small" bordered>
        <a-descriptions-item label="告警名称" :span="2">{{ detail.alert_name }}</a-descriptions-item>
        <a-descriptions-item label="等级"><a-tag :color="{critical:'red',warning:'orange',info:'blue'}[detail.severity]">{{ detail.severity }}</a-tag></a-descriptions-item>
        <a-descriptions-item label="环境">{{ detail.env }}</a-descriptions-item>
        <a-descriptions-item label="生命周期"><a-tag :color="detail.status==='FIRING'?'red':'green'">{{ detail.status }}</a-tag></a-descriptions-item>
        <a-descriptions-item label="处理状态">{{ processLabel(detail.process_status) }}</a-descriptions-item>
        <a-descriptions-item label="首次触发">{{ detail.first_trigger_time }}</a-descriptions-item>
        <a-descriptions-item label="最近触发">{{ detail.last_trigger_time }}</a-descriptions-item>
        <a-descriptions-item label="恢复时间">{{ detail.recovery_time || '-' }}</a-descriptions-item>
        <a-descriptions-item label="触发次数">{{ detail.repeat_count }}</a-descriptions-item>
        <a-descriptions-item label="指纹" :span="2"><code>{{ detail.fingerprint }}</code></a-descriptions-item>
        <a-descriptions-item label="内容" :span="2"><pre style="white-space:pre-wrap;margin:0">{{ detail.content }}</pre></a-descriptions-item>
      </a-descriptions>

      <div style="margin:12px 0" v-if="detail">
        <a-space>
          <a-button size="small" :disabled="detail.process_status!=='PENDING'" @click="doAction('ack')">确认</a-button>
          <a-button size="small" :disabled="!['PENDING','ACKNOWLEDGED'].includes(detail.process_status)" @click="doAction('process')">处理中</a-button>
          <a-button size="small" type="primary" :disabled="!['ACKNOWLEDGED','PROCESSING'].includes(detail.process_status)" @click="doAction('complete')">完成</a-button>
          <a-button size="small" :disabled="detail.process_status!=='PROCESSED'" @click="doAction('reopen')">重开</a-button>
        </a-space>
      </div>

      <a-tabs v-if="detail">
        <a-tab-pane key="notifications" tab="通知记录">
          <a-table :dataSource="notifications" :columns="notifyColumns" rowKey="id" size="small" :pagination="false">
            <template #bodyCell="{ column, record }">
              <template v-if="column.key === 'status'"><a-tag>{{ record.status }}</a-tag></template>
              <template v-if="column.key === 'action'">
                <a-button v-if="record.status==='FAILED'" type="link" size="small" @click="retryNotify(record)">重试</a-button>
              </template>
            </template>
          </a-table>
        </a-tab-pane>
        <a-tab-pane key="history" tab="处理历史">
          <a-timeline style="margin-top:12px">
            <a-timeline-item v-for="h in history" :key="h.id">
              <b>{{ h.operator }}</b> {{ h.action }}（{{ h.old_status }} → {{ h.new_status }}）
              <div style="color:#999;font-size:12px">{{ h.created_at }} {{ h.comment }}</div>
            </a-timeline-item>
          </a-timeline>
        </a-tab-pane>
      </a-tabs>
    </a-drawer>
  </div>
</template>

<script setup>
import { ref, onMounted } from 'vue'
import { message } from 'ant-design-vue'
import { ReloadOutlined } from '@ant-design/icons-vue'
import {
  GetAlarmEventsApi, GetAlarmEventDetailApi, GetAlarmEventNotificationsApi,
  GetAlarmEventHistoryApi, AckAlarmEventApi, ProcessAlarmEventApi,
  CompleteAlarmEventApi, ReopenAlarmEventApi,
} from '@/api/alarm'
import { RetryNotifyApi } from '@/api/alarm'

const list = ref([]); const loading = ref(false)
const page = ref(1); const size = ref(20); const total = ref(0)
const filters = ref({ severity: undefined, status: undefined, process_status: undefined, alarm_key: '' })

const processLabel = (s) => ({PENDING:'待处理',ACKNOWLEDGED:'已确认',PROCESSING:'处理中',PROCESSED:'已处理'}[s] || s)

const columns = [
  { title: '等级', key: 'severity', width: 90 },
  { title: '告警名称', dataIndex: 'alert_name', width: 200, ellipsis: true },
  { title: '环境', dataIndex: 'env', width: 80 },
  { title: 'alarm-key', dataIndex: 'alarm_key', width: 140, ellipsis: true },
  { title: '内容', dataIndex: 'content', ellipsis: true },
  { title: '生命周期', key: 'status', width: 100 },
  { title: '处理状态', key: 'process_status', width: 100 },
  { title: '首次触发', dataIndex: 'first_trigger_time', width: 160 },
  { title: '最近触发', dataIndex: 'last_trigger_time', width: 160 },
  { title: '操作', key: 'action', width: 80, fixed: 'right' },
]

const notifyColumns = [
  { title: '类型', dataIndex: 'notification_type', width: 100 },
  { title: '接收组', dataIndex: 'receiver_id', width: 100 },
  { title: '渠道', dataIndex: 'channel', width: 100 },
  { title: '状态', key: 'status', width: 100 },
  { title: '发送时间', dataIndex: 'send_time', width: 160 },
  { title: '说明', dataIndex: 'error_message', ellipsis: true },
  { title: '操作', key: 'action', width: 80 },
]

const detailOpen = ref(false); const detail = ref(null)
const notifications = ref([]); const history = ref([])

const fetchList = async (p) => {
  if (typeof p === 'number') page.value = p
  loading.value = true
  try {
    const { data } = await GetAlarmEventsApi({ ...filters.value, page: page.value, size: size.value })
    list.value = data.data || []; total.value = data.total || 0
  } finally { loading.value = false }
}

const openDetail = async (record) => {
  const { data } = await GetAlarmEventDetailApi(record.id)
  detail.value = data.data
  notifications.value = (await GetAlarmEventNotificationsApi(record.id)).data.data || []
  history.value = (await GetAlarmEventHistoryApi(record.id)).data.data || []
  detailOpen.value = true
}

const doAction = async (action) => {
  let comment = ''
  if (action === 'reopen') {
    comment = window.prompt('重新打开原因（必填）')
    if (!comment) return
  } else {
    comment = window.prompt(`确认执行 ${action} 操作？可填写备注`) || ''
  }
  const api = { ack: AckAlarmEventApi, process: ProcessAlarmEventApi, complete: CompleteAlarmEventApi, reopen: ReopenAlarmEventApi }[action]
  await api(detail.value.id, { comment })
  message.success('操作成功')
  await openDetail({ id: detail.value.id })
  await fetchList()
}

const retryNotify = async (record) => {
  await RetryNotifyApi(record.id)
  message.success('已加入重试队列')
  notifications.value = (await GetAlarmEventNotificationsApi(detail.value.id)).data.data || []
}

onMounted(fetchList)
</script>
