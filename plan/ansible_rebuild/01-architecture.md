# 01 · 整体架构与核心链路（函数级走读）

> 前置阅读：[00-overview.md](00-overview.md)
> 本文把 5 条核心链路走到函数级；每个函数的完整实现细节在所属仓库文档。

---

## 1. 分层视图

```text
┌───────────────────────────────────────────────────────────────────────────┐
│ 用户层    DBA / SRE / 网络工程师 / 平台管理员                                 │
└───────────────────────────────────────────────────────────────────────────┘
     │ 浏览器                             │ git push feature 分支
     ▼                                   ▼
┌──────────────────────┐   ┌────────────────────────────────────────────────┐
│ ops-pipeline-web     │   │ Bitbucket Server (project=<project>, repo=<content-repo>)│
│ React18+antd5 :3000  │   │ 分支 dev/sit/master；Webhook → pipeline /webhook │
└─────────┬────────────┘   └──────────────┬─────────────────────────┬────────┘
          │ Bearer JWT                     │ X-Hub-Signature         │ REST token
          ▼                                │ (HMAC-SHA256)           │
┌─────────────────────────────────────────────┐     │
│ ops-pipeline :8090                           │─────┘
│  middleware: Context(trace) → Recovery →     │
│    JWTAuth(auth.enabled) / WebhookSignature  │
│  services: pr(lint→promote) / lint(4-linter) │
│           agent(sync/deploy) / ansible_sync  │
│  client: bitbucket(go-git) / cmdb /         │
│          ansible_master(31方法) / agent(4方法)│
│  task: lint_worker(N并发池)/lint_gc           │
│  store: lint_results/agent_status/approval    │
└───────┬───────────────┬──────────┬──────────┘
        │ ops-gateway    │ X-Token   │ /api/v1/cmdb/*(同 ops 配置)
        │ InternalToken  │ (env+branch 寻址)
        ▼               ▼
┌────────────────────────┐   ┌──────────────┐
│ ansible_master :8900    │   │ CMDB API     │
│  middleware:            │   │ hosts/labels │
│   InternalTokenCheck     │   └──────────────┘
│   (Redis GET == value)   │
│  cache: ClusterCache      │
│   (version::key, CIDR)    │
│  services: project_exec / │
│   project_exec_source /   │
│   execution_log /         │
│   project_file(_upload)   │
│  常驻循环: ProjectJobUpdate│
│   (2s)/ AnsibleAsyncJob-  │
│   Update / LogArchive(5s) │
│  task: cron scheduledTask │
│   (10s diff DB)            │
│  dao: GORM 9 表            │
└───────┬─────────────────┘
        │ X-Token（cluster.addr/token）
        ▼
┌─────────────────────────────────────────────┐   ┌─────────────────────────┐
│ ansible-agent ×3                             │   │ MySQL 库 ansible_master │
│  /api/v1/playbook/exec|run                   │   │ master 全表 + pipeline   │
│  /api/v1/project/{exec,source/prepare,sync,  │   │ lint 三表               │
│   file,job/:id,job/:id/log,archive}          │   ├─────────────────────────┤
│  /api/v1/git/sync  /ping  /info              │   │ Redis: InternalToken/   │
│  持有 /opt/<content-repo> 检出                 │   │ <secrets-session-token-key>/集群 token    │
└───────┬─────────────────────────────────────┘   ├─────────────────────────┤
        │ SSH become root, forks=20               │ S3 <s3-bucket>     │
        ▼                                         │ files/ + execution-logs/ │
┌─────────────────────┐                          └─────────────────────────┘
│ 目标主机 EC2/IDC     │
└─────────────────────┘
```

## 2. 链路 1：变更发布（开发者改 Ansible 内容）

```text
① 开发者从 master 建 feature 分支，改 playbooks/roles/scripts/files
② 提 PR → dev
③ Bitbucket Webhook POST {pipeline}/webhook/bitbucket
   头 X-Hub-Signature: sha256=<hmac(secret, body)>
   → middleware.WebhookSignature：读全 body → 重算 HMAC → hmac.Equal 对比 →
     重写 body（io.NopCloser）→ 不匹配 401
   → controller.HandleBitbucketWebhook：decode WebhookEvent → 立即 200 → go services.HandleWebhookEvent
④ services.HandleWebhookEvent switch evt.EventKey:
     "pr:opened" | "pr:from_ref_updated" | "pr:modified":
       submitLintFn(LintJob{PRId, CommitHash: FromRef.LatestCommit, FromRef, TargetRef})
       （submitLintFn 由 task.RegisterSubmitLint 注入，解 services→task 循环依赖）
     "pr:merged": go TriggerAnsibleProjectSync(ToRef.DisplayID)
       → ansiblemaster.SyncProjectClusters()（让 master 驱动全部 v2 agent git pull）
⑤ task.SubmitLint → chan(256) 满则丢弃并报错 → lint_worker N 个 goroutine 消费:
⑥ services.RunLint(job):
   a. workDir = lint.workDir/<commitHash>；写 lint_results PENDING；PostBuildStatus INPROGRESS
   b. defer（无论成败）：统计 error/warning → Set lint_results → PostBuildStatus
      SUCCESSFUL("Lint 通过") / FAILED("Lint 失败：N 错误 M 警告")；os.RemoveAll(workDir)
   c. bitbucket.FetchPR(workDir, PRId, commit, fromRef)
      （go-git fetch refs/pull-requests/{id}/from 到 repoCacheDir bare 缓存 + worktree 检出）
   d. DiffFiles(repoDir, targetRef, commit) → 变更文件列表；空则全量 4 目录
   e. errgroup 并行 4 个 linter（ctx 带 timeout=lint.timeoutSec）：
      - ansible-lint（production profile）→ playbooks/** roles/**
      - shellcheck -S error                → scripts/**/*.sh
      - flake8 --max-line-length=120       → scripts/**/*.py
      - files_check                       → files/**（≤10MB、无可执行位）
   f. 任何一个 issue.Severity=="error" → FAILED；否则 SUCCESSFUL
⑦ lint_gc（每小时）: DELETE lint_results WHERE finished_at < now - resultRetainHours
⑧ 管理员在 PRBoard 审批合并（validatePRForMerge 校验 + admins 白名单）
⑨ PromotePR 晋级（04 §9 全校验链）→ sit PR → master PR
⑩ pr:merged webhook → TriggerAnsibleProjectSync → agent git pull 对应分支
```

## 3. 链路 2：执行任务（运维在页面跑 playbook）

```text
前端 AnsibleExec 页：
  选类型 → GET /api/v1/ansible/catalog（pipeline → master GetCatalog → agent 项目树）
  选主机 → POST /api/v1/cmdb/hosts/search（pipeline cmdb.SearchHosts，10min 标签缓存）
  填 extraVars → 提交 POST /api/v1/ansible/exec

ops-pipeline controller.AnsibleExec:
  1. ansiblemaster.Get() 未配置 → ServerError "ansible_master not configured"
  2. ShouldBindJSON → ExecRequest；Creator 空 → userEmail(JWT)
  3. normalizeExecutionMode（空=并行 / cluster_sequential）
  4. execType=="file"：fileSource 默认 "upload"（只支持 s3）；fileName+fileKey 必填；target 默认 fileName
  5. resolveExecHostSnapshots(inventory)：
       cmdb.SearchHosts(IPList) → 命中: taskHostSnapshotFromCMDB(host, source="cmdb")
       未命中: TaskHostSnapshot{HostIP, Source:"inventory"}；去重去空白
  6. client.Exec(req, traceId) → ops-gateway POST /ansible-master/api/v2/ansible/project/exec
     头：Authorization=ops token、X-Trace + X-Trace-Id（双发）

ansible_master services.ProjectExec(param):
  stage 参数规整: execType→code(7/8/9)、outputFormat、executionMode、
         effectiveMaxFailPercent、file 类型 destPath 必填、prepareProjectFileExec(fileKey 校验)
  stage route: 逐 IP cache.GetProjectClusterByIP → map[clusterKey][]IP；无集群即整体失败
  stage source_prepare: prepareProjectExecutionSource（见 §3.1）
  playbookId = middleware.RandomString(20)
  extraVars 注入 maxFailPercent；cluster_sequential 时 forks="1"
  逐集群（clusterKeys 顺序）:
    projectExtraVarsForCluster: 强制 extraVars["ansible_user"]=clusterRemoteUser(cluster)
      （cluster 配置拥有连接身份，调用方不得覆盖；空则按 provider 默认 aliyun→root / 其他→ec2-user）
    dao.CreateProjectTaskRecords(task, taskResult, snapshots)（事务：task + result + snapshots）
    go startProjectJob → cluster.Client.ProjectExec(AgentProjectExecInput{...})
      → agent POST /api/v1/project/exec → data.jobId → dao.UpdateTaskResult(ansible_job_id)

§3.1 prepareProjectExecutionSource（源一致性协议，project_exec_source.go）:
  keys = sort(clusterTargets keys)
  1. 校验所有集群 cluster.ProjectBranch 非空且一致（不一致报错：两个集群名+分支）
  2. resolver = keys[0] 集群 → PrepareProjectSource{SourceBranch}
     → agent fetch 分支头 → 返回 {resolvedCommit, repoFingerprint, fresh, checkoutReady}
  3. validatePreparedProjectSource: branch 匹配 + fresh + checkoutReady + commit 非空
  4. follower 集群（keys[1:]）→ PrepareProjectSource{SourceBranch, RequestedCommit: snapshot.Commit}
     → agent fetch 到精确 commit → 校验 resolvedCommit==snapshot.Commit 且 repoFingerprint 一致
  产出 projectExecutionSource{Branch, Commit, RepoFingerprint, ResolverCluster}
  → 全链写进 task.ScriptExecutionParameters 元数据 + job.Source

master 常驻循环 controller.ProjectJobUpdate（2s 一轮，project_job.go）:
  dao.GetProjectTasksInProgress() → 每任务 dao.GetResultByTaskId:
    finished==1 → 只传播失败位
    ansibleJobId=="" → 未启动，allDone=false
    cache.GetProjectClusterFromCache(result.AnsibleKey) → cluster.Client.GetProjectJob(jobId)
      → job.Status ∈ {SUCCESS, FAILED} → EnsureTaskExecutionLog（建归档行）
      → source 校验: job.Source.{SourceBranch,ResolvedCommit} != expected(task 元数据)
        → 该主机 result 直接 Failed："agent job source mismatch: ..."
      → job.Progress → dao.UpsertTaskProgress（task_progress 每任务一行 upsert）
      → SUCCESS/FAILED → dao.ClaimTaskResultFinalization(result.ID)（幂等锁）→
        buildProjectHostResults（按 hostStats 拆每主机 result 行；无 stats 时
        parseProjectTextHostResults 从日志文本解析）→ projectHostResultsForStorage
        （executionLogStorage==s3 时 stdout 只留摘要，truncate 65535/2048）→
        persistProjectHostResults → 任一 failed → anyFailed
    全部 finished → UpdateTask status=FINISH/FAILED("one or more project jobs failed")

前端轮询（AnsibleTasks 详情 + LogTerminal，见 05 §4）:
  pollStatus 3s: getTask(taskId) → FINISH/FAILED 停
  pollLog 1s:   getTaskLog(taskId, cursor.current) → chunk 追加 → cursor.current=nextOffset
                → done 且 logStatus ∈ {READY, LEGACY} 停
```

## 4. 链路 3：日志归档（任务完成后）

```text
services.ExecutionLogArchiveWorker（5s ticker）:
  reconcileMissingExecutionLogs()  # 补漏：已 finished 且无归档行的 result
  for i<10 && archiveOneExecutionLog():
    dao.ClaimExecutionLogArchive()  # 取一条到期待归档（log_status=LOCAL 或 RETRYING 且 next_retry_at<=now）
    archiveExecutionLog(record):
      cluster.Client.GetProjectJobLog(jobId, offset, 256KiB) 循环读 agent 日志:
        校验游标自洽: chunk.Offset==written && nextOffset==written+len(chunk)
        写 temp 文件 + sha256 流式累加；done 结束；stall（next==written 且空 chunk）报错
      uploadProjectFileStreamWithLimits(…, max=20GiB, part=16MiB) → S3
      HeadObject 校验 ContentLength == written
      dao.MarkExecutionLogReady: bucket/object_key/s3_uri/raw_size/object_size/sha256/etag/archived_at
    失败 → MarkExecutionLogRetry: retry_count+1, next_retry_at=now+min(2^min(n,9), 900)s
  ackReadyExecutionLogs(): 取 20 条 READY 未确认 → agent ArchiveProjectJob(jobId) → agent_archived_at

读取路径 services.GetTaskExecutionLog(taskID, offset, limit):
  找 ansible_execution_log 行 → READY → S3 RangeGetObject（readArchivedExecutionLog）
  无行/未 READY → 经 agent GetProjectJobLog 读（同时 fallback legacyExecutionLogChunk
  拼 task_result.stdout/stderr —— v1 任务无归档行时的兼容路径）
  返回 ExecutionLogChunk{chunk, offset, nextOffset, totalSize, done, source,
                         logStatus, s3Uri, objectKey, sha256, archivedAt}
  trimExecutionLogUTF8: 截断处回退到 UTF-8 边界；normalizeExecutionLogLimit 默认 64KiB/call
```

## 5. 链路 4：定时任务（ansible_master 独有）

```text
task.Run() → cron.New(cron.WithSeconds()) → go scheduledTask(c, &exit)
scheduledTask 循环（10s）:
  dao.GetScheduledTaskByStatus(1)
  启动全量 addTask；之后 diff ScheduledTaskCronMap:
    UpdatedAt 变化 → Remove + addTask（更新）
    新 ID → addTask；消失 → Remove
addTask(record):
  unmarshal request_body → *PlaybookExecParam
  record.QueryUri != "" → setRequestBody: Redis Keys("<ops-internal-token-prefix>*") 找 TTL>5 的 key
    → client.GetServiceTreeList(queryUri, token)（服务树 → 主机列表）
    → requestBody.TargetServers = [{IP, Provider, UserId, Region, VpcId}]
  c.AddFunc(record.ScheduledTime, controller.PlaybookExecClient{…}.TaskPlaybookExec)
  → 到点重放 v1 PlaybookExec 流程（复用现有执行链）
```

## 6. 链路 5：Agent 管理与灰度（ops-pipeline 管理面）

```text
services.SyncAgent(env, force):
  agentclient.Get(env) → c.GitSync(ctx 60s, force) → POST {agent}/api/v1/git/sync
  成功 → store.GetAgentStatus().Set(env, {CurrentCommit, LastSyncAt})
services.DeployAgent(env, req):
  agentclient.PlaybookRun(ctx 300s, {Playbook, Tags, Limit, ExtraVars})
  → POST {agent}/api/v1/playbook/run（agent 对自己跑滚动更新 playbook）
services.TriggerAgentSyncByBranch(branch)（现只被 catalog 类流程用，见 04 §8）:
  agentclient.GetByBranch(branch) → GitSync(60s, false)
Webhook 合并路径用的是 TriggerAnsibleProjectSync（master 全集群 git pull），
与 agent 管理页的手动 sync 是两条并行入口 —— agent API 又一次双端实现（决策 #1）。
```

## 7. 横切：认证分段与 Trace

```text
浏览器 ──Authorization: Bearer <JWT>──► ops-pipeline
JWT: HS256(auth.jwt.secret), ttl 14400s, Claims{email, username}
     签发: services.ExchangeCodeForJWT → validateEmailDomain(白名单 4 域)

ops-pipeline ──Authorization: <ops-gateway token>（密钥引用解析后明文）
              + X-Trace + X-Trace-Id──► ops-gateway ──InternalToken──► ansible_master
master InternalTokenCheck: 头 InternalToken 的值 = Redis key
  GET key → value=="<token-fixed-value>" 放行；否则 403 "token认证失败"
  例外路径: /ping /metrics /internal/token /debug*；env=dev 全放行
  外部 token 获取: GET /internal/token → middleware.GetSelfAccessToken()
    → Redis GET <access-token-pointer-key> → 当前 <access-token-prefix>:<hmac> key
    （GenerateSelfAccessToken 每 1802s 轮换，TTL 3610s，半周期重叠保证调用方刷新窗口）

master/pipeline ──X-Token──► ansible-agent
  master: cluster 表 token（WithToken 解密会话）；pipeline: agents[].token 配置
Trace: pipeline Context() 取 X-Trace-Id（无则 uuid）→ 回写响应头
  pipeline→master 双发 X-Trace/X-Trace-Id；master→agent X-Trace（common.HeaderTraceKey）
```

## 8. 可用性与降级矩阵

| 故障 | 影响 | 行为/runbook |
|------|------|--------------|
| Bitbucket 不可用 | 新 PR/lint/晋级断 | 已合入内容不受影响；agent 本地检出仍在执行链上 |
| CMDB 不可用 | 前端选主机断；exec 快照降级 source=inventory；backfill 无法补 | 已提交任务照常执行 |
| S3 不可用 | 文件上传失败；日志归档 RETRYING 重试 | `executionLogStorage` 切 `mysql` + 滚动重启 master（08 §6.1） |
| Redis 不可用 | master 全部非 dev 调用 403（含 pipeline→master） | agent 直连与 v1 本地执行不受影响；Redis 恢复即自愈 |
| agent 单环境故障 | 该环境任务 FAILED | IP 路由只命中健康集群；retry-draft 重放 |
| ops-gateway 故障 | pipeline→master 断 | master 直连（旧 ops 域名/v1 面）不受影响 |
| 归档 RETRYING 卡住 | 日志读仍走 agent（可用），只是不落 S3 | 查 S3 IAM（PutObject/AbortMultipart）+ 网络 |

## 9. 容量与性能基线（重建时保留）

- master ProjectExec 分阶段 timing 日志（stage=route/source_prepare/db_records/total）。
- 归档上限 20 GiB/任务；单次读取 64 KiB（normalizeExecutionLogLimit）；agent 块 256 KiB。
- 上传 1 GiB + 1 MiB 请求余量；16 MiB part multipart；<1 part 单 PUT。
- pipeline lint：并发池 N、队列 256、超时 lint.timeoutSec、结果保留 resultRetainHours。
- agent 执行 ansible.cfg：forks=20、fact 缓存 jsonfile 3600s、SSH ControlPersist=60s。
- master 轮询节奏：job 2s、v1 异步、归档 5s（每轮最多 10 条 + 补漏）、cron diff 10s。