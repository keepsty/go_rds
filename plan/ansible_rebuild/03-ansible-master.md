# 03 · ansible_master 重建指南（执行控制面）

> 前置阅读：[01-architecture.md](01-architecture.md)
> 定位：Ansible 编排 API 服务器——任务编排、IP→集群路由、调 agent、日志归档 S3、定时任务、集群管理。唯一使用 `go-common` 的仓库；MySQL 库 `ansible_master` 的 owner。
> 代码核对基准：`cmd/main.go`、`internal/apiserver/**`、`docs/schema.sql`、`docs/migrations/*`。

---

## 1. 技术栈与依赖

| 层 | 选型 | 版本 |
|----|------|------|
| Go | 1.25 | — |
| Web | gin（经 `core.Router` 封装） | v1.12.0 |
| ORM | gorm + driver/mysql（go-common 初始化连接池） | v1.25.11 |
| 缓存 | go-redis/v9 | v9.0.3 |
| 配置 | BurntSushi/toml | v1.4.0 |
| 定时 | robfig/cron/v3（`cron.WithSeconds()`） | v3.0.1 |
| HTTP client | go-resty/v2 | v2.7.0 |
| 日志 | zap（经 go-common log）+ lumberjack 轮转 | v1.27.0 |
| 指标 | prometheus/client_golang | v1.20.2 |
| Swagger | swaggo/gin-swagger | v1.6.1 |
| AWS | aws-sdk-go-v2/service/autoscaling（+ s3/secretsmanager 经 go-common 传递） | v1.40.6 |
| 集合 | deckarep/golang-set（ClusterRun diff） | v1.8.0 |
| **内部库** | `<internal-vcs>/ops/go-common` | **v1.2.9** |

go-common 提供：`mysql`（GORM 封装+连接池）、`redis`、`log`（zap）、`secrets`（AWS Secrets Manager）、`audit`、`awscloud`（S3 client 构造，`services/project_file.go:15` 使用）。**GOPRIVATE/内部 VCS 凭据必须先配好**（go.mod 的 module 路径即真实私服域名）。

## 2. 目录结构（模块清单一一对应下文小节）

```text
ansible_master/
├── cmd/main.go                       # §3 启动装配（顺序固定）
├── config/config.go                  # §4 配置
├── internal/apiserver/
│   ├── core/router.go                # §5.1 Router 封装 + core.Context
│   ├── router/router.go              # §5.2 全部路由
│   ├── middleware/                   # §4.2 token / §5.3 JSONResp / metrics / audit / context / recover
│   ├── cache/ansible_cluster.go      # §6 集群缓存与 IP 路由
│   ├── ansible_agent_call/           # §7 agent 客户端（8 方法）
│   ├── services/
│   │   ├── project_exec.go           # §8 ProjectExec 编排
│   │   ├── project_exec_source.go    # §8.2 源一致性协议
│   │   ├── project_file.go/_upload.go# §11 文件域
│   │   ├── execution_log.go          # §9 日志归档
│   │   ├── playbook.go               # §10 v1 执行（1200+ 行）
│   │   ├── cluster.go / stats.go / scheduled_task.go / collection.go
│   ├── controller/
│   │   ├── project_exec.go / project_job.go   # §8.3 异步收敛轮询
│   │   ├── playbook*.go / cluster.go / scheduled_task.go / collection.go /
│   │   ├── stats.go / catalog.go / project_file.go / execution_log.go /
│   │   ├── internal.go / middleware_manage.go / pod.go
│   ├── dao/                          # §12 GORM 访问层（9 表）
│   ├── model/                        # DTO + 请求/响应类型
│   ├── rdb/                          # Redis 封装
│   ├── task/                         # §13 cron 计划任务
│   ├── client/                       # cmdb.go / autoscaling.go
│   ├── logger/ system/ projectresult/ # 日志初始化 / 系统信息 / 结果聚合
├── internal/common/errorx            # 错误码
├── codedeploy/ansible_master/        # appspec.yml + build.sh + prod.toml + systemd
└── docs/                             # schema.sql / migrations / api-v2-ansible-execution.md
```

## 3. 启动装配（cmd/main.go，顺序固定，重建时照抄）

```go
func action(ctx *cli.Context) error {
    c, _ := config.NewCfg(opt.CfgFile)      // TOML 解析；cluster.version 缺省补 ops-pipeline-v2
    c.Print()
    logger.Init(c.Log)
    // 密钥链（注意顺序依赖）：
    secClient := secrets.NewClient(secrets.WithToken(""))     // 匿名 client
    redisPasswd, _ := secClient.GetValue(c.Redis.Password)    // 密钥引用 → Secrets Manager 解析
    rdb.SetRDB(myredis.NewClient(&redis.Options{Addr: c.Redis.Addr, Password: redisPasswd}))
    tokenValue, _ := rdb.GetRDB().Get(ctx, "<secrets-session-token-key>").Result()   // Redis 里的 AWS SMS 会话 token
    secClient = secrets.NewClient(secrets.WithToken(tokenValue))   // 带 token 重建 client
    userPasswd, _ := secClient.GetValue(c.Mysql.UserPasswd)
    dao.InitMysql(userPasswd + c.Mysql.Dsn)                   // 全 DSN = 凭据 + Dsn 拼接
    cache.ClusterRun()                                        // 集群缓存全量加载（§6）
    task.Run()                                                // cron 计划任务（§13）
    go controller.AnsibleAsyncJobUpdate()                     // v1 结果轮询
    go middleware.SetMasterOutboundToken() 循环 3605s          // 轮换 <master-outbound-token-key>（§4.2）
    go middleware.GenerateSelfAccessToken() 循环 1802s        // 轮换外部 <access-token-prefix>: token（§4.2）
    go controller.ProjectJobUpdate()                          // v2 job 收敛（§8.3）
    go services.ExecutionLogArchiveWorker()                   // 日志归档（§9）
    e := router.Router(c); e.Run(c.Http.Addr)
}
```

**重建要点**：`<secrets-session-token-key>` 是 master 自身依赖的前置 Redis key（由部署环境/其他服务写入）；`SetMasterOutboundToken` panic 即启动失败（Redis 必须可用）。

## 4. 配置（config/config.go + codedeploy prod.toml）

```go
type CfgFile struct {
    App, Env, CmdbAddr, GinMode string
    Mysql Mysql             // userPasswd(密钥引用) + dsn（无凭据前缀）
    Redis Redis              // addr + password(密钥引用)
    Http *Http               // addr
    Log *log.LogCfg          // file/errFile/level/encoding/stdout/maxSize/maxBackups/maxAge
    Audit *Audit             // close / address
    K8sAddr, JobAddr string  // K8s exec / job 服务地址（v1 K8s 链路）
    AwsCert *AwsCert         // roleName（跨账户 AWS 凭证）
    AnsibleProject *AnsibleProjectConfig
    Cluster *ClusterConfig   // version
}
// GetClusterVersion(): cluster.version 缺省 → DefaultClusterVersion = "ops-pipeline-v2"
```

prod.toml 关键值（[08-deployment.md](08-deployment.md) §5 有全量密钥表）：

```toml
[http] addr = "0.0.0.0:8900"
[mysql] userPasswd = "<secret-ref>"       # 密钥引用语法（值不落文档；格式为内部约定的引用前缀包裹密钥名）
       dsn = "@tcp(<rds-endpoint>:3306)/ansible_master?charset=utf8mb4&parseTime=true&loc=Asia%2FShanghai&timeout=5s"
[redis] addr = "<redis-endpoint>:6379"; password = "<secret-ref>"
[cluster] version = "ops-pipeline-v2"
[ansibleProject]
  projectPath = "/opt/app/ansible-master/<content-repo>"
  fileBucket = "<s3-bucket>"; filePrefix = ""; fileRegion = "<aws-region>"
  executionLogStorage = "s3"        # s3 | mysql；非法/缺失默认 mysql
[awsCert] roleName = "<cross-account-role>"
```

`GetExecutionLogStorage()` 启动读取一次，**切换需滚动重启**。

## 4.2 InternalToken 与轮换（middleware/internal_token_check.go，逐行口径）

```go
// 常量
InternalCheckRedisExpire = 3605  // 秒
InternalToken            = "<token-fixed-value>"   // Redis 值（不是头名！）
MasterOutboundTokenKey    = "<master-outbound-token-key>"   // master→其他服务的自身 token（Redis key 名）
// 头名: common.HeaderInternalTokenKey = "InternalToken"（Swagger 写的 X-Internal-Token 是错的）

func InternalTokenCheck() core.HandlerFunc {
    放行: /ping、/metrics、/internal/token、/debug* 前缀、env==dev
    校验: value := c.GetHeader("InternalToken")
          interalToken, err := rdb.Get(value)
          err != nil || interalToken != "<token-fixed-value>" → 403 "token认证失败"
}
func SetMasterOutboundToken()  // master 自身出站 token：每 3605s
    "<master-outbound-token-key>" + HmacSHA256(unixnano, <内部固定关键字>)   // 关键字为代码常量，此处不列明
    → SET <master-outbound-token-key> <value> EX 3605
func GenerateSelfAccessToken()  // 外部调用 token：每 1802s（半 TTL 轮换，旧 key 仍有效 ~TTL/2）
    tokenKey = "<access-token-prefix>:" + HmacSHA256(unix, keyword)
    SET tokenKey "<token-fixed-value>" EX 3610
    SET <access-token-pointer-key> tokenKey EX 3610     // 指针 key
func GetSelfAccessToken()   // GET /internal/token 用：读指针 key
```

**重建契约**：调用方拿到的 token 是 Redis **key**；放行判断是 GET(key)=="<token-fixed-value>"。三处（本中间件、ops-pipeline 的 token 获取、ops-gateway 透传）必须一致。

## 5. Web 层

### 5.1 core.Router（所有 handler 的统一签名）

```go
type HandlerFunc func(c *Context)          // core.Context 包装 *gin.Context
// 用法: middleware.WithJSONResp(func(c *core.Context) (interface{}, error) {...})
// wrapHandler: gin.HandlerFunc { hd(ContextTransform(ctx)) }
// Router.Group/Use/GET/POST/... 逐一转发到 gin 对应方法
```

### 5.2 路由全表（router/router.go；中间件链 InternalTokenCheck → Context → Recovery → Audit → Prom）

`/ping`、`GET /internal/token`（controller.GetInternalToken → middleware.GetSelfAccessToken）、`/swagger/*any` 例外注册。

**/api/v1**（Legacy + 少量 project 端点，双注册见 §5.3）：

| 组 | 端点 → handler |
|----|----------------|
| playbook | `POST /ansible/playbook`→PlaybookExec；`GET /ansible/cluster`→GetCluster；`GET /ansible/task/list`→PlaybookTask；`GET /ansible/result/:id`→PlaybookResult；`GET /ansible/result/playbook/:playbookId`；`GET /ansible/result/export/data/:id`；`POST /hosts/check`→HostsCheck |
| collection | `GET /collection/list`、`POST /collection`、`DELETE /collection/:taskId` |
| scheduled | `GET/POST/PUT/DELETE /scheduled/task*` + `POST /scheduled/task/run/:id` |
| cluster | `GET/POST/PUT/DELETE /ansible/cluster*` + `POST /ansible/cluster/autoscaling`→UpdateClusterAutoscaling |
| middleware | `GET /middleware/changeHistory`、`POST /middleware/exec` |
| project（v1 前缀也注册） | `POST /ansible/project/exec`→ProjectExec；`POST /ansible/project/sync`→SyncProjectToClusters；`GET /ansible/stats|catalog|files`；`POST /ansible/files/upload` |

**/api/v2**（新平台，ops-pipeline 实际调用面）：

| 端点 → handler | 说明 |
|---------------|------|
| `POST /ansible/project/exec`→ProjectExec | §8 |
| `POST /ansible/project/sync`→SyncProjectToClusters | 全 v2 agent git pull（返回 total/success/failed） |
| `GET /ansible/task/list`→ProjectPlaybookTask | 只查 version=ops-pipeline-v2 |
| `GET /ansible/task/environments`→ProjectTaskEnvironments | 快照 env 去重 |
| `PUT /ansible/task/:id/host-snapshots`→UpsertProjectTaskHostSnapshots | 补写快照 |
| `GET /ansible/result/:id` / `:playbookId` | 单任务 / 聚合 |
| `GET /ansible/task/:id/log?offset=&limit=`→GetTaskExecutionLog | §9 游标 |
| `GET /ansible/task/:id/log/download`→DownloadTaskExecutionLog | S3 流式下载 |
| `GET /ansible/stats` / `GET /ansible/catalog` / `GET/POST /ansible/files*` | 统计 / agent 项目树 / 文件 |
| `GET/POST/PUT/DELETE /ansible/cluster*` | v2 集群 CRUD（ListProjectCluster 等 handler 过滤 version） |

### 5.3 WithJSONResp（middleware_jsonresponse.go）

```go
// data==nil → 空 map；err 类型分流：
// *errorx.BaseError → Response{Code: e.Code(), Msg: e.Error(), TraceId, Data}
// 其他 error        → errorx.NewError(errorx.ServerError, err.Error()) 同构
// 成功              → Code=HttpCustomizeCodeOK(0), Msg="success"
type Response struct{ Code int; Msg, TraceId string; Data interface{} }
```

错误码（internal/common/errorx）：`0 OK / -1 Fail / 4 NoPermission / 5 NoAuth / 10000 UnknownError / 10001 ServerError / 10002 ParamError`。

## 6. 集群缓存与 IP 路由（cache/ansible_cluster.go，完整行为）

```go
type Cluster struct { Cluster dao.ClusterInfo; Client *ansible_agent_call.Client; CidrsNet []*net.IPNet; CacheKey string }
var clusterCache = &ClusterCache{ClusterMap: map[string]Cluster{}}  // RWMutex

func ClusterRun()  // 启动全量 + 手动刷新入口
    dao.GetAllCluster("") → mapset diff（新增 AddCluster / 交集 UpdateCluster / 删除 DeleteCluster）

AddCluster(cluster):
    newClient: WithToken(cluster.Token) + WithBaseURL(cluster.Addr)  // 失败 → "ansible client init faild"
    privateKeysAnalyze: unmarshal private_keys JSON → 逐个 GetSecretManageValue(密钥引用) 解密 password
    key = clusterCacheKey(cluster) = version(空→"legacy") + "::" + GetKey()
    GetKey() = fmt.Sprintf("%s-%s-%s-%s", Provider, UserId, Region, VpcId)   // dao/ansible.go:44
UpdateCluster: 同 key 且 UpdatedAt 相同 → "no update"；先 delete 后写
GetProjectClusterByIP(ip) / GetLegacyClusterByIP(ip):
    getClusterByIP(ip, accept):
      accept = Project: version==config.GetClusterVersion()；Legacy: isLegacyVersion
      遍历全部集群 × CidrsNet: ipNet.Contains(ip) → 最长前缀 ones 最大者胜出
      无 CIDR 命中 → 名为 "default" 的集群兜底（限当前 accept 域）；否则 false
GetProjectClusterFromCache(key) = GetCluster(version::key)
getClusterFromCacheByK8sClusterName: strings.Split(K8sClusterNames, ",") 精确匹配
```

**重建契约**：缓存 key 格式 `version::provider-user-region-vpc`（version 空串归一化为 `legacy`）——`GetClusterByBaseKeyAndVersion` 与 `ClusterRun` diff 都依赖它。

## 7. agent 客户端（ansible_agent_call/，8 个方法）

文件：`api.go`（v1：PlaybookRun `POST /api/v1/playbook/exec`、CheckHostsRun `POST /api/v1/hosts/check`）与 `project.go`（v2）：

| 方法 | agent 端点 | 关键请求字段 | 成功判定 |
|------|-----------|-------------|---------|
| ProjectExec | `POST /api/v1/project/exec` | AgentProjectExecInput{TraceID(header X-Trace), ExecType"playbook"/"role", ExecutionMode, Target, FileSource, FileName, LocalPath, OutputFormat, Inventory[], ExtraVars, PrivateKeys[], Forks, Verbose, MaxFailPercent, DestPath/FileMode/FileOwner/FileGroup, SourceBranch, RequestedCommit} | HTTP 200 && code==0 && data.jobId != ""（空 jobId 报错） |
| PrepareProjectSource | `POST /api/v1/project/source/prepare` | {SourceBranch, RequestedCommit?, TraceID} | data!=nil && Fresh && CheckoutReady && ResolvedCommit!=""（否则 invalid snapshot） |
| ProjectSync | `POST /api/v1/project/sync` | — | data!=nil |
| UploadProjectFile | `POST /api/v1/project/file` | multipart（io.Pipe 流式：fileName 字段 + file part） | code==0 |
| GetProjectJob | `GET /api/v1/project/job/{jobId}` | — | data.Job.Status ∈ RUNNING/SUCCESS/FAILED |
| GetProjectJobLog | `GET /api/v1/project/job/{jobId}/log?offset&limit` | — | AgentProjectLogChunk{chunk, offset, nextOffset, totalSize, done, status} |
| ArchiveProjectJob | agent 归档确认端点 | — | 归档 ack |
| PlaybookRun（v1） | `POST /api/v1/playbook/exec` | PlaybookRunInput | HTTP 200 |

agent envelope：`{code, msg, traceId, data}`。

## 8. ProjectExec 编排（services/project_exec.go，逐 stage）

```go
// 常量
projectExecutionModeClusterSequential = "cluster_sequential"

func ProjectExec(param *model.ProjectExecParam) (output, retErr):
  defer: 记录 timing{stage:"total", duration_ms, success, inventory_count, cluster_count, task_id}
  1. projectExecTypeCode(execType)     // "playbook"→7 "role"→8 "file"→9（task.playbook_exec_type）
     projectOutputFormat / projectExecutionMode（默认并行）/ effectiveMaxFailPercent
     execType==file 且 DestPath=="" → "destPath is required for file exec"
     prepareProjectFileExec(param)  // fileKey→S3 key 解析、LocalPath 准备
  2. route（timing stage:"route"）:
       for ip in Inventory: cache.GetProjectClusterByIP(ip) → clusterTargets[GetKey()] += ip
       无集群 → fmt.Errorf("no ansible cluster found for IP %s", ip)
  3. source（timing stage:"source_prepare"）: prepareProjectExecutionSource(clusterTargets, TraceID) → §8.2
  4. playbookId = middleware.RandomString(20)
     extraVars = projectExtraVars(param, maxFailPercent)
     hostSnapshots = normalizeProjectHostSnapshots(Inventory, HostSnapshots):
       按 HostIP 去重；source 缺省 "cmdb"；inventory 有而快照没有 → {HostIP, Source:"inventory"}
     forks: cluster_sequential → "1"；否则 param.Forks>0 → strconv
  5. for clusterKey in clusterKeys（顺序）:
       cluster = cache.GetProjectClusterFromCache（丢失 → "cluster disappeared after source prepare"）
       projectExtraVarsForCluster: out["ansible_user"] = clusterRemoteUser(cluster)
         // cluster.RemoteUser 非空优先；空按 provider: aliyun/alicloud→root，其他→ec2-user
         // 注释明确：调用方的 ansible_user 永不覆盖集群配置
       taskRecord = dao.TaskInfo{ JobName, JobDescribe=BPMTicket, Hosts=join(ips,","),
         FileName=projectTaskFileName(param), Status:"IN PROGRESS", PlaybookExecType=&execType,
         MaxFailPercent, CmdContent, ScriptExecutionParameters=projectExecMetadata(param,source),
         PlaybookExtraVars=extraVarsJSON, Dest, PlaybookId, Creator, Version=TaskVersionOpsPipelineV2 }
       taskResult = dao.TaskResultInfo{Host: ips[0], AnsibleKey: clusterKey,
         ClusterName: cluster.Cluster.Name, Stdout: "queued: preparing project execution"}
       clusterSnapshots = NewTaskHostSnapshotInfo(0, clusterName, hostSnapshots[ip])...
       dao.CreateProjectTaskRecords(taskRecord, taskResult, clusterSnapshots)  // 事务（timing stage:"db_records"）
       go startProjectExecJob(input{TaskID, TaskResultID, ClusterKey, Inventory, Param 副本,
          OutputFormat, ExtraVars=clusterExtraVars, Forks, MaxFailPercent, Source, TraceID})
  6. return &ProjectExecOutput{TaskId: lastTaskId, PlaybookId, ProjectBranch: source.Branch, CommitHash: source.Commit}
```

### 8.2 源一致性协议（services/project_exec_source.go，完整逻辑）

```go
func prepareProjectExecutionSource(clusterTargets map[string][]string, traceID) (source, keys, err):
  keys = sort(clusterTargets keys)              // 确定性 resolver 选择
  for key: cluster = GetProjectClusterFromCache; Client==nil → err
           clusterBranch = cluster.Cluster.ProjectBranch
           空 → "projectBranch is not configured for ansible cluster %s"
           不一致 → "target ansible clusters use different project branches: %s=%s, %s=%s"
  resolver = keys[0]:
    resolver.Client.PrepareProjectSource{SourceBranch: branch, TraceID}
    → snapshot = {Branch, Commit: ResolvedCommit, RepoFingerprint, ResolverCluster}
    validatePreparedProjectSource: SourceBranch==branch && Fresh && CheckoutReady
                                   && Commit!=""（timing{role:"resolver"}）
  follower = keys[1:]:
    PrepareProjectSource{SourceBranch, RequestedCommit: snapshot.Commit}   // 精确 commit
    validate: ResolvedCommit==snapshot.Commit && RepoFingerprint==snapshot.RepoFingerprint
              （timing{role:"follower"}）
```

该 snapshot 写进 `task.ScriptExecutionParameters`（`projectExecMetadata`），执行期由 §8.3 的 source 校验消费。

### 8.3 异步收敛：controller.ProjectJobUpdate（project_job.go）

```go
for { pollProjectJobs(); sleep 2s }
pollProjectJobs():
  tasks = dao.GetProjectTasksInProgress()           // status=="IN PROGRESS" AND version==v2
  for task:
    results = dao.GetResultByTaskId(task.ID); len==0 → skip（不是立即置终态）
    allDone, anyFailed = true, false
    expectedBranch, expectedCommit = expectedProjectSource(task.ScriptExecutionParameters)
    for result:
      result.Finished==1 → if Failed||Unreachable: anyFailed；continue
      result.AnsibleJobId=="" → allDone=false; continue
      cluster = GetProjectClusterFromCache(result.AnsibleKey)（缺失→allDone=false）
      jobOut = cluster.Client.GetProjectJob(result.AnsibleJobId)
      job.Status ∈ {SUCCESS,FAILED} → services.EnsureTaskExecutionLog(task.ID, result)  // 归档行
      // ★ 源校验（正确性核心）:
      expectedBranch!="" && expectedCommit!="" && (job.Source==nil ||
        job.Source.SourceBranch!=expectedBranch || job.Source.ResolvedCommit!=expectedCommit)
        → UpdateTaskResult{Finished:1, Failed:true, Stderr/Stdout:"agent job source mismatch: branch=%s commit=%s, expected …"}
        → anyFailed；continue
      job.Progress != nil → dao.UpsertTaskProgress（phase/mode/percent/total|completed|success|failed|unreachable Hosts/
                            currentTask/completedUnits/totalUnits）
      switch job.Status:
      case "SUCCESS":
        claimed = dao.ClaimTaskResultFinalization(result.ID)   // 抢到才允许落终态（幂等）
        !claimed → allDone=false
        hostResults = buildProjectHostResults(task, result, jobOut.Data.Log, job.Error, job.Progress)
          // 有 Stats/hostStats: buildProjectHostResults 按 hostStats 拆 per-host 行 +
          // formatProjectHostRecap("host: ok=N changed=N failed=N unreachable=N")
          // 无 stats: parseProjectTextHostResults(logText, hosts) 从 PLAY RECAP 文本解析
        projectHostResultsForStorage(hostResults, progress, storage):
          storage=="s3" → stdout 换成摘要（truncateProjectResultSummary 2048）；正文只留在 S3
        persistProjectHostResults(seedID, rows)  // 失败 → ReleaseTaskResultFinalization + allDone=false
        projectHostResultsFailed(rows) → anyFailed
        （无 hostResults 分支: buildJobSummary(stats) + joinJobOutput(summary, projectLogBodyForStorage(log))）
        job.FinishedAt/StartedAt → dao.UpdateTask{Duration}
      case "FAILED":
        anyFailed=true; 同上 claim 流程; stderr=truncateProjectResultSummary(job.Error)
      default: allDone=false
    allDone → UpdateTask{Status: anyFailed? "FAILED":"FINISH",
                          FailReason: anyFailed? "one or more project jobs failed":""}
```

**truncate 口径**：`truncateLog` 65535（task_result.stdout 上限）；`truncateProjectResultSummary` 2048。

## 9. 执行日志体系（services/execution_log.go）

常量与状态机：

```go
defaultExecutionLogPrefix    = "ops-pipeline/execution-logs"   // ansibleProject.logPrefix 可覆盖
defaultExecutionLogChunkSize  = 256 << 10   // 256 KiB（读 agent 分块）
maxExecutionLogChunkSize      = 1 << 20
maxExecutionLogArchiveSize    = 20 << 30    // 单任务日志归档上限 20 GiB
maxExecutionLogHydrationSize  = 64 << 20
log_status: LOCAL → (PENDING) → RETRYING(带 next_retry_at) → READY(archived_at) → agent_archived_at
```

```go
func EnsureTaskExecutionLog(taskID, result)  // 幂等建行：taskID!=0 且 AnsibleJobId!=""
    → dao.EnsureExecutionLog({TaskId, AnsibleJobId, AnsibleKey, ClusterName, LogStatus: LOCAL})

func ExecutionLogArchiveWorker():
  ticker 5s:
    reconcileMissingExecutionLogs()          // finished 但无归档行的 result 补建
    for i:=0; i<10 && archiveOneExecutionLog(); i++ {}   // 每轮至多 10 条
    ackReadyExecutionLogs()                  // 20 条 READY 未 ack → agent ArchiveProjectJob

func archiveOneExecutionLog() bool:
  record = dao.ClaimExecutionLogArchive()    // LOCAL 或 (RETRYING && next_retry_at<=now)
  err := archiveExecutionLog(record):
    cluster = GetProjectClusterFromCache(record.AnsibleKey)
    tmp = os.CreateTemp("ansible-execution-log-*.log"); hash = sha256.New()
    for:
      out = cluster.Client.GetProjectJobLog(jobId, written, 256KiB)
      游标自洽校验: out.Offset==written && NextOffset==written+len(chunk)（否则 invalid agent log cursor）
      io.MultiWriter(tmp, hash).Write(chunk)
      Done → break；NextOffset==written && chunk=="" → "agent log cursor stalled"
    uploadProjectFileStreamWithLimits(ctx, s3, bucket, executionLogObjectKey(record),
        tmp, max=20GiB, part=16MiB)          // §11 的同一上传器
    HeadObject: ContentLength == objectSize == written（三数一致才 READY）
    dao.MarkExecutionLogReady(record.ID, {bucket, object_key, s3_uri, raw_size, object_size,
                                          sha256, etag, archived_at})
  失败: dao.MarkExecutionLogRetry(ID, retryCount+1,
        next_retry_at = now + min(2^min(n,9), 15min) 秒, err)   // 指数退避上限 15 分钟

func executionLogObjectKey(record) = "<logPrefix>/YYYY/MM/DD/task-<taskID>/<ansibleJobId>.log"（UTC 日期）

func GetTaskExecutionLog(taskID, offset, limit) → ExecutionLogChunk:
  normalizeExecutionLogLimit(limit)         // 默认 64 KiB/call
  行存在且 READY → readArchivedExecutionLog: S3 Range(GetObject) [offset, offset+limit)
  否则 → agent GetProjectJobLog + legacyExecutionLogChunk（v1 兼容: 拼 task_result.stdout/stderr）
  trimExecutionLogUTF8                       // 截断处回退到 UTF-8 边界
  applyExecutionLogMetadata → 返回 {chunk, offset, nextOffset, totalSize, done, source,
      logStatus, s3Uri, objectKey, sha256, archivedAt}
func OpenTaskExecutionLog(taskID) → 下载流（S3 GetObject 全量）
```

`executionLogStorage` 开关语义（docs/ansible-execution-log-rollout.md 原文口径）：`s3`=正文只在 Agent/S3，MySQL 仅主机状态/recap/短错误摘要；`mysql`=兼容模式（正文写 task_result）；**非法或缺失默认 mysql**（防升级后静默停止兼容写入）；只影响 v2 project 任务；切换需滚动重启；切换不回灌历史。S3 前置：PutObject/GetObject/AbortMultipartUpload + ListMultipartUploads；Bucket 加密 + Versioning；Lifecycle ≥ 审计要求；不得对日志前缀配 1 天删除。

## 10. v1 兼容面（services/playbook.go 1200+ 行，概要）

- `PlaybookExec`：v1 参数（命令/脚本/模板/旧文件/K8s/终止 6 类 exec_type 1–6）→ `GetLegacyClusterByIP` 路由 → agent `PlaybookRun` + `CheckHostsRun` → task/task_result（version 空）。
- `controller.AnsibleAsyncJobUpdate`：v1 版的 job 轮询（`GetResultByJobIdIsUndone`）。
- K8s exec（`k8sAddr`）、pod 操作（controller/pod.go）、中间件操作（`POST /middleware/exec` 写 `middleware_change_history`：createTopic/deleteTopic/rollingChangeKfkEc2…）、collection、scheduled_task CRUD。
- 重建优先级：v2 链路全量 > v1 只读兼容（task list/result）> v1 执行兼容（按需）。

## 11. 文件域（services/project_file.go + project_file_upload.go）

```go
const MaxProjectFileSize = 1 << 30                      // 1 GiB
      MaxProjectFileRequestSize = MaxProjectFileSize + (1 << 20)   // 请求体上限（+1 MiB multipart 开销）
      projectFileUploadPartSize = 16 << 20              // 16 MiB part
      defaultProjectFilePrefix = "ops-pipeline/files"; defaultProjectFileLimit=50; maxProjectFileLimit=200

func UploadProjectFile(input{Context, OriginalName, Reader, UploadID, OnProgress}):
  key, fileName = newProjectFileObjectKey(prefix, originalName, now, uploadID)
  size, etag = uploadProjectFileStream(ctx, s3, bucket, key, reader, onProgress)
  → ProjectFileItem{FileName, OriginalName, FileKey=key, S3Uri, Size, ETag, UploadID, UpdatedAt}

func uploadProjectFileStreamWithLimits(reader, max, partSize):
  limited = newProjectFileSizeReader(reader, max)   // 超限检测: remaining==0 后再 Read 1 字节，
                                                    // 读到数据 → ErrProjectFileTooLarge
  首 part 读满？ n < partSize → 单 PutObject（buffer[:n]）
  否则 multipart: CreateMultipartUpload → 循环 UploadPart(16MiB buffer) → Complete；错误 Abort
  onProgress 阶段: single_put_started / part_uploaded{Bytes, Parts} / completed

ListProjectFiles(q, limit): ListObjectsV2 分页（pageSize 1000），按 UpdatedAt 排序，limit 默认 50 ≤200
prepareProjectFileExec: fileKey → 转发给 agent 的 fileName/localPath（fileSource="upload"）
```

## 12. DAO 层（9 表全量函数清单）

| 表 | 关键函数（dao/*.go） |
|----|---------------------|
| task | `GetTaskByQuery()`（分页+status/creator/file/hosts 筛选）、`ScriptOrPlaybookIsRunning()`、`GetTaskByPlaybookId()`、`GetProjectTasksInProgress()`、`CreateProjectTaskRecords()`（事务：task+result+snapshots）、`UpdateTask()` |
| task_result | `GetResultByTaskId()`、`GetResultByJobIdIsUndone()`、`UpdateTaskResult()`、`ClaimTaskResultFinalization()`/`ReleaseTaskResultFinalization()`（幂等终态锁）、`FinalizeClaimedTaskResult()`、`persistProjectHostResults` |
| task_host_snapshot | `NewTaskHostSnapshotInfo()`、批量创建、upsert、backfill 读取（无快照的 v2 任务、200 IP/批 CMDB） |
| task_progress | `UpsertTaskProgress()`（每 task 一行） |
| cluster | `GetAllCluster(version)`、`GetAllClusterExceptVersion`、`GetClusterList(带筛选)`、`Create/Update/DeleteCluster(+ExceptVersion)`、`GetKey()` |
| scheduled_task | `GetScheduledTaskByStatus(1)`、CRUD |
| task_collection | CRUD（删除走 `Unscoped().Delete()` 物理删） |
| middleware_change_history | 记录/查询 |
| ansible_execution_log | `EnsureExecutionLog()`（幂等）、`ClaimExecutionLogArchive()`、`MarkExecutionLogRetry()`、`MarkExecutionLogReady()`、`GetReadyExecutionLogsNeedingAgentAck(20)`、按 task/job 查询 |

分页统一 `PageList(db, param.ListParam)`；排序 `createTime→created_at`，ascending=true 升序默认降序。字段级 DDL 见 [06-data-model.md](06-data-model.md)。

## 13. cron 计划任务（task/scheduled_task.go，完整行为）

```go
task.Run(): c := cron.New(cron.WithSeconds()); go scheduledTask(c, &exit)
ScheduledTaskCronMap = map[uint]{EntryID, ScheduledTaskInfo}   // 进程内 diff 状态

scheduledTask 循环（10s）:
  records = dao.GetScheduledTaskByStatus(1)   // err → panic（启动期）/ log（运行期）
  启动: 全量 addTask
  diff:
    UpdatedAt 变化 → c.Remove + addTask（"update task"）
    新 ID → addTask（"add task"）
    map 有 records 无 → c.Remove + delete（"delete task"）
  exitTask → 全量 Remove 退出（多处内联检查，任何分支退出前都清）

addTask(record):
  json.Unmarshal(record.RequestBody) → *PlaybookExecParam
  record.QueryUri != "" → setRequestBody:
    getInternalToken(): Redis Keys("<ops-internal-token-prefix>*") → 取首个 TTL>5 的 key
    client.GetServiceTreeList(queryUri, token) → hosts.Data.Ahihosts
    → requestBody.TargetServers = [{PrivateIP, Provider, UserID, Region, VpcID}]
  requestBody.Creator = record.Creator
  c.AddFunc(record.ScheduledTime, controller.PlaybookExecClient{RequestBody}.TaskPlaybookExec)
```

## 14. 构建与运行

```bash
go build -o cmd/ansible_master cmd/main.go
env GOOS=linux GOARCH=amd64 go build -o cmd/ansible_master cmd/main.go    # 部署交叉编译
./cmd/ansible_master -c etc/dev.toml        # env=dev 时 InternalToken 全放行
./cmd/ansible_master -V
swag init -g cmd/main.go -o docs --parseDependency --parseInternal        # Swagger 重生成
go mod vendor
# 测试
go test ./internal/apiserver/cache/ ./internal/apiserver/services/ ./internal/apiserver/controller/ ./internal/apiserver/ansible_agent_call/
```

部署：AWS CodeDeploy（`codedeploy/ansible_master/`：appspec.yml → ApplicationStart: Scripts/update.sh timeout 180；systemd `ansible_master.service`）。详见 [08-deployment.md](08-deployment.md) §3。

## 15. 从零重建的操作顺序（本仓库视角）

1. Go 工程 + `GOPRIVATE=<内部 VCS 域>/*` + go-common v1.2.9 引入。
2. `core.Router` + `ContextTransform` + `WithJSONResp` + `errorx`（§5）——先立统一 handler 签名。
3. `config.CfgFile` + `rdb` + go-common mysql/log/secrets 装配（§3 顺序，含 <secrets-session-token-key> 依赖）。
4. dao：以 `docs/schema.sql` 为准建 9 表 GORM 模型 + 迁移链执行（[06-data-model.md](06-data-model.md) §3）。
5. `cache/ansible_cluster`（§6 全函数 + mapset diff 的 ClusterRun）。
6. `ansible_agent_call` 8 方法（§7）。
7. `services/project_file*`（§11 上传器先于 exec：file 类型依赖它）。
8. `services/project_exec_source`（§8.2 源一致性协议——**测试必须覆盖 resolver/follower/repoFingerprint 不一致**）。
9. `services/project_exec`（§8）+ `controller/project_job.go`（§8.3 收敛轮询——测试覆盖 source mismatch / claim 幂等 / 无 stats 文本解析）。
10. `services/execution_log`（§9）+ 归档 worker 测试（游标自洽 / retry 退避 / HeadObject 校验）。
11. v1 兼容面按需（§10）+ cron（§13）。
12. InternalToken 三件套（§4.2）+ Prometheus metrics + Audit。
13. Swagger 注释**这次补全 v2**（现状 BasePath/注释只覆盖 v1，官方文档明确调用方以 router + docs 为准——重建时应消除该分裂）。

## 16. 已知风险 / 注意（核对代码得出）

- Swagger `@securityDefinitions` 写的是 `X-Internal-Token`，实际头是 `InternalToken`（[07-contracts.md](07-contracts.md) §2.2）。
- `InternalTokenCheck` 里 `c.Next()` 在 else 分支内——403 路径靠 `c.Abort()` 生效，行为正确但重建时注意别把 Abort 漏了。
- `clusterCacheKeyFor` 对 version 空串归一化 `legacy`；`isLegacyCluster` = 空或 != 当前配置 version。改 `cluster.version` 配置值会瞬时改变 Legacy/Project 划分——生产不动这个配置。
- prod `ginMode=debug`、`audit.close=true`（现状），重建时评估改 release/开 audit。
- `GetKey()` 用 `UserId`（无下划线）字段拼接 `provider-{userId}-{region}-{vpcId}`，是路由键的权威实现（dao/ansible.go:44）。
- 定时任务 `getInternalToken` 依赖 `<ops-internal-token-prefix>*` 前缀的 Redis key（ops 平台写入），是跨系统隐式契约。
- 