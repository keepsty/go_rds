# 09 · 重建落地手册（M0→M5 里程碑 + 验收命令）

> 前置阅读：全部 00–08。每阶段给出：**产出物 → 关键契约 → 验收命令**。任一验收不过不进下一阶段。
> 单人全栈预估：M0 半天 / M1 3–5 天 / M2 1–1.5 周 / M3 3–5 天 / M4 2–3 天 / M5 3–4 天（约 4 周；v1 兼容面按需裁剪）。

---

## M0 — 基础设施（半天）

**产出**：MySQL 库 `ansible_master`（两账号最小授权）、Redis、S3 bucket（加密+Versioning+Lifecycle）、SecretsManager 条目、IAM 角色、Nginx 骨架+域名、lint 工具机（ansible-lint/shellcheck/flake8）。

**验收**：

```bash
# 两账号权限矩阵（pipeline 账号查 task 应被拒）
mysql -u ansible_master -e "SHOW TABLES IN ansible_master"
mysql -u ops_pipeline    -e "SELECT COUNT(*) FROM ansible_master.task"        # 期望: 拒绝
# S3（master 角色）
aws s3api put-object --bucket <s3-bucket> --key ops-pipeline/files/.probe --body /dev/null
aws s3api head-object --bucket <s3-bucket> --key ops-pipeline/files/.probe
# 密钥引用解析（两套各一次）
python3 -c "pass"  # 占位：实际用 go-common / pkgs/secretmanager 各写一次单测跑通
```

## M1 — 内容仓库 + agent（3–5 天）

**产出顺序**：[02-infra-repo.md](02-infra-repo.md) §6 六步（建仓 → 分支保护 → sre 巡检 playbooks → dba 中间件 → init_* 角色 → 锁版本）+ agent ×3（`[ansibleProject]`）。

**关键契约**：`ansible.posix==1.5.4`（core 2.11 约束）；分支 dev/sit/master 禁 push；Build Status key=`ansible-lint` 门禁（规则先开，M3 联动后生效）。

**验收**：

```bash
# 三环境 agent 检出 + 冒烟（任一 agent 上）
cd /opt/<content-repo> && git branch --show-current        # dev/sit/master 对应环境
ansible-playbook playbooks/sre/print-hostname.yml -i inventory/<env>/hosts.yml --check
# lint 全绿
ansible-lint playbooks/ roles/ && shellcheck scripts/**/*.sh && flake8 scripts/
grep -A3 "amazon.aws" collections/requirements.yml          # 版本已锁（不再缺 version）
# agent 配置核对
grep -A6 ansibleProject /etc/ansible-agent/config.toml     # gitBranch 与环境对应
```

## M2 — ansible_master（1–1.5 周）

**产出顺序**（[03-ansible-master.md](03-ansible-master.md) §15 十三步）：
配置/装配 → core.Router → dao 9 表 → cache → agent client 8 方法 → project_file（上传器）→ project_exec_source（源一致性）→ project_exec → project_job 收敛 → execution_log → v1 按需 → cron → InternalToken/metrics。

**关键契约**（写错全链返工）：

```go
// 缓存 key（version 空串→"legacy"）
clusterCacheKeyFor(version, baseKey) = version + "::" + baseKey
GetKey() = fmt.Sprintf("%s-%s-%s-%s", Provider, UserId, Region, VpcId)   // dao/ansible.go:44
// InternalToken 判定
GET(header("InternalToken") 的值) == "<token-fixed-value>"
// 源一致性三断言（resolver/follower 同一套）
Fresh && CheckoutReady && ResolvedCommit==预期 && RepoFingerprint==resolver
// truncate 口径
task_result.stdout 65535 / 失败摘要 2048 / 日志读取 64KiB / 归档 20GiB / agent 读块 256KiB
```

**验收**：

```bash
# 迁移与测试
mysql -u ansible_master ansible_master < docs/schema.sql    # + 5 个 migrations 按日期序
go test ./internal/apiserver/cache/ ./internal/apiserver/services/ \
       ./internal/apiserver/controller/ ./internal/apiserver/ansible_agent_call/
# dev 模式启动（InternalToken 放行）+ 三型执行
./cmd/ansible_master -c etc/dev.toml &
curl -s localhost:8900/ping
curl -s -X POST localhost:8900/api/v2/ansible/project/exec -H 'Content-Type: application/json' \
  -d '{"execType":"playbook","target":"playbooks/sre/print-hostname.yml","inventory":["10.x.x.x"],
       "creator":"you@<corp-domain-1>"}'    # → {taskId, playbookId, projectBranch, commitHash}
# 轮询到 FINISH 后核对落库
mysql -e "SELECT status,version FROM ansible_master.task ORDER BY id DESC LIMIT 1"      # FINISH / ops-pipeline-v2
mysql -e "SELECT COUNT(*) FROM ansible_master.task_host_snapshot WHERE task_id=<id>"
mysql -e "SELECT log_status,object_key,sha256 FROM ansible_master.ansible_execution_log"  # READY + 键 + hash
# 日志游标 + 下载
curl -s "localhost:8900/api/v2/ansible/task/<id>/log?offset=0" | jq '.nextOffset, .logStatus'
curl -s -o /tmp/t.log "localhost:8900/api/v2/ansible/task/<id>/log/download" && sha256sum /tmp/t.log
# file 分发三步（upload → exec file → 目标机核对权限）
curl -s -X POST localhost:8900/api/v2/ansible/files/upload -F file=@/tmp/sample | jq .data.fileKey
# cluster_sequential 跨两集群：确认两 jobId 且集群串行（forks=1）
# InternalToken：非 dev 配置下无头 403、有头（/internal/token 取）通过；停 Redis → 403 确认
```

## M3 — ops-pipeline（3–5 天）

**产出顺序**（[04-ops-pipeline.md](04-ops-pipeline.md) §15 十二步）：
secretmanager → store(001/002) → bitbucket(pr/build_status) → WebhookSignature → lint worker+4 linter → auth → agent client → ansible_master 31 方法+controller → pr 晋级 → cmdb → overview。

**验收**：

```bash
mysql -u ops_pipeline ansible_master < scripts/migrations/001_lint_results.sql
mysql -u ops_pipeline ansible_master < scripts/migrations/002_lint_results_per_pr.sql
go test ./...
# webhook 签名六用例（照 middleware_webhook_sig_test.go）
go test ./internal/apiserver/middleware/ -run TestWebhookSignature -v
# 本地端到端 lint
./ops-pipeline -c etc/dev.toml &
WEBHOOK_SECRET=xxx bash scripts/test-webhook.sh                 # pr:opened → lint 触发
bash scripts/test-webhook.sh pr:from_ref_updated 5
# lint 结果 + Bitbucket build status（页面上核对 SUCCESSFUL/FAILED 回写）
mysql -e "SELECT pr_id,commit_hash,target_ref,status FROM ansible_master.lint_results ORDER BY started_at DESC LIMIT 5"
# SSO 全链 + 非白名单域拒绝
# 晋级矩阵（dev→sit / sit→prod / commit 漂移拒 / 环境分支拒 / 重复拒——后端中文错误文案为校验输出）
# 透传执行 + 日志游标 + retry 还原
curl -s -X POST localhost:8090/api/v1/ansible/exec -H 'Content-Type: application/json' -d '{...}'   # 快照 source=cmdb
curl -s "localhost:8090/api/v1/ansible/tasks/<id>/log?offset=0" | jq '.nextOffset,.logStatus'
# backfill 幂等（重复调用到 tasksScanned=0）
bash scripts/smoke-test.sh     # 全绿
```

## M4 — 前端（2–3 天）

**产出顺序**（[05-ops-pipeline-web.md](05-ops-pipeline-web.md) §8 八步）：client.ts 三件套 → store/路由守卫 → 六个 api 域（TS 类型对齐）→ Overview → PRBoard/PRDetail → Agents → Ansible 域（LogTerminal 游标协议）。

**验收**：

```bash
npm run build        # tsc 零错误 + vite build
```

浏览器走查清单：
- [ ] 登录/登出/401 自动跳 /login；token 过期重登。
- [ ] PRBoard：lint 面板展示、FAILED 禁合并、promote 错误文案可读。
- [ ] AnsibleExec：catalog 选类型 → CMDB 选机 → extraVars → 提交 → 详情页。
- [ ] LogTerminal：增量渲染、归档后无感切换（logStatus READY 仍正常显示）、下载按钮、全屏 Esc。
- [ ] retry / retry-draft 回填正确（execType/extraVars/fileMeta）。
- [ ] 刷新任意路由不 404（SPA fallback）。

## M5 — 集成与切换（3–4 天）

**任务**：生产配置全量（[08-deployment.md](08-deployment.md) §5 表逐项）→ Nginx 两个上传 location → Bitbucket webhook + 分支保护 → Azure AD → 按 [08-deployment.md](08-deployment.md) §2 顺序发布 → backfill → 演练。

**端到端终验**（生产口径）：

```bash
# 1. 变更发布链：改 infra → PR dev → lint SUCCESSFUL → 合并 → promote 到 sit → master → agent 自动 sync
#    → 在页面执行该 playbook → 日志归档 S3
curl -s https://ops-pipeline.<prod-domain>/ping
# 2. 双入口演练：直调 master v2 与经 pipeline 各执行一次，task/result 行一致
# 3. 1 GiB 上传（dd if=/dev/zero of=/tmp/1g bs=1m count=1024）全链路流式（期间 Nginx 机器磁盘无临时文件堆积）
# 4. runbook 演练：
#    S3 切 mysql → canary → 切回（08 §6.1 全步骤）
#    停 Redis → 403 确认 → 恢复自愈
#    agent force sync + 源一致性拦截演示（改 cluster.project_branch 为不一致值 → exec 应拒绝）
```

## 横切验收（总 DoD）

- [ ] 双端同步红线成立：agent API 变更同时改 ansible_agent_call 与 client/agent（07 §4.5）。
- [ ] pipeline 不直连 master 业务表（DB 账号层面即拒绝）。
- [ ] 版本隔离：v1 Legacy 与 v2 Project 集群/任务互不串扰（cluster.version 过滤验证）。
- [ ] X-Trace 全链贯穿（三服务日志同一 trace ID 可互查）。
- [ ] Prometheus 指标暴露（master /metrics：uptime/http_request_count_total/…）。
- [ ] Swagger 与实际一致（本次重建应消除 BasePath/X-Internal-Token 两处失实）。
- [ ] 文档集与代码同步（每阶段结束修订对应文档）。

## 风险登记册（重建期间维护）

| 风险 | 缓解 | 锚点 |
|------|------|------|
| amazon.aws 未锁版本 | M1 立即锁 | [02 §7](02-infra-repo.md) |
| repoCacheDir 误置 lint.workDir | 部署清单核对 | [04 §16](04-ops-pipeline.md) |
| <secrets-session-token-key> 前置依赖缺失 | M0 确认写入方 | [03 §3](03-ansible-master.md) |
| Swagger 失实误导联调 | 以 07 契约文档为准 | [07 §7](07-contracts.md) |
| admins 空名单跳过合并校验 | 生产必配非空 | [04 §16](04-ops-pipeline.md) |
| Redis 单点=执行入口全断 | 评估高可用 | [01 §8](01-architecture.md) |
| token 在 localStorage | 评估 httpOnly cookie | [05 §9](05-ops-pipeline-web.md) |
| gin/resty 版本漂移 | 对齐评估非必须 | [03 §1](03-ansible-master.md) |