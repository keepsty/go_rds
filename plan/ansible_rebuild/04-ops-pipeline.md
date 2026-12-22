# 04 · ops-pipeline 重建指南（Pipeline 管理面后端）

> 前置阅读：[01-architecture.md](01-architecture.md)
> 定位：SSO/JWT、Bitbucket Webhook→Lint CI、PR 晋级、agent 管理、CMDB 选机、透传 ansible_master v2 执行 API。**不依赖 go-common**。
> 代码核对基准：`cmd/main.go`、`internal/apiserver/**`、`pkgs/secretmanager`、`scripts/migrations/*`。

---

## 1. 技术栈

| 层 | 选型 | 版本 |
|----|------|------|
| Go | 1.25 | — |
| Web | gin（同样的 core.Router + WithJSONResp 模式） | v1.10.0 |
| DB | **无 ORM**——go-sql-driver/mysql 直查 | v1.10.0 |
| Git | go-git/v5（PR fetch / bare 校验缓存 / catalog 扫描） | v5.19.1 |
| HTTP | go-resty/v2（双实例：默认 10min / 上传 30min） | v2.13.1 |
| 日志 | zap | v1.27.0 |
| 并发 | golang.org/x/sync（errgroup） | v0.20.0 |
| 认证 | Microsoft OAuth2 手写 client + 自签 JWT（HS256） | 标准库 |

与 ansible_master 的版本漂移：gin 1.10 vs 1.12、resty 2.13 vs 2.7（本仓更新）。

## 2. 目录结构

```text
ops-pipeline/
├── cmd/main.go                    # §3 装配（顺序固定）
├── config/types.go                # §4 配置结构（全部字段）
├── pkgs/secretmanager/            # 密钥引用语法解析：GetSecret()/GetDsn()/IsSecretRef —— go-common secrets 的等价物
├── internal/apiserver/
│   ├── middleware/                # §5.1 Context(trace)/JWTAuth/WebhookSignature/WithJSONResp/Recovery
│   ├── jwtutil/jwt.go            # IssueJWT/ValidateJWT
│   ├── router/router.go          # §5.2 路由全表
│   ├── controller/               # auth/webhook/pr/lint/agent/ansible/ansible_cluster/cmdb/overview/upload_progress
│   ├── services/
│   │   ├── auth.go               # §6 SSO + 域名白名单
│   │   ├── lint.go + linters/     # §7 Lint CI（4 linter）
│   │   ├── pr.go                 # §9 PR 创建/晋级/合并校验
│   │   ├── agent.go              # §8 agent 管理面
│   │   ├── ansible_sync.go       # TriggerAnsibleProjectSync（经 master 全集群 sync）
│   │   ├── webhook.go            # 事件分发（§7.1）
│   │   └── overview.go
│   ├── client/
│   │   ├── bitbucket/            # §10 client.go/pr.go/build_status.go/catalog.go(go-git 本地缓存)
│   │   ├── ansible_master/       # §11 31 方法客户端
│   │   ├── agent/                # §12 4 方法 × per-env
│   │   └── cmdb/                  # §13 SearchHosts/ResolveHostLabels(10min 缓存)
│   ├── store/                    # lint_store_mysql/agent_status_store/approval_store
│   ├── task/                     # lint_worker(§7.2)/lint_gc/task.Run
│   └── common/errorx
├── scripts/migrations/           # 001_lint_results.sql / 002_lint_results_per_pr.sql
├── scripts/                      # test-webhook.sh / smoke-test.sh / install-lint-tools.sh / download-lint-tools.sh
├── docs/                         # architecture/configuration/nginx-upload-streaming/task-host-snapshot-backfill
└── ops-pipeline.service          # systemd
```

## 3. 启动装配（cmd/main.go，顺序固定）

```go
func run(ctx):
  config.NewCfg(cfgPath) → buildLogger → zap.ReplaceGlobals
  configureSecretResolution(cfg)     # Redis 可用时把 addr/password 填进 secretmanager 配置（辅助解析）
  resolveSecretRefs(cfg)            # 逐字段密钥引用解析：bitbucket.token/webhook.secret/mysql.userPasswd/
                                     # agents[i].token/ops.token/auth.microsoftOAuth.clientSecret/auth.jwt.secret
  bitbucket.token 为空 → 启动失败（"bitbucket.token is required"）
  mysqlDSN: env==dev → 直用 Dsn；否则 secretmanager.GetDsn(UserPasswd, Dsn)
  store.Init(mysqlDSN)
  bitbucket.Init(cfg) ; go bitbucket.WarmValidationCache(ctx)   # bare 仓库预热，失败仅 warn
  agent.InitClients(cfg.Agents)
  cfg.Ops 配置时: opsToken = ops.token（非 dev 或 IsSecretRef → GetSecret）
    cmdb.Init(ops.addr, opsToken, ops.skipHttps)
    ansiblemaster.Init(ops.addr, opsToken, ops.skipHttps)
  cfg.Auth.Enabled → services.InitAuth(cfg.Auth)
  task.Run(ctx)     # RegisterSubmitLint(SubmitLint) 解循环依赖 → initLintPool(N) → startLintGC
  http.Server{Addr, router.Router(cfg)} + 优雅退出（SIGTERM 5s shutdown）
```

## 4. 配置结构（config/types.go 全字段）

```go
type CfgFile struct {
    App, Env, GinMode string
    Http *Http                       // addr=:8090
    Log *LogCfg
    Bitbucket *Bitbucket             // baseURL/project/repo/token/buildStatusKey/defaultBranch/
                                     //   repoCacheDir/validationTimeoutSec=90
    Webhook *Webhook                  // secret/allowedEvents
    Lint *Lint                        // workDir/maxConcurrency/timeoutSec/ansibleLintBin/shellcheckBin/
                                     //   flake8Bin/flake8MaxLineLength=120/fileMaxSizeMB=10/
                                     //   fileForbidExecutable/resultRetainHours
    Mysql *MysqlCfg                   // userPasswd(密钥引用)/dsn（Dsn 不含凭据前缀）
    Redis *RedisCfg                   // addr/password —— 只用于 secretmanager 密钥引用解析（无业务缓存）
    Agents []AgentCfg                 // [[agents]] env/addr/token/branch/projectPath
    AnsibleMaster *AnsibleMasterCfg   // addr（当前实现兼容字段；实际出站走 Ops.Addr）
    Ops *OpsCfg                       // addr/token/skipHttps —— ansible_master 与 cmdb 客户端共用
    Auth *Auth                        // enabled/frontendURL/microsoftOAuth{clientId,clientSecret,tenantId,redirectUri}/jwt{secret,ttl}
    Admins []string                   // 可审批合并 change→master PR 的邮箱；空=跳过校验
}
```

## 5. Web 层

### 5.1 中间件

```go
Context():        tid = header X-Trace-Id（无则 uuid）→ c.Set("traceId") + 回写响应头 X-Trace-Id
JWTAuth(secret):  Authorization Bearer 解析 → ValidateJWT → c.Set("userEmail"/"userName")；失败 401
WebhookSignature(secret): secret=="" → 放行；头 X-Hub-Signature 必须 "sha256=" 前缀；
                  读全 body 重算 HMAC → hmac.Equal → 401；body 回灌 io.NopCloser
WithJSONResp(h):  handler(c) (interface{}, error) → {code, msg, traceId, data}
Recovery():       panic → 500 + zap
```

### 5.2 路由全表（router/router.go）

```text
GET  /ping                        POST /webhook/bitbucket            # 签名中间件
auth.enabled 时:
  GET /auth/authorize | /auth/callback | /auth/userinfo(JWT)   POST /auth/logout
/api/v1（auth.enabled 时整组 JWTAuth）:
  GET  /overview/stats | /overview/pipelines | /overview/recent
  GET  /pr/list    POST /pr    GET /pr/:id | /pr/:id/diff    GET /branch/list
  POST /pr/:id/promote | /approve | /decline | /merge    DELETE /pr/:id/approve
  GET  /lint/pr/:id    GET /lint/:commitHash    POST /lint/:commitHash/rerun
  GET  /agent/list    GET /agent/:env    POST /agent/:env/ping | /sync | /deploy
  POST /ansible/exec                  # §11 透传 exec（快照补全）
  POST /ansible/files/upload          # 流式透传 → master → S3（X-Upload-Id/X-Trace-Id 头）
  GET  /ansible/files | /ansible/stats | /ansible/catalog | /ansible/clusters
  POST /ansible/clusters/sync        PUT/DELETE /ansible/clusters/:id
  GET  /ansible/tasks | /ansible/tasks/environments
  POST /ansible/tasks/host-snapshots/backfill
  GET  /ansible/tasks/playbook/:playbookId | /tasks/playbook/:playbookId/retry-draft
  GET  /ansible/tasks/:id | /tasks/:id/log | /tasks/:id/log/download | /tasks/:id/retry-draft
  POST /ansible/tasks/:id/retry
  POST /cmdb/hosts/search | /cmdb/hosts/labels
  GET  /cmdb/field-values | /cmdb/tag-keys | /cmdb/tag-values
```

## 6. SSO 认证（services/auth.go + controller/auth.go，完整流程）

```go
var allowedEmailDomains = []string{"<corp-domain-1>", "<corp-domain-2>", ...}   // 现为 4 个公司邮箱域白名单（services/auth.go 内硬编码，新增域名改代码重发）

GetAuthorizeURL(): login.microsoftonline.com/{tenant}/oauth2/v2.0/authorize
                    ?client_id&response_type=code&redirect_uri&response_mode=query
                    &scope="openid profile email"&state=uuid
AuthCallback:  code → POST token endpoint → access_token → GET graph.microsoft.com/oidc/userinfo
              → {email, name} → validateEmailDomain（白名单外 → err） → jwtutil.IssueJWT
              → 302 {frontendURL}/login/callback?token=xxx
IssueJWT/ValidateJWT: HS256(secret), Claims{email, username, exp=now+ttl(默认 14400s)}
AuthUserInfo: JWT → 当前用户信息；logout: 前端清 localStorage 即可（无服务端会话）
```

Azure AD 注册（docs/configuration.md）：Redirect URI 本地 `http://localhost:8090/auth/callback`、生产 `https://ops-pipeline.<prod-domain>/auth/callback`（同一 App Registration 可多 URI）。`auth.enabled=false` 时代理全跳过；前端配套 `.env.local VITE_SKIP_AUTH=true`。

## 7. Lint CI（webhook → lint.go → 4 linter）

### 7.1 事件分发（services/webhook.go）

```go
submitLintFn  // task.RegisterSubmitLint 注入（解 services→task 循环 import）
HandleWebhookEvent(evt):  // 外层 recover 兜底
  switch evt.EventKey {
  case "pr:opened", "pr:from_ref_updated", "pr:modified":
      submitLintFn(LintJob{PRId, CommitHash: FromRef.LatestCommit, FromRef, TargetRef: ToRef.DisplayID})
      队列满 → "lint queue full, job dropped"
  case "pr:merged":
      go TriggerAnsibleProjectSync(evt.PullRequest.ToRef.DisplayID)
      // → ansiblemaster.SyncProjectClusters()（master 驱动全部 v2 agent git pull）
  default: debug 忽略
  }
```

### 7.2 lint worker（task/lint_worker.go）

```go
initLintPool(n): lintJobs = chan(LintJob, 256); 起 n 个 goroutine for range lintJobs { services.RunLint(job) }
SubmitLint: select 写入；default → "lint queue full (capacity 256)"
startLintGC(ctx, retainHours): 定时 DELETE 过期 lint_results
```

### 7.3 RunLint（services/lint.go，完整流程）

```go
workDir = lint.workDir/<commitHash>
  store.GetLint().Set(PENDING); PostBuildStatus(commitHash, "INPROGRESS", "ansible-lint 进行中")
  defer（recover 兜底 panic→FAILED）:
      error/warning 计数 → Set(result) → PostBuildStatus
      state = FAILED ? "Lint 失败：N 错误 M 警告" : SUCCESSFUL "Lint 通过"
      os.RemoveAll(workDir)                       # ★ workDir 用后即删
  repoDir = bitbucket.FetchPR(workDir, PRId, commit, fromRef)
  changedFiles = bitbucket.DiffFiles(repoDir, targetRef, commit)
  err || len==0 → changedFiles = ["playbooks/","roles/","scripts/","files/"]   # 全量兜底
  ctx = WithTimeout(lint.timeoutSec)
  errgroup 并行 4 linter（每个 linter 内部 recover→chan）:
      linters.NewAnsibleLinter / NewShellcheckLinter / NewFlake8Linter / NewFilesChecker(cfg)
  汇总 issues；any(issue.Severity=="error") → FAILED
```

### 7.4 四个 linter（linters/，接口）

```go
type Linter interface { Name() string; Lint(ctx, repoDir, files) ([]model.LintIssue, error) }
filterByPrefix(files, prefixes...)      # 公共：按变更路径过滤
ansible-lint:  production profile     → playbooks/** roles/**
shellcheck:    -S error               → scripts/**/*.sh
flake8:        --max-line-length=120  → scripts/**/*.py
files_check:   ≤fileMaxSizeMB(10) 且无可执行位（fileForbidExecutable）→ files/**
```

**关键契约**：`repoCacheDir` 必须在持久化可写目录、**不能**在 `lint.workDir` 下（lint 完成会删整个 workDir，连带删缓存则退化为全量 clone）；`validationTimeoutSec=90` 同时限制首 clone 与增量 fetch，客户端断开时校验取消。

## 8. Agent 管理（services/agent.go + client/agent）

```go
ListAgents/GetAgent:  汇总配置 + store.GetAgentStatus() 状态
PingAgent(env):       c.Ping(ctx) → 耗时 ms（/ping）
SyncAgent(env, force): c.GitSync(ctx 60s, force) → POST /api/v1/git/sync {force}
                      成功 → AgentStatus.Set(env, {CurrentCommit: CommitHash, LastSyncAt: now})
DeployAgent(env, req): c.PlaybookRun(ctx 300s, {Playbook, Tags, Limit, ExtraVars})
                      → POST /api/v1/playbook/run（agent 自滚动更新）
TriggerAgentSyncByBranch(branch): GetByBranch → GitSync(60s,false)
```

## 9. PR 晋级（services/pr.go，校验链完整口径）

```go
PromotePR(upstreamID):
  upstream = GetPR(id)；State != "MERGED" → "只有已合并的上游 PR 才能晋级"
  sourceBranch = FromRef.DisplayID; sourceCommit = FromRef.LatestCommit
  isSystemBranch(sourceBranch) → "环境分支整体晋级已禁用，请从具体变更 PR 发起晋级"
  switch targetStage(ToRef.DisplayID):
    case "dev":  containedInSit ? (containedInProd ? "该变更已包含在 Prod，无需继续晋级"
                                                 : next=prodBranch/Prod)
                              : next=sitBranch/SIT      # IsCommitContainedIn 两次探测
    case "sit":  next=prodBranch/Prod
    default:     "该 PR 已经是生产阶段，不能继续晋级"
  GetBranch(sourceBranch).LatestCommit != sourceCommit
      → "源分支已从 %s 更新到 %s，请重新完成 Dev 验证"
  listActivePromotionPRs():
    !hasMergedStage(prs, sourceBranch, sourceCommit, 当前阶段) → "上游环境缺少相同分支和相同 Commit 的已合并 PR"
    next==prod && !hasMergedStage(prs, sourceBranch, sourceCommit, "dev") → "该变更尚未以相同 Commit 合入 Dev"
    findStagePR(prs, sourceBranch, sourceCommit, 下一阶段) 已存在
      → "该变更已存在 %s PR #%d（%s）"
  description 追加 "晋级自 PR #%d，固定源 Commit：%s"
  → CreatePR({FromBranch: sourceBranch, ToBranch: nextTarget, Title, Description})

validatePRForMerge(ctx, pr)（merge 前同口径）:
  stage=="" → "平台不支持该目标分支"；isSystemBranch → 拒绝
  源分支最新 commit != PR 的 commit → "源分支已更新，当前 PR 的验证结果已失效"
  stage=="dev" → ValidateFeatureBase(ctx, sourceBranch, mergedStageCommits(prs, sourceBranch, "dev")...)
      # bare 仓库包含性校验：feature 只能含 master 基线 + 自己已合入 dev 的 commit
Admins: 非空时 merge 操作校验操作者 ∈ admins；空则跳过（SSO 未接入期过渡）
```

## 10. Bitbucket 客户端（client/bitbucket）

```go
client.go:  Init(cfg) 全局; NewClientDirect 测试用
pr.go:      ListBranches/GetBranch/IsCommitContainedIn(commit, ref)/ListPRs/GetPR/CreatePR/
            ApprovePR/UnapprovePR/DeclinePR/MergePR/GetPRDiff/FetchPR(workDir, prId, commit, fromRef)/
            DiffFiles(repoDir, targetRef, commit)/WarmValidationCache/ValidateFeatureBase
build_status.go: PostBuildStatus(commitHash, state, desc)
                 → POST /rest/build-status/1.0/commits/{hash} {state, key: cfg.BuildStatusKey}
                 GetBuildStatus(commitHash)
catalog.go: GetCatalog(workDir, branch, forceRefresh) —— go-git 本地检出 + scanDir:
            playbooks/*.yml（读注释头 description/team/inputs）+ roles/*（meta）+ scripts + files
            openOrClone/fetchBranch/checkoutCatalogBranch/setCatalogBranchConfig/parsePlaybookMeta/
            parseCatalogInputs/readCatalogCommentHeader/inferPlaybookTeam
```

## 11. ansible_master 客户端（client/ansible_master，31 方法）

```go
Init(addr, token, skipHTTPS): 双 resty 实例（默认 10 分钟 / 上传 30 分钟）
    SetHeader("Authorization", token); skipHTTPS → InsecureSkipVerify transport
Get(): 全局客户端；SetClientForTest 供测试
tokenFingerprint(token): 日志脱敏用

api.go（路径前缀 /ansible-master/，经 ops-gateway）:
  Exec(req ExecRequest, traceID...)      → POST /ansible-master/api/v2/ansible/project/exec
      // 双发 X-Trace + X-Trace-Id；结构化出入站日志（trace_id/method/url/exec_type/inventory_count/
      // duration_ms/状态码/code/msg）；code!=0 → ansibleMasterError
  SyncProjectClusters()                  → POST /api/v2/ansible/project/sync（total/success/failed）
  GetStats() → normalizeStats            → GET  /api/v2/ansible/stats
  UploadFile(input UploadFileInput)      → POST /api/v2/ansible/files/upload
      // 必须 multipart/form-data 且带 boundary；透传 Content-Type；
      // 头 X-Trace-Id + X-Upload-Id；body=input.Reader 直传（流式）；30 分钟超时通道
  ListFiles(params) → []ProjectFileItem
  ListClusters(params) / CreateCluster / UpdateCluster / DeleteCluster
  GetTasks(params) / GetTaskEnvironments(version) / GetTask(id) / GetTaskByPlaybookID(playbookId)
  UpsertTaskHostSnapshots(taskID, snapshots)
  GetTaskLog(id, offset) → TaskLog（chunk/nextOffset/totalSize/done/logStatus/s3Uri/sha256/…）
  OpenTaskLogDownload(id) → 下载流
types.go: ExecRequest{jobName, bpmTicket, execType, executionMode, fileSource, fileName, fileKey,
          target, outputFormat, inventory[], extraVars, forks, verbose, maxFailPercent,
          destPath, fileMode, fileOwner, fileGroup, creator, hostSnapshots[]}（见 07 §3.1）
```

### 11.1 AnsibleExec controller（controller/ansible.go，透传语义）

```go
AnsibleExec(c):
  client 未配置 → ServerError "ansible_master not configured"
  bind ExecRequest; Creator 空 → userEmail(JWT)
  normalizeExecutionMode; execType=="file": fileSource 默认 "upload"（只支持 s3 文件）;
    fileName/fileKey 必填; target 默认 fileName
  req.HostSnapshots = resolveExecHostSnapshots(req.Inventory):
    cmdb.SearchHosts(IPList) → 命中: taskHostSnapshotFromCMDB(host, "cmdb")（全字段映射）
    未命中: {HostIP, Source:"inventory"}；TrimSpace + 去重
  client.Exec(req, traceId)
AnsibleUploadFile:      X-Upload-Id 头透传；uploadProgressReader（每 step 字节回调进度上报）
AnsibleGetTaskLog:     ansibleClientAndTaskID → client.GetTaskLog(id, offset)
AnsibleRetryTask:      retryExecRequestFromTask(task) 还原 ExecRequest 再 exec
  （retryExecType: 7→playbook 8→role 9→file；splitHosts/retryExtraVars/retryFileMeta/normalizeExecutionMode）
AnsibleRetryTaskDraft / AnsibleRetryPlaybookDraft:   只回填表单不执行
AnsibleBackfillTaskHostSnapshots: 分批 ≤200 IP/CMDB 查询，幂等，
  循环调用到 tasksScanned==0；未解析主机保留 IP + source=backfill，环境留空不猜
```

## 12. agent 客户端（client/agent/api.go，4 方法）

```go
InitClients(agents): per-env resty（X-Token 头 + baseURL=addr）；Get(env)/GetByBranch(branch)
Ping(ctx)             → GET  /ping → 耗时 ms
GitSync(ctx, force)   → POST /api/v1/git/sync {"force":bool} → GitSyncResult
PlaybookRun(ctx, in)  → POST /api/v1/playbook/run {playbook, tags, limit, extraVars}
GetInfo(ctx)          → GET  /api/v1/info → AgentInfo（分支/commit/执行状态）
```

## 13. CMDB 客户端（client/cmdb）

```go
Init(addr, token, skipHTTPS)  —— 与 ansible_master 共用 OpsCfg（ops-gateway base）
SearchHosts(req SearchHostsReq{provider,user_id,region,vpc,tags[],ip_list}) → {hosts, notFoundIPList}
  // Host 字段（types.go）：instance_id/instance_name/private_ip/host_name/name/provider/user_id/
  //   region/vpc_id/status/env/cluster-name/service-name/component/application/managed-by/business-line/tags
  //   注意 JSON 键是 kebab-case（"cluster-name"）——自研 UnmarshalJSON 兼容
ResolveHostLabels(ips): hostLabelCacheTTL=10min 进程内缓存
  getCachedHostLabels → 未命中 SearchHosts → buildHostLabel（extractNameTag 从 tags JSON 提取 name）→ 缓存
FieldValues/TagKeys/TagValues: 选机过滤器的枚举来源
```

## 14. 构建与运行

```bash
go build ./... && go test ./...
./ops-pipeline -c etc/dev.toml
bash scripts/test-webhook.sh [pr:from_ref_updated] [prId]      # WEBHOOK_URL/WEBHOOK_SECRET 可覆盖
bash scripts/smoke-test.sh                                      # 部署后全链路冒烟
bash scripts/install-lint-tools.sh / download-lint-tools.sh    # lint 二进制准备
mysql < scripts/migrations/001_lint_results.sql                # 先 001
mysql < scripts/migrations/002_lint_results_per_pr.sql         # 后 002（PK 不变；语义每 PR+commit+target 一条）
```

systemd：`ops-pipeline.service`。部署细节见 [08-deployment.md](08-deployment.md)。

## 15. 从零重建的操作顺序（本仓库视角）

1. Go 工程 + core.Router/WithJSONResp/errorx（与 master 同构，先立契约）。
2. `pkgs/secretmanager`：IsSecretRef/GetSecret/GetDsn/ConfigureSecretResolution（Redis 辅助解析）。**测试**：密钥引用前缀识别 + 非 dev DSN 拼接。
3. store：lint_results（001/002 迁移）/ agent_status / approval。**测试**：per-PR 唯一语义。
4. bitbucket client：先 pr.go + build_status.go（webhook 链路最小集），catalog.go 与 WarmValidationCache 后置。
5. WebhookSignature 中间件（HMAC 对比 + body 回灌）——**测试照 middleware_webhook_sig_test.go 的 6 个用例全抄**。
6. task/lint_worker + services/lint.go + 4 linter。**测试**：RunLint 全流程（FetchPR 失败/全量兜底/error 判 FAILED/workDir 清理）。
7. auth：auth.go + jwtutil + 路由组（enabled=false 可关）。
8. agent client + agent.go 服务。
9. ansible_master client 31 方法 + ansible controller（exec 快照/upload 流式/retry 还原/backfill）。**测试**：retryExecRequestFromTask 的 execType/extraVars/fileMeta 还原矩阵。
10. pr.go 晋级校验链。**测试**：PromotePR 全分支矩阵（dev→sit / dev→prod 直跳含 sit / sit→prod / 已在 prod / commit 漂移 / 重复晋级 / 环境分支拒绝）。
11. cmdb client（标签 10min 缓存）+ overview。
12. 冒烟脚本过全绿。

## 16. 已知风险 / 注意

- **共库红线**：lint 三表建在 ansible_master 库，需要 CREATE 权限——与 master 部署协调（[06-data-model.md](06-data-model.md) §3）。
- `repoCacheDir` 误置 `lint.workDir` 下 = 每轮被删 → 全量 clone 风暴。
- `Admins` 为空时合并校验跳过——生产必须配非空名单（docs 已写明这是过渡行为）。
- 双 `X-Trace`/`X-Trace-Id` 是兼容现状（master 只认 `X-Trace`），统一需双仓同步。
- `AnsibleMasterCfg.addr` 与 `OpsCfg.addr` 并存（实际出站用 Ops.Addr）——重建时合并成一个配置段，避免误导。
- lint 队列满直接丢弃（256 容量）：PR 更新风暴时可能漏 lint，依赖 Bitbucket 侧重投或手工 rerun。
- 