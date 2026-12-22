# 00 · Ansible 平台重建指南 · 总览与导航

> 本文档集面向「从零重建整个平台」的场景：按顺序阅读并实现，可以完整复刻 4 个仓库的每一个模块、每张表、每条后台循环与每条数据链路。所有描述以当前代码为准。
>
> 参考实现：db-inspector/docs/rebuild-guide.md 的详细度标准——函数级行为、关键契约代码、可复制的验收命令。

---

## 平台是什么

4 个仓库组成双系统 Ansible 平台：

| 系统 | 解决的问题 | 仓库 |
|------|-----------|------|
| **系统 A：Pipeline 平台** | 代码生命周期：Bitbucket PR 审批 / Lint CI 门禁 / 变更晋级（dev→sit→master 同分支同 Commit）/ Agent 管理 | `ops-pipeline`（Go 后端）+ `ops-pipeline-web`（React 前端） |
| **系统 B：执行平台** | 日常执行：CMDB 选主机 → playbook/role/脚本/文件分发任务 → 游标日志 → S3 归档 | `ansible_master`（Go 执行控制面，被 ops-pipeline 前端透出） |

两个系统共享：**同一个 MySQL 库 `ansible_master`**（ansible_master 写业务表、ops-pipeline 写 lint 平台表）、**同一个 Ansible 内容仓库** `<content-repo>`、**同一批 ansible-agent**（dev:8081 / sit:8082 / prod:8083）。

```
用户浏览器
   │ /api /auth (Bearer JWT)
   ▼
ops-pipeline-web (React SPA, dev :3000)
   │
   ▼
ops-pipeline (Go, :8090) ──► Bitbucket Server（Webhook / PR / Build Status）
   │ ops-gateway 代理（InternalToken + X-Trace）          │ Webhook: pr:opened → lint
   ▼                                                      │ pr:merged → agent git pull
ansible_master (Go, :8900) ──► CMDB / AWS ASG / S3 / MySQL / Redis
   │ X-Token（cluster 表 addr/token）
   ▼
ansible-agent ×3 ──git pull 分支──► <content-repo> ──SSH become root──► 目标主机
```

`ansible-agent` 是第 5 个系统，不在 4 仓库内。本文档集只覆盖它对外暴露的 API 契约（07 §4）与配置改造要求（02 §3）。

## 文档地图（阅读/实现顺序）

```
00-overview（本文档）──────────────────────────────── 平台定位与决策
 └► 01-architecture ── 分层架构 + 5 条核心链路的函数级走读
     ├► 02-infra-repo ──── 内容仓库（被 agent 检出）
     ├► 03-ansible-master ─ 执行控制面：17 个模块逐一详解
     ├► 04-ops-pipeline ── 管理面后端：13 个模块逐一详解
     ├► 05-ops-pipeline-web ─ 前端：页面/组件/轮询协议
     ├► 06-data-model ──── 9 张表完整 DDL + 迁移链 + 访问矩阵
     ├► 07-contracts ───── 服务间 API 契约（含 agent 端点全集）
     └► 08-deployment ──── 部署顺序 / Nginx / 密钥 / 故障 runbook
         └► 09-rebuild-checklist ─ M0→M5 落地手册 + 验收命令
```

## 平台级关键设计决策（实现前必读的 12 条）

1. **双入口驱动同一批 agent**：`ops-pipeline`（`client/agent`，管理面直连）与 `ansible_master`（`ansible_agent_call`，执行面）都实现了 agent 客户端。agent API 变更必须双端同步发布（07 §4.5）。
2. **两 Go 服务共库不共 ORM**：master 用 GORM；pipeline 用 database/sql 只读写自己的表（lint_results / agent_status / approval），其余任务数据一律走 master 的 HTTP API（06 §4 红线）。
3. **版本隔离**：`cluster.version` / `task.version` = `ops-pipeline-v2` 标记新平台。缓存 key = `version::provider-user-region-vpc`，Legacy 与 Project 集群互不可见（03 §5）。
4. **源一致性协议**（新平台最核心的正确性设计）：多集群执行前，选第一个集群（按 key 排序）作为 resolver 解析分支头 commit，其余 follower agent fetch **同一 commit**；执行期 2s 轮询还会校验 agent job 的 sourceBranch/resolvedCommit 与预期一致，不一致直接判失败（03 §6.2 / §7）。
5. **变更晋级模型**：feature 分支（基于 master 基线）→ PR dev → 同分支同 SHA 晋级 sit → 晋级 master；环境分支整体晋级被 `isSystemBranch` 禁止；合并不删源分支（04 §9）。
6. **日志双存储 + 游标协议**：运行中浏览器每 1s 携带 `nextOffset` 拉增量；任务完成后 master 分块读 agent 日志（256 KiB/块，SHA-256 流式计算）→ S3 multipart → HeadObject 校验 → `ansible_execution_log` 置 READY → 读切换 S3 Range。`executionLogStorage = s3|mysql` 运行开关（03 §9）。
7. **InternalToken 是 Redis 里的 key**：调用方把 token key 放在 `InternalToken` 头里；master 用该 key GET Redis，值等于 `"<token-fixed-value>"` 才放行。master 启动后每 3605s 轮换 `<master-outbound-token-key>`，每 1802s 生成外部访问 token `<access-token-prefix>:<hmac>`（值即 <token-fixed-value>，TTL 3610s，指针 key `<access-token-pointer-key>`）（03 §4.2）。
8. **1 GiB 文件上传全链路流式**：`projectFileSizeReader`（超限探针 1 字节）→ 16 MiB part multipart（小于一个 part 走单 PUT）→ 每层 Nginx 必须 `proxy_request_buffering off`（03 §11 / 08 §4）。
9. **认证三段**：web→pipeline = JWT HS256（Microsoft SSO 换发，邮箱域名白名单 4 个）；pipeline→master = InternalToken（Redis）；→agent = X-Token 静态配置（07 §2）。
10. **异步任务收敛靠轮询不用回调**：master 三个常驻循环——`ProjectJobUpdate`（2s，agent job → task_result/task_progress/task 状态）、`AnsibleAsyncJobUpdate`（v1）、`ExecutionLogArchiveWorker`（5s，日志归档）+ cron `scheduledTask`（10s diff 数据库）。重建时保持轮询架构，不要改成 webhook（agent 是无回调能力的简单服务）。
11. **Trace 三段贯穿**：pipeline `Context()` 中间件取 `X-Trace-Id`（无则 uuid）回写响应头；pipeline→master 双发 `X-Trace` + `X-Trace-Id`（master 只认 `X-Trace`）；master→agent `X-Trace` 头（07 §2.4）。
12. **内容与代码分离**：playbooks/roles 改动只动 `<content-repo>`；master 侧 `projectPath=/opt/app/ansible-master/<content-repo>`、agent 侧 `/opt/<content-repo>`（或 cluster 表 project_branch 对应检出）。

## 端口与地址速查

| 组件 | 地址 | 出处 |
|------|------|------|
| ops-pipeline-web | dev `:3000`（Vite proxy → :8090） | `vite.config.ts` |
| ops-pipeline | `:8090`；生产 `https://ops-pipeline.<prod-domain>` | `docs/configuration.md` |
| ansible_master | `0.0.0.0:8900` | `codedeploy/.../prod.toml` |
| ansible-agent dev/sit/prod | `:8081` / `:8082` / `:8083`（分支 dev/sit/master） | `docs/architecture.md` |
| ops-gateway base | `https://<ops-gateway-domain>/ops-gateway/v1`（master 路径前缀 `/ansible-master/`） | `client/ansible_master/api.go` |
| MySQL | `<rds-endpoint>:3306/ansible_master` | prod.toml |
| Redis | `<redis-endpoint>:6379`（ElastiCache） | prod.toml |
| S3 | bucket `<s3-bucket>`，文件前缀 `ops-pipeline/files`，日志前缀 `ops-pipeline/execution-logs` | `services/project_file.go:22` / `execution_log.go:17` |

## 文档间跳转约定

- 实现细节 → 所属仓库文档（03/04/05）
- 接口格式与字段 → [07-contracts.md](07-contracts.md)
- 落库 → [06-data-model.md](06-data-model.md)
- 部署/密钥/runbook → [08-deployment.md](08-deployment.md)
- 验收命令 → [09-rebuild-checklist.md](09-rebuild-checklist.md)