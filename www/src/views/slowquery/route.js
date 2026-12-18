const route = {
  name: 'slowquery',
  path: '/slowquery',
  component: () => import('./index.vue'),
  meta: { title: '慢查询分析', icon: 'FieldTimeOutlined', keepAlive: true },
}

export default route
