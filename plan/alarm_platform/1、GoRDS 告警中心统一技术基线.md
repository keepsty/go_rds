GoRDS 告警中心统一技术基线
本文档是 GoRDS 告警中心所有设计 Agent 和开发 Agent 的统一约束。
后续模块设计不得擅自改变本文档已经确认的技术决策。确实需要调整时，必须提出原因、影响范围和替代方案，由主 Agent 确认后更新。

修订记录：2026-12-20 评审修订——D017 调整为一期不引入 Redis 静默缓存；新增 D021～D024；alarm_key_route 纳入规则管理核心表；alarm_instance_rule 增加 env 冗余列。
修订记录：2026-12-20 补充澄清——CMDB 并非外部系统，指 GoRDS 自身的集群元数据表（database_servicegroup / database_instance / hosts）；D004 释义更新，env 值域对齐 environment 字段（prod/rc/k8s/press）。
修订记录：2026-12-20 决策补充——D012 更新（显式删除事务内级联删除告警数据）；新增 D025～D027（元数据通用 db_type 扩展、默认绑定规则、offline 屏蔽与删除级联）。
1. 项目基本信息
项目
约定
项目名称
GoRDS 告警中心
项目方式
基于现有 GoRDS 二次开发
部署方式
企业内网、私有化部署
规则管理中心
GoRDS
指标采集和计算
Prometheus
告警路由
Alertmanager
资产来源
GoRDS 集群元数据（database_servicegroup / database_instance / hosts，本文档统称 CMDB）
业务数据存储
GoRDS 现有数据库体系
缓存
Redis
规则同步
独立 CLI
告警处理
GoRDS API + Worker
2. 统一业务术语
术语
定义
env
环境，对应集群元数据 environment 字段（0:prod 1:rc 2:k8s 3:press）；告警中心内部统一使用字符串值（prod/rc/k8s/press），与元数据数值的映射由代码常量约定
service
GoRDS 管理的数据库服务，对应集群元数据 database_servicegroup（集群）
service_id
服务唯一标识
service_type
数据库类型，取自集群元数据扩展的 db_type 字段（mysql/tidb/doris/clickhouse 等，见 D025）
instance
数据库实例，对应集群元数据 database_instance
instance_id
实例唯一标识（database_instance.id）
template
告警规则模板
template_id
告警模板 ID
instance_rule
服务实例与告警模板的绑定规则
alarm-key
告警分类和通知路由标识
severity
告警等级，例如 critical、warning
receiver
告警接收组
fingerprint
Alertmanager 告警指纹
silence
临时静默策略
desired_hash
当前期望规则摘要
applied_hash
最近一次成功发布规则摘要
batch_id
一次规则同步批次标识
所有模块统一使用上述术语，避免同一个概念出现多种命名。
3. 已确认的技术决策
编号
决策
一期要求
D001
GoRDS 作为告警管理中心
必须
D002
Prometheus 负责指标和规则计算
必须
D003
Alertmanager 负责告警路由和 Webhook
必须
D004
集群元数据（database_servicegroup / database_instance / hosts，统称 CMDB）作为服务实例拓扑来源；元数据与告警业务数据同在 GoRDS 数据库，不存在外部 CMDB 系统
必须
D005
实例是规则管理的最小粒度
必须
D006
规则默认继承模板
必须
D007
自定义规则保存完整规则快照
必须
D008
自定义规则不受模板更新覆盖
必须
D009
规则同步通过 GoRDS 内部 API
必须
D010
Rule Sync CLI 独立运行
必须
D011
规则同步使用 Hash 对比
必须
D012
对账兜底的规则删除必须具备保护机制；通过 GoRDS 接口显式删除集群/实例时，在同一事务内同步删除告警规则相关数据
必须
D013
规则发布必须支持校验和回滚
必须
D014
告警事件使用 fingerprint 识别
必须
D015
告警生命周期和人工处理状态分离
必须
D016
告警通知异步处理
必须
D017
一期静默判断直接查询 MySQL，不引入 Redis 静默缓存
必须
D018
MySQL 是静默唯一事实来源
必须
D019
一期不增加完整业务 Version
必须
D020
二期再考虑服务级、实例级和发布级 Version
暂不实现
D021
alarm-key 在同一环境内全局唯一，不同数据库类型不允许同名 alarm-key
必须
D022
Alertmanager 仅配置指向 GoRDS 的单一 Webhook receiver，分组参数与 repeat_interval 与 GoRDS 通知策略对齐
必须
D023
fingerprint 身份仅由注入的最小稳定标签集决定，annotations 不参与
必须
D024
规则同步状态按 (env, target_id) 单行维护，不做规则级状态表
必须
D025
集群元数据扩展通用数据库类型与部署形态字段（db_type：mysql/tidb/doris/clickhouse 等；部署形态一期由 environment 的 k8s 枚举表达，保留独立维度扩展空间），告警 service_type 取自 db_type，新增类型零改造适配
必须
D026
新集群默认按 (db_type, env) 自动绑定模板库中匹配的启用模板；MySQL 生产集群默认绑定 service_type=mysql、env=prod 的全部启用模板
必须
D027
offline/mantain 实例屏蔽其告警规则（不生成有效规则、不删数据）；通过 GoRDS 接口显式删除实例/集群时，在同一事务内同步删除告警规则相关数据（D012）
必须
4. 统一数据模型约束
4.1 规则管理
核心表：
• alarm_instance_rule
• alarm_rule_template
• alarm_service_template
• alarm_key_config
• alarm_key_route
• alarm_receiver
规则继承约定：
[代码块]
alarm_instance_rule 主要字段：
字段
说明
id
主键
service_id
服务 ID
instance_id
实例 ID
env
环境（冗余列，须与模板 env 一致）
template_id
模板 ID
is_custom
是否自定义
data
自定义完整规则快照
is_enabled
是否启用
created_at
创建时间
updated_at
更新时间
唯一约束：
[代码块]
明确约束：
• 不增加 is_muted。
• 不增加 sync_status。
• 不增加 version。
• 静默使用独立表。
• 同步状态使用独立表。
4.2 模板
alarm_rule_template 必须包含：
• template_name
• service_type
• env
• alarm_key
• severity
• query_expr
• duration
• summary
• description
• labels
• annotations
• is_enabled
模板属于特定环境，不能直接跨环境混用。
4.3 服务模板绑定
alarm_service_template 表示服务期望使用哪些告警模板。
核心字段：
• service_id
• service_type
• env
• template_id
• is_enabled
• created_at
• updated_at
CMDB 定义当前实例集合，服务模板绑定定义期望规则集合，实例规则表保存实际实例级关联。
4.4 alarm-key 和接收组
alarm_key_config 负责维护：
[代码块]
约束：
• 一个数据库可有多个 alarm-key。
• 同一等级可以配置多个接收组。
• 不发送通知也必须保留告警事件。
• 必须区分环境。
• 机器人凭证不能明文返回前端。
• 接收组和机器人配置与 Prometheus Rule 文件分离。
不要将一个 alarm-key 简化成只能对应一个机器人。
5. 规则同步约束
核心表：
• alarm_rule_sync_state
• alarm_rule_sync_log
alarm_rule_sync_state 按 (env, target_id) 单行维护整体同步状态，规则级变更明细由同步日志承载（D024）。
5.1 Hash 机制
字段
含义
desired_hash
当前期望规则摘要
applied_hash
最近一次成功应用摘要
sync_status
当前同步状态
last_sync_time
最近同步时间
last_error
最近同步错误
只有 Prometheus 确认成功加载后才能更新 applied_hash。
5.2 同步流程
[代码块]
5.3 删除保护
删除分两条路径（D012、D027）：
主路径——显式删除：通过 GoRDS 接口删除集群/实例时，在同一事务内级联删除告警规则相关数据。
兜底路径——对账保护：对账发现记录消失（绕过接口的直接删库）时，必须实现：
1. 实例首次消失进入 DELETE_PENDING。
2. 至少经过两次完整对账确认。
3. 删除保护时间。
4. 删除数量和比例阈值。
5. 超阈值暂停自动删除。
发布保护（两条路径共同依赖）：
9. 发布前保存上一份成功规则文件。
10. 发布失败恢复上一份成功配置。
建议初始阈值：
• 单次删除超过 10 条发出预警。
• 删除超过总规则数 10% 暂停自动删除。
• 删除超过 30% 需要人工确认。
这些数值是初始建议，最终应支持按环境和目标配置。
5.4 第一阶段版本策略
不建设完整业务 Version。
采用：
• desired_hash。
• applied_hash。
• batch_id。
• 同步批次日志。
• 最近一次成功规则文件快照。
第二阶段考虑：
• 服务级 Version。
• 实例级 Version。
• 发布级 Release Version。
6. 告警事件约束
核心表：
• alarm_event
• alarm_notify_log
6.1 告警生命周期
[代码块]
告警生命周期和人工处理状态分离。
生命周期：
• FIRING
• RESOLVED
人工处理：
• PENDING
• ACKNOWLEDGED
• PROCESSING
• PROCESSED
不能用人工处理状态覆盖告警生命周期。
6.2 fingerprint
• 使用 Alertmanager 提供的 fingerprint。
• 相同告警重复推送应幂等更新。
• 告警恢复更新对应事件。
• 同一 fingerprint 恢复后再次触发，需要建立新的事件生命周期。
• 不能因为 fingerprint 唯一约束而覆盖历史生命周期。
• 注入标签必须最小化且值稳定，annotations 不参与 fingerprint 计算：标签值变化会产生新 fingerprint，导致同一告警被拆成多个生命周期（D023）。
具体事件表唯一约束及活跃事件识别方案，由 Agent 3 设计并在跨模块审查中确认。
7. 通知约束
通知路由：
[代码块]
必须支持：
• 一个 alarm-key 对应多个接收组。
• 一个接收组对应多个通知渠道的扩展能力。
• 不通知策略。
• 通知去重。
• 通知冷却。
• 失败重试。
• 发送结果记录。
通知失败不能影响告警事件持久化。
8. 静默约束
核心表：
• alarm_silence
静默范围：
• SERVICE
• INSTANCE
• ALARM_KEY
可选限定：
• env
• severity
• start_time
• end_time
存储策略：
组件
职责
MySQL
持久化静默配置，唯一事实来源
Redis
二期引入静默匹配缓存（一期不使用）
定时任务
到期状态更新（仅展示与统计用途）
执行约束：
• 新增：先 MySQL，后 Redis。
• 解除：先更新 MySQL，再删除 Redis。
• Redis 故障：降级查询 MySQL。
• 静默只抑制通知，不停止规则计算。
• 到期静默必须自动失效。
• 必须防止缓存写入失败造成错误通知。
9. 模块职责边界
模块
负责
不负责
规则管理
模板、实例规则、alarm-key
Prometheus 规则计算
CMDB 对账
服务实例拓扑同步
发送告警通知
Rule Sync
规则生成、校验、发布
告警事件处理
Prometheus
指标采集和规则计算
业务告警处理状态
Alertmanager
分组、路由、Webhook
GoRDS 业务数据管理
告警事件
告警生命周期
指标计算
通知 Worker
静默判断、通知发送
规则生成
前端
配置、查询和操作
直接修改底层规则文件
10. 安全和可靠性约束
1. Rule Sync CLI 使用独立服务身份认证。
2. 服务身份需要环境级授权。
3. 所有规则发布操作记录审计。
4. 机器人 Webhook 和 Token 加密存储。
5. 前端密钥脱敏。
6. Webhook 必须具备身份验证和请求校验。
7. 通知发送必须具备重试和幂等保护。
8. 同步任务必须防止多实例并发覆盖。
9. 规则发布采用临时文件、校验和原子替换。
10. 不允许规则同步异常影响现有生产规则。
11. Agent 协作规范
11.1 角色
Agent
负责模块
主 Agent
总体架构、统一决策、文档整合
Agent 1
告警规则管理和数据模型
Agent 2
CMDB 对账和规则同步
Agent 3
告警事件和通知
Agent 4
静默和告警处理
Agent 5
前端和 API
Agent 6
部署、测试和生产准入
审查 Agent
跨模块设计审查
11.2 输出要求
每份技术设计必须包含：
1. 设计目标。
2. 模块职责和边界。
3. 总体架构。
4. 核心业务流程。
5. 数据库设计。
6. API 接口设计。
7. 异常处理。
8. 并发、幂等和重试。
9. 部署和运行要求。
10. 实施步骤。
11. 验收标准。
12. 待决策事项。
11.3 变更规则
Agent 不得自行修改已经确认的统一技术决策。
发现问题时必须输出：
• 当前决策。
• 存在的问题。
• 修改建议。
• 影响模块。
• 兼容性影响。
由主 Agent 确认后统一更新。
11.4 文档引用
模块文档应引用：
• 本文档中的统一术语。
• 总体建设方案中的架构边界。
• 其他模块已经确认的 API 契约。
禁止复制一份不同版本的基础数据模型。
12. 待确认事项
以下事项需要在对应模块设计时确认，不能作为已冻结决策：
事项
负责 Agent
集群元数据 db_type / 部署形态字段改造后的取值规范与存量数据迁移方案（db_type 与现有 middleware/ha_type 字段的归并关系）
Agent 1、2
事件与通知数据保留周期与归档策略
Agent 6
Prometheus 多集群、多目标发布方式
Agent 2
Rule Sync CLI 的具体部署和认证机制
Agent 2
Alertmanager Webhook 的具体接入拓扑
Agent 3
fingerprint 对应多次生命周期的事件模型
Agent 3
通知去重窗口和冷却时间
Agent 3
静默匹配优先级和缓存一致性实现
Agent 4
GoRDS 现有权限模型如何复用
Agent 5
Prometheus 数据源管理与采集配置边界
Agent 6
13. 设计完成标准
所有模块文档完成后，必须满足：
• 数据模型统一。
• 接口定义一致。
• 模块职责无重叠。
• 核心业务流程闭环。
• 异常处理明确。
• 删除和发布具备安全保护。
• 告警事件与通知解耦。
• 静默具备故障降级能力。
• 文档可以直接指导后续 AI Agent 开发。