告警中心前端与API设计
1. 文档目标
本文定义 GoRDS 告警中心的前端页面、交互流程、API 设计和权限要求，作为 AI Agent 开发依据。
主要目标：
• 在 GoRDS 中统一管理告警规则。
• 支持服务、实例、模板和告警路由配置。
• 提供告警事件查询、确认和处理能力。
• 支持通知接收组管理。
• 支持静默创建、查询和解除。
• 提供规则同步状态和执行记录查询。
• 保持前后端职责清晰，避免重复实现后端业务逻辑。
2. 页面整体规划
建议在 GoRDS 增加独立的「告警中心」菜单。
2.1 页面结构
[代码块]
2.2 页面设计原则
• 优先复用 GoRDS 现有 UI 组件、布局和权限体系。
• 不单独建设一套前端技术栈。
• 页面操作以表格、详情抽屉、弹窗为主。
• 高风险操作必须二次确认。
• 告警事件列表优先展示当前需要处理的信息。
• 不在前端实现规则继承、路由匹配、静默判断等业务逻辑。
• 不直接访问 Prometheus 或 Alertmanager 管理接口。
3. 告警总览
3.1 页面目标
提供告警中心运行情况的快速概览。
3.2 展示内容
建议展示：
• 当前 FIRING 告警数量。
• Critical 告警数量。
• Warning 告警数量。
• 待处理告警数量。
• 今日新增告警数量。
• 当前有效静默数量。
• 最近同步失败的 target 数量。
提供最近告警列表和最近规则同步异常列表。
3.3 数据要求
总览数据由 GoRDS 后端聚合提供，避免前端多接口重复计算。
建议接口：
GET /api/alarms/dashboard
4. 告警事件页面
4.1 告警列表
支持以下筛选：
• 环境
• 服务
• 实例
• alarm-key
• severity
• 生命周期状态
• 人工处理状态
• 触发时间
列表字段建议：
字段
说明
告警等级
Critical / Warning / Info
告警名称
Prometheus Alert 名称
环境
prod / test 等
服务
服务名称
实例
实例名称
告警状态
FIRING / RESOLVED
处理状态
PENDING / ACKNOWLEDGED 等
首次触发
触发时间
最近触发
最近一次触发时间
默认优先展示 FIRING 且未处理的告警。
4.2 告警详情
详情页建议包含：
• 告警基本信息。
• 告警标签和描述。
• 首次触发时间、最近触发时间、恢复时间。
• 生命周期状态。
• 人工处理状态。
• 通知发送记录。
• 静默抑制信息。
• 操作历史。
支持操作：
• 确认告警。
• 标记处理中。
• 标记处理完成。
• 重新打开。
• 人工重试通知。
4.3 告警详情接口
• GET /api/alarms/events/{id}
• GET /api/alarms/events/{id}/notifications
• GET /api/alarms/events/{id}/history
列表接口：
GET /api/alarms/events
支持分页和排序，默认按最近触发时间倒序。
5. 告警规则管理
5.1 告警模板
页面功能：
• 模板列表。
• 新增模板。
• 编辑模板。
• 删除模板。
• 启用/禁用模板。
• 查看模板绑定服务。
模板字段：
• 模板名称。
• 服务类型。
• 环境。
• alarm-key。
• severity。
• 告警表达式。
• 持续时间。
• 告警摘要。
• 告警描述。
• labels。
• annotations。
• 启用状态。
规则表达式需要进行基础格式校验，最终合法性以 promtool 校验为准。
接口：
• GET /api/alarms/rule-templates
• POST /api/alarms/rule-templates
• PUT /api/alarms/rule-templates/{id}
• DELETE /api/alarms/rule-templates/{id}
• POST /api/alarms/rule-templates/{id}/enable
• POST /api/alarms/rule-templates/{id}/disable
删除模板前必须检查是否存在服务绑定，不能直接级联删除有效规则。
5.2 服务规则
页面展示服务已绑定的模板。
功能：
• 查询服务。
• 查看服务绑定模板。
• 新增模板绑定。
• 解除模板绑定。
• 启用/禁用绑定。
• 查看服务下实例数量。
接口：
• GET /api/alarms/services/{service_id}/templates
• POST /api/alarms/services/{service_id}/templates
• DELETE /api/alarms/services/{service_id}/templates/{template_id}
• PUT /api/alarms/services/{service_id}/templates/{template_id}
服务和实例基本信息直接来自 GoRDS 集群元数据表（与告警数据同库，CMDB），通过 servicegroup_id / instance_id join 获取，前端不另行维护第二份资产数据。
5.3 实例规则
页面展示实例最终生效规则。
需要区分：
• 继承模板。
• 实例自定义。
• 已禁用。
支持：
• 查看最终生效规则。
• 自定义规则。
• 恢复默认。
• 启用/禁用实例规则。
自定义时，前端提交完整规则数据，由后端保存快照。
恢复默认时：
• is_custom = 0
• data = NULL
前端不能直接修改数据库字段，也不能自行合并模板与实例配置。
接口：
• GET /api/alarms/instances/{instance_id}/rules
• PUT /api/alarms/instances/{instance_id}/rules/{template_id}
• POST /api/alarms/instances/{instance_id}/rules/{template_id}/reset
• POST /api/alarms/instances/{instance_id}/rules/{template_id}/enable
• POST /api/alarms/instances/{instance_id}/rules/{template_id}/disable
6. 通知管理
6.1 接收组管理
页面支持：
• 新增接收组。
• 编辑接收组。
• 启用/禁用接收组。
• 测试通知。
• 查看关联路由。
字段：
• 环境。
• 接收组名称。
• 通知渠道。
• Webhook 地址。
• Secret。
• 启用状态。
安全要求：
• Webhook 和 Secret 必须加密存储。
• 列表接口只返回脱敏数据。
• 编辑时不回显原始凭证。
• 修改凭证时单独提交新值。
• 测试通知必须由后端完成。
接口：
• GET /api/alarms/receivers
• POST /api/alarms/receivers
• PUT /api/alarms/receivers/{id}
• DELETE /api/alarms/receivers/{id}
• POST /api/alarms/receivers/{id}/test
6.2 alarm-key 管理
页面展示：
• 环境。
• 服务类型。
• alarm-key。
• 名称。
• 描述。
• 启用状态。
接口：
• GET /api/alarms/keys
• POST /api/alarms/keys
• PUT /api/alarms/keys/{id}
• DELETE /api/alarms/keys/{id}
alarm-key 是告警分类标识，不是通知地址。
6.3 告警路由
路由配置维度：
env + alarm_key + severity
页面支持：
• 选择环境。
• 选择 alarm-key。
• 选择 severity。
• 选择一个或多个接收组。
• 设置只记录不通知。
• 启用/禁用路由。
同一个 alarm-key 和 severity 可以配置多个接收组，也可以配置不通知。
接口：
• GET /api/alarms/routes
• POST /api/alarms/routes
• PUT /api/alarms/routes/{id}
• DELETE /api/alarms/routes/{id}
保存时由后端校验路由冲突和接收组有效性。
7. 静默管理
7.1 页面功能
支持：
• 创建静默。
• 查询静默。
• 查看静默详情。
• 提前解除静默。
• 查看静默历史。
创建静默时选择：
• 环境。
• 静默范围：服务、实例、alarm-key。
• 对应服务、实例或 alarm-key。
• severity，可选。
• 开始时间。
• 结束时间。
• 静默原因。
页面应明确显示静默生效时间和结束时间，避免用户误以为创建成功即刻生效。
7.2 接口
• GET /api/alarms/silences
• POST /api/alarms/silences
• GET /api/alarms/silences/{id}
• POST /api/alarms/silences/{id}/cancel
• GET /api/alarms/silences/{id}/history
解除操作需要二次确认。
8. 规则同步管理
8.1 同步状态
展示维度：
• 环境。
• Prometheus target。
• 规则总数。
• 新增规则数。
• 修改规则数。
• 删除规则数。
• desired_hash。
• applied_hash。
• 最近同步时间。
• 同步状态。
• 最近错误。
支持按环境、target 和同步状态筛选。
8.2 同步历史
展示：
• batch_id。
• 环境。
• target。
• 操作类型。
• 规则变更数量。
• 执行结果。
• 是否回滚。
• 开始时间。
• 结束时间。
• 错误详情。
8.3 人工触发同步
支持对指定环境、target 发起同步。
要求：
• 操作前提示同步影响。
• 后端校验权限。
• 同一个 target 已有同步任务时拒绝重复执行或返回已有任务。
• 前端展示任务执行状态。
• 不允许前端直接操作 Prometheus 文件和 reload 接口。
接口：
• GET /api/alarms/rule-sync/states
• GET /api/alarms/rule-sync/logs
• GET /api/alarms/rule-sync/logs/{batch_id}
• POST /api/alarms/rule-sync/trigger
9. API 通用规范
9.1 响应结构
复用 GoRDS 现有 API 响应规范。如果没有统一规范，可采用：
[代码块]
分页参数：
• page
• page_size
分页返回：
[代码块]
具体响应字段应与 GoRDS 既有接口保持一致，不要为告警中心单独建立另一套响应规范。
9.2 错误处理
错误响应需要包含：
• 稳定的错误码。
• 可读错误信息。
• 必要的字段校验错误。
前端根据错误码展示信息，不依赖解析后端异常堆栈。
9.3 权限控制
建议按模块定义权限：
权限
说明
alarm:event:view
查看告警
alarm:event:process
处理告警
alarm:rule:view
查看规则
alarm:rule:manage
管理规则
alarm:route:manage
管理告警路由
alarm:receiver:manage
管理接收组
alarm:silence:view
查看静默
alarm:silence:manage
管理静默
alarm:sync:view
查看同步状态
alarm:sync:trigger
手动触发同步
权限需要接入 GoRDS 现有 RBAC，不能在告警中心自行维护用户和角色。
9.4 API 安全
• 用户 API 复用 GoRDS 登录认证。
• 内部 API 与用户 API 分离。
• 内部 Rule Sync API 使用独立身份认证。
• Webhook API 使用独立身份认证。
• 所有管理接口执行权限校验。
• 敏感凭证不得出现在响应和普通日志中。
10. 前后端交互约束
1. 前端只负责数据展示和用户交互。
2. 规则继承由后端完成。
3. 告警路由由后端完成。
4. 静默匹配由后端完成。
5. 通知发送由 Worker 完成。
6. Prometheus 规则发布由 Rule Sync CLI 完成。
7. CMDB 资产信息来自 GoRDS 集群元数据表（同库 join），无外部资产查询链路。
8. 所有关键写操作必须记录审计。
9. 长时间任务使用任务 ID 查询执行状态。
10. 所有列表接口必须支持分页。
11. 实施步骤
1. 检查 GoRDS 现有前端框架、路由、组件库和 RBAC。
2. 增加告警中心菜单和页面路由。
3. 实现告警总览和事件列表。
4. 实现事件详情、确认和处理。
5. 实现模板、服务规则和实例规则页面。
6. 实现接收组和 alarm-key 管理。
7. 实现告警路由管理。
8. 实现静默管理。
9. 实现规则同步状态和历史页面。
10. 对接后端 API 并完成权限验证。
12. 验收标准
• 告警中心菜单接入 GoRDS。
• 所有页面遵循现有 UI 规范。
• 告警列表支持筛选、分页和详情查看。
• 规则模板支持完整 CRUD。
• 服务和实例规则支持查看、修改及恢复默认。
• 接收组和路由配置可以正常管理。
• 静默支持创建、查询和解除。
• 告警事件支持确认、处理和完成。
• 可以查询通知发送记录。
• 可以查看规则同步状态和历史。
• 人工触发同步具备权限和并发保护。
• 敏感凭证不会通过前端接口明文暴露。
13. 一期明确不做
• 不建设独立前端系统。
• 不重复实现 Prometheus 和 Alertmanager 管理界面。
• 不允许前端直接操作 Prometheus。
• 不建设复杂告警可视化分析。
• 不建设复杂报表和自定义大屏。
• 不在前端实现规则继承、路由匹配和静默判断