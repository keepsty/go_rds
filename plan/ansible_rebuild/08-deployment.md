# 08 · 部署与运维（拓扑 / 顺序 / Nginx / 密钥 / Runbook）

> 前置阅读：[01-architecture.md](01-architecture.md)、[07-contracts.md](07-contracts.md)

---

## 1. 部署拓扑

```text
                     ops-pipeline.<prod-domain>
                            │
              ┌─────────────┴──────────────┐
              │ 前置 Nginx                  │
              │  · 静态 dist + SPA fallback │
              │  · /api /auth /ping /webhook → ops-pipeline:8090
              │  · /api/v1/ansible/files/upload 精确 location（流式，§4.1）│
              └─────────────┬──────────────┘
                            ▼
                    ops-pipeline :8090 (systemd)
                            │ Authorization=ops token + InternalToken + X-Trace 双发
                            ▼
              ops-gateway（https://<ops-gateway-domain>/ops-gateway/v1）
              └ /ops-gateway/v1/ansible-master/api/v2/ansible/files/upload 精确 location（流式）
                            ▼
                    ansible_master :8900 (CodeDeploy + systemd)
                    ├─► MySQL ansible_master 库（两服务共库）
                    ├─► Redis（InternalToken/<secrets-session-token-key>/<master-outbound-token-key>/<access-token-prefix>:*/<ops-internal-token-prefix>*）
                    ├─► S3 <s3-bucket>（files/ + execution-logs/）
                    ├─► CMDB（cmdbAddr）/ AWS ASG（awsCert.roleName）
                    ▼
        dev-agent:8081 / sit-agent:8082 / prod-agent:8083
                    └─ /opt/<content-repo>（git pull dev/sit/master）─SSH become root─► 目标主机

Bitbucket Server ──Webhook──► https://ops-pipeline.<prod-domain>/webhook/bitbucket
```

## 2. 发布顺序（铁律）

**带 DB 迁移**（必须先行）：

```
① 执行迁移（06 §3 全链中新增的部分）
② 部署 ansible_master（先：pipeline 依赖 master 的新表/新字段）
③ 部署 ops-pipeline
④ 部署 ops-pipeline-web
⑤ 上线后动作（backfill 循环等）
```

**无迁移日常发布**：建议 master → pipeline → web（pipeline 透传面最宽，最后发布缩小 404 窗口）。
**agent API 变更**：先 agent（兼容旧字段）→ 再 master/pipeline 同步。

## 3. 各组件部署方式

### 3.1 ansible_master — AWS CodeDeploy

- `codedeploy/ansible_master/appspec.yml`：`version 0.0 / os: linux / hooks: ApplicationStart → Scripts/update.sh (timeout 180)`。
- `build.sh`：`env GOOS=linux GOARCH=amd64 go build -o cmd/ansible_master cmd/main.go`。
- `Contents/prod.toml` 随包发布（只含密钥引用，无明文密钥）；`Contents/ansible_master.service` systemd。
- 交叉编译产物 + appspec 组成 CodeDeploy application。

### 3.2 ops-pipeline — systemd

- `ops-pipeline.service` + 二进制 + `etc/<env>.toml`；`-c` 指定配置。
- 部署后 `bash scripts/smoke-test.sh` 冒烟。
- lint 二进制就绪：`scripts/install-lint-tools.sh` 或 `download-lint-tools.sh`。

### 3.3 ops-pipeline-web — 静态托管

- `npm run build` → dist → Nginx 静态目录；SPA history fallback（try_files → /index.html）。
- 同域部署免 `VITE_API_BASE`；跨域时配置。

### 3.4 ansible-agent

- 平台 Agents 页 deploy（`POST /agent/:env/deploy` → agent `/api/v1/playbook/run` 自滚动更新）或手工部署。
- `[ansibleProject]` 配置块（07 §4.4）；`projectPath=/opt/<content-repo>`。

## 4. Nginx 关键配置

### 4.1 1 GiB 上传流式（两层各一个精确 location，缺一退化）

```nginx
# ops-pipeline 前置 —— 代理 /api/v1/ansible/files/upload 的 location：
location = /api/v1/ansible/files/upload {
    client_max_body_size 1025m;          # 1 GiB + 1 MiB multipart 开销（与应用请求体上限一致）
    client_body_timeout 1800s;
    proxy_http_version 1.1;              # 无 Content-Length 的 chunked 流式必需
    proxy_request_buffering off;         # ★ 核心指令：不落盘缓冲
    proxy_read_timeout 1800s;
    proxy_send_timeout 1800s;
    proxy_pass http://ops_pipeline_upstream;
}

# ops-gateway 前置 —— 也可只在宽 location 内为该 URI 加精确匹配：
location = /ops-gateway/v1/ansible-master/api/v2/ansible/files/upload {
    client_max_body_size 1025m;
    client_body_timeout 1800s;
    proxy_http_version 1.1;
    proxy_request_buffering off;
    proxy_read_timeout 1800s;
    proxy_send_timeout 1800s;
    proxy_pass http://ops_gateway_upstream;
}
```

说明（docs/nginx-upload-streaming.md 原文口径）：`proxy_buffering off` 管的是**响应**缓冲，本接口响应很小，不是必需项；漏配 `proxy_request_buffering off` 的任何一层都会整文件落盘再转发，流式链路失效。

### 4.2 常规反代要点

- `/api/`、`/auth/`、`/ping`、`/webhook/` → 127.0.0.1:8090（或 upstream）。
- Webhook：放行 Bitbucket Server 出网网段；保留 `X-Hub-Signature` 头（不被代理剥掉）。
- 当前日志为轮询（1s+游标），无 SSE；若未来改 SSE 需响应方向 `proxy_buffering off`。

## 5. 密钥管理表

| 密钥 | 形式 | 位置 | 解析方 |
|------|------|------|--------|
| MySQL 口令 | 密钥引用（内部语法） | master prod.toml | go-common secrets（需先取 Redis `<secrets-session-token-key>` 建 session） |
| Redis 口令 | 密钥引用（内部语法） | 同上 | 同上（匿名 secrets client） |
| cluster 私钥密码 | 密钥引用（内部语法） | cluster 表 private_keys JSON | master `GetSecretManageValue`（带 secrets-session-token session） |
| ops-gateway token | 密钥引用（非 dev）/ 明文（dev） | pipeline `[ops].token` | pkgs/secretmanager |
| agent X-Token | 明文 | pipeline `[[agents]].token` / master cluster 表 `token` | — |
| InternalToken | Redis key（运行时） | `<access-token-prefix>:*` / 指针 `<access-token-pointer-key>` | — |
| JWT secret | 配置（密钥引用可） | pipeline `[auth.jwt].secret` | 启动时解析 |
| Microsoft OAuth | clientId/clientSecret/tenantId（密钥引用可） | pipeline `[auth.microsoftOAuth]` | 同上 |
| Bitbucket token | 配置（密钥引用可） | pipeline `[bitbucket].token` | 同上 |
| Webhook secret | 配置（密钥引用可） | pipeline `[webhook].secret` | 同上 |

AWS IAM：master 角色 —— S3（files + execution-logs 前缀的 PutObject/GetObject/AbortMultipartUpload/ListMultipartUploads）、SecretsManager、autoscaling、跨账户 `<cross-account-role>`；pipeline 角色 —— SecretsManager + git fetch 出网。

## 6. 故障 runbook

### 6.1 S3 故障 → 日志切 MySQL

```
1. master 配置 executionLogStorage = "mysql"
2. master 滚动重启；不要停归档 worker（RETRYING 记录继续重试 S3）
3. 发 canary 任务，确认 task_result 恢复保存 stdout/stderr 正文
4. S3 恢复且 RETRYING 清空 → 切回 "s3"，再次滚动重启
注意：切 mysql 只影响切换后完成的新任务；agent 未归档日志不会自动回灌 MySQL
```

### 6.2 Redis 故障

现象：pipeline→master 全部 403（InternalToken 无法生成/校验）；影响 = v2 执行入口全断；master 直连（旧 ops 域名）与 agent 不受影响。恢复即自愈（`GET /internal/token` 重新可取）。

### 6.3 agent 不同步 / 内容陈旧

```
1. Agents 页 ping → 确认存活
2. POST /agent/:env/sync {"force":true} → 看 GitSyncResult（commitHash/fetchedAt）
3. 核对 cluster.project_branch 与 agent [ansibleProject].gitBranch 一致（源一致性协议硬校验）
4. 终极：Agents 页 deploy（agent 自滚动更新）
```

### 6.4 日志读不到 / 游标不前进

```
1. 查 ansible_execution_log.log_status：LOCAL/RETRYING=走 agent 路径（正常可用）；
   READY=应读 S3
2. RETRYING 卡住 → 查 S3 IAM（PutObject/AbortMultipartUpload/ListMultipartUploads）与网络；
   next_retry_at 指数退避上限 15min
3. READY 但 S3 读失败 → 核对 object_key（<logPrefix>/YYYY/MM/DD/task-<id>/<jobId>.log）与 HeadObject 长度
```

### 6.5 Webhook 不触发 lint

```
1. Bitbucket webhook 页看投递记录（签名/网络）
2. 核对 secret 与 [webhook].secret 一致、事件在 allowedEvents
3. pipeline 日志查 repoCacheDir 是否可写、是否被放进 lint.workDir（会被 GC 连带删除）
4. 本地复现：bash scripts/test-webhook.sh [pr:from_ref_updated] [prId]
```

### 6.6 1 GiB 上传 413/超时

按 §4.1 逐层核对两个精确 location；再查 pipeline upload 通道（30 分钟）与 master S3 part 参数（16 MiB）。

## 7. 重建步骤（部署面清单）

1. 基础设施：MySQL / Redis / S3 / SecretsManager / IAM（§5）/ Nginx / 域名 / DNS。
2. agent ×3 部署（`[ansibleProject]`）+ infra 仓库建仓（[02-infra-repo.md](02-infra-repo.md) §6）。
3. 迁移 + 部署 ansible_master（§2 顺序）→ 注册 v2 集群（cluster 表）。
4. 部署 ops-pipeline（配置 + lint 工具 + 001/002 迁移 + smoke-test）。
5. Nginx：静态 + 反代 + 两个上传精确 location。
6. Bitbucket：webhook 注册 + 分支保护（Build Status key=ansible-lint 门禁）。
7. Azure AD 应用注册（Redirect URI 两条）→ SSO 联调。
8. 端到端验收（[09-rebuild-checklist.md](09-rebuild-checklist.md) §7 全链 + runbook 演练）。