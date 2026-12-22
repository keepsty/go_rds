CMDB资产对账与规则同步设计
1. 文档目标
本文定义 CMDB 资产对账和 Prometheus 规则同步的技术实现，作为 AI Agent 开发依据。
核心目标：
 • 自动发现集群元数据（database_servicegroup / database_instance）中新增、变更、删除的数据库服务和实例。
 • 自动维护服务模板绑定及实例规则记录。
 • 对资产删除进行保护，避免元数据误删或直接删库操作导致大量规则被误删。
 • 将 GoRDS 中的有效规则同步到 Prometheus。
 • 支持增量同步、规则校验、原子发布、失败回滚。
 • 保证同步过程可追踪、可重试、可审计。
2. 模块架构
2.1 组件划分
组件
职责
Reconcile Worker（GoRDS 内部定时任务，复用现有 cron 框架）
定时读取集群元数据，执行资产对账
Rule Sync API
向同步组件提供完整有效规则
Rule Sync CLI
获取规则、生成 Prometheus Rule、执行发布
Prometheus
加载规则并执行指标计算
MySQL
保存集群元数据、资产规则关系、同步状态和同步日志
Redis
分布式锁及必要的短期状态缓存
Reconcile Worker 作为 GoRDS 进程内定时任务运行，不需要独立部署；Rule Sync CLI 独立部署、独立运行。
本文档中 CMDB 一词指 GoRDS 自身的集群元数据表（database_servicegroup 集群、database_instance 实例、hosts 主机），不是外部系统；元数据与告警业务数据同在 GoRDS 数据库中。
2.2 架构流程
        集群元数据（GoRDS DB）
                  |
                  v
        Reconcile Worker（内部 cron）
                  |
          资产完整性校验
                  |
          服务/实例对账
                  |
                  v
                GoRDS
          +-------+--------+
          |                |
     规则管理数据       Rule Sync API
                           |
                           v
                     Rule Sync CLI
                           |
                    获取完整有效规则
                           |
                    生成 Prometheus Rule
                           |
                     promtool 校验
                           |
                       原子发布
                           |
                           v
                       Prometheus
                           |
                     检查加载状态
                           |
                     更新同步状态
3. CMDB 资产对账设计
3.1 对账原则
集群元数据（本文档仍沿用 CMDB 称呼）是服务和实例拓扑的唯一来源，GoRDS 不允许自行创建与元数据脱离的正式资产关系。
元数据与告警业务数据同在 GoRDS 数据库，对账本质是同库内两批表的一致性维护，不存在外部 CMDB API 失败、分页不完整等外部依赖故障模式。
对账遵循以下原则：
 1. 新增集群和实例自动创建对应规则关系。
 2. 资产变更时更新对应资产信息。
 3. 资产消失不能立即删除规则，必须经过保护流程。
 4. 自定义实例规则不得被模板更新覆盖。
 5. 对账操作必须幂等，可重复执行。
 6. 实例 status 为 offline/mantain 时视为下线维护，不触发删除流程；仅物理删除的记录才进入消失流程。
 7. 对账任务与集群删除接口的竞态由数据库事务和条件更新处理，见 4.5。
3.2 对账范围
主要维护以下关系：
 • 服务与告警模板的绑定关系：alarm_service_template
 • 实例与告警模板的规则关系：alarm_instance_rule
服务模板绑定由 GoRDS 管理，CMDB 对账负责根据服务类型、环境等信息完成必要的实例规则维护，不擅自修改用户主动配置的模板绑定。
服务与实例的展示信息（名称、环境、负责人等）直接从集群元数据表 join 获取：元数据与告警业务数据同库，告警事件列表、规则管理页面通过 servicegroup_id / instance_id 关联 database_servicegroup、database_instance、hosts 即可，不需要额外资产快照表。
3.3 新增服务和实例
处理流程：
 1. 从集群元数据表读取服务及实例拓扑（database_servicegroup join database_instance、hosts）。
 2. 校验服务 ID、实例 ID、环境、服务类型等必要字段。
 3. 查询服务已绑定的告警模板。
 4. 根据服务绑定关系，为新实例创建 alarm_instance_rule。
 5. 新建记录默认设置：
    ◦ is_custom = 0
    ◦ data = NULL
    ◦ is_enabled = 1
 6. 已存在的记录不重复创建。
规则采用模板继承机制，实例不保存重复的默认规则内容。
默认绑定（基线 D026）：新集群按 (db_type, env) 自动创建与模板库中匹配启用模板的 alarm_service_template 绑定及对应实例规则；MySQL 生产集群即自动绑定 service_type=mysql、env=prod 的全部启用模板。有匹配模板才绑定，无匹配则仅建立拓扑关联，不产生规则。
实例创建与状态无关：offline 实例同样建立规则关系，但被有效规则生成排除（见 3.6）。
3.4 模板绑定变化
服务新增模板绑定时：
 • 为该服务下所有有效实例创建对应实例规则关系。
 • 已存在记录保持不变。
 • 新增记录默认继承模板。
服务解除模板绑定时：
 • 不立即物理删除实例规则记录。
 • 将对应关系标记为待清理。
 • 确认解绑后，根据删除保护策略清理。
 • 自定义实例规则需要保留审计记录，不能无记录直接删除。
模板绑定的启用状态发生变化时，应同步影响该模板对应的有效规则，但不能修改实例自定义快照。
模板绑定的新增与解除不需要显式触发即时对账：一期由对账 Worker 周期性全量对账幂等兜底，变更最迟在下个对账周期生效；如需加速，可在绑定变更事务中写入待对账标记，Worker 优先处理。
3.5 模板规则更新
模板规则发生变化时：
 • 默认实例继续继承最新模板。
 • is_custom = 1 的实例继续使用自己的 data 快照。
 • 不需要批量更新默认实例规则内容。
 • Rule Sync API 返回解析后的最终有效规则。
对账 Worker 不负责计算最终 Prometheus 表达式。

3.6 实例状态变更（offline 屏蔽）
实例 status 在 online / offline / mantain 之间变化时：
 • 不增删实例规则数据，仅影响有效规则集合。
 • offline / mantain 实例被排除在有效规则之外（Rule Sync API 过滤），Prometheus 侧不再产生其告警。
 • 恢复 online 后自动重新纳入，经下轮 Rule Sync 同步生效。
 • 状态变化改变期望规则集合（desired_hash），由下一轮同步自然发布，无需额外触发机制。
状态本身以 database_instance.status 为准，不冗余存储；对账 Worker 每轮对账顺带反映最新状态。

4. 资产删除保护
4.1 删除状态
实例消失后不立即删除规则关系，采用待删除状态。
建议增加资产对账状态字段或独立的资产待删除记录，用于记录：
 • service_id
 • instance_id
 • status
 • first_missing_at
 • last_missing_at
 • confirm_after
 • last_reconcile_batch_id
状态：
ACTIVE
  |
  | 首次在对账快照中发现记录已物理删除
  v
DELETE_PENDING
  |
  | 再次完整对账仍不存在
  | 且满足保护时间
  v
DELETE_CONFIRMED
  |
  v
CLEANED
实例重新出现时：
DELETE_PENDING -> ACTIVE
4.2 删除保护规则
初始建议：
保护项
策略
首次消失
只标记 DELETE_PENDING
二次确认
下一次完整对账仍不存在
最小确认间隔
至少 10 分钟
普通规则保护期
至少 30 分钟
单次删除超过 10 条
产生告警
删除比例超过 10%
暂停自动删除
删除比例超过 30%
强制人工确认
上述阈值需要配置化，按环境和 Prometheus target 独立计算。
4.3 禁止删除的情况
以下情况禁止执行任何自动删除：
 • 删除数量或比例超过安全阈值。
 • 对账事务执行失败或数据校验异常。
 • 元数据表中实例记录仍存在（含 offline/mantain 状态）。
删除操作必须记录批次、对象、原因和执行结果。

4.4 删除前备份
执行 Prometheus 规则删除前：
 1. 保存最近一次成功发布的规则文件。
 2. 计算本次计划删除数量。
 3. 执行删除阈值检查。
 4. 通过后才能进入发布流程。
元数据删除保护和 Prometheus 发布保护是两层独立保护，不能相互替代。

4.5 与集群删除接口的竞态
集群和实例的删除主入口是 GoRDS 现有的集群管理 API（硬删除），对账周期内资产的消失也主要由该入口产生。两类保护并存：
1. 集群删除 API（主路径）：在同一数据库事务内同步删除告警规则相关数据——实例删除级联删除 alarm_instance_rule（含自定义快照），集群删除级联删除 alarm_service_template 及其下全部实例规则；Prometheus 侧规则由 desired_hash 变化经 Rule Sync 下轮发布删除（基线 D012、D027）。
2. 对账 Worker：发现记录消失时按 4.1 状态机进入 DELETE_PENDING，经二次确认与保护期后才清理规则关系，兜住绕过检查的直接删库操作。
3. 双方都以元数据表记录存在性为准：Worker 用条件更新（WHERE status=DELETE_PENDING）防止与删除 API 并发时的重复处理，删除 API 不得直接清理告警规则表以外的删除保护状态。
5. Rule Sync API 设计
Rule Sync CLI 不直接访问 GoRDS 数据库，通过内部 API 获取规则。
5.1 API 职责
Rule Sync API 负责：
 • 根据环境和 Prometheus target 查询规则。
 • 解析模板继承关系。
 • 读取实例自定义规则。
 • 过滤禁用规则与 offline/mantain 实例的规则。
 • 关联 alarm-key 和通知路由配置。
 • 返回 Prometheus 可直接使用的完整规则数据。
 • 返回期望规则 Hash 和必要的同步元数据。
CLI 不负责理解 GoRDS 的模板继承和实例自定义逻辑。
5.2 API 示例
GET /internal/alarm/rules
请求参数：
{
  "env": "prod",
  "target_id": "prometheus-prod-01"
}
返回示例：
{
  "target_id": "prometheus-prod-01",
  "env": "prod",
  "desired_hash": "sha256:xxxx",
  "rules": [
    {
      "service_id": "service-001",
      "instance_id": "instance-001",
      "template_id": 1001,
      "alarm_key": "tidb",
      "severity": "critical",
      "alert": "TiDBHighCPU",
      "expr": "cpu_usage > 90",
      "for": "5m",
      "labels": {
        "env": "prod",
        "service_id": "service-001",
        "instance_id": "instance-001",
        "alarm_key": "tidb",
        "severity": "critical"
      },
      "annotations": {
        "summary": "TiDB CPU 使用率过高"
      },
      "routes": [
        {
          "receiver_id": 100,
          "notify_enabled": true
        }
      ]
    }
  ]
}
字段仅为接口示例，正式字段以 GoRDS 规则管理模块的数据结构为准。
5.3 API 约束
 • 仅允许内部同步组件访问。
 • 使用独立身份认证。
 • 按环境和 target 授权。
 • 不返回机器人 webhook、secret 等敏感凭证。
 • 返回完整有效规则，不要求 CLI 二次解析继承关系。
 • 支持分页或大结果集分批获取。
 • 必须保证一次同步获取的数据具有一致性，避免分页期间规则发生变化造成数据不完整。
 • 返回数据需要包含稳定的规则标识。
如果采用分页，应使用一致性快照或数据版本标识，确保整个批次的数据来自同一逻辑快照。
5.4 同步结果回写接口
CLI 发布完成后必须将结果回写 GoRDS；前端展示的同步状态与历史以回写数据为准。
POST /internal/alarm/sync-result
请求字段：
• batch_id：同步批次标识。
• env、target_id。
• result：SUCCESS / FAILED / ROLLED_BACK。
• applied_hash：仅 result=SUCCESS 时携带。
• total_rules、added_count、updated_count、deleted_count。
• error_message、rollback_result。
• started_at、finished_at。
约束：
1. 使用与规则查询相同的内部身份认证。
2. 按 batch_id 幂等，重复回写不产生重复日志。
3. 仅 result=SUCCESS 允许更新 applied_hash。
4. 回写失败不影响 Prometheus 已生效的规则状态；CLI 本地记录结果并在下一轮同步前重试回写。
6. Rule Sync CLI 设计
6.1 部署方式
Rule Sync CLI 作为独立进程部署，不嵌入 GoRDS Web 服务。
建议运行方式：
 • 每个环境配置独立 target。
 • 默认每 10 分钟执行一次。
 • 支持人工触发。
 • 支持指定环境和 target 执行。
 • 同一个 target 同一时间只允许一个同步任务执行。
CLI 配置至少包含：
gorDS:
  api_url: "http://gords-internal"
  token: "${GORDS_SYNC_TOKEN}"

sync:
  interval: 10m
  timeout: 5m
  lock_ttl: 10m

targets:
  - id: prometheus-prod-01
    env: prod
    rule_dir: /etc/prometheus/rules
    reload_url: http://prometheus:9090/-/reload
实际配置需要根据现有 Prometheus 部署方式调整，不能假设所有环境共用一个 Prometheus 集群。
6.2 同步流程
开始同步
   |
获取 target 锁
   |
调用 Rule Sync API
   |
获取完整有效规则
   |
计算规则 Hash
   |
与 applied_hash 比较
   |
   +-- 相同 --> 结束
   |
   +-- 不同
         |
      生成规则文件
         |
      生成变更计划
         |
      检查删除阈值
         |
      promtool check rules
         |
      保存上一份成功配置
         |
      写入临时文件
         |
      原子替换规则文件
         |
      触发 Prometheus reload
         |
      检查 Prometheus 加载状态
         |
      +-- 成功 --> 更新 applied_hash
         |
         +-- 失败 --> 恢复上一份配置
发布成功或失败后，调用 5.4 的回写接口更新 GoRDS 中的同步状态、applied_hash 与批次日志；CLI 本地状态仅作过程记录，GoRDS 侧以回写数据为准。
6.3 规则生成
CLI 将 API 返回的完整有效规则转换成 Prometheus Rule YAML。
建议按照环境、服务类型或 target 拆分规则文件，避免单个文件过大或单个文件错误影响全部规则。
生成规则时必须保证：
 • Alert 名称稳定。
 • 标签包含环境、服务、实例、alarm-key 和 severity。
 • annotations 保留必要的告警描述。
 • 不将 webhook、机器人地址写入 Prometheus Rule。
 • 不在 CLI 内重新实现模板继承。
 • 不在 CLI 内自行推导接收组关系。
alarm_key_route 的路由关系由 GoRDS 负责解析。CLI 消费接口返回的路由信息或同步契约，不重复实现路由匹配逻辑。
6.4 Hash 增量同步
使用规则内容计算 desired_hash。
Hash 计算需要：
 1. 对规则按稳定标识排序。
 2. 对 JSON/YAML 数据进行规范化。
 3. 排除更新时间等非规则字段。
 4. 对最终规则内容计算 SHA256。
判断逻辑：
条件
操作
desired_hash = applied_hash
无需发布
desired_hash != applied_hash
生成变更计划
API 获取失败
不发布
规则校验失败
不发布
Prometheus 加载失败
回滚
只有 Prometheus 确认成功加载后，才允许更新 applied_hash。
不能在文件写入成功或 reload 请求返回成功时提前更新。
7. 发布安全机制
7.1 发布前校验
发布前必须执行：
 1. 检查 API 返回数据完整性。
 2. 检查规则标识是否重复。
 3. 检查必要标签和表达式。
 4. 检查删除数量和比例。
 5. 执行 promtool check rules。
 6. 确认目标 Prometheus 可用。
任何校验失败都必须终止本次发布。
7.2 原子发布
建议采用以下步骤：
 1. 在规则目录同一文件系统下生成临时目录。
 2. 写入本次规则文件。
 3. 执行 promtool 校验。
 4. 保存当前成功规则文件快照。
 5. 原子切换规则文件。
 6. 触发 Prometheus reload。
 7. 检查 Prometheus 实际加载状态。
不能直接覆盖正在使用的规则文件。
如果 Prometheus 不支持当前配置方式下的原子目录切换，应采用可恢复的文件替换策略，并在部署前验证。
7.3 发布成功判断
至少检查：
 • Prometheus reload 请求成功。
 • Prometheus targets/rules 接口可正常访问。
 • 本次目标规则已出现在 Prometheus 加载结果中。
 • 不存在本次发布引入的规则加载错误。
确认成功后：
 • 更新 applied_hash。
 • 更新 last_sync_time。
 • 更新 sync_status = SUCCESS。
 • 写入同步日志。
7.4 失败回滚
出现以下情况必须回滚：
 • promtool 校验失败。
 • 文件替换失败。
 • reload 失败。
 • Prometheus 规则加载状态异常。
 • 发布后规则未按预期生效。
回滚步骤：
 1. 恢复上一份成功规则文件。
 2. 再次触发 Prometheus reload。
 3. 检查旧规则是否恢复。
 4. 保留原有 applied_hash。
 5. 更新同步状态为 FAILED。
 6. 记录错误原因和回滚结果。
如果回滚也失败，必须产生高优先级告警，并保留现场文件供人工处理。
8. 同步状态与日志
8.1 alarm_rule_sync_state
保存当前规则同步状态。
同步状态按 target 维度单行维护，不做规则级状态表（基线 D024）：desired_hash 与 applied_hash 本身就是 target 级整体快照摘要，与发布批次整体成败一致；规则级新增、修改、删除明细由同步日志承载统计。
核心字段：
字段
说明
env
环境
target_id
Prometheus target
desired_hash
当前期望规则摘要
applied_hash
最近一次成功应用摘要
sync_status
当前同步状态
last_sync_time
最近同步时间
last_error
最近错误信息
updated_at
更新时间
唯一键：
(env, target_id)
状态建议：
• PENDING
• SUCCESS
• FAILED
8.2 alarm_rule_sync_log
保存每次同步批次的执行记录。
建议字段：
 • batch_id
 • env
 • target_id
 • operation_type
 • total_rules
 • added_count
 • updated_count
 • deleted_count
 • result
 • error_message
 • rollback_result
 • started_at
 • finished_at
同步日志用于排障和审计，不承担当前状态存储职责。
8.3 一致性要求
 • desired_hash 表示 GoRDS 当前期望状态。
 • applied_hash 表示 Prometheus 最近一次成功应用状态。
 • 发布失败时不得更新 applied_hash。
 • 同一批次的规则状态更新必须具备事务或可恢复机制。
 • target 级发布成功后，才能将本批次相关状态统一标记成功。
9. 并发与幂等
9.1 并发控制
同一个 Prometheus target 只能存在一个发布任务。
建议使用 Redis 分布式锁：
alarm:rule-sync:lock:{target_id}
要求：
 • 获取锁失败则跳过本次执行。
 • 锁必须有 TTL。
 • 执行过程中定期续期。
 • 任务结束释放锁。
 • 锁失效后必须重新确认当前规则文件和 applied_hash，避免旧任务覆盖新任务。
如果部署环境不具备可靠 Redis 锁能力，可以使用数据库锁或单实例调度，但不能允许多个 CLI 无保护并发发布。
9.2 幂等要求
相同规则内容重复同步：
 • 不重复发布。
 • 不重复生成无意义的变更记录。
 • 不重复更新 applied_hash。
发布任务失败后重试：
 • 重新读取 GoRDS 最新规则。
 • 重新计算 Hash。
 • 重新生成变更计划。
 • 不直接使用上次失败批次的旧规则数据。
10. 异常处理
异常
处理方式
对账事务失败
记录错误，本周期不执行删除
实例短暂消失（误删后恢复）
进入 DELETE_PENDING，重新出现自动回 ACTIVE
元数据为空或骤降
终止本周期删除并告警
GoRDS API 不可用（CLI 侧）
不发布规则
规则数据不完整
终止发布
Hash 计算异常
终止发布
promtool 校验失败
不替换正式文件
Prometheus reload 失败
回滚
Prometheus 加载状态异常
回滚并告警
Redis 锁不可用
停止发布或采用已验证的备用锁机制
回滚失败
高优先级告警，人工介入
11. 实施步骤
建议按以下顺序开发：
 1. 集群元数据结构扩展（前置项，基线 D025）：database_servicegroup 增加通用数据库类型字段 db_type 与部署形态标识（一期由 environment 的 k8s 枚举表达，保留独立维度扩展空间），存量数据按现有集群归入 mysql 迁移。
 2. 实现集群元数据读取和对账任务（GoRDS 内部 cron），含默认绑定（D026）。
 3. 实现服务、实例规则关系自动对账。
 4. 实现实例消失保护和删除状态管理。
 5. 实现 Rule Sync API，返回完整有效规则（过滤禁用规则与 offline/mantain 实例）。
 6. 实现 Rule Sync CLI 和 target 配置。
 7. 实现 Prometheus Rule 文件生成。
 8. 实现 Hash 增量判断。
 9. 实现 promtool 校验、原子发布和 reload。
 10. 实现发布状态确认和失败回滚。
 11. 实现同步状态、日志、告警和人工触发入口。
12. 验收标准
集群元数据对账
 • 新增实例能够自动创建规则关系。
 • 模板绑定新增后能够自动补齐实例规则。
 • 新集群按 (db_type, env) 自动绑定匹配模板（MySQL 生产默认绑定 mysql+prod 模板）。
 • 实例 offline/mantain 后其告警规则从有效集合移除，恢复 online 后自动恢复。
 • 默认实例能够继承模板最新规则。
 • 自定义实例不受模板更新影响。
 • 元数据读不到或对账失败时不会触发删除。
 • 实例短暂消失不会立即删除规则。
 • 超过删除阈值时能够暂停自动删除。
Prometheus 同步
 • API 能够返回完整有效规则。
 • CLI 能够生成合法 Prometheus Rule。
 • 相同 Hash 不重复发布。
 • 规则变化能够正确识别新增、修改、删除。
 • promtool 校验失败不会影响线上规则。
 • Prometheus 加载成功后才更新 applied_hash。
 • 发布失败能够恢复上一份成功配置。
 • 同一个 target 不会发生并发覆盖。
运维能力
 • 支持定时同步。
 • 支持人工触发。
 • 可以查询最近同步结果。
 • 可以查询历史同步日志。
 • 同步失败有明确错误信息。
 • 删除和发布操作有审计记录。
13. 一期明确不做
 • 不引入完整规则 Version 体系。
 • 不建设复杂发布审批。
 • 不在 CLI 内实现规则继承逻辑。
 • 不在 GoRDS 内实现 Prometheus 指标计算。
 • 不将机器人 webhook 写入 Prometheus Rule。
 • 不允许元数据异常或对账失败时自动清理资产。
 • 不允许未经保护的批量删除。
 • 不允许多个同步任务并发覆盖同一个 target。
 • 不做规则级同步状态表，同步状态按 target 维度维护。
14. 开发前需要确认
以下内容必须在开发前结合现有环境确认：
 1. 集群元数据与告警术语的字段映射细则：service_id ↔ database_servicegroup.id、instance_id ↔ database_instance.id、env ↔ environment（0:prod 1:rc 2:k8s 3:press）、service_type ← 扩展后的 db_type 字段（mysql/tidb/doris/clickhouse 等）；db_type 与现有 middleware/ha_type 字段的归并关系及存量数据迁移方案。
 2. Prometheus 数据源与集群元数据的 target 划分关系（哪个集群的实例由哪个 Prometheus 采集）。
 3. Prometheus 的实际部署数量和 target 划分。
 4. Prometheus 规则文件目录、配置加载方式及 reload 权限。
 5. Prometheus 是否启用 --web.enable-lifecycle，或采用其他 reload 方式。
 6. Rule Sync CLI 的部署位置和网络连通性。
 7. GoRDS 现有 Redis、任务调度及内部 API 认证规范。
 8. database_instance / hosts 数据的写入与删除入口：当前仓库未见其写入代码，疑似由外部工具直接写库。若实例删除发生在 GoRDS 之外，事务内级联删除（D027 主路径）无法覆盖，对账保护状态机将成为唯一防线，保护期与阈值需按该风险设定；需确认删除动作的实际入口后再定主次。
以上内容属于部署适配项，不得由 Agent 根据假设直接写死。
交付要求： Agent 2 完成后，需与 Agent 1 对齐 alarm_rule_template、alarm_service_template、alarm_instance_rule、alarm_rule_sync_state、alarm_rule_sync_log 的字段及接口契约，再进入开发。