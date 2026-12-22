# DB-Inspector 项目重建指南

> 本文档面向「从零重建整个项目」的场景：按本文顺序，可以完整复刻 DB-Inspector 的每一个模块、每一张表、每一条定时任务与每一条数据链路。所有描述均以当前代码为准（分支 `kain-dashboard`）。

---

## 目录

1. [项目概述](#1-项目概述)
2. [技术栈与依赖](#2-技术栈与依赖)
3. [总体架构](#3-总体架构)
4. [仓库目录结构](#4-仓库目录结构)
5. [核心数据模型（Pydantic）](#5-核心数据模型pydantic)
6. [数据库设计](#6-数据库设计)
7. [后端模块详解（inspector/）](#7-后端模块详解inspector)
8. [巡检插件层（checkers/）](#8-巡检插件层checkers)
9. [日志分析插件层（analyzers/）](#9-日志分析插件层analyzers)
10. [前端（frontend/）](#10-前端frontend)
11. [定时任务全景](#11-定时任务全景)
12. [Prometheus 推送指标全景](#12-prometheus-推送指标全景)
13. [辅助脚本（scripts/）](#13-辅助脚本scripts)
14. [测试（tests/）](#14-测试tests)
15. [部署与构建](#15-部署与构建)
16. [配置参考](#16-配置参考)
17. [关键设计决策与业务口径](#17-关键设计决策与业务口径)
18. [从零重建的操作顺序](#18-从零重建的操作顺序)

---

## 1. 项目概述

**DB-Inspector** 是一个数据库与中间件统一巡检平台，核心能力：

- **多组件健康巡检**：MySQL、PostgreSQL、Redis、Valkey、MongoDB、Elasticsearch、OpenSearch、Kafka、ZooKeeper、ClickHouse、TiDB、Doris、OceanBase、Oracle 共 14 类 checker；外加 `log_*` 系列离线日志分析器。
- **结构化巡检结果**：每次巡检产出 `CheckResult → findings + modules`，落库后供前端仪表盘、趋势图、治理图表消费。
- **风险项治理闭环**：`finding_status` 表记录人工处理状态（未处理/处理中/已完成/误报/复核无风险）+ `severity_override` 双向升降级；`fingerprint`（32-hex）作为跨轮次稳定实体身份。
- **业务线归属与报告**：`database_ownership` 表 + `p0_mapping.json` seed，把实例/库归属到业务线/Leader；`report_business`/`report_snapshot` 实时/每日快照渲染 HTML 报告，按 Leader 打包 zip。
- **AWS 数据链路**：跨账户 AssumeRole/SSO 鉴权 → CloudWatch 慢日志（FilterLogEvents）+ ReadLatency（GetMetricData）每日预取缓存。
- **Redis 独立扫描**：慢查询（每 10 分钟）+ Key 分析（每日 07:00 全库 SCAN），独立于 12h full 巡检。
- **告警与监控出口**：Alerter 规则引擎（log/DingTalk/Slack webhook）+ Prometheus Pushgateway 四类指标推送（critical 风险 / Redis 慢查询 / Redis 大key / 空密码监控）。
- **认证与审计**：可选 OIDC SSO + 密码登录（bcrypt），`users`/`audit_logs` 表，管理员/查看者两种角色。

---

## 2. 技术栈与依赖

### 后端（requirements.txt）

```text
pymysql              # MySQL 存储/巡检连接
psycopg2-binary      # PostgreSQL 存储
redis                # Redis 巡检/扫描
pymongo              # MongoDB
kafka-python-ng      # Kafka
fastapi              # Web 框架
uvicorn[standard]    # ASGI Server
jinja2               # HTML 报告模板
clickhouse-driver    # ClickHouse
pyyaml               # config.yaml / instances.yaml / alert_rules.yaml
apscheduler          # 定时调度
pydantic             # 数据模型
httpx                # OIDC HTTP 客户端
itsdangerous         # 签名 session cookie
bcrypt               # 密码哈希
oracledb             # Oracle
boto3                # AWS (STS/RDS/CloudWatch/Secrets Manager)
```text

### 前端（frontend/package.json）

```text
vue ^3.5.13          # 核心
vue-router ^4.5.0    # 路由（history 模式）
pinia ^2.3.1         # 状态管理
naive-ui ^2.40.3     # UI 组件库
echarts ^5.6.0 + vue-echarts ^7.0.3   # 图表
@vicons/ionicons5    # 图标
vite ^6.2.0 + typescript ~5.7.3 + vue-tsc   # 构建
```text

### 运行时

- Python 3.12（Dockerfile 基础镜像 `python:3.12-slim`）
- 前端生产运行时：`nginx:alpine`（模板化 nginx.conf）
- 目标平台：linux/amd64（macOS 上用 buildx 交叉构建）

---

## 3. 总体架构

```text
┌─────────────┐     ┌─────────────────┐     ┌──────────────────────────┐
│   Browser   │────▶│  Nginx :80      │────▶│  FastAPI (uvicorn :8000) │
│  Vue3 SPA    │     │  /api/ → proxy  │     │                          │
│             │◀────│  / → SPA 静态    │     │  AuthMiddleware          │
└─────────────┘     │  gzip/缓存      │     │  AuditMiddleware         │
                    └─────────────────┘     │  RateLimiter(内存)        │
                                            │  CheckScheduler(APSchdlr)│
                                            │  Alerter                │
                                            └───────────┬──────────────┘
                                                        │
        ┌───────────────────────────────────────────────┼─────────────────────┐
        │                       │                       │                     │
┌───────▼───────┐   ┌───────────▼─────────┐   ┌──────────▼──────┐   ┌─────────▼─────────┐
│  存储层 db.py │   │ checkers/analyzers  │   │ AWS 链路         │   │ Prometheus         │
│ SQLite/MySQL/│   │ (插件注册表)         │   │ STS→CW→缓存表    │   │ Pushgateway (PUT) │
│ PostgreSQL    │   │                     │   │                  │   │                   │
└───────────────┘   └─────────────────────┘   └──────────────────┘   └───────────────────┘
        │                       │                                            │
        │              ┌────────▼─────────┐                        ┌──────────▼──────────┐
        │              │ 目标实例          │                        │ DingTalk/Slack       │
        │              │ MySQL/Redis/ES/… │                        │ webhook 告警          │
        │              └──────────────────┘                        └─────────────────────┘
```text

三条关键数据流：

1. **巡检流**：Scheduler/API 触发 → `collector.run_check` → checker 实例 `connect()/check_all()/get_results()` → `CheckResult` → `db.save_check_result` → 报告缓存失效 → Prometheus 风险推送 → Alerter 规则评估 → alerts 落库。
2. **AWS 流（非必要，知识aws 抓不到慢查询文本，如果有其他功能拿到慢查询，就可忽略）**：每日 01:00（慢日志）/ 01:10（ReadLatency）→ `aws_auth` 取 session → `aws_target` 解析日志组目标 → `aws_logs`/`aws_latency` 分页拉取 → 聚合按 cw_digest → `aws_slowlog_cache`/`aws_latency_cache` 按天 UPSERT。
3. **报告流**：巡检数据 + ownership 归属 → `report_business`（实时渲染，TTL 缓存）或 `report_snapshot`（每日 02:12 渲染落 `snapshot_reports` 表）→ 前端 iframe 预览 / 按 Leader 打包 zip。

---

## 4. 仓库目录结构

```text
db-inspector/
├── run.py                     # CLI 入口：check / serve / migrate-db
├── build.sh                   # Docker 镜像构建 + 导出脚本
├── Dockerfile                 # 后端镜像（python:3.12-slim）
├── Dockerfile.frontend        # 前端镜像（nginx:alpine + dist）
├── docker-compose.yaml        # 双容器编排
├── config.yaml                # 存储库配置（database: 段）
├── alert_rules.yaml           # 告警规则
├── requirements.txt
├── .env / .env.example        # 环境变量（含 DB/AWS/OIDC/Prometheus 全部开关）
│
├── inspector/                 # 后端核心包
│   ├── __init__.py
│   ├── app.py                 # FastAPI 工厂 + lifespan + 限流器
│   ├── config.py              # YAML 配置加载
│   ├── models.py              # Pydantic 模型
│   ├── db.py                  # 多方言存储层（4554 行，最大的模块）
│   ├── registry.py            # checker/analyzer 注册表
│   ├── collector.py           # 巡检编排器
│   ├── scheduler.py           # APScheduler 定时任务
│   ├── alerter.py             # 告警规则引擎
│   ├── auth.py                # OIDC 客户端 + 签名 cookie
│   ├── middleware.py          # AuthMiddleware
│   ├── audit.py               # AuditMiddleware
│   ├── report.py              # Jinja2 单次巡检 HTML 报告
│   ├── report_business.py     # 业务报告引擎（实时渲染）
│   ├── report_snapshot.py     # 报告每日快照引擎
│   ├── ownership.py           # 业务线归属解析
│   ├── redis_scan.py          # Redis 慢查询/Key 分析独立扫描
│   ├── prometheus_push.py     # 4 类 Pushgateway 推送
│   ├── empty_password_monitor.py  # 空密码高频监控
│   ├── sql_normalize.py       # ps digest ↔ CW digest 桥接
│   ├── table_cache_churn.py   # table_open_cache churn 判定共享逻辑
│   ├── risk_review.py         # 风险项复核分发（review 方法注册表）
│   ├── aws_auth.py            # AWS 跨账户鉴权（prod/local 两模式）
│   ├── aws_target.py          # CW 慢日志目标身份解析
│   ├── aws_logs.py            # CloudWatch 慢日志采集
│   ├── aws_latency.py         # CloudWatch ReadLatency 采集
│   ├── aws_secrets.py         # AWS Secrets Manager 取存储库凭证
│   ├── migrate.py             # SQLite → MySQL/PG 数据迁移
│   ├── routes/
│   │   ├── api.py             # 主 REST API（2306 行）
│   │   ├── auth.py            # /api/auth/*（OIDC + 密码登录）
│   │   ├── users.py           # /api/users/*（含 _require_admin）
│   │   └── audit.py           # /api/audit-logs
│   ├── reportlib/             # vendored 报告渲染器（原 inspect_data 离线脚本）
│   │   ├── gen_report.py       # 多组件风险扫描报告基座
│   │   ├── gen_unified_report.py  # 3-tab 统一报告 + 过滤管线
│   │   ├── gen_leader_report.py  # 按 Leader 报告
│   │   ├── gen_business_report.py# 按业务线报告
│   │   └── p0_mapping.py      # P0 文档 → 业务线/Leader/集群映射
│   └── data/p0_mapping.json    # 镜像内 vendored seed（构建时从 inspect_data 拷入）
│
├── checkers/                  # 巡检插件（14 个组件）
│   ├── __init__.py            # 自动 import 触发注册
│   ├── base.py                # BaseChecker 基类
│   ├── mysql.py  postgresql.py  redis.py  mongodb.py  elasticsearch.py
│   ├── kafka.py  zookeeper.py  clickhouse.py  tidb.py  doris.py
│   ├── oceanbase.py  oracle.py     # oracle.py 同时注册 clickhouse 段落之外组件
│   └── （elasticsearch.py 内含 @register_checker("opensearch")）
│
├── analyzers/                 # log_* 离线日志分析插件（7 个）
│   ├── __init__.py  base.py
│   └── mysql.py postgresql.py redis.py mongodb.py elasticsearch.py kafka.py zookeeper.py
│
├── frontend/                  # Vue 3 前端
│   ├── nginx.conf             # 生产 nginx（gzip/缓存/API 代理/SPA）
│   ├── vite.config.ts  tsconfig*.json  package.json
│   └── src/
│       ├── main.ts  App.vue  router.ts  constants.ts
│       ├── api/index.ts        # 全部 API 客户端 + TS 类型
│       ├── stores/             # Pinia: instances.ts checks.ts alerts.ts
│       ├── composables/        # useAuth.ts useTheme.ts
│       ├── views/              # 14 个页面
│       └── components/         # 22 个通用组件
│
├── scripts/                   # 一次性/运维脚本
│   ├── seed_dev_mysql.py  backfill_fingerprints.py  backfill_fingerprint_hex.py
│   ├── demo_governance_summary.py  monitor_empty_password.py
│
├── tests/                     # pytest 测试（29 个文件）
├── inspect_data/              # 离线报告源（p0_mapping.json 权威 seed、raw 快照）
├── data/                      # SQLite 库 + 推送状态文件 + 报告输出
└── docs/                      # architecture.md、IAM 部署文档、本文件
```text

---

## 5. 核心数据模型（Pydantic）

`inspector/models.py` — 全平台的领域对象，重建时**先写这个文件**：

```python
class Finding(BaseModel):
    category: str                    # 检查分类 slug，如 slow_queries / locks / memory
    name: str                        # 展示名（易变，如 "Top SQL #1"，会跨轮轮换指向不同实体）
    severity: Literal["critical", "warning", "info"]
    message: str
    detail: dict = {}                # 任意结构（SQL/stats/fix 建议），JSON 落库
    fingerprint: str = ""            # 稳定实体身份，32-hex；空则落库时用 md5(name) 兜底

class CheckMetric(BaseModel):
    label: str; value: str
    baseline_value: Optional[str]    # baseline 模块的期望值
    status: Literal["healthy","warning","critical","info"] = "healthy"
    internal: bool = False           # True = *_prev 增量回写项，不展示给用户

class CheckModule(BaseModel):
    name: str; slug: str             # slug == category，add_module 按 slug 自动收集 findings
    status: Literal["healthy","warning","critical"]
    metrics: list[CheckMetric]
    findings: list[Finding]

class CheckResult(BaseModel):
    instance_name: str
    component: str                   # 即 instance.type
    timestamp: datetime; duration_ms: int
    findings: list[Finding]           # 顶层扁平 findings
    summary: dict                     # {critical, warning, info, total_checks}
    raw_markdown: str                 # checker CLI 输出转的 markdown
    modules: list[CheckModule]
    id: Optional[int]                 # 落库后的 result_id
    connection_failed: bool = False
    check_type: str = "full"          # full | baseline

class Instance(BaseModel):
    name: str                         # 主键，正则 ^[a-zA-Z0-9_-]+$
    type: str                         # mysql/postgresql/redis/valkey/.../log_*
    host: str; port: Optional[int]
    environment: Optional[str]        # production/staging/dev/stress…（stress 被统计口径屏蔽）
    account: Optional[str]            # AWS 12 位账号 ID（跨账户 AssumeRole 用）
    source: Optional[str]             # aws / alicloud / self_hosted（AWS 链路要求 aws）
    user: Optional[str]; password_env: Optional[str]; password: Optional[str]
    tags: list[str]
    options: dict                     # 组件专属选项 + 调度/开关（见 §7 collector）

class AlertRule(BaseModel):
    component="*"; category="*"; severity="critical"
    metric=None; operator=">="; threshold=1.0
    notify=["log"]; cooldown_minutes=30

class Alert(BaseModel):                # alerter 内存产物，落库时拆平
    rule / instance_name / finding / timestamp / notified / id
```python

**重建要点**：`Finding.fingerprint` 的编码规则必须与 `db._fp_encode`、`checkers/base._encode_fingerprint` 完全一致（见 §17.1）。

---
## 6. 数据库设计

`inspector/db.py` 维护 **16 张表**，三套方言 DDL（`_SCHEMA_SQLITE` / `_SCHEMA_MYSQL` / `_SCHEMA_PG`）。重建时按下列表逐一建立，再实现 `_migrate()` 的增量迁移链。

### 6.1 表清单与语义

| 表 | 主键/唯一键 | 语义 |
|---|---|---|
| `instances` | `name` | 巡检实例注册表；`tags`/`options` 存 JSON 文本 |
| `check_results` | `id` 自增 | 每轮巡检一行；`summary`/`raw_markdown` 存 JSON/文本；`check_type` = full/baseline；外键 `instance_name` ON DELETE/UPDATE CASCADE |
| `findings` | `id` 自增 | result 下属行；`detail` JSON；`fingerprint` 默认 ''；索引 `(result_id,category,fingerprint)`、`(category,fingerprint)`、`(result_id,fingerprint)` |
| `modules` | `id` 自增 | result 下属行；`metrics`/`findings` JSON 文本 |
| `alerts` | `id` 自增 | 告警历史（rule_config JSON） |
| `scheduler_jobs` | `id` TEXT（形如 `check_{instance}_{type}`） | DB 持久 job；`enabled`、`last_success` |
| `scheduler_events` | `id` 自增 | missed/error/max_instances/timeout 事件留痕（RETENTION_DAYS 概率清理） |
| `finding_status` | UNIQUE `(instance_name, category, fingerprint)` | 人工处理状态 + `severity_override`（NULL=未覆盖） |
| `users` | `id` / UNIQUE `username` | role: admin/viewer；`password_hash` bcrypt |
| `audit_logs` | `id` 自增 | AuditMiddleware 写入的变更审计 |
| `aws_slowlog_cache` | PK `(instance_name, event_date)` | CW 慢日志按天聚合 JSON（`data.aggregated[]`：cw_digest/sql/db/exec_count/total_time_sec/max_time_sec/rows_examined/ps_digest + 顶层 events） |
| `aws_latency_cache` | PK `(instance_name, event_date)` | ReadLatency 按天 `{avg_seconds, max_seconds, samples}` |
| `redis_slowlog` | UNIQUE `(instance_name, node, command_prefix)` | Redis 慢查询最新快照；`first_seen_at` 首次记录时间（delta 判新）；`log_id` 仅展示属性 |
| `redis_key_analysis` | `id` 自增 | 每次全库 SCAN 一行快照；`type_dist/big_keys/prefix_mem/prefix_count/no_ttl/scanned_roles` JSON；`error`/`partial` 落库失败态 |
| `database_ownership` | UNIQUE `(instance_name, database_name, business_line)` | 库级归属（`database_name=''` = 实例级兜底）；`source` = manual/seed |
| `snapshot_reports` | PK `(report_date, scope, biz)` | 每日报告 HTML 存档；scope = overview/biz/governance/summary |

### 6.2 存储层机制（重建 db.py 必须实现的）

- **配置解析** `load_db_config(config_path)`：config.yaml `database:` 段（`${VAR}` 语法）→ 环境变量 `DB_TYPE/DB_HOST/DB_PORT/DB_NAME/DB_USER/DB_PASSWORD` 覆盖 → `PASSWORD_FETCH_METHOD=aws_sm` 时从 AWS Secrets Manager 拉凭证（优先级最高）。
- **方言适配**：`_adapt_sql` 把 `?` 转 `%s`（MySQL/PG）；`_query` 三方言统一返回 `list[dict]`（小写键名）；`_insert_id` 处理 PG `RETURNING` 与 MySQL `lastrowid`。
- **LEFT 函数注册**：sqlite 连接上 `create_function("LEFT", 2, s[:n])`，使 MySQL 风格 `LEFT(timestamp,10)`（取日期）聚合 SQL 在 sqlite 上可直接跑。
- **连接池**（仅 MySQL/PG）：`queue.LifoQueue(maxsize=DB_POOL_MAX=8)` + 线程局部；`_PooledConn` 代理 `close()` 归还池、ping 失效丢弃重建；sqlite 不池化（每连接新开，WAL + foreign_keys ON）。
- **事务** `_transaction(conn)`：sqlite 显式 commit；MySQL/PG 临时关 autocommit、成功 commit、异常 rollback、退出恢复。
- **初始化 `init_db()`**：按方言执行 DDL（MySQL 索引单独建，吞 1061 重复键错）→ `_migrate()`。
- **`_migrate()` 增量链**（全部幂等，按序执行）：
  - instances 补 `environment/account/source` 列；
  - scheduler_jobs 补 `last_success`；空表时从 `instances.options.schedule` 自动建默认 job；存量 `0 */6 * * *` 默认档统一迁到 `0 */12 * * *`；
  - scheduler_events / snapshot_reports 防御建表；
  - 分页过滤列建索引（MySQL TEXT 列带前缀长度）；
  - check_results 补 `check_type`；
  - MySQL `_migrate_mysql_cascade`：从 information_schema 动态发现外键，补 ON UPDATE CASCADE；
  - sqlite `_migrate_sqlite_cascade`：create-new → copy → drop → rename 重建受影响表补 CASCADE；
  - finding_status：建表（含 `severity_override`）→ fingerprint 列迁移（旧行回填 `_fp_encode(name)`）→ 唯一键迁移（MySQL 先删旧 `uk_instance_category_name`，防止 ON DUPLICATE KEY 命中旧键）；
  - findings 补 `fingerprint` 列 + `(category,fingerprint)` / `(result_id,fingerprint)` 索引（MySQL 前缀 64）；
  - `idx_results_component_ts` 复合索引；
  - `_migrate_redis_slowlog_key`：把历史上误建的 `(instance,node,log_id)` 唯一键重建为 `(instance,node,command_prefix)`（三方言各自实现：MySQL 双表原子 RENAME；PG 先折叠去重再换约束；sqlite create-new→copy-dedup→rename；均保留每组 start_unix 最新一条）；
  - `_migrate_redis_key_analysis_cols`：补 `prefix_count/scanned_roles/error/pttl_failed_count/partial` 列。
- **保留策略**：`check_results`/`scheduler_events` 在写入路径 ~1% 概率触发清理（RETENTION_DAYS 默认 90）；aws 两张缓存与 redis 两张表由每日 03:30 prune job 清理。

### 6.3 关键查询函数（报告/仪表盘口径全部在这里）

- `get_findings_list(...)`：风险项列表。`since` 默认 3 天；按 `(instance, category, fingerprint)` 去重聚合 messages/dates；`repeat_days` = 出现的不同日期数；`include_escalated=True` 时 LEFT JOIN finding_status 按「有效 severity」过滤；`instance_name` 用 LIKE 子串匹配；`_exclude_env_clause` 屏蔽 stress。
- `get_governance_summary / get_governance_history`：治理进度分布（未处理/处理中/已完成/复核无风险）与每日 total/new/fixed（fingerprint 集合差）。
- `get_dashboard_overview`：实例分桶、现存 critical/warning（有效级别，最新一轮去重）、fixed、`new_14d`（**HAVING MIN(timestamp) >= 窗口**，窗口过滤不能进 WHERE）、`slow_avg_delta_pct`（aws_slowlog_cache 近 7 天 vs 前 7 天日均总耗时变化）。
- `get_finding_repeat_days(_multi)` / `get_fixed_findings(_multi)`：出现天数（`COUNT(DISTINCT LEFT(timestamp,10))`，窗口 REPORT_REPEAT_WINDOW_DAYS=30 天）与「连续 N 天未复现 = 已修复」。
- `get_findings_multi`：IN(...) 一次取多 result 的 findings（报告聚合防 N+1）。
- finding_status：`_resolve_fingerprint`（前端只传 name 时，取「最新一条带该 name 的 finding 的 fingerprint」——名字轮换后状态跟着屏幕上的实体走）；`update_finding_status` / `update_finding_severity`（三方言 UPSERT）；`batch_get_finding_status`（`(?,?,?)` 元组 IN）。
- 慢查询域：`get_slow_queries_top_findings`（直连 ps Top SQL findings）、`get_aws_slowlog_cache`、`get_aws_latency_cache`。
- Redis 域：`get_redis_slowlog(_latest/_delta)`、`get_redis_key_analysis(_latest/_recent_two/_at)`、`get_redis_report_snapshot`（报告四视图数据）。
- ownership：`upsert_/seed_/delete_/list_/get_database_ownership`（seed 只 insert-if-absent）。
- 快照：`upsert_/get_/get_latest_/list_dates/list_bizs/delete_before snapshot_reports`。

---

## 7. 后端模块详解（inspector/）

### 7.1 run.py — CLI 入口

三个子命令：

- **`check`**：`--instance <name>` 单实例或全实例；`--output json|html|summary`。加载 config.yaml → 从 DB 取实例 → `collector.run_check` → 打印/存库。
- **`serve`**：`--host/--port/--dev`。启动时先 `_migrate_yaml_to_db`（DB 为空且存在 `instances.yaml` 时自动迁移实例，剥掉明文密码）；`--dev` 模式额外 `npm run dev` 起 Vite（:5173 代理 /api → :8000），退出时 terminate；生产模式 `uvicorn.run(app)`。
- **`migrate-db`**：`--source sqlite 路径 --force`，调 `inspector/migrate.py` 把 SQLite 全量搬到 `DB_TYPE` 指定的 MySQL/PG。

### 7.2 inspector/app.py — FastAPI 应用工厂

- **`_CheckRateLimiter`**（模块级单例 `rate_limiter`）：内存冷却器，防手动触发风暴。
  - 单实例巡检 60s；run-all 30s；AWS 全量 collect 300s；单实例 AWS collect 120s；AWS test 拉取 30s；Redis 慢查询扫描 60s；Key 分析扫描 300s（全库 SCAN 较重）。
  - 返回剩余秒数或 None（放行并记录时间戳）。
- **`lifespan`**（启动钩子，顺序固定）：
  1. `load_db_config(config.yaml)` → `init_db()`；
  2. `ownership.seed_ownership(instances)`（insert-if-absent 灌业务线 seed，幂等）；
  3. 读 `alert_rules.yaml` → 构建 `Alerter`；
  4. `CheckScheduler(alerter).start()`（DB job + 全局任务全注册）；
  5. `report_snapshot.ensure_today_snapshot()`（首次部署当天兜底生成快照）；
  6. 存 `app.state.alerter / scheduler`。关闭时 `scheduler.stop()`。
- **`create_app()`**：CORS（`CORS_ORIGINS`，默认 :5173，生产同源不用）；挂 4 个 router 到 `/api`；OIDC 启用时加 `x-forwarded-proto` scheme 修正中间件；`AuthMiddleware` + `AuditMiddleware`。
- `import checkers` 在模块顶部保证插件注册先于任何请求。

### 7.3 inspector/config.py — YAML 加载

- `load_instances(path)`：读 `instances.yaml`（`instances:` 列表），`password_env` → 运行时从环境变量解析密码，构造 `Instance`。
- `load_alert_rules(path)`：读 `alert_rules.yaml` `rules:` → `AlertRule` 列表。

### 7.4 inspector/registry.py — 插件注册表

两个模块级 dict：`CHECKER_REGISTRY` / `ANALYZER_REGISTRY`；装饰器 `@register_checker("mysql")` / `@register_analyzer("log_mysql")` 注册；`get_checker/get_analyzer/list_components` 查询。`checkers/__init__.py` 与 `analyzers/__init__.py` 在包导入时 `ensure_registered()` 遍历 import 全部子模块（已在 sys.modules 的跳过，ImportError 降级 debug 日志）。

### 7.5 inspector/collector.py — 巡检编排器

- **`_build_checker_kwargs(instance)`**：按 type 把 Instance 字段映射为 checker `__init__` kwargs。要点：
  - `report=False`（平台模式，抑制 checker 的 stdout 打印）；
  - mysql 额外传 `instance_name/account/source` + AWS options（`aws_region/rds_identifier/aws_role_name/aws_external_id/aws_name_prefix`）；
  - valkey → redis checker（`effective_type` 兼容）；ES host 带 port 时原位改写 URL；kafka host+port 拼 bootstrap_servers；`log_*` 传 `log_file/start_time/end_time`；
  - 所有类型统一附 `criticality`（P0-L 等分级基线）。
- **`_run_check_internal`**：`get_checker/get_analyzer` → 无注册则产出 `no_checker` critical finding；`connect()` 失败产出 `connection_failed` critical（`_last_connect_error` 记录真实错误）；`baseline_only` 走 `check_baseline()`（无该方法产出 info）；`check_all()` 在 `redirect_stdout(StringIO)` 内执行（线程安全）；`get_results()` 收集 findings/summary/modules，`_md_chunks` 收集 raw markdown；任何异常产出 `check_error` critical 且**永不抛出**。
- **`save_result(result)`**：`save_check_result` 落库后调 `report_business.invalidate_business_report_cache()`（失败不影响落库）。
- **`run_all / run_check_async / run_all_async`**：手动/后台触发路径；`_run_check_background` 用 `_running_checks` dict + 锁做进程内防重入（`is_check_running` 供 API 409 判断），完成后推 Prometheus + Alerter 评估 + alerts 落库。

### 7.6 inspector/scheduler.py — 定时调度

APScheduler `BackgroundScheduler`，`job_defaults={"misfire_grace_time": 3600}`（默认 1s 会让整轮数百 job 因心跳迟到被丢——放宽到 1h）。

**实例级 job**：`_register_aps_job` 把 DB 行注册为 cron job；`_run_scheduled_check` 在 detached 线程跑（`CHECK_TIMEOUT_SECONDS=600` 熔断：超时放弃线程、记 `check_timeout` 事件，调度器不被 hang 卡死）；完成后推 Prometheus + Alerter。

**全局任务**（`start()` 内直接注册，无 DB 行）：

| job | cron | 说明 |
|---|---|---|
| `aws_slowlog_collect` | 01:00 | 拉前一天 CW 慢日志按天 UPSERT |
| `aws_latency_collect` | 01:10 | 拉前一天 ReadLatency |
| `redis_slowlog_collect` | `*/10` 分钟 | 仅 opt-in（`options.redis_slowlog_enabled`）实例；整轮互斥 `_redis_slowlog_round_active`（默认上一轮没扫完跳过本轮，`REDIS_SLOWLOG_ALLOW_OVERLAP=true` 放开） |
| `redis_key_analysis_collect` | 07:00 | 仅 opt-in（`options.redis_key_analysis_enabled`）；`_run_redis_key_analysis_batch` 按 `REDIS_KEY_ANALYSIS_MAX_WORKERS=4` 并发分批 + 批内 `STAGGER_SECONDS=5` 错峰 |
| `daily_report_snapshot` | 02:12 | 渲染当日全部报告快照落库 |
| `daily_report_snapshot_fallback` | 04:12 | 当天快照不齐则补跑 |
| `daily_prune` | 03:30 | 清理 aws 两缓存（90d）/redis slowlog（30d）/key analysis（90d） |

**扫描线程**：`_run_redis_scan_in_thread(kind)`：daemon 线程 + join(timeout)（slowlog 120s / key 1200s，env 可调），成功后 `repush_redis_slowlog` / `repush_redis_key_analysis`。

**事件监听**：`_on_scheduler_event` 把 MISSED/ERROR/MAX_INSTANCES 写 `scheduler_events` 表；EXECUTED 只更新 `last_success`（不追加事件行，防无界增长）。

**Job 管理 API 面**：`add_job`（校验实例存在 + cron 合法）→ DB 落行 + APS 注册；`update_job` remove+re-add；`pause/resume_job`；`delete_job`；`rebuild_jobs_for_instance`（改名后按新 job_id 前缀重建）；`_enrich_job` 合并 APS `next_run_time`。

`SCHEDULER_ENABLED=false` 环境变量整体不启动。`_opt_enabled` 宽松 truthy 解析（bool/数字/字符串）。

### 7.7 inspector/alerter.py — 告警引擎

- `_match_rule`：component/category 通配；severity 有序匹配（critical>warning>info，rule 指定级别 ≤ finding 实际级别即命中）；`metric` 存在时从 `finding.detail[metric]` 取值按 operator/threshold 比较。
- `Alerter.evaluate(result)`：规则 × findings 全匹配；`_last_alerts` 内存 cooldown（key = rule三元组:instance）；命中的构造 `Alert` → `_notify` → 返回 fired 列表（**落库由调用方负责**）。
- 通知渠道：`log`（logger.warning）、`dingtalk`（`DINGTALK_WEBHOOK` markdown 消息）、`slack`（`SLACK_WEBHOOK`），urllib 实现，10s 超时。

### 7.8 inspector/auth.py + middleware.py + routes/auth.py — 认证

- **OIDCConfig**：`ENABLE_OIDC=true` 且 client_id/wellknown 齐全才 enabled；`discover()` 拉 `.well-known/openid-configuration` 填 endpoints。
- **state 防 CSRF**：`generate_state`（token_urlsafe(32)）→ `_sign_state`（itsdangerous TimestampSigner，5min TTL）→ 回调 `_verify_state`。
- **session cookie**：`inspector_session`，`create_session_cookie`（TimestampSigner 签 JSON，`SESSION_MAX_AGE=12h`）；`SECRET_KEY` 未设时 OIDC 启用则 raise，未启用用 dev-only-secret。`secure_cookie` 从 callback URL scheme 推导（可 `OIDC_SECURE_COOKIE` 显式覆盖）。
- **AuthMiddleware**：永远尝试解析 cookie 填 `request.state.user`；`SKIP_AUTH_PATHS`（login/callback/config/logout/user/password-login/docs…）放行；非 `/api/*`（静态资源）放行；**OIDC 关闭时匿名放行**（保护由路由级 `_require_admin` 决定）；OIDC 开启且无有效会话 → 401。
- **routes/auth.py**：`/api/auth/config`（SSO 是否启用 + 密码登录可用性）、`/login`（302 到 IdP）、`/callback`（code 换 token → userinfo → upsert_user → 建 admin 角色 → 签 cookie 重定向前端）、`/logout`、`/user`、`/password-login`（`INITIAL_ADMIN_PASSWORD` 首登自动建 admin，之后 bcrypt 存 `users.password_hash`）。
- **routes/users.py**：`_require_admin(request)`（401 无 user / 403 非 admin）——**所有变更型 API 的守卫**；users CRUD + 角色管理（admin 数量为 0 时禁止降级/删除最后一个）。
- **audit.py（AuditMiddleware）**：POST/PUT/DELETE 一律写 `audit_logs`（action 由路径前缀映射，user 取 `request.state.user`，skip 只读与高频路径）。

### 7.9 inspector/prometheus_push.py — 4 条推送链路

标准库 urllib，**零第三方依赖**；`PROMETHEUS_PUSHGATEWAY_URL` 空 = 全部禁用。每实例一个 Pushgateway group（`/metrics/job/{job}/instance/{instance}`，**PUT 整组快照替换**）。

| 链路 | job（env 可覆盖） | 指标 | 语义 |
|---|---|---|---|
| critical 风险 | `db_inspector` | `db_inspector_risk_finding` | 有效 critical（override 优先）=1；上轮推过本轮消失的推 0 清除；状态文件 `data/risk_last_seen.json`（frozenset 二元组持久化，线程锁） |
| Redis 慢查询 | `db_inspector_redis_slowlog` | `db_inspector_redis_slowlog_duration_us` | 按 `(node, command_prefix)` 去重最新一条；labels 含 `event_time`（start_utc）、`client_ip`（客户端 IP，SLOWLOG client_address 去端口，Redis ≥ 6.0 才有） |
| Redis 大key/无TTL | `db_inspector_redis_key` | `db_inspector_redis_bigkey_bytes` / `db_inspector_redis_key_no_ttl` | 每日快照 big_keys Top-N + no_ttl Top-N |
| 空密码监控 | `db_inspector_empty_password`（empty_password_monitor.py） | `db_inspector_empty_password_up/_users` | up=0 时本轮不推 users（快照替换自动清零） |

- **`strip_dynamic_name`**：推送 label 前剥掉 name 的动态后缀（`#N`、`(N)`、`-> N`、`= N`、`: 库表`、末尾数值），防高基数序列；**只影响推送，不动业务 identity**。
- **`push_risk_findings(result, environment)`**：巡检落库后调用；新鲜 finding 的空 fingerprint 先补 `_fp_encode(name)`（与落库口径一致，override 才能对上 finding_status 键）。
- **`repush_instance(name)`**：管理员调 severity 后立即从 DB 重推（无需等下轮巡检）。
- 三个 job 相互独立，PUT 互不覆盖。所有失败仅 logger.warning，**绝不阻塞巡检**。

### 7.10 inspector/redis_scan.py — Redis 独立扫描（766 行）

与 12h full 巡检**互不复用**。算法移植自 obj-ops-tool 四个脚本。

**`scan_redis_slowlog(instance)`**：SLOWLOG GET Top N → 每条提取 `command_prefix`（首个空格前的命令名 + 首参数归一）→ `save_redis_slowlog` UPSERT（唯一键 `(instance,node,command_prefix)`；重复前缀只刷新最近一次字段，保留 `first_seen_at`）。

**`scan_redis_key_analysis(instance)`**：单遍 SCAN 产出五类结果，每次落一行快照：
- 前缀提取：`SEP_RE`（`: - # / . @ | , ; $ = % ~ ^ & * + ? !` 与空白，**不含下划线**）按分隔符剥末段，fallback 长度 32；
- **type_dist**：TYPE 分布；**big_keys**：每类型 Top-N（`STRLEN/HLEN/LLEN/ZCARD/SCARD/XLEN` + 优先 `MEMORY USAGE` 真实内存）；
- **prefix_mem**：前缀内存占比（采样估算，`TOTAL_SAMPLES_CAP=60000` 硬上限；样本 key 用 `SpooledTemporaryFile` 承载，超 `SAMPLES_SPILL_THRESHOLD=16MB` 滚落磁盘临时文件防 OOM）；
- **prefix_count**：前缀 key 数/占比 Top-N；**no_ttl**：PTTL 精确判 `-1`（永久）的无 TTL 前缀 Top-N；
- `MAX_PREFIXES=100000` 前缀基数上限（超限并入 `__other__` 桶）；`MAX_PREFIX_OUTPUT=500` 输出截断；
- 支持 单机 / Sentinel / Cluster 三模式（cluster 逐分片节点扫）；优先扫 replica（`scan_mode='replica'`）；
- **失败/截断也落库**（`error` / `partial=1`），杜绝「触发没结论」的静默失败；per-instance 进程内守卫 `is_scan_running` 拦重入。

### 7.11 AWS 链路（aws_auth / aws_target / aws_logs / aws_latency / aws_secrets）

- **aws_auth.py**：`AUTH_MODE` 两模式。
  - `prod`（默认）：默认凭证链（EC2 Instance Profile/env/~/.aws）为基础身份，跨账户 `STS AssumeRole` 到 `{CROSS_ACCOUNT_ROLE_NAME}`（默认 `<cross-account-role-name>`，path `<role-path>`，IAM 部署见 `docs/iam-setup-cross-account-role.md`）；同账号短路（get_caller_identity 相同则复用默认凭证）。
  - `local`：优先 `~/.aws/config` 中带 `sso_account_id` 的 SSO profile（`boto3.Session(profile_name=...)`）；显式 role_name 时才 AssumeRole fallback。
  - 配置优先级：`.env` > portals.yaml `cross_account` 段（自动探测 db-upgrade `backend/config/portals.yaml`，可 `CROSS_ACCOUNT_CONFIG_PATH` 覆盖）> 代码默认。
  - CLI：`python -m inspector.aws_auth config|profiles|selfcheck <account_id>|selfcheck-prod <account_id>`。
- **aws_target.py**：把实例解析成唯一 CW slowquery 目标。三级匹配链：`options.rds_identifier` 显式 → 默认规约 `f"{aws_name_prefix}{instance.name}"` → 全量 Describe 后缀匹配（多候选报错）；命中后 DescribeLogGroups 校验日志组存在（Aurora `/aws/rds/cluster/{id}/slowquery` vs RDS `/aws/rds/instance/{id}/slowquery`）。**describe 失败不静默吞**（会误报「找不到 RDS」，见记忆 aws-cw-target-naming-502-diagnosis）。CLI：`python -m inspector.aws_target preflight <name>`。
- **aws_logs.py**：`FilterLogEvents` 分页拉取（页 1000，max_events 防失控）→ 解析 `{timestamp, sql}` → `normalize_sql`（折叠空白/常量位 `?`/IN 列表，截 512 字符）→ `cw_digest = md5(normalize_sql[:512])`（事件自带 DigestHash 优先）→ 按 cw_digest 聚合 exec/total/max/rows → 按事件日期 UPSERT `aws_slowlog_cache`。窗口 = 前一天一整天（UTC）。`collect_aws_slowlog_test`（近 N 小时只读测试，`_TEST_MAX_EVENTS_PER_TARGET=1000` 上限）。
- **aws_latency.py**：`GetMetricData` 拉 `AWS/RDS` 的 `ReadLatency`（Average，period 1h）→ 按天平均 `{avg_seconds, max_seconds, samples}` → `aws_latency_cache`。
- **aws_secrets.py**：`get_username_password(secret_id, region, kms_key_id)` 从 Secrets Manager 拉存储库凭证（JSON `username/password`），供 db.py `PASSWORD_FETCH_METHOD=aws_sm` 路径。

### 7.12 inspector/sql_normalize.py — SQL 指纹桥接

ps 侧 DIGEST 与 CW 侧 cw_digest 无法精确互推；但**同一逻辑 SQL** 的 `normalize(CW 原文) ≈ normalize(ps DIGEST_TEXT)`。`ps_normalize`：去反引号（`` `t` . `id` `` → `t.id`）+ 收拢点周围空格，再走 `normalize_sql`。`build_ps_digest_map` / `attach_ps_digest`：报告里 CW Top 命中 ps 字典时补 `ps_digest`，衔接 finding_status 与历史追踪。

### 7.13 inspector/table_cache_churn.py — 表缓存判定共享逻辑

`check_table_cache`（checkers/mysql.py）与 `risk_review.review_mysql_table_cache` 共用，防口径漂移。核心：**只看占用率会误报**（热表复用长期满），必须看增量——`Opened_tables 增量/秒 > 0.1~1 且 overflows 上涨 = 真 churn`；占用满但增量小 = 假性满（仍报 critical，fix 文案引导找 churn 源）。占用已满时同周期内 `probe_table_cache_growth` 短窗口 6 轮采样（1s 间隔）复核「此刻是否真满」。上次累计值经 `modules.metrics` 的 `*_prev` 字段回写/读取（契约字段 `PREV_LABELS`，internal metric 不展示）。

### 7.14 inspector/risk_review.py — 风险项复核（3553 行）

`POST /api/findings/inspect` 的后端：管理员对单个风险项跑复核检查。`@register_review(component, category, name_pattern)` 装饰器注册复核方法（按组件→分类→名字模式）；`dispatch_review` 用 asyncio.gather 并行跑全部命中复核；返回 `RiskInspectResult{risk_name, risk_description, review_results: [{label, ok, detail, value, threshold}], overall: safe|warning|critical|unknown}`。覆盖 MySQL（锁/表缓存/长事务等）、Redis 等复核。

### 7.15 inspector/empty_password_monitor.py — 空密码高频监控

`check_user_security` 只在 12h 巡检触发，空密码需要持续盯。每 10s（`--interval` 可调）对 MySQL 系实例（mysql/tidb/doris/oceanbase，`--types` 可选）轻量探测：一条 `SELECT VERSION()` + 一条 `mysql.user` 查询（5s/10s 超时）。**排除口径与 check_user_security 完全一致**（aliyun_root / AWS RDS 内置 / rdsadmin / mariadb.sys）。打点 `db_inspector_empty_password_up/_users`（独立 job group 快照替换）。`scripts/monitor_empty_password.py` 是其 CLI 包装（`--once -v` 调试、留空 URL 仅探测）。

### 7.16 inspector/ownership.py — 业务线归属解析（327 行）

两层 seed：`inspect_data/p0_mapping.json`（权威，构建时也 vendored 到 `inspector/data/`）+ `database_ownership` 表人工 override。

**解析优先级**：库级 override（`database_name` 非空）> 实例级 override（`database_name=''`）> seed 实例级。**seed 只落生产实例**（`environment ∈ {production, prod}` 或为空视为生产）。

**短名→长名解析**：p0_mapping.json 用短名（risk），DB-Inspector 用长名（<风险集群长名> / <其他集群长名>）；`_TYPE_ALIAS` 映射类型标注，`_REDIS_TAIL` 正则剥 `-redis/-valkey` 尾缀；归属行以长名落库，可直接与 findings/instances 等值 join。

对外：`list_business_lines()`（业务线 + Leader + 共享实例冲突横幅）、`resolve_ownership(instance, db)`、`seed_ownership()`（启动幂等）、`build_short_long_map()`（报告引擎用）。

> 注意（记忆 p0-biz-source-lark-bitable）：业务线/Leader 的**权威源**是飞书多维表，docs/P0-service-db.md 与 p0_mapping.json 均为派生；组织架构变更须回源头改后重导出。一档+二档合并后 43→34 条业务线。

### 7.17 inspector/report_business.py — 实时业务报告引擎（508 行）

**为什么在进程内实时渲染**：offline 脚本靠 curl+cookie 拉快照，生产容器无 cookie 且不随巡检更新；本模块直接调用 reportlib 的过滤/渲染管线，数据源改为 `inspector.db`，按「业务线→Leader→集群」最新一轮实时成文。

`_install_reportlib_modules()` 把 `inspector/reportlib` 插入 sys.path 0（sys.modules 抢占，防外部 inspect_data 抢注），然后 `import gen_report/gen_unified_report/gen_leader_report`。

**缓存**：`_cache` 持有 biz_clusters/html{biz}/overview/governance/summary；TTL 60s 兜底 + 巡检落库后 `invalidate_business_report_cache()` 主动失效；`_biz_resolve_lock` 单飞（冷缓存并发请求共享一次解析）。

对外：`render_business_html(biz)`（单业务线，`lead.build_biz_report`）、`render_overview_html()`（全部业务线三层总览）、`governance_summary()`（一句话全量汇总）、`business_line_governance()`（每线 risk_desc）、`build_leader_zip()`（`{英文名} P0服务数据库&中间件水位治理报告.zip`，文件名 UTF-8 RFC5987 编码）。

### 7.18 inspector/report_snapshot.py — 报告每日快照

把「实时渲染」改为「每日定时渲染 + 落库存档」：`generate_daily_snapshot(date)` 一次解析全量业务线集群（复用 report_business 缓存）→ 总览 + 各业务线 HTML + governance/summary 结构化 JSON → UPSERT `snapshot_reports`（scope = overview/biz/governance/summary）→ 删 31 天前旧快照。`ensure_today_snapshot()` 幂等兜底（启动时 + 04:12）。`_refresh_lock` 进程内锁（手动刷新与定时任务互斥）。读接口只 SELECT，前端预览/下载/zip 全走快照。

### 7.19 inspector/reportlib/ — vendored 报告渲染器（5 个模块）

原 inspect_data 离线脚本的 vendored 副本，**以裸名互相 import**（须把目录加 sys.path）。

- **gen_report.py**（2348 行）：多组件风险扫描报告基座。`RISK_ITEMS` 定义每组件的「分类→风险项」清单（mysql 19 项：慢查询/全表扫描/排序/错误SQL/会话/锁/长事务/连接统计/库大小/大表/碎片/索引/binlog 4 形态等）；`api_get/fetch_clusters/fetch_checks/parse_finding` 数据获取；`count_severities/get_findings_by_category/map_risk_status/get_priority` 聚合；`CATEGORY_LABELS/COMPONENT_LABELS` 中文标签。
- **gen_unified_report.py**（1936 行）：3-tab 统一报告 + **过滤管线**（`is_md_allowed` 按《巡检项-性能高可用影响汇总.md》白名单过滤 category；`is_suppressed_critical` 压制类 critical；`keep_fragmentation/keep_index_size_detail/keep_redis_idle_conns/apply_db_size_filters` 业务过滤）+ **finding 渲染**（`build_finding_fields` 逐条字段、`_sql_bottleneck_summary` 慢查询画像一句话摘要、`_non_sql` 摘要、`renumber_top_findings` 重排 Top N 序号）+ `render_component_tab`（概览 + 风险矩阵 + 三级折叠明细）。
- **gen_leader_report.py**（826 行）：组件 tab + 每 Leader 一个 tab；`governance_summary()` 一句话汇总（线上与 demo 共用同一函数）。
- **gen_business_report.py**：按业务线分组；Leader 为 tab，「服务→集群」两级折叠。
- **p0_mapping.py**：解析 docs/P0-service-db.md → `{业务线: {Leader: {服务: [(集群短名, 类型)]}}}`；`resolve_instance_name(short, type)` 短名→长名。

### 7.20 inspector/report.py — 单次巡检 HTML

Jinja2（`inspector/templates/report.html`）渲染 CheckResult 列表为 HTML 报告，输出 `data/reports/`。供 `run.py check --output html` 与 `GET /api/reports/{result_id}/html`。

### 7.21 inspector/migrate.py — SQLite → MySQL/PG

`migrate_from_sqlite(source_path, force)`：目标非 sqlite 校验 → 目标已有数据时 force 确认 → 逐表（instances/check_results/findings/modules/alerts/scheduler_jobs/finding_status/users/audit_logs…）按依赖顺序搬行 → 返回统计。

### 7.22 inspector/routes/api.py — 主 REST API（2306 行）

全部挂 `/api` 前缀。核心分组（**重建时按此清单逐一实现**）：

**实例 CRUD**：`GET/POST /instances`（分页 + 五过滤器 type/environment/source/account/search + status 过滤；options 响应剥掉 password/secret 键）、`GET/PUT/DELETE /instances/{name}`（PUT 支持 `new_name` 改名 → rename_instance → rebuild jobs；改名/删除均 admin）；创建实例自动建默认 job（`options.schedule` 或 `0 */12 * * *`）。

**巡检触发**：`POST /instances/{name}/check`、`POST /instances/{name}/baseline`（admin + 409 running + 429 冷却）；`POST /checks/run`（全实例）；`GET /checks/status`。

**巡检历史**：`GET /instances/{name}/checks`（page/page_size 分页，窗口 3m；或旧版 limit/offset）、`/checks/latest`、`GET /checks`、`GET /checks/{id}`（findings + modules + repeat_days 注入）、`DELETE /checks/{id}`。

**AWS 手动链路**：`POST /instances/{name}/collect`（单实例 slowlog+latency 周采集，后台）、`/collect-test?hours=N`（近 N 小时只读同步返回）、`POST /aws/collect`（全实例后台）。

**慢查询报告**：`GET /instances/{name}/slowlog-report`（CW 缓存 → 三类 Top：by_max_time 20 / by_total_time 20 / by_exec_count 10 + 耗时分布分桶 + 日序列 + ReadLatency 序列 + ps digest 桥接）；`GET /slowlog-top10`（CW 缓存优先，回退直连 ps findings `get_slow_queries_top_findings`）；`POST /slowlog-top10/match`（粘贴 SQL 归一化匹配曲线高亮）。

**告警/调度/组件/baseline**：`GET /alerts`；`GET/POST/PUT/DELETE /scheduler/jobs[/{id}]` + pause/resume（`check_type` 校验 full/baseline）；`GET /components`；`GET /baselines`。

**统计与治理**：`GET /stats`、`/stats/trend`、`/stats/governance-history`、`/stats/overview`、`/stats/governance-summary`（与表格同参数联动）、`/findings/new-today`。

**风险项治理**：`GET /findings`（分页 + 六过滤器 + include_escalated）、`/findings/history`、`GET/PUT /findings/status`（登录即可改状态；写审计日志）、`PUT /findings/severity`（admin；成功后 `repush_instance` 立即生效）、`POST /findings/inspect`（admin；risk_review 分发）。

**归属**：`GET /business-lines`、`GET /ownership[/conflicts|/{instance}[/{db}]]`、`PUT /ownership`、`DELETE /ownership/{instance}`。

**业务报告**：`GET /business-reports`（业务线索引 + risk_desc）、`/overview`、`/summary`、`/zip`；快照组 `GET /business-reports/snapshots`、`/snapshot/{date}/overview|zip|{biz}`（**字面路径必须先于 `/{biz}` 注册**）；`POST /business-reports/refresh`（admin，抢 `_refresh_lock` 409）；`GET /business-reports/{biz}`（实时渲染，`as_attachment=1` 下载）。

**Redis 域**：`GET /instances/{name}/redis-slowlog`（双口径 Top 摘要）、`POST .../redis-slowlog/scan`（手动扫描 + 落库后 repush）、`GET .../redis-key-analysis`（最新+近 N 快照）、`POST .../redis-key-analysis/scan`；skill 只读组 `GET /redis/slowlog/instances|latest|delta`、`/redis/key-analysis/latest|delta`（两版快照新增/消失/占比突变）；`POST /instances/redis-scan/batch-enable`（批量开 opt-in 开关）。

**辅助函数**：`_validate_name`（`^[a-zA-Z0-9_-]+$` 防路径穿越）、`_result_to_api/_module_to_api/_enrich_modules_repeat`（repeat_days 注入）、慢查询聚合器 `_slowlog_top10_series/_max_series/_findings_*`（digest→per_day 展开同构输出）、`_slowlog_duration_distribution`（9 桶，exec_count 加权 + sql_count 去重）。

---

## 8. 巡检插件层（checkers/）

### 8.1 BaseChecker 契约（base.py，359 行）

子类只需：设 `component` 类属性、实现 `check_all()`、可选覆写 `connect()/close()`。基类提供：

- **`add_finding(category, name, severity, message, detail=None, key=None)`**：`key` = 稳定实体标识（SQL DIGEST / `db.tbl` / 索引名）→ `_encode_fingerprint`：已是 32-hex 原样保留，否则 `md5(key)` → 32-hex。同时同步 `self.issues`（CLI 兼容）。
- **`add_module(name, slug, metrics, findings=None)`**：findings 缺省按 `category == slug` 自动收集；模块 status 由 metrics/findings 的最高严重度推导。
- **`get_results()`**：组装 `{component, findings, summary{critical,warning,info,total_checks}, modules}`；无 findings 时从 issues 兜底。
- **CLI 报告**：`_init_report` 把 `sys.stdout` 重定向到 self（`write()` tee 到终端 + `_md_chunks`，`_ansi_to_md` 剥 ANSI 色、`【标题】`→`##`）；平台模式 `report=False` 由 collector redirect_stdout 抑制。
- **baseline 助手**：`_parse_criticality('p0-l') → ('p0','l')`；`_get_baseline_value(rule, level, latency_type)`（先找 `p0l` 再 `p0` 再 `baseline`）；`_compare_baseline`（数值 float 比较防 "5.000000"）；`_format_baseline_value`。
- 工具：`_summarize_client_sources`（Top10 IP(连接数)）、`_display_width`（CJK 双宽对齐）。

### 8.2 各 checker 检查项清单

**mysql.py（5624 行，40 个 check_ 方法，含 baseline）**：basic_status、replication_status、innodb_status、table_cache（用 table_cache_churn 共享逻辑）、slow_queries（总耗时 Top）、slow_queries_max（单条耗时 Top）、slow_queries_detail（>1s 真实 SQL）、locks、metadata_locks、threads、database_size、top_tables、index_size、query_cache、baseline、data_safety、binary_log、error_log、disk_space、user_security（空密码）、binlog_space（4 形态：未设过期/过短/过长/空间过大）、long_transactions、deadlocks、duplicate_indexes、unused_indexes、full_scan_queries、table_fragmentation、auto_increment_usage、client_sources、connection_stats、active_sessions（全表扫描会话/磁盘临时表）、buffer_pool、charset_collation、sort_usage、table_io、error_queries、index_usage、transaction_stats、user_statistics、aws_rds_cw_target（CW 目标配置守卫）。
> 注意：真实慢查询明细需 `performance_schema` 的 `events_statements_history_long` consumer **ON**（AWS RDS 必须在 Parameter Group 设置——见记忆 aws-mysql-forwarded-host-perf-schema）。

**redis.py（2964 行，21 个 check_ 方法，含 baseline）**：basic_info、memory、persistence、replication、performance、slow_queries、baseline、config、dangerous_commands、key_patrol（大键/过期巡逻，与独立 redis_scan 分离）、cluster_status、client_analysis、replication_detail、client_buffers、eviction、key_expiry、disk_space、command_stats、key_type_distribution、replication_backlog、connected_clients_detail。支持 单机/Sentinel/Cluster。

**elasticsearch.py（8119 行，29 个 check_ 方法（含 baseline/check_all），同时注册 opensearch）**：cluster_status、nodes_status、performance、index_stats、cache_settings、indices_status、shard_allocation、cluster_settings、baseline、disk_usage、shard_density、thread_pool、connections_and_timeouts、segments_and_refresh、heap_memory、knn（kNN 巡检：JVM 堆占比、图数碎片告警、逐出累计阈值 100）、hot_threads、translog、running_tasks、snapshot_backup、security_settings、mapping_explosion、shard_docs_count、slowlog_settings、ilm_policy、node_versions、pending_tasks、repository_verification。`check_all(parallel=True)` 并行执行。

**postgresql.py（3494 行）**：basic_info、performance、replication、locks、long_transactions、vacuum_and_bloat、indexes、baseline、configuration、statistics、wal_archive、database_age、top_tables、disk_space…

**mongodb.py（2744 行，26 个 check_）**：basic_info、performance、replica_set、sharding、slow_queries、indexes、locks、storage、configuration、baseline、backup_status、disk_space、write_concern、journal_latency、client_sources、current_ops、wiredtiger、connections、oplog_window、collection_stats、replication_lag_detail、server_sessions…

**kafka.py（1569 行，15 个）**：broker_connectivity、cluster_metadata、topic_details、consumer_groups、log_dirs、configuration、baseline、common_issues、client_sources、replica_health、consumer_lag、topic_config、broker_versions、offline_partitions、partition_balance。

**zookeeper.py（1507 行，19 个）**：connectivity、cluster_status、configuration、baseline、monitoring_metrics（mntr 四字命令）、data_consistency、autopurge、jvm_health、data_integrity、performance_tips、client_sources、latency、watch_stats、connections_detail、common_issues、ephemeral_nodes。

**clickhouse.py（1023 行）/ oracle.py（2112 行）/ oceanbase.py（793 行）/ tidb.py（730 行）/ doris.py（716 行）**：各自协议连接 + 基础/复制/性能/锁/空间检查。collector 对 tidb（:4000）/doris（:9030）/oceanbase（:2881）/oracle（service_name）有专属 kwargs。

### 8.3 新增 checker 的步骤

1. `checkers/<name>.py`：`@register_checker("<name>")` + 继承 `BaseChecker` + `component = "<name>"` + `check_all()`；
2. `checkers/__init__.py` 的 `_CHECKER_MODULES` 追加模块名；
3. 需要新 kwargs 时在 `collector._build_checker_kwargs` 加分支；
4. 前端 `InstanceForm.vue` 的类型选项与 options 表单按需补充。

---

## 9. 日志分析插件层（analyzers/）

`log_*` 类型实例走 `get_analyzer`。`BaseAnalyzer(BaseChecker)` 复用 findings/modules 体系：

- `__init__(log_file, start_time, end_time, report)`；`connect()` = 加载日志文件 + 按时间戳过滤（无时间戳行保留）。
- 助手：`_grep_lines(*keywords)`、`_count_by_keyword`、`_extract_timestamp`（`timestamp_patterns` 正则）。
- 共享检查：`check_basic_stats`（ERROR/WARN/INFO 计数与分级 finding）、`check_error_statistics`（`(\w+Exception|\w+Error):` Top10 类型统计）。
- 7 个实现：log_mysql / log_postgresql / log_redis / log_mongodb / log_elasticsearch / log_kafka / log_zookeeper，各自 `check_all()` 之上叠加组件特有关键词分析。

---

## 10. 前端（frontend/）

### 10.1 构建与入口

- `vite.config.ts`：dev 代理 `/api → :8000`；`npm run build` = `vue-tsc -b && vite build` 产出到 `frontend/dist/`。
- `main.ts`：createApp + Pinia + router + naive-ui。
- `router.ts`：13 条路由（login/dashboard/instances/instance-detail/check-detail/check-slowlog/redis-slowlog/redis-key-analysis/alerts/scheduler/business-reports/users/audit-logs），**非 public 路由有 auth guard**：懒加载 `/api/auth/config` 判 SSO 启用与登录态，401 跳 login。
- `constants.ts`：severity 中文标签、状态色等全局常量。

### 10.2 api/index.ts — 全部 API 客户端

完整 TS 接口定义（Finding/CheckModule/CheckResult/Instance/Alert/SchedulerJob/Slowlog*/Redis*…）+ 与后端一一对应的请求函数。**后端加接口时此处必须同步**。

### 10.3 stores（Pinia）

- `instances.ts`：实例列表/筛选状态（与后端五过滤器联动）。
- `checks.ts`：巡检结果/运行中检查轮询。
- `alerts.ts`：告警列表。

### 10.4 views（14 个页面）

| 页面 | 职责 |
|---|---|
| LoginView | SSO 跳转 / 密码登录 |
| DashboardView | 一句话概览横幅（stats/overview）+ 现存风险 + 今日新增 + 趋势图 |
| InstanceListView | 实例分页管理（筛选/添加/改名/删除/触发巡检/AWS collect） |
| InstanceDetailView | 实例信息 + Check History 分页 + ModuleCard 卡片组 + 慢查询趋势 |
| CheckDetailView | 单次巡检：finding 表（repeat_days/status/severity 升降级）+ 模块卡片 |
| SlowQueryCheckView | MySQL 慢查询报告页（CW/ps 双源 Top10 曲线 + 耗时分布 + 粘贴 SQL 匹配） |
| RedisSlowlogView | Redis 慢查询（双口径 Top + 手动扫描按钮） |
| RedisKeyAnalysisView | Key 分析五视图 + 跨天对比（delta） |
| AlertsView / SchedulerView | 告警列表 / 调度任务管理（暂停/恢复/改 cron） |
| BusinessReportsView | 业务线报告中心（实时 + 快照日期选择 + zip 下载 + iframe 预览） |
| UsersView / AuditLogsView | 用户与角色管理 / 审计日志查询 |

### 10.5 components（22 个）

`AppLayout`（侧栏布局）、`ModuleCard/ModuleGroup`（模块卡片）、`FindingTable`、`CriticalFindingsTable`（与治理图表共用同一组筛选参数——见记忆 findings-filter-linkage）、`FindingsSummary`、`GovernanceSummaryCharts/GovernanceTrendChart`、`TrendChart/CheckHistoryChart`（echarts 封装）、`HealthScore`、`StatsCard`、`SeverityBadge/StatusDot`、`InstanceForm`（动态 KV options 表单）、`RedisSlowlogCard/RedisKeyAnalysisCard/CloudWatchSlowlogCard`、`SqlAnalysisDialog`（SQL 详情/建议）、`RunningCheckBar`、`BackButton`、`DashboardSummaryBanner`。

### 10.6 nginx.conf（生产）

- `:80`；`/api/ → proxy_pass http://backend:${BACKEND_PORT}`（X-Real-IP/X-Forwarded-*，读超时 60s，SSE 关 buffering）；SPA `try_files ... /index.html`；
- gzip（level 6, JS/CSS/JSON/SVG/字体）；`/assets/` 一年 immutable 缓存（带 hash），`index.html` no-cache 保证发版即生效；`X-Content-Type-Options nosniff` + `X-Frame-Options SAMEORIGIN`。
- 镜像里通过 `nginx:alpine` 的 `/etc/nginx/templates/default.conf.template` 模板化 `${BACKEND_PORT}`。

---

## 11. 定时任务全景

| 时间 | 任务 | 目标 | 写入 |
|---|---|---|---|
| 每 12h（`0 */12 * * *`，每实例默认 job） | full 巡检 | 全部启用实例 | check_results/findings/modules + Prometheus + alerts |
| 实例自定义 | baseline 巡检 | 同上（check_baseline） | check_results（check_type=baseline） |
| 每日 01:00 | aws_slowlog_collect | AWS MySQL 实例前一天 CW 慢日志 | aws_slowlog_cache |
| 每日 01:10 | aws_latency_collect | 同上 ReadLatency | aws_latency_cache |
| 每 10 分钟 | redis_slowlog_collect | opt-in redis/valkey | redis_slowlog + Prometheus 慢查询 job |
| 每日 07:00 | redis_key_analysis_collect | opt-in redis/valkey（4 并发分批+5s 错峰） | redis_key_analysis + Prometheus key job |
| 每日 02:12 | daily_report_snapshot | 全量业务线 | snapshot_reports |
| 每日 04:12 | daily_report_snapshot_fallback | 当天快照缺则补 | snapshot_reports |
| 每日 03:30 | daily_prune | retention 清理 | aws 两缓存 90d / redis slowlog 30d / key analysis 90d |
| 启动时 | ensure_today_snapshot + ownership seed | 兜底 | snapshot_reports / database_ownership(seed) |
| 常驻脚本 | monitor_empty_password.py（10s） | MySQL 系实例 | Pushgateway up/users |

---

## 12. Prometheus 推送指标全景

```promql
# critical 风险(值 1=活跃, 0=已清除)
db_inspector_risk_finding{severity, component, category, name(剥序), instance, environment}
# Redis 慢查询耗时(微秒)
db_inspector_redis_slowlog_duration_us{instance, environment, node, command_prefix, event_time, client_ip}
# Redis 大 key 字节 / 无 TTL key 数
db_inspector_redis_bigkey_bytes{instance, environment, type, key, node}
db_inspector_redis_key_no_ttl{instance, environment, prefix}
# 空密码
db_inspector_empty_password_up / db_inspector_empty_password_users{component, environment, instance}

# 常用查询
count(db_inspector_risk_finding == 1)
sum by (instance) (db_inspector_risk_finding == 1)
sort_desc(db_inspector_redis_slowlog_duration_us{instance="..."})
sort_desc(sum by (instance, client_ip) (db_inspector_redis_slowlog_duration_us))  # 按客户端 IP 聚合
topk(10, db_inspector_redis_bigkey_bytes)
db_inspector_empty_password_users > 0
```promql

四个 job group 相互独立，PUT 快照替换语义，`PROMETHEUS_PUSH_TIMEOUT=2s` 失败仅告警。

---

## 13. 辅助脚本（scripts/）

| 脚本 | 用途 |
|---|---|
| `seed_dev_mysql.py` | 从 `inspect_data/raw/dev-mysql-6253.json` 真实快照按天回填多天历史（演示/联调用；测试环境造数见记忆 test-env-business-report-seeding：报告空多半是 environment 非 production 拦截短名解析） |
| `backfill_fingerprints.py` | 给 seed 后无 DIGEST 的 slow_queries/slow_queries_max/full_scan_queries findings 按 `detail.sql` 回填 cw_digest 指纹（error_queries 等无 SQL 类保持 name 兜底） |
| `backfill_fingerprint_hex.py` | 指纹统一 32-hex 编码回填 |
| `demo_governance_summary.py` | 本地构造样本跑 `gen_leader_report.governance_summary()`，演示有数据时的一句话汇总 |
| `monitor_empty_password.py` | 空密码监控 CLI（`--interval/--once -v/--types`） |

> 注意（记忆 fingerprint-no-backfill）：**历史 93% 空指纹不回填也不 name 兜底**，查询侧统一 `fingerprint <> ''` 直接过滤。

---

## 14. 测试（tests/）

29 个 pytest 文件，覆盖：

- 存储与迁移：test_db / test_config / test_models / test_middleware / test_bridge
- 巡检编排：test_collector / test_registry / test_scheduler / test_alerter / test_binlog_retention / test_index_checks / test_table_cache_churn
- AWS 链路：test_aws_auth / test_aws_target / test_aws_logs / test_aws_secrets
- 慢查询与指标：test_slow_query_metrics / test_slowlog_report / test_keep_p0_p1_slow_query（P0/P1 保留口径）
- Redis：test_redis_key_analysis / test_redis_report_views
- 报告：test_report_snapshot
- 其他：test_api / test_auth / test_prometheus_push / test_empty_password_monitor / test_elasticsearch_knn

```bash
pytest tests/ -q          # 本地跑全量
```bash

---

## 15. 部署与构建

### 15.1 build.sh

```bash
./build.sh amd64 --push
# 1. docker buildx --platform linux/amd64 构建后端镜像
# 2. 前端：宿主机 npm install && npm run build（macOS Docker DNS 兼容）
# 3. buildx 构建前端镜像（nginx:alpine + dist + nginx.conf 模板）
# 4. 校验两个镜像存在
# 5. --push 时导出 dist/db-inspector-{backend,frontend}-amd64.tar.gz
```bash

### 15.2 Dockerfile 关键点

后端镜像**必须**把 `inspect_data/p0_mapping.json` 拷成 `inspector/data/p0_mapping.json`（镜像内 vendored seed；`ownership.find_seed_path` 优先仓库根 `inspect_data/`，回退包内副本）。CMD 用 `sh -c exec` 以便 `${BACKEND_PORT}` 展开且 PID 1 正确转发信号。

### 15.3 docker-compose.yaml

- backend：`./data:/app/data`（SQLite + 状态文件 + 报告输出）、`alert_rules.yaml` 与 `config.yaml` 只读挂载、`env_file: .env`、`TZ=Asia/Shanghai`。
- frontend：`${FRONTEND_PORT:-80}:80`，依赖 backend，nginx 模板渲染 `${BACKEND_PORT}`。
- 自定义网络 `<内网子网>/24`。
- 离线部署：注释 build 段直接用 `image:`；升级 = `docker load` 新镜像 → `docker compose up -d`。

### 15.4 本地开发

```bash
python3 -m venv .venv && source .venv/bin/activate
pip install -r requirements.txt
cd frontend && npm install && npm run build && cd ..
python3 run.py serve --dev      # API :8000 + Vite HMR :5173
```bash

---

## 16. 配置参考

### 16.1 .env（全量变量，见 .env.example）

| 组 | 变量 | 默认 | 说明 |
|---|---|---|---|
| 存储 | `DB_TYPE/DB_HOST/DB_PORT/DB_NAME/DB_USER/DB_PASSWORD` | sqlite | MySQL/PG 需提前建库 |
| | `DB_RETENTION_DAYS` | 90 | check_results/scheduler_events 保留 |
| | `PASSWORD_FETCH_METHOD` + `AWS_SECRET_ID/AWS_REGION/AWS_KMS_KEY_ID` | 空 | aws_sm 时从 Secrets Manager 拉存储库凭证 |
| AWS | `AUTH_MODE` | prod | prod=AssumeRole / local=SSO |
| | `AWS_DEFAULT_REGION` | ap-northeast-1 | |
| | `CROSS_ACCOUNT_ROLE_NAME/_PATH/_EXTERNAL_ID/_CONFIG_PATH` | <cross-account-role-name> / <role-path> | 优先级 .env > portals.yaml > 默认 |
| 服务 | `BACKEND_PORT/FRONTEND_PORT` | 8000/80 | |
| 认证 | `ENABLE_OIDC` + `OIDC_WELLKNOWN_URL/_CLIENT_ID/_CLIENT_SECRET/_CALLBACK_URL/_RP_SCOPES/_RP_SIGN_ALGO/_VERIFY_SSL` | false | 未配置完全不启用 |
| | `SECRET_KEY` | — | OIDC/密码登录启用时必填（签名 cookie） |
| | `INITIAL_ADMIN_PASSWORD` | 空 | 首次密码登录自动建 admin，之后 bcrypt 入库，可移除 |
| | `OIDC_SECURE_COOKIE` | 自动 | 显式覆盖 secure cookie |
| 告警 | `DINGTALK_WEBHOOK/SLACK_WEBHOOK` | — | Alerter 渠道 |
| Prometheus | `PROMETHEUS_PUSHGATEWAY_URL` | 空=禁用 | 本地 <LOCAL_PUSHGATEWAY>:8080 / 生产 <PROD_PUSHGATEWAY>:8080 |
| | `PROMETHEUS_JOB_NAME/_SLOWLOG_JOB_NAME/_REDIS_KEY_JOB_NAME/_EMPTY_PWD_JOB_NAME` | db_inspector / db_inspector_redis_slowlog / db_inspector_redis_key / db_inspector_empty_password | 四个独立 job group |
| | `PROMETHEUS_RISK_STATE_DIR/_PUSH_TIMEOUT` | `<repo>/data` / 2s | 状态文件 + 超时 |
| 调度 | `SCHEDULER_ENABLED` | 启用 | false 整体不启动 |
| | `REDIS_SCAN_TIMEOUT_SECONDS/_SLOWLOG_TIMEOUT_SECONDS` | 1200/120 | 扫描熔断 |
| | `REDIS_SLOWLOG_ALLOW_OVERLAP` | 否 | 上一轮没扫完是否允许重叠 |
| | `REDIS_KEY_ANALYSIS_MAX_WORKERS/_STAGGER_SECONDS` | 4/5 | Key 分析分批并发与错峰 |
| | `REDIS_KEY_ANALYSIS_SAMPLES_SPILL_THRESHOLD/_MAX_PREFIXES/_MAX_PREFIX_OUTPUT` | 16MB/100000/500 | 扫描内存防护 |
| 其他 | `REPORT_REPEAT_WINDOW_DAYS` | 30 | repeat_days 统计窗口 |
| | `DB_POOL_MAX` | 8 | MySQL/PG 连接池 |
| | `CORS_ORIGINS` | :5173 | 开发跨域 |

### 16.2 config.yaml

`database:` 段（type/path/host/port/name/user，支持 `${VAR}`；密码永远走 env/Secrets Manager）+ 注释形式的 `cross_account:` 段。

### 16.3 alert_rules.yaml

内置 7 条规则：全组件 critical → log；MySQL/PG 复制延迟阈值 → dingtalk；Redis 内存 >90% → warning；ES 集群状态 / kNN critical → dingtalk。

---

## 17. 关键设计决策与业务口径

### 17.1 Fingerprint 编码（三处实现必须一致）

`checkers/base._encode_fingerprint` == `db._fp_encode` == 落库/推送口径：
- 已是 32-hex（SQL DIGEST / cw_digest）→ 原样保留；
- 其他明文实体标识（库名 / `db.tbl` / 索引名 / name 兜底）→ `md5(key)` 32-hex。
- finding 落库时 `f.fingerprint or _fp_encode(name)`；模块内 finding 同样编码。
- 历史 93% 空指纹行：不回填不兜底，查询统一 `fingerprint <> ''` 过滤。

### 17.2 severity_override（双向升降级）

- 只写 `finding_status.severity_override`，**绝不改 findings 原始 severity**（统计/治理口径不变）；
- `effective_severity = override or 原始`；critical 计数、Prometheus 推送、`include_escalated` 列表均按有效级别；
- 调整后 `repush_instance` 立即生效，无需等下轮巡检。

### 17.3 stress 环境屏蔽

`STRESS_ENV = "stress"`；`_exclude_env_clause(alias)` 生成 `environment IS NULL OR <> 'stress'`（老数据 NULL 当正常实例）。**只屏蔽统计口径**（dashboard/governance/findings/overview），实例管理页仍可查。`get_filter_options` 的环境下拉与统计侧同源。

### 17.4 慢查询画像分档

总耗时高 ≠ 瓶颈。二维四档（avg_time_sec × avg_rows）：`bottleneck_scan / bottleneck_wait / high_freq_scan / fyi` + `max_bottleneck`（`gen_unified_report._sql_bottleneck_summary`）。`slow_queries`（总耗时 Top）与 `slow_queries_max`（单条耗时 Top）是**两类独立 Top**；报告读 CW 缓存优先，无 CW（自建）回退直连 ps findings。

### 17.5 实例名与短名

- 实例 `name` 必须匹配 `^[a-zA-Z0-9_-]+$`（防路径穿越）；
- p0_mapping.json 短名 → 实例长名解析（`_TYPE_ALIAS` + `-redis/-valkey` 尾缀剥离）；
- AWS 实例名带账号前缀（如 `<账号前缀>-`），`rds_identifier` 应填真实集群名（见记忆 aws-cw-target-naming-502-diagnosis：502 的双根因是命名对不上 + describe 异常被吞）。

### 17.6 报告数据新鲜度

- 巡检落库 → `invalidate_business_report_cache()` → 下一轮报表反映最新数据（TTL 60s 兜底）；
- 报告信息缺失先查 raw 缓存（`inspect_data/raw/*.json`）是否旧数据；**SQL 截断是 RDS history_long 限制，非 bug**（记忆 unified-report-renderers-and-cache）。

### 17.7 并发与防重入（多层）

1. API 层 `_CheckRateLimiter`（冷却 30~300s）；
2. 进程层 `_running_checks`（409 already running）；
3. scheduler 层 detached 线程 + join timeout（放弃线程不 kill，per-instance 守卫拦重入）；
4. redis 慢查询整轮 `_redis_slowlog_round_active` 全局锁；
5. 报告快照 `_refresh_lock`（手动 vs 定时互斥）；
6. report_business 单飞锁 + TTL 缓存。

### 17.8 SQLite 兼容性

所有聚合 SQL 用 MySQL 风格书写（`LEFT(timestamp,10)`），sqlite 侧注册 `LEFT` UDF；日期函数按方言三分支（`DATE('now','-Nd')` / `DATE_SUB` / `CURRENT_DATE - INTERVAL`）。

---

## 18. 从零重建的操作顺序（落地手册）

> 按里程碑 M0→M6 推进。每个阶段给出：**前置 → 产出物 → 关键契约 → 验收命令**。任一验收不过不要进入下一阶段。单人全栈按此顺序约 3~4 周可达 M5（checkers 是工作量大头，可按需裁剪组件范围）。

### M0 — 骨架跑通（半天）

**产出物**：`requirements.txt`、`config.yaml`、`.env.example`、`run.py`（check/serve/migrate-db 三子命令先写 serve 骨架）。

```bash
mkdir db-inspector && cd db-inspector
git init
python3 -m venv .venv && source .venv/bin/activate
pip install -r requirements.txt
cp .env.example .env        # 先全部留默认（DB_TYPE=sqlite）
```

**验收**：`python -c "import fastapi, apscheduler, pymysql, redis, httpx, itsdangerous, bcrypt, boto3"` 无 ImportError。

### M1 — 存储 + 模型 + 注册表（2~3 天）

**产出顺序（有依赖，不能乱）**：

1. `inspector/models.py` — 按 §5 逐字段抄，一个不多一个不少（`Finding.fingerprint` 默认 `""`，`CheckMetric.internal`，`Instance.environment/account/source` 这三个过滤列必须有）。
2. `inspector/registry.py` — 两个 dict + 4 个装饰器/查询函数，20 行。
3. `inspector/config.py` — `load_instances/load_alert_rules`。
4. `inspector/db.py` 分四步写，**每步跑一次验收**：
   a. `load_db_config` + `_connect/_connect_sqlite` + `_adapt_sql/_exec/_query/_query_row`；
   b. 三方言 DDL（§6.1 的 16 张表）+ `init_db()`；
   c. `_migrate()` 增量链（§6.2，先把 redis_slowlog 唯一键直接建成 `(instance_name, node, command_prefix)`，迁移函数仍然写上——老库修复逻辑要保留）；
   d. 查询函数按 §6.3 清单逐个补，**每个函数单测随写随跑**。

**关键契约（写错后面全部返工）**：

```python
# inspector/db.py 顶部，与 checkers/base.py 逐字一致
_FP_HEX_RE = re.compile(r"^[0-9a-f]{32}$")
def _fp_encode(key: str) -> str:      # 32-hex 原样；否则 md5(key)
# sqlite 连接必须注册：
conn.create_function("LEFT", 2, lambda s, n: None if s is None else s[:int(n)])
# 落库口径（save_check_result 内）：
fp = f.fingerprint or _fp_encode(f.name)
# 统计口径（所有查询函数）：
_exclude_env_clause(alias)  # environment IS NULL OR <> 'stress'
```

**验收**：

```bash
python -c "
from inspector.db import load_db_config, init_db
load_db_config('config.yaml'); init_db(); print('schema ok')"
python -m pytest tests/test_db.py tests/test_models.py tests/test_config.py -q
```

### M2 — 插件框架 + 首个 checker（3~5 天）

**产出物**：`checkers/base.py`（完整 §8.1，含 `_encode_fingerprint`）、`analyzers/base.py`、`checkers/__init__.py` + `analyzers/__init__.py`（自动注册）、`inspector/collector.py`、**一个真实 checker**（建议先做 redis.py 或 mysql.py 的 3~5 个检查项打通全链路，其余检查项后补）。

**关键契约**：

```python
# collector._build_checker_kwargs: report=False 必传（抑制 CLI 打印）
# collector._run_check_internal 的四条短路路径一个不能少：
#   no_checker → connection_failed → no_baseline(baseline 型) → check_error(永不抛)
# BaseChecker.add_finding(key=...) 的 key 才产生 fingerprint；不传则落库 md5(name)
```

**验收**：

```bash
python3 run.py check --instance <测试实例> -o json   # 能跑出 CheckResult
python -m pytest tests/test_collector.py tests/test_registry.py -q
# 注册数（按当前实现应为 14）：
python -c "import checkers; from inspector.registry import list_components; print(len(list_components()))"
```

### M3 — Web + 调度 + 告警（3~4 天）

**产出物与顺序**：`inspector/app.py`（`_CheckRateLimiter` + lifespan 七步）→ `routes/users.py`（先写 `_require_admin`，其他路由都 import 它）→ `routes/auth.py` + `auth.py` + `middleware.py` + `audit.py` → `routes/api.py`（按 §7.22 分组实现，实例 CRUD/巡检触发/checks 历史先行，报告与 Redis 域先返回 503 占位）→ `scheduler.py`（实例级 job + 8 全局任务，此时全局任务先注册成「只打日志」的桩，M5 再填真实现）→ `alerter.py` + `alert_rules.yaml`。

**验收**：

```bash
python3 run.py serve --port 8000 &
curl -s localhost:8000/api/health                     # {"status":"ok"}
curl -s -X POST localhost:8000/api/instances -H 'Content-Type: application/json' \
  -d '{"name":"test-redis","type":"redis","host":"127.0.0.1","port":6379}'
curl -s -X POST localhost:8000/api/instances/test-redis/check   # {"status":"running"...}
sleep 5 && curl -s localhost:8000/api/checks | head -c 300     # 有结果行
curl -s -X POST localhost:8000/api/instances/test-redis/check  # 429（60s 冷却生效）
python -m pytest tests/test_api.py tests/test_scheduler.py tests/test_alerter.py \
  tests/test_auth.py tests/test_middleware.py -q
```

### M4 — Redis 独立链路 + Prometheus（3 天）

**产出物**：`prometheus_push.py` → `redis_scan.py`（§7.10 五类结果 + 三连接模式 + SpooledTemporaryFile 溢出 + MAX_PREFIXES 上限 + error/partial 落库）→ api.py 的 Redis 域路由与 batch-enable → scheduler 的三个 redis 任务换成真实现。

**验收**（起一个 Pushgateway）：

```bash
docker run -d -p 9091:80 prom/pushgateway
PROMETHEUS_PUSHGATEWAY_URL=http://localhost:9091 python3 run.py serve &
# 触发慢查询扫描后：
curl -s localhost:9091/metrics | grep db_inspector_redis   # 出现 slowlog/bigkey 序列
# 再触发一轮巡检：
curl -s localhost:9091/metrics | grep db_inspector_risk_finding
python -m pytest tests/test_redis_key_analysis.py tests/test_prometheus_push.py \
  tests/test_redis_report_views.py -q
```

### M5 — AWS 链路 + checkers 全量（并行推进，1~2 周）

**AWS 产出顺序**：`aws_secrets.py`（无外部依赖）→ `aws_auth.py`（两模式 + CLI，先 `selfcheck` 跑通）→ `aws_target.py`（三级匹配 + preflight CLI）→ `aws_logs.py`/`aws_latency.py`（按天 UPSERT）→ `sql_normalize.py` 桥接 → `table_cache_churn.py`/`risk_review.py`/`empty_password_monitor.py`。

```bash
# 每步验收（账号 ID 与角色按 docs/iam-setup-cross-account-role.md 部署）：
python -m inspector.aws_auth config
python -m inspector.aws_auth selfcheck <account_id>            # local 模式
python -m inspector.aws_target preflight <instance_name>      # 日志组校验
# 生产容器内验证 CW 预取：
curl -s -X POST 'localhost:8000/api/instances/<name>/collect-test?hours=1'   # 同步返回 events/top_sql
python -m pytest tests/test_aws_auth.py tests/test_aws_target.py \
  tests/test_aws_logs.py tests/test_aws_secrets.py -q
```

**checkers 全量**：按 §8.2 清单逐组件补齐（mysql 40 / es 29 / pg / mongodb / kafka / zk / 其余）。每个 checker 完成标准：`run.py check --instance <该类型测试实例>` 出完整 modules、`pytest tests/test_<相关>.py` 绿。**AWS RDS 真实慢查询明细上线前确认**：Parameter Group 打开 `events_statements_history_long` consumer（不开则 slow_queries_detail 恒为空，这是环境限制不是 bug）。

### M6 — 报告 + 前端 + 部署（3~4 天）

**报告产出顺序**：`report.py` → `reportlib/` 5 模块（先 gen_report 基座，再 unified 的过滤管线，再 leader/business/p0_mapping）→ `ownership.py` + 准备 `inspect_data/p0_mapping.json` → `report_business.py`（sys.path 抢占 + 单飞缓存）→ `report_snapshot.py` → api.py 报告路由（**字面路径先于 `/{biz}` 注册**，否则 overview/summary/zip 会被吞）。

**报告验收**：

```bash
curl -s localhost:8000/api/business-reports | python3 -m json.tool | head   # 业务线索引 + risk_desc
curl -s localhost:8000/api/business-reports/overview | head -c 200          # 三层总览 HTML
curl -s -X POST localhost:8000/api/business-reports/refresh                 # 手动快照
curl -s -o /tmp/leader.zip localhost:8000/api/business-reports/zip && unzip -l /tmp/leader.zip
python scripts/demo_governance_summary.py                                   # 汇总口径本地演示
```

**业务线数据源注意**：p0_mapping.json 只是派生快照，**业务线/Leader 的权威源是飞书多维表**（wiki token 见 docs/P0-service-db.md 头部）；组织架构变更流程 = 改飞书表 → 重导出 docs/P0-service-db.md → 重生成 p0_mapping.json → `delete_seeded_ownership()` 后重启（seed 只 insert-if-absent，不删旧行）。当前口径为一档+二档合并后 34 条业务线。

**前端**：vite 脚手架 → `api/index.ts`（TS 接口与后端响应字段逐一对齐，这是前后端联调最贵的返工点，宁先多写）→ router + auth guard → stores → views/components → `nginx.conf`。验收：`npm run build` 零 TS 错误（package.json 的 build 已含 vue-tsc）；浏览器走通 登录→仪表盘→实例→巡检详情→风险状态变更→报告预览 全链路。

**部署**：

```bash
./build.sh amd64 --push          # 产物 dist/db-inspector-{backend,frontend}-amd64.tar.gz
scp dist/db-inspector-*.tar.gz user@server:/opt/db-inspector/
ssh server 'cd /opt/db-inspector && docker load < db-inspector-backend-amd64.tar.gz \
  && docker load < db-inspector-frontend-amd64.tar.gz && docker compose up -d'
```

Dockerfile 三处易错点：**必须** `COPY inspect_data/p0_mapping.json inspector/data/p0_mapping.json`（镜像内 ownership seed 来源）；CMD 用 `sh -c exec`（`${BACKEND_PORT}` 展开 + PID1 信号）；compose 挂载 `./data:/app/data`（SQLite、推送状态文件 risk_last_seen.json、报告输出都在这）。

**上线终验清单**（逐条 curl）：

```bash
curl -s <host>/api/health                                  # 200
curl -s <host>/api/components                              # 14 个 checker
curl -s <host>/api/stats/overview                          # 实例/critical/warning 计数非 0
curl -s <host>/api/findings?severity=critical | head -c 300 # 风险列表出数
curl -s <host>/api/business-reports/snapshots              # 快照日期非空（等 02:12 或手动 refresh）
curl -s <pushgateway>:9091/metrics | grep db_inspector     # 四类指标齐
```

### 回填与运维脚本（上线后）

```bash
# 存量数据迁移/回填按需执行：
python3 run.py migrate-db --source data/inspector.db          # sqlite → MySQL/PG
python scripts/backfill_fingerprints.py --dry-run             # 旧数据补 SQL 指纹（仅 slow_queries* 三类）
python scripts/seed_dev_mysql.py                              # 测试环境造数（报告空白排查见 §17）
nohup python scripts/monitor_empty_password.py &              # 空密码常驻监控（systemd/supervisor 托管）
```

> 造数后报告仍空的最常见原因：实例 `environment` 非 production，ownership seed 拦截短名解析（seed 只落生产实例）——把实例 environment 改成 production 即出数据。