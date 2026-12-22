# 07 · 服务间契约（接线图与字段全集）

> 前置阅读：[01-architecture.md](01-architecture.md)
> 本文汇总 4 仓库之间 + 它们对外的全部接口契约。字段级以各仓库文档为准，这里是重建时的完整对照表。

---

## §1. 契约总图

```text
[A] Bearer JWT          [B] InternalToken（经 ops-gateway）      [F] X-Token
浏览器 ──────────────► ops-pipeline ──────────────────► ansible_master
                          │  [C] X-Token（env/branch 寻址）           │
                          ├────────────► ansible-agent ×3 ◄──────────┤  [F]
                          │  [D] Bitbucket REST + Webhook       [G] CMDB / ASG / S3 / MySQL / Redis
                          └────────────► CMDB（同 ops-gateway 凭据）
```

## §2. 认证与传递头（全部头名精确值）

### §2.1 A：浏览器 → ops-pipeline

`Authorization: Bearer <JWT>`；JWT = HS256(auth.jwt.secret)，ttl 14400s，Claims{email, username}。
例外路径：`/ping`、`/auth/authorize|callback|logout`、`/webhook/bitbucket`；auth.enabled=false 全跳过。

### §2.2 B：ops-pipeline → ansible_master

- 头名 **`InternalToken`**（Swagger 写 `X-Internal-Token` 是**错的**；`common.HeaderInternalTokenKey`）。
- 值 = Redis **key**；放行条件 `GET key == "<token-fixed-value>"`。
- token 获取：`GET {master}/internal/token` → `<access-token-pointer-key>` 指针 key 的值（`<access-token-prefix>:<hmac>`）。
- 其余传递头（建议）：`X-Email`（creator 缺省）、`X-Username`、`X-Caller`、`X-Trace` / `X-Trace-Id`。
- master 侧放行例外：`/ping`、`/metrics`、`/internal/token`、`/debug*`、env=dev。
- 非 dev 缺 token → HTTP 403 body `"token认证失败"`。

### §2.3 C/F：→ ansible-agent

`X-Token: <token>`（pipeline 从 `agents[].token`；master 从 cluster 表 `token`，`WithToken` 解密会话）。
agent envelope：`{code, msg, traceId, data}`。

### §2.4 Trace

| 边界 | 头 |
|------|-----|
| 浏览器 → pipeline | `X-Trace-Id`（pipeline Context 生成/透传，回写响应头） |
| pipeline → master | `X-Trace` + `X-Trace-Id` 双发（master 只认 `X-Trace`） |
| master → agent | `X-Trace`（`common.HeaderTraceKey`） |

## §3. ops-pipeline → ansible_master（经 ops-gateway）

base：`{ops.addr}`（如 `https://<ops-gateway-domain>/ops-gateway/v1`）+ master 前缀 `/ansible-master/`。
超时：默认 10 分钟；上传 30 分钟（独立 resty 实例）。

### §3.1 执行链路

| pipeline 方法 | master 路径 | 说明 |
|--------------|-------------|------|
| Exec | `POST /ansible-master/api/v2/ansible/project/exec` | §3.2 请求体；返回 {taskId, playbookId, projectBranch, commitHash} |
| GetTasks / GetTask / GetTaskByPlaybookID | `GET /api/v2/ansible/task/list|/:id`、`/result/playbook/:playbookId` | v2 过滤 version |
| GetTaskEnvironments | `GET /api/v2/ansible/task/environments` | 快照 env 去重 |
| UpsertTaskHostSnapshots | `PUT /api/v2/ansible/task/:id/host-snapshots` | 补写 |
| GetTaskLog(id, offset) | `GET /api/v2/ansible/task/:id/log?offset&limit` | §3.4 游标响应 |
| OpenTaskLogDownload(id) | `GET /api/v2/ansible/task/:id/log/download` | 流式下载 |
| SyncProjectClusters | `POST /api/v2/ansible/project/sync` | 全 v2 agent git pull；{total, success, failed} |

### §3.2 ExecRequest 字段全集（pipeline types.go → master ProjectExecParam）

```jsonc
{
  "jobName": "", "bpmTicket": "",          // job_describe 列
  "execType": "playbook|role|file",        // → playbook_exec_type 7/8/9
  "executionMode": "|cluster_sequential",  // sequential 时 forks=1（集群间串行）
  "fileSource": "upload",                   // file 类型仅支持 s3 上传文件
  "fileName": "", "fileKey": "",            // fileKey=UploadFile 返回（S3 key）
  "target": "",                             // playbook/role 名或目标文件名
  "outputFormat": "",
  "inventory": ["10.0.0.1", ...],           // IP 列表（路由+执行目标）
  "extraVars": {"k": "v"},
  "forks": 0, "verbose": false, "maxFailPercent": 0,
  "destPath": "", "fileMode": "", "fileOwner": "", "fileGroup": "",
  "creator": "",                             // 缺省取 X-Email → userEmail(JWT)
  "hostSnapshots": [/* TaskHostSnapshot 21 字段，见 06 §2.3 */]
}
```

**集群注入**（master 侧，调用方不可控）：`extraVars["ansible_user"] = cluster.remote_user`（空则 provider 兜底 aliyun→root/其他→ec2-user）；`extraVars` 注入 maxFailPercent。

### §3.3 集群 / 文件 / 统计

`GET/POST/PUT/DELETE /ansible-master/api/v2/ansible/cluster*`（字段 = 06 §2.7 表）；`POST /api/v2/ansible/files/upload`（multipart 流式 ≤1 GiB+1 MiB，头 X-Upload-Id/X-Trace-Id，返回 ProjectFileItem{fileName, fileKey, s3Uri, size, etag, uploadId}）；`GET /api/v2/ansible/files`；`GET /api/v2/ansible/stats`；`GET /api/v2/ansible/catalog`（agent 项目树 + playbook 注释头 meta）。

### §3.4 日志游标响应（ExecutionLogChunk，03 §9）

```jsonc
{ "chunk": "...", "offset": 0, "nextOffset": 65536, "totalSize": 0, "done": false,
  "source": "agent|s3|mysql", "logStatus": "LOCAL|RETRYING|READY|LEGACY",
  "s3Uri": "", "objectKey": "", "sha256": "", "archivedAt": null, "downloadUrl": "" }
```

前端协议：`cursor = data.nextOffset`；停止 = 任务终态 或 (done && logStatus ∈ {READY, LEGACY})；单次默认 64 KiB，UTF-8 边界安全截断。

## §4. → ansible-agent（master 的 ansible_agent_call + pipeline 的 client/agent 双实现）

### §4.1 master → agent（执行面，8 端点）

| 端点 | 方法 | 请求要点 | 成功判定 |
|------|------|---------|---------|
| `/api/v1/playbook/exec` | POST | v1 PlaybookRunInput | HTTP 200 |
| `/api/v1/hosts/check` | POST | HostsCheckInput | HTTP 200 |
| `/api/v1/project/exec` | POST | AgentProjectExecInput（§4.2） | code==0 且 data.jobId!="" |
| `/api/v1/project/source/prepare` | POST | {sourceBranch, requestedCommit?} + X-Trace | data.fresh && checkoutReady && resolvedCommit!="" |
| `/api/v1/project/sync` | POST | — | data!=null |
| `/api/v1/project/file` | POST | multipart 流式 {fileName 字段, file part} | code==0，data.{fileName, localPath} |
| `/api/v1/project/job/{jobId}` | GET | — | data.job{status RUNNING/SUCCESS/FAILED, stats, progress, error, source} |
| `/api/v1/project/job/{jobId}/log?offset&limit` | GET | 字节游标 | data{chunk, offset, nextOffset, totalSize, done, status} |
| ArchiveProjectJob | POST | 归档确认 | agent 保留日志 ≥24h 后可清 |

AgentProjectJobSource（源校验消费）：`{configuredBranch, sourceBranch, requestedCommit, resolvedCommit, fetchedAt, fresh, repoFingerprint, target}`。

### §4.2 AgentProjectExecInput 关键字段（master → agent exec）

```jsonc
{ "execType": "playbook|role", "executionMode": "|cluster_sequential", "target": "",
  "fileSource": "", "fileName": "", "localPath": "", "outputFormat": "",
  "inventory": [], "extraVars": {}, "privateKeys": [{"privateKeyName":"","password":""}],
  "forks": "", "verbose": false, "maxFailPercent": 0,
  "destPath": "", "fileMode": "", "fileOwner": "", "fileGroup": "",
  "sourceBranch": "", "requestedCommit": "" }
```

### §4.3 pipeline → agent（管理面，4 端点）

| 端点 | 方法 | 用途 |
|------|------|------|
| `/ping` | GET | 健康（返回耗时 ms 由 pipeline 计算） |
| `/api/v1/git/sync` | POST `{"force":bool}` | git pull；返回 {branch, commitHash, fetchedAt, fresh, …} |
| `/api/v1/playbook/run` | POST `{playbook, tags, limit, extraVars}` | agent 自滚动更新（deploy） |
| `/api/v1/info` | GET | 分支/最近 commit/执行状态 |

### §4.4 agent 配置块（agent 侧需要存在的契约）

```toml
[ansibleProject]
projectPath = "/opt/<content-repo>"
gitRepo = "ssh://git@<internal-vcs-domain>/ops/<content-repo>.git"
gitBranch = "dev|sit|master"    # 与 cluster.project_branch 一致（源一致性协议要求多集群一致）
validEnvs = ["dev","sit","prod"]
```

### §4.5 双端同步红线

`/api/v1/playbook/exec|run`、`/api/v1/git/sync` 在 master（ansible_agent_call）与 pipeline（client/agent）**各有一份客户端实现**。agent API 任何变更：先 agent 兼容旧字段发布 → 再两端同步升级。git/sync 的调用方还有 webhook 合并链路（TriggerAnsibleProjectSync 经 master）与 agent 管理页（pipeline 直连）两条并行入口。

## §5. ↔ Bitbucket Server

| 方向 | 接口 | 用途 |
|------|------|------|
| 出 | `GET/POST /rest/api/1.0/projects/{project}/repos/{repo}/pull-requests*` | List/Get/Create/approve/decline/merge/diff |
| 出 | 分支查询 + `IsCommitContainedIn(commit, ref)` | 晋级探测（同 commit 是否已在 sit/master） |
| 出 | `POST /rest/build-status/1.0/commits/{commitHash}` | `{state: INPROGRESS|SUCCESSFUL|FAILED, key: "ansible-lint", desc}` |
| 入 | Webhook `POST {pipeline}/webhook/bitbucket` | 头 `X-Hub-Signature: sha256=<hmac-sha256(secret, body)>`；事件 pr:opened / pr:from_ref_updated / pr:modified / pr:merged / pr:declined（allowedEvents 过滤） |

PR 语义（晋级模型全规则）见 04 §9；分支保护见 02 §3。

## §6. ↔ CMDB

| 调用方 | 用途 | 端点 |
|--------|------|------|
| pipeline client/cmdb | 主机搜索（选机过滤器）+ host 标签解析（10min 进程内缓存） | ops-gateway 代理（同 OpsCfg 凭据） |
| pipeline controller | exec 前快照补全（SearchHosts IPList → TaskHostSnapshot）+ backfill（200 IP/批） | 同上 |
| master client/cmdb.go | v1/scheduled TargetServers 解析（GetServiceTreeList）+ 快照补全 | cmdbAddr 配置直连 |

Host JSON 键 kebab-case（`cluster-name`/`service-name`/`managed-by`/`business-line`）——cmdb 包自研 UnmarshalJSON 兼容。

## §7. 兼容性与演进注意

- master Swagger `@BasePath /api/v1` + `@securityDefinitions X-Internal-Token` 均与实际不符——**契约以 router + docs 文档为准**；重建时补全 Swagger 并改正头名。
- `InternalToken` 头名、`X-Trace`/`X-Trace-Id` 双发是历史包袱；统一需三端同步（master 中间件、pipeline client、ops-gateway 透传）。
- envelope：agent `{code,msg,traceId,data}`；master/pipeline `{code,msg,traceId,data}`——前端只认 code/msg/data。
- 上传路径两跳 nginx 的精确 location 见 [08-deployment.md](08-deployment.md) §4.1（漏配 = 非流式退化）。