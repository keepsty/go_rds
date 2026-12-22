# 05 · ops-pipeline-web 重建指南（前端）

> 前置阅读：[01-architecture.md](01-architecture.md)、[04-ops-pipeline.md](04-ops-pipeline.md)（后端契约来源）
> 代码核对基准：`src/**`（AnsibleExec 1393 行 / PRBoard 766 行 / LogTerminal 等）。

---

## 1. 技术栈

| 项 | 版本 | 用途 |
|----|------|------|
| react / react-dom | ^18.3.1 | — |
| typescript | ^5.5.2 | build = `tsc && vite build`（TS 错误即构建失败） |
| antd + @ant-design/icons | ^5.18.0 / ^5.3.7 | UI |
| react-router-dom | ^6.24.0 | 路由 |
| @reduxjs/toolkit + react-redux | ^2.2.5 / ^9.1.2 | authSlice / themeSlice |
| axios | ^1.7.2 | api/client.ts 单例 |
| framer-motion | ^11.2.12 | 动画 |
| dayjs | ^1.11.11 | 时间 |
| vite | ^5.3.1 | dev :3000 proxy → :8090 |

## 2. 目录结构

```text
src/
├── main.tsx / App.tsx            # 路由装配 + PrivateRoute 守卫
├── api/
│   ├── client.ts                 # §3 axios 单例（三件套拦截器）
│   ├── pr.ts lint.ts agent.ts ansible.ts cmdb.ts overview.ts
├── store/                        # authSlice（token/user）/ themeSlice（暗色）
├── components/                   # HashTag LintResultPanel PRDetailDrawer PRFlowGuide
│                                 # PipelineFlow PrivateRoute StatusBadge
├── layouts/
├── pages/
│   ├── Overview/                 # stats + pipelines + recent
│   ├── PRBoard/index.tsx         # 766 行：dev/sit/master 看板 + 审批/合并/晋级
│   ├── PRDetail/                 # 详情 + diff + LintResultPanel
│   ├── Agents/                   # ping/sync/deploy
│   ├── AnsibleExec/index.tsx     # 1393 行：执行提交页（§4）
│   ├── AnsibleTasks/             # 任务列表 + 详情
│   ├── Ansible/                  # 执行域共享件：
│   │   ├── LogTerminal.tsx       # 游标日志终端（§5 轮询协议实现）
│   │   ├── ServerModal.tsx shared.tsx
│   ├── AnsibleClusters/ AnsibleStats/ ApiDocs/
│   ├── Login/ LoginCallback/     # SSO token → localStorage ops_token
├── types/index.ts                # ApiResponse 等全局类型
├── utils/lintReport.ts
└── vite-env.d.ts
```

## 3. api/client.ts（前后端唯一契约点，必须最先写）

```ts
const TOKEN_KEY = 'ops_token'
client = axios.create({ baseURL: import.meta.env.VITE_API_BASE || '', timeout: 30_000 })

请求拦截: localStorage['ops_token'] → headers.Authorization = `Bearer ${token}`
响应拦截:
  1. envelope 拆解: res.data 是 {code,msg,data} → code!==0 → reject(Error(msg || `API error code ${code}`))
     code===0 → 直接返回 data（业务代码拿到的就是 data，不再剥一层）
  2. 401: url 不以 /auth/ 开头 → localStorage.removeItem + window.location.href = '/login'
```

**重建契约**：所有页面代码假设"成功的返回值就是 data"——后端 envelope 变化只改这一个文件。

## 4. AnsibleExec 页交互流（对应链路 2 的 UI 端）

```
① 选执行类型（playbook / role / file 分发）
   → GET /api/v1/ansible/catalog（master agent 项目目录树：playbooks/roles/scripts/files + 注释头 meta）
② 选目标主机 → POST /api/v1/cmdb/hosts/search
   （env/provider/业务组/标签过滤 → Host 列表；选中行 → 提交时 inventory=private_ip 列表）
③ 填 extraVars（动态 KV 表单）+ 可选 forks/maxFailPercent/executionMode(cluster_sequential)/destPath
④ file 类型: 先 POST /api/v1/ansible/files/upload（X-Upload-Id，进度条）→ 拿 fileKey → 再 exec
⑤ 提交 POST /api/v1/ansible/exec → {taskId, playbookId, projectBranch, commitHash}
⑥ 跳任务详情页（AnsibleTasks 详情 + LogTerminal）
```

## 5. LogTerminal（游标日志协议的前端实现，pages/Ansible/LogTerminal.tsx）

```tsx
const cursor = useRef(0)
// 任务状态轮询 3s:
pollStatus(): ansibleApi.getTask(taskId)
  → status ∈ {FINISH, FAILED} → setDone(true) 停轮询
// 日志轮询 1s:
pollLog(): ansibleApi.getTaskLog(taskId, cursor.current)
  → setLogMeta(data); chunk = data.chunk ?? data.lines?.join('\n')
  → setLogText(prev => prev + chunk)
  → cursor.current = data.nextOffset ?? cursor.current     // ★ 游标永远用服务端 nextOffset，不自算
  → data.done: setDone(true)
    data.logStatus ∈ {READY, LEGACY} → 停轮询
taskId 变化 → 全状态重置（logText/cursor/done）
done 后: downloadLog() → GET /tasks/:id/log/download → blob → a.download = `ansible-task-${taskId}.log`
全屏: Escape 退出; 自动滚动 scrollTop = scrollHeight（logText/fullscreen 变化时）
```

**重建契约**：1s 日志 / 3s 状态；停止条件三选一（任务终态 / done+logStatus READY|LEGACY / 组件卸载 cancelled）；`nextOffset` 是唯一推进依据。

## 6. PRBoard 交互流

```
GET /pr/list → 按 ToRef.DisplayID 分组 dev/sit/master 三列
PR 卡片: 状态 Badge + lint 结果（GET /lint/pr/:id → LintResultPanel：error/warning 计数 + issue 列表）
操作:
  approve/unapprove/decline: POST/DELETE /pr/:id/approve 等
  merge: POST /pr/:id/merge（后端 validatePRForMerge 拦截：源更新/环境分支/基线校验）
  promote: POST /pr/:id/promote → PromotePR 校验链失败时 toast 展示后端中文错误文案
PipelineFlow / PRFlowGuide: feature → dev → sit → master 晋级状态可视化
```

## 7. 构建与部署

```bash
npm install
npm run dev        # :3000（vite proxy /api /auth /ping /webhook → :8090）
npm run build      # tsc && vite build → dist
npm run preview
```

- 环境变量：`VITE_API_BASE`（跨域部署）、`VITE_SKIP_AUTH=true`（开发跳过登录）。
- 生产：dist 静态托管 + SPA history fallback（所有未知路径 → index.html）；同域部署时无需 `VITE_API_BASE`。
- vite.config.ts：alias `@ → ./src`。

## 8. 从零重建的操作顺序

1. Vite + React + TS 脚手架；依赖按 §1；alias + proxy 按 §7。
2. `types/ApiResponse` + `api/client.ts`（§3 三件套：注 token / 拆 envelope / 401 跳登录）。
3. store（authSlice/themeSlice）+ PrivateRoute + 布局。
4. Login/LoginCallback（`/login/callback?token=xxx` → localStorage）。
5. `api/*.ts` 六个域模块——**TS 类型与后端响应字段逐一对齐（最贵返工点，宁先多写）**。
6. Overview → PRBoard → PRDetail（LintResultPanel/PipelineFlow）→ Agents。
7. Ansible 域：catalog 类型选择 → CMDB 选机 → exec 提交 → 任务列表/详情 → LogTerminal（§5 协议）→ retry/retry-draft → 集群/统计页。
8. ApiDocs 页。
9. 验收：`npm run build` 零 TS 错误；浏览器走通 登录→看板→执行→日志→retry 全链。

## 9. 已知风险 / 注意

- token 在 localStorage（XSS 可窃取）——平台当前取舍；改 httpOnly cookie 需后端配合改 callback 重定向。
- LogTerminal 的游标协议依赖后端 `nextOffset`（03 §9），前端不得按 chunk.length 自推进。
- antd5 + React18 并发渲染下引入更多三方组件注意版本兼容；framer-motion 与 antd 动画组件隔离使用。
- 30s axios 全局超时：exec/上传是长请求，这两个 api 模块必须覆盖 timeout（上传走 blob/进度回调，exec 后端 10 分钟）。