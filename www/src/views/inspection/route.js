const route = {
  name: 'inspection',
  path: '/inspection',
  component: () => import('./index.vue'),
  meta: { title: '数据库巡检', icon: 'SafetyCertificateOutlined', keepAlive: true },
}

export default route
