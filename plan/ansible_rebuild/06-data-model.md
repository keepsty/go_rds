# 06 · 数据模型与迁移（完整 DDL + 迁移链 + 访问矩阵）

> 前置阅读：[01-architecture.md](01-architecture.md)
> 权威来源：`ansible_master/docs/schema.sql`（含全部迁移 ALTER）、`docs/migrations/*.sql`、`ops-pipeline/scripts/migrations/*.sql`。

---

## 1. 总览

**单 MySQL 实例 / 单库 `ansible_master`**，两 Go 服务共用：

- `ansible_master`：GORM owner。AutoMigrate + 手工迁移双轨。
- `ops-pipeline`：database/sql 只读写自己的 3 张表（lint_results / agent_status / approval）；**其余数据一律经 master HTTP API**。

Redis：master 的 InternalToken / <secrets-session-token-key> / <master-outbound-token-key>；pipeline 不用 Redis 做业务缓存（cmdb 标签缓存是进程内 10min）。
S3：文件（`ops-pipeline/files`）+ 日志（`ops-pipeline/execution-logs`）。

## 2. 表清单（9 张业务表 + 3 张 pipeline 表）

所有 master 业务表带 GORM `gorm.Model`（id BIGINT UNSIGNED AUTO_INCREMENT / created_at / updated_at / deleted_at DATETIME(3)，软删除）。例外：`task_progress`、`task_host_snapshot` 快照行、`ansible_execution_log`。

### 2.1 task（执行任务主表）

```sql
job_name VARCHAR(255) NOT NULL DEFAULT ''            -- 任务名称
hosts TEXT                                           -- 目标主机（逗号分隔）
file_name VARCHAR(255) NOT NULL DEFAULT ''          -- playbook/脚本名
duration VARCHAR(64) NOT NULL DEFAULT ''            -- 执行耗时（Round 后字符串）
status VARCHAR(32) NOT NULL DEFAULT ''              -- IN PROGRESS / FINISH / FAILED
fail_reason TEXT
job_describe TEXT                                    -- 任务描述（= BPMTicket）
playbook_exec_type TINYINT                           -- 1命令 2脚本 3模板 4旧文件 5K8s 6终止 7project playbook 8project role 9project file
max_fail_percentage INT
cmd_content TEXT
script_execution_header VARCHAR(255) NOT NULL DEFAULT ''  -- v1 脚本执行头 #!/bin/bash
script_execution_parameters TEXT                    -- v1 脚本参数 / v2 任务元数据(JSON: sourceBranch/commit/repoFingerprint/resolverCluster)
playbook_extra_vars TEXT                            -- extraVars JSON
dest VARCHAR(512) NOT NULL DEFAULT ''               -- 文件分发目标路径
target_servers TEXT                                 -- 目标服务器 JSON（v1/scheduled）
k8s_info TEXT                                        -- K8s 执行信息 JSON
playbook_id VARCHAR(64) NOT NULL DEFAULT ''         -- 20 位随机串，跨集群聚合键
creator VARCHAR(128) NOT NULL DEFAULT ''
version VARCHAR(64) NOT NULL DEFAULT ''            -- ''=v1 / 'ops-pipeline-v2'=新平台
-- 索引: idx_task_status / idx_task_creator / idx_task_version /
--        idx_task_playbook_exec_type / idx_task_playbook_id / idx_task_deleted_at
```

常用查询：`GetTaskByQuery()`（分页+多条件）、`ScriptOrPlaybookIsRunning()`、`GetTaskByPlaybookId()`、`GetProjectTasksInProgress()`（status='IN PROGRESS' AND version=v2）。

### 2.2 task_result（每主机/每集群结果）

```sql
task_id BIGINT UNSIGNED NOT NULL DEFAULT 0
task_name VARCHAR(255);  host VARCHAR(64)           -- v2: 每集群首 IP 占位行 → 归档后展开 per-host
action VARCHAR(64);  ansible_job_id VARCHAR(64)     -- agent 异步 jobId（唯一）
changed TINYINT(1) DEFAULT 0;  msg TEXT;  ansible_facts TEXT
stdout LONGTEXT;  stderr LONGTEXT                    -- s3 模式下 stdout=摘要(truncate 65535)、stderr=短摘要(2048)
module_stderr/stdout LONGTEXT;  cmd TEXT
failed TINYINT(1) DEFAULT 0;  finished TINYINT DEFAULT 0;  failed_when_result TINYINT(1) DEFAULT 0
skipped TINYINT(1) DEFAULT 0;  skip_reason VARCHAR(512);  unreachable TINYINT(1) DEFAULT 0
ansible_key VARCHAR(255)                              -- cluster 缓存 key（version::provider-user-region-vpc）
cluster_name VARCHAR(128) DEFAULT ''                 -- 展示/统计用
-- 索引: idx_task_result_task_id / ansible_job_id / finished / cluster_name
```

**v2 生命周期**：创建时 1 行占位（Stdout="queued: preparing project execution"）→ ProjectExec 回填 ansible_job_id → 收敛轮询 ClaimTaskResultFinalization → buildProjectHostResults 展开 per-host 行（persistProjectHostResults 用 seedID 原位更新 + 新增）。

### 2.3 task_host_snapshot（执行时 CMDB 快照，迁移 20260812）

每 (task_id, host_ip) 一行（UNIQUE uk_task_host_snapshot_task_host）。字段 21 列：instance_id/instance_name/host_name/provider/user_id/region/vpc_id/env/cluster_name（CMDB 侧）/execution_cluster_name/service_name/component/application/managed_by/business_line/status/source。
`source` ∈ `cmdb`（exec 时前端/pipeline 补全）/ `inventory`（无 CMDB 数据兜底）/ `backfill`（回填，未解析只留 IP，env 留空）。

### 2.4 task_progress（迁移 20260722，无 gorm.Model）

```sql
PRIMARY KEY task_id;  phase VARCHAR(32);  mode VARCHAR(32) DEFAULT 'indeterminate'
percent INT;  total_hosts/completed_hosts/success_hosts/failed_hosts/unreachable_hosts INT
current_task VARCHAR(512);  completed_units/total_units INT;  updated_at DATETIME(3)
-- 每任务一行，UpsertTaskProgress 全字段 upsert（agent job.Progress 透传）
```

### 2.5 task_collection

user VARCHAR(128) + task_id，UNIQUE uk_user_task (user, task_id)。**物理删除**（Unscoped().Delete()）。

### 2.6 scheduled_task

name/description/query_uri VARCHAR(512)（服务树 URI，执行前 getInternalToken + GetServiceTreeList 解析 TargetServers）/request_body TEXT（PlaybookExecParam JSON）/scheduled_time VARCHAR(64)（cron 含秒）/status TINYINT(1) 1启用/creator/updater。

### 2.7 cluster（迁移 20260730/20260804 + version 迁移）

```sql
name VARCHAR(128);  auto_scaling_group_arn VARCHAR(512);  provider VARCHAR(32)   -- awscloud/idc
remote_user VARCHAR(64) DEFAULT ''                   -- SSH 用户；空时执行兜底 aliyun→root 其他→ec2-user
user_id VARCHAR(64);  region VARCHAR(32);  vpc_id VARCHAR(64)   -- GetKey() = provider-user_id-region-vpc_id
description TEXT;  addr VARCHAR(256);  token VARCHAR(512)       -- agent API 地址 + X-Token
k8s_cluster_names TEXT                                -- 逗号分隔（缓存按 Split(",") 匹配）
private_keys TEXT                                     -- JSON 数组 [{privateKeyName, password(密钥引用)}]
cidrs TEXT                                            -- JSON 数组 ["10.0.0.0/16",...]（路由网段）
project_branch VARCHAR(255) NULL                     -- 该 agent 期望检出的 infra 分支（源一致性协议要求多集群一致）
version VARCHAR(64) NOT NULL DEFAULT 'v1'              -- 'ops-pipeline-v2'=新平台；空/其他=Legacy
creator/updater VARCHAR(128)
-- UNIQUE uk_cluster_version_provider_user_region_vpc (version, provider, user_id, region, vpc_id)
-- 索引 idx_cluster_version / idx_cluster_version_project_branch / idx_cluster_name
```

### 2.8 ansible_execution_log（迁移 20260810）

```sql
task_id BIGINT UNSIGNED;  ansible_job_id VARCHAR(64)  -- UNIQUE（每 agent job 一行）
ansible_key VARCHAR(255);  cluster_name VARCHAR(255)
bucket VARCHAR(255);  object_key VARCHAR(1024);  s3_uri VARCHAR(1200)
log_status VARCHAR(32) DEFAULT 'LOCAL'                 -- LOCAL → RETRYING(next_retry_at) → READY(archived_at) → ack(agent_archived_at)
raw_size/object_size BIGINT;  sha256 VARCHAR(64);  etag VARCHAR(255)
retry_count INT;  last_error TEXT;  next_retry_at DATETIME(3)
archived_at DATETIME(3);  agent_archived_at DATETIME(3)
-- 索引: idx_ansible_execution_log_status_retry(log_status, next_retry_at) / task_id
```

对象键 `<logPrefix>/YYYY/MM/DD/task-<taskID>/<ansibleJobId>.log`（logPrefix 默认 `ops-pipeline/execution-logs`，UTC 日期）。

### 2.9 middleware_change_history

change_type/create_parameters TEXT(JSON)/cluster_name/playbook_task_id BIGINT UNSIGNED/changed_by。`POST /middleware/exec` 写入（createTopic/deleteTopic/rollingChangeKfkEc2…）。

### 2.10 lint_results（ops-pipeline 写，002 迁移后口径）

```sql
commit_hash VARCHAR(64) PRIMARY KEY
pr_id INT NOT NULL DEFAULT 0;  from_ref VARCHAR(255) DEFAULT '';  target_ref VARCHAR(255) DEFAULT ''
status VARCHAR(32) NOT NULL DEFAULT 'INPROGRESS'      -- INPROGRESS/SUCCESSFUL/FAILED（status 值集）
issues MEDIUMTEXT NOT NULL                            -- 结构化 issue JSON
error_count INT;  warning_count INT
started_at/finished_at BIGINT;  duration_ms BIGINT
log_tail TEXT
INDEX idx_lint_pr_id (pr_id)
-- 001 版每 commit 一条 → 002 版"每 PR+commit+目标分支一条"（同 SHA 的 sit/prod lint 不互相覆盖）
```

### 2.11 agent_status / approval（ops-pipeline 写）

agent 健康状态缓存（env → current_commit/last_sync_at…）与审批记录表（store/agent_status_store.go、approval_store.go）。

## 3. 迁移链（跨仓库全局执行顺序）

**全新环境按序执行**（每条幂等性以 IF NOT EXISTS / ADD COLUMN 幂等为准）：

```sql
-- ① ansible_master/docs/schema.sql            基线 8 表 + 全部 ALTER（cidrs/version/remote_user/task.version/
--                                            task_result.cluster_name/uk_cluster_*）
-- ② ansible_master/docs/migrations/20260722_task_progress.sql
-- ③ ansible_master/docs/migrations/20260730_cluster_remote_user.sql
-- ④ ansible_master/docs/migrations/20260804_cluster_project_branch.sql
-- ⑤ ansible_master/docs/migrations/20260810_ansible_execution_log.sql     -- 只建新表，不动旧 execution_log
-- ⑥ ansible_master/docs/migrations/20260812_task_host_snapshot.sql
-- ⑦ ops-pipeline/scripts/migrations/001_lint_results.sql
-- ⑧ ops-pipeline/scripts/migrations/002_lint_results_per_pr.sql          -- 必须 ⑦ 之后
```

**带迁移的发布顺序**（docs/task-host-snapshot-backfill.md 官方口径）：

```
迁移 20260812 → 部署 ansible_master → 部署 ops-pipeline → 部署 ops-pipeline-web
（迁移先行的原因：新执行原子创建 task + result + host_snapshot 三表联写）
```

**backfill**（上线后，幂等，循环到 0）：

```bash
curl -X POST -H "Authorization: Bearer ${OPS_PIPELINE_TOKEN}" \
  "${OPS_PIPELINE_URL}/api/v1/ansible/tasks/host-snapshots/backfill?limit=200"
# 处理 ops-pipeline-v2 无快照任务；每批 ≤200 IP 查 CMDB；
# 未解析主机保留 IP + source=backfill，环境留空不猜
```

## 4. 职责与访问矩阵（红线）

| 表 | 写 | 读 | 访问方式 |
|----|----|----|---------|
| task / task_result / task_progress / task_host_snapshot | ansible_master | master；pipeline **经 API** | GORM |
| cluster / scheduled_task / task_collection / middleware_change_history / ansible_execution_log | ansible_master | 同上 | GORM |
| lint_results / agent_status / approval | ops-pipeline | ops-pipeline | database/sql |

红线：pipeline 不直连 master 业务表；DB 账号按此矩阵最小授权（pipeline 账号只有 lint 三表 DML）。

## 5. 非 SQL 存储的语义表

| 存储 | key/前缀 | 语义 |
|------|---------|------|
| Redis | `<secrets-session-token-key>` | AWS SMS 会话 token（部署环境写入；master 启动读取后建 secrets client） |
| | `<master-outbound-token-key>` | master→他服务自身 token，3605s 轮换 |
| | `<access-token-prefix>:<hmac>` | 外部调用 token key，值固定 `<token-fixed-value>`，TTL 3610s，1802s 轮换 |
| | `<access-token-pointer-key>` | 上述 token 的指针 key（GET /internal/token 返回它） |
| | `<ops-internal-token-prefix>*` | ops 平台内部 token（scheduled_task 的 getInternalToken 扫描用） |
| S3 | `ops-pipeline/files` | 分发文件（≤1 GiB，16 MiB multipart） |
| | `ops-pipeline/execution-logs` | 日志归档（≤20 GiB/任务；加密+Versioning；Lifecycle≥审计期） |
| Agent 本地 | `.log` | 运行中日志源；归档 ack 后保留 ≥24h，未 ack 不按 TTL 删 |

## 6. 重建步骤（数据层）

1. 建 MySQL 实例 + `ansible_master` 库；执行 §3 全链迁移；用 `docs/schema.sql` 核对最终结构。
2. 两个 DB 账号最小授权（§4 矩阵）。
3. Redis 建实例；确认 `<secrets-session-token-key>` 的写入方（部署环境）存在——master 启动硬依赖。
4. S3 bucket：加密 + Versioning + Lifecycle（文件/日志前缀分别评估）；IAM 见 [08-deployment.md](08-deployment.md) §5。
5. 按 §3 尾部顺序部署三服务，执行 backfill 循环。