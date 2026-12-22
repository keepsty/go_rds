# GoRDS 阶段 D-v2 / E / F 修订计划（用户参考方案对齐版）

> 修订依据：用户提供的两份参考方案（plan/inspect_rebuild.md、plan/slow_low_tidb_mysql.md）+ 用户决策
> 用户决策记录：
> 1. MySQL/Doris 与 TiDB 两类慢查询都用 **clicktail**（Altinity/clicktail）采集，**两类用不同表结构，统一存 ClickHouse**；Redis 慢查询保持阶段 D 现状（go_rds_slowquery MySQL 存储）
> 2. ClickHouse 本地新建容器（开发验证用）
> 3. 巡检纳入：Finding 指纹+治理闭环、告警引擎、分类聚合+治理统计、Prometheus 推送（全选）

---

## 一、慢查询链路 v2（clicktail + ClickHouse）

### 架构

```
MySQL slow log 文件 ──┐
                      ├─ clicktail（mysql parser）──► ClickHouse 表1: mysql_slow_query（MySQL/Doris 共用，MySQL 格式）
Doris slow log 文件 ──┘
TiDB slowlog 容器日志文件 ── clicktail（regex parser 或评估）──► ClickHouse 表2: tidb_slow_query（TiDB 格式）
Redis SLOWLOG GET ──────────── 阶段 D 采集器（保持现状）──► go_rds_slowquery（MySQL）
GoRDS 查询服务：按 db_type 路由读取（CH 两表 FINAL 去重 / MySQL Redis 表）
```

- 阶段 D 已提交的 SQL 采集器（mysql/tidb/doris）保留为备用通道（配置关闭，不删代码）；Redis 采集器继续使用。
- 表结构由 GoRDS 提供 schema SQL（clicktail 要求用户预建表），表/数据集名 `gorods_slowquery.mysql_slow_query` / `gorods_slowquery.tidb_slow_query`。

### 待验证项（Wave DV1 实测）

| # | 事项 | 方法 | 风险 |
|---|---|---|---|
| V1 | clicktail 在现代 Go（1.23）能否构建 | clone + go build；失败则评估 Go 版本降级/容器内构建/补丁 vendored | 中——项目 2019 年后不活跃 |
| V2 | mysql parser 对 Doris slow log 格式的兼容性 | 本地造 Doris 格式日志喂 clicktail，比对解析结果；不兼容→Doris 改用 regex parser 或记录为不支持 | 中 |
| V3 | TiDB 慢日志用 regex parser 的可行性 | clicktail regex 模式造 TiDB 日志样本验证；不可行→评估最小自研解析写入 CH（脱离 clicktail，但仍读日志文件不发 SQL） | 中 |
| V4 | 本地 ClickHouse 容器 + 两表 schema | docker run clickhouse/clickhouse-server；执行 schema SQL | 低 |

### Wave 划分

```
Wave DV1（环境与验证，Orchestrator+1 agent）  V1-V4 实测 + 两张表 schema 定稿 + 示例 clicktail.conf ×2
Wave DV2（2 agent 并行）  DV2a GoRDS 查询服务改造（CH 读取/FINAL/按类型路由/明细+排行+趋势+采集状态+导出 API）
                          DV2b 前端四页面改造（明细/排行/趋势/采集状态 + 导出按钮）
Wave DV3（1 agent）       端到端集成（造 MySQL 慢日志→clicktail→CH→API→页面）+ 全量回归
```

### 关键设计（对齐参考方案）

- 表结构按参考方案 6.2 裁剪：来源标识（record_id SHA256 由 clicktail 输出？**待验证 V1 时确认 clicktail 是否生成唯一 ID，若无则用 (file,offset) 复合列**）、event_time/query_time/各阶段耗时/执行统计/digest/normalized_sql/raw_log；缺失 NULL 不填 0
- 查询去重：ReplacingMergeTree + 查询 FINAL（排行/趋势可按参考 7.2 降级近似，页面注明）
- 采集状态：clicktail **无 Prometheus 指标输出**——偏离参考方案，改用 CH 内 `max(ingest_time)` 新鲜度判定（延迟>120s=延迟、无数据=中断），Deviation 记录在案；后续换自研采集器可回切 Prometheus
- 导出：CSV + 操作审计（复用平台审计记录）
- 权限：数据权限按集群/实例校验本期从简（登录用户可查），后续接权限中心（参考方案待确认项 2）

---

## 二、阶段 E（巡检）修订：纳入参考方案治理闭环

### E1 已完成（8058291）需小幅扩展

- ItemResult 增加 `Category`（检查分类，如 slow_queries/locks/memory）与 `FindingKey`（稳定实体标识，供指纹编码）——engine 兼容改动（小）。

### Wave 划分

```
Wave E2（1 agent）  E2a 治理模型扩展：Finding 指纹（md5(key) 32-hex，编码三处一致）
                    + finding_status 表（人工状态五档 + severity_override，不改原始 severity）
                    + effective_severity 口径 + engine 产出 Finding 化 ItemResult
Wave E3（3 agent 并行）  E3a MySQL+TiDB 规则 | E3b Redis+CH 规则 | E3c Doris 规则
                        （每库 3-5 条：连接数/慢查询增速/主从延迟/内存命中率/磁盘/FE-BE 存活等）
Wave E4（2 agent 并行）  E4a 告警规则引擎（规则匹配+cooldown+复用 pkg/notifier 渠道）
                        + 治理统计 API（repeat_days/new/fixed 集合差）+ Prometheus 推送（本地容器验证）
                        E4b 巡检前端页面（结果列表/详情/治理看板/告警列表）+ 调度接线（cron+bootstrap AutoMigrate）
Wave E5（1 agent）  集成验证 + 全量回归
```

### 关键设计（对齐 inspect_rebuild.md 口径）

- severity 映射：参考三态（critical/warning/info）↔ 阶段 E 五态——映射表写死：critical↔critical、warning↔warning、ok/info↔info、unknown/not_applicable 不参与治理统计
- 指纹：`fp = md5( FindingKey )`（已是 32-hex 原样保留）；同一实体跨轮次稳定
- finding_status：UNIQUE(instance, category, fingerprint)；状态五档；`effective_severity = override or 原始`，统计/告警/推送全按有效级别
- 治理统计：repeat_days=出现日期数（30 天窗）、fixed=连续 N 天未复现、new=集合差
- 告警：AlertRule（component/category/severity 阈值）+ cooldown（key=规则:实例）+ 渠道复用 pkg/notifier（钉钉/企微/邮件，参考方案的 log 渠道→平台日志）
- Prometheus：本地 Docker 起 Pushgateway，critical 风险推送（PUT 快照替换语义）——运维标识零依赖实现（标准库 http，参照参考方案 7.9）
- 调度：cron per-instance（insight_instances 全量巡检，互斥/超时熔断对齐参考 scheduler 语义），结果落平台库 inspection_results

---

## 三、阶段 F（备份恢复）——用户决策修订（2026-12-19）

### 备份工具矩阵（用户指定：各库专用工具）

| 数据库 | 物理备份 | 逻辑备份 | 恢复 | 执行位置约束 |
|---|---|---|---|---|
| MySQL | **xtrabackup** | **mysqldump** | xtrabackup --copy-back / mysql 客户端导入 | mysqldump/dumpling 可远程执行；**xtrabackup 需在 DB 主机本地文件系统执行**（备份文件落 DB 主机）→ 走 SSH 执行器或部署 agent，F2 任务定稿时裁定 |
| TiDB | **br**（BR 工具） | **dumpling**（导出）/ **lightning**（导入） | lightning | br/dumpling 可远程（PD/ TiDB 地址）；lightning 本地导入 |
| Doris | Doris 原生 BACKUP（仓库/SSD） | EXPORT | RESTORE | SQL 语句走适配器执行 |
| Redis | RDB（BGSAVE/文件复制） | —— | RDB 载入 | DB 主机本地 |
| ClickHouse | clickhouse-backup 或 BACKUP 语句 | —— | 同工具恢复 | 待 F2 定稿 |

- **执行器模式**：沿用 gh-ost 的受控外部命令模式——每工具 config 配置（binary path/args/凭据传递），命令白名单 + 审计 + 超时（对齐 plan.md 10.1 不自研备份引擎）
- **凭据传递**：密码经受控参数/环境变量注入，不落日志（对齐安全审查口径）
- F1-F4 任务规格按本矩阵修订：策略模型增加 `method`（physical/logical）与 `tool` 字段；不同工具的进度跟踪/文件元数据（xtrabackup 产出目录 vs mysqldump 单文件）差异化

### 原计划（保留基线）

F0（cluster/backup 按钮 bug 修复）→ F1-F4（策略/任务/官方工具/恢复审批 RESTORE+迁移脚本/前端）。阶段 E 完成后启动。

---

## 二-A、集群详情页多卡片栏改造（用户 2026-12-19 指令）

集群详情页包含以下页签（卡片栏）：

| 页签 | 数据来源 | 状态 |
|---|---|---|
| 实例信息 | cluster 模块现有数据 | 已有，增强展示 |
| 慢查询 | slowquery v2 按 instance_ids 过滤（后端契约+前端嵌入并行开发中） | 进行中 |
| 库表数据量 | **新增**：每日快照表（information_schema.tables 聚合 data_length+index_length+table_rows，cron 每日采集）+ 当前量实时查询 | 需开发 |
| 库表趋势 | 快照表按天分布趋势图（每库每表数据量分布） | 需开发（依赖快照） |
| 高可用组件 | cluster 模块现有拓扑数据（主从角色/ProxySQL/FE/BE）渲染集群拓扑 | 需开发（数据已有） |
| 集群状态检测 | inspection 引擎按集群实例集合聚合（每实例巡检结果+汇总） | 需开发（复用 E 阶段） |
| 集群监控 | config 新增 `monitor.grafana_base_url`，详情页 iframe 嵌入（用户：只映射一个地址即可） | 需开发（简单） |

### Wave 划分（依赖：等 E4a 提交后启动——bootstrap/cron.go 有纠缠）

```
Wave CD1（1 agent）  库表快照模型+采集 cron+API（当前量/按天趋势）+ Grafana 配置字段
Wave CD2（1 agent）  集群详情页前端总装：全部页签（含慢查询页签交付物接入）
Wave CD3             集成验证（真实集群数据 → 各页签出数）
```

- Grafana iframe：URL 模板 `config.monitor.grafana_base_url` + 集群名参数；X-Frame-Options 由 Grafana 侧 allow_embedding 配置（部署说明注明）
- 状态检测页签：复用 inspection API（instance_ids 过滤扩展沿用慢查询契约）
- 拓扑：master/slave/proxy/FE/BE 角色关系用现有 cluster 模块数据渲染（纯 CSS/组件，不引依赖）

---

## 四、执行顺序

```
当前：Wave DV1 验证（clicktail/CH/Doris 格式）→ Wave DV2 → DV3   【慢查询 v2】
随后：E2a 治理模型 → E3 三路规则 ∥ E4 → E5                       【阶段 E 扩展】
最后：阶段 F（F0→F1-F4）                                         【备份恢复】
```

> 注：E2a 与 DV1-DV3 无文件交集，可穿插并行；每任务仍走"实现→规格审查→质量审查→修复→重审"闭环；迁移脚本只入库待人工批准。
