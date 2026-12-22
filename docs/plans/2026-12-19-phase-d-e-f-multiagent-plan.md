# GoRDS 阶段 D/E/F 多 Agent 协作实现计划

> **面向 AI 代理的工作者：** 沿用 subagent-driven-development 流程（实现→规格审查→质量审查→修复→重审），步骤使用复选框跟踪。
> 基线：`yky-adapter` 分支，阶段 B/C 已完成（提交至 5529a4d）。**严格按 D→E→F 顺序推进，不并行启动不同阶段。**
> 通用红线：文件白名单隔离、TDD、agent 不自行 commit（控制者路径限定提交）、不触碰其他会话并行改动（salt 删除/cluster 未提交改动）、npm 用 nvm PATH、不修改 models 列 gorm tag（列扩展走迁移脚本）。

**目标：** 交付 plan.md 阶段 D（慢查询采集与分析）、E（自动巡检与健康评估）、F（备份恢复管理），含后端模块、采集/巡检可独立部署入口、前端页面、迁移脚本与测试。

**技术栈：** 沿用 Go/Gin/GORM + robfig/cron + go-redis；指纹复用 pkg/query.Fingerprint；通知复用 pkg/notifier；零新增第三方依赖（采集/巡检全部走 SQL/驱动既有能力）。

---

## 阶段 D：慢查询采集与分析

### 架构决策

- 采集与检索分离：**采集器可独立部署**（`backend/cmd/collector` 独立二进制，共享 internal 包），GoRDS 主服务只做配置、检索入口与审计——满足 plan.md 8.1 "独立部署" 且不引入微服务。
- 分析存储：同实例独立数据库 `go_rds_slowquery`（collector DSN 可配），避免写入业务库（plan 8.1）；表 `slow_queries`（标准字段 + SQL 原文）+ `collect_cursors`（断点续采）。
- 幂等去重：UNIQUE(instance_id, fingerprint, first_seen_ts_s)；重复批次静默跳过。
- 资源保护：单批上限、单条 SQL 长度截断、采集窗口与并发可配；失败退避；Redis SetNX 多副本互斥（复用 orders 模式）。

### 任务分解与依赖

```
Wave D1（1 agent 串行）  D1 数据模型/存储层 + D2 采集器框架（接口/标准化/去重/写入）
Wave D2（3 agent 并行）  D3a MySQL+TiDB 采集 | D3b ClickHouse+Doris 采集 | D3c Redis SlowLog 采集
Wave D3（2 agent 并行）  D5 collector 二进制+配置+调度 | D6 检索 API + 前端页面
Wave D4（1 agent）       D7 集成验证 + 全量回归
```

### D1+D2：模型/存储/框架

- 新建 `backend/internal/slowquery/`：`models/`（SlowQuery 记录 + CollectCursor）、`store/`（写入/去重/游标，独立 DSN）、`collect/`（Collector 接口 + Normalize + Fingerprint 复用 + 批量限流）。
- 标准字段（plan 8.3）：db_type/instance_id/db_name/fingerprint/sql 原文/用户@host/耗时 us/扫描行数/返回行数/错误/采集批次/源记录 ID；缺失指标留空不填零。
- TDD：store 去重/游标推进/截断/限流（store 测试用 DSN 门控 + sqlmock 式伪驱动，不引新依赖可用接口 mock）。

### D3a/b/c：各库采集实现（各自子目录，互不相交）

- `collect/mysql/`+`collect/tidb/`：TiDB 用 `information_schema.cluster_slow_query`；MySQL 用 `performance_schema.events_statements_history_long`（timer_wait 过滤）。
- `collect/clickhouse/`（system.query_log，type=QueryFinish 慢查询）+ `collect/doris/`（audit_log 表，耐ungszeit 判定）。
- `collect/redis/`：SLOWLOG GET（增量游标按递增序号）。
- 全部：DSN 门控集成测试（离线全跑，在线 t.Skip）；Fetch 返回标准化事件 + 游标。

### D5：collector 入口

- `backend/cmd/collector/main.go`：读独立配置（collector.yaml：GoRDS API 拉实例清单 or 直读平台库、各实例 enable/window/batch_limit、存储 DSN）。
- 调度：ticker 逐实例采集；Redis SetNX 锁防多副本重复；失败退避重试；实例级限流。
- 实例清单来源：直接读平台库 `insight_instances`（解密密码，collector 与平台同信）——配置简单化，注释标注后续可改 API 拉取。

### D6：检索 API + 前端

- 后端新模块 `internal/slowquery/`（routers/views/forms/services）：`/api/v1/slowquery/records`（分页/筛选 instance/db_type/时间窗/指纹/耗时阈值）+ `/api/v1/slowquery/summary`（聚合趋势，按天/按指纹 TopN）——只读 `go_rds_slowquery`（service 层独立 DB 连接或经 collector 共享 store 包只读方法）。
- 前端 `www/src/views/slowquery/`（列表/详情抽屉/简单趋势图）+ 路由注册（动态权限路由模块清单）+ `www/src/api/slowquery.js`。

### D 阶段验收（plan 8.5 对应）

- [ ] 去重幂等测试通过；游标断点续采测试通过
- [ ] MySQL 本地真实采集验证（performance_schema 有数据即跑）；TiDB/CH/Doris/Redis DSN 门控测试就绪
- [ ] 前端列表/详情/趋势可用；全量回归绿

---

## 阶段 E：自动巡检与健康评估

### 架构决策

- 巡检执行在 GoRDS 主服务内（cron 驱动，plan 15 任务可靠性要求：互斥/超时/重试）；规则为插件注册表（rule registry），结果落库可追溯规则版本。
- 健康评分 = 确定性规则加权求和（权重配置化），大模型不做评分（plan 9.2）。

### 任务分解

```
Wave E1（2 agent 并行）  E1 规则/任务/结果模型 + 执行框架（registry/调度/互斥/超时）
Wave E2（3 agent 并行）  E3a MySQL/TiDB 规则 | E3b Redis+ClickHouse 规则 | E3c Doris 规则
Wave E3（2 agent 并行）  E4 评分+报告 API+告警 | E5 前端页面
Wave E4（1 agent）       集成验证 + 全量回归
```

- E1：`internal/inspection/`：models（InspectionRule 静态代码注册不做 DB 表、InspectionTask、InspectionResult/Item）；Rule 接口 `Check(ctx, adapter, cfg) []ItemResult`（走 B 阶段适配层，能力校验）；score 权重配置。
- E3 首批规则（每库 3-5 条，各有 rule_id/severity/建议文档）：MySQL/TiDB——连接数使用率、慢查询数激增、TiDB running DDL、主从延迟（Seconds_Behind）；Redis——内存峰值使用率、命中率、连接数、持久化状态；CH——磁盘剩余、只读副本、active mutations 积压；Doris——FE/BE 存活、tablet 健康度、存储使用率。
- E4：评分确定性计算（权重配置化+缺失指标不计分）、`/api/v1/inspection/...` 报告 API、通知复用 notifier（严重项触发）。

---

## 阶段 F：备份恢复管理

### 前置任务

- **F0：修复 cluster/backup"创建任务没反应"**（用户报告的 bug，属备份域；先诊断前后端链路再修，修复同时完成 cluster 模块未提交改动的整理确认——该模块是其他会话遗留，修复只触碰必要文件）。

### 任务分解

```
Wave F1（1 agent）  F0 按钮 bug 诊断修复
Wave F2（2 agent 并行）  F1 策略/任务/记录模型扩展（平台级备份管理挂 instance） | F2 执行器对接（mysqldump/Redis RDB/CH BACKUP/Doris BACKUP）
Wave F3（2 agent 并行）  F3 恢复审批（orders RESTORE 类型 + 迁移脚本）+ 恢复执行 | F4 前端页面
Wave F4（1 agent）       集成验证 + 全量回归 + 文档
```

- 备份执行：受控执行器封装官方工具（mysqldump 为主，Redis BGSAVE/文件管理，CH/Doris BACKUP SQL），命令白名单 + 审计 + 超时；不自研引擎（plan 10.1）。
- 恢复：高风险——必须走工单审批（orders 新增 RESTORE 类型，SQLType 列 ENUM 迁移脚本）；执行仅人工触发，AI 不参与（plan 10.4）。
- 文件元数据：存储位置/大小/校验/保留期，删除保留期内文件必须审批。

---

## 阶段 G：AI Agent（P2）

**本轮不启动**。依赖 Python 独立服务 + 企业内模型网关接入方式（模型供应商/内网地址/鉴权）未确定，需单独规划；且 plan 11 要求 Agent 不直连生产库、只调 GoRDS 只读 API——建议 D/E/F 验收后再启动。

---

## 执行纪律（沿用 B/C）

1. 每任务一个新 agent + 两阶段审查（规格→质量），修复后重审；
2. 控制者统一提交（路径限定，避免混入其他会话改动）；
3. 每 Wave 结束全量 `go test ./...`（+ 前端 build，前端 Wave）+ gofmt/vet；
4. 生产红线：迁移脚本只入库不执行；真实备份/恢复/采集对生产实例的一切操作需人工批准。
