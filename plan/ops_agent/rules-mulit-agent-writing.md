# docs/rules 多 Agent 写作执行计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 用多个 Agent 并行重写 / 复核 `docs/rules/` 下的 10 份规范文档，使每份文档的每条事实都有仓库证据，且彼此不重复、不冲突。

**Architecture:** 先由一个 Agent 串行产出「事实基线」（所有路径、命令、阈值、类名的唯一真相，带 `file:line` 证据），再按**主题所有权矩阵**把文档切成互不重叠的写集合，交给互不依赖的写手 Agent 并行写作；接着由与写手不同的评审 Agent 按基线逐条核验；最后由单个集成 Agent 收口索引与交叉引用，并用机械校验脚本兜底格式与死链。

**Tech Stack:** Markdown、Python 3（校验脚本，`python3 -I`）、仓库现有 `docs/rules/` 目录结构。

**Spec:** 需求来自 `docs/rules/` 现有 10 份文档的写作要求，以及本文件「附录 A：事实基线」将要固化的仓库事实。执行者读本计划 + 事实基线即可，无需再读历史会话。

## Global Constraints

- 本仓库**不是 git 仓库**（无 `.git`），因此所有「提交」步骤替换为「保存并自检」，不要执行 `git commit`。
- 文档语言：中文。面向国际贡献者的入口不新增，沿用 `readme_en.md`。
- 文档落点：`docs/rules/`。计划与基线落点：`docs/plans/`。
- 每个写手 Agent **只允许写自己名下的文件**，不得修改他人文件、`README.md`、`.ai/`。
- 任何路径、命令、类名、阈值，必须以事实基线或仓库实读为准；**基线中没有的一律不得写入**，确需引用则标注「未验证」。
- 行宽不强制，但表格与代码块必须闭合、代码块必须带语言标识、文件必须以单个换行结尾。
- 单文件长度上限：400 行。超过即拆分为两份，不允许长文堆叠。
- 并发上限：写作阶段同时最多 4 个 Agent，评审阶段最多 3 个。

## Review Focus

多 Agent 写作最容易出问题、且写手自己的自检抓不到的几类情况，逐条给出对策：

1. **编造路径**——写手根据经验补出 `apigw/bk_apigw_resources.yaml`、`scripts/check_sensitive_info.sh` 这类看似合理但不存在的路径。对策：评审 Agent 对文中每个反引号包住的路径做 `test -e` 验证。
2. **同一主题两份说法**——`backend.md` 与 `api-design.md` 都写装饰器栈，改了一处另一处漂移。对策：主题所有权矩阵 + 集成 Agent 的重复段落扫描。
3. **把「应该有」写成「已有」**——例如声称仓库有依赖漏洞扫描、有 `SECURITY.md`。对策：基线中显式列出「已知缺口」，写手必须原样保留缺口表述。
4. **基线本身过期**——写手照抄基线，但基线取自错误分支或旧快照。对策：基线任务必须先核对 `runtime.txt` / `requirements.txt` / `package.json` 的当前值。
5. **交叉引用死链**——写手 A 引用了写手 B 尚未产出的文件或章节号。对策：章节引用只用文件名，不用章节号；集成阶段统一校验。

---

## 文件结构与主题所有权矩阵

先锁死「一个主题只有一个所有者」，这是多 Agent 并行不打架的前提。

| 文档 | 所有者 | 独有主题（只有这份能写） | 允许的交叉内容（只能写成一句话指针） |
| --- | --- | --- | --- |
| `architecture.md` | W1 | 分层与依赖方向、模块划分、模块内层次、扩展点、架构变更门槛 | 配置读取方式 |
| `backend.md` | W2 | 运行基线、格式化/lint 硬约束、导入与文件头、错误码、异常体系、提交规范 | APIGW、数据库、测试、架构 |
| `api-design.md` | W3 | URL、命名、请求方法、响应结构、分页、入参校验、scope 语义、装饰器栈、接口变更同步清单 | 权限（指向 security）、错误码（指向 backend） |
| `database.md` | W4 | 字段、软删除、索引约束、迁移、查询与慢查询、事务、缓存、数据修复 | 副作用链路 |
| `testing.md` | W5 | 框架、目录对应、命名、Mock、断言、必测变更、测试环境边界 | 安全测试清单 |
| `security.md` | W6 | 认证鉴权、白名单、输入处理、Mako 沙箱、敏感数据、越权、注入、已知缺口 | 权限（与 api-design 互指，各写各的层） |
| `plugins.md` | W7 | 插件组成、基类、版本化、调度、输入输出、表单、变量、远程插件 | 类型转换（指向 backend） |
| `frontend.md` | W8 | Vue 栈、目录、ESLint、请求层、Vuex、路由、构建、移动端 | 响应结构与分页（指向 api-design） |
| `release.md` | W9 | 分支模型、版本号、发布笔记、产物、发布检查、依赖升级、回退 | 文档打包（指向 api-design） |
| `README.md` | 集成 Agent I1 | 索引、阅读路径、权威优先级、已知缺口、维护方式 | — |

**写集合互不相交**：W1–W9 各自只有一个文件；`README.md` 只由 I1 写；事实基线由 F0 写，写手只读。

## 事实基线的内容约定

F0 产出的 `docs/plans/2026-12-10-rules-fact-baseline.md` 必须包含以下六节，每条事实附 `file:line` 或可复现命令：

| 节 | 内容 |
| --- | --- |
| 1. 运行基线 | `.runtime.txt`、`requirements.txt` 中 Django / DRF / celery / bamboo-pipeline / blueapps 的实际版本 |
| 2. 路径清单 | `gcloud/` 模块表、`config/urls_custom.py` 挂载表、APIGW 资源与文档归档的真实路径 |
| 3. 门禁清单 | `.flake8`、`pyproject.toml`、`.pre-commit-config.yaml`、`commitlint.config.js`、`frontend/desktop/.eslintrc.js` 的实际值；**并逐一验证 hook 引用的脚本是否存在** |
| 4. 约定清单 | 错误码前缀与码值、异常基类、logger 名、返回结构、分页实现、软删除实现、插件基类名 |
| 5. 前端清单 | `package.json` 依赖版本、ESLint 关键规则、`src/` 目录、i18n 文件位置、构建脚本 |
| 6. 已知缺口 | 不存在但被引用的脚本/文件、缺失的安全文档、缺失源码的目录 |

第 3 节与第 6 节是防止幻觉的关键：**基线必须明确写出「什么不存在」**。

---

### Task 0: 产出事实基线

**Files:**
- Create: `docs/plans/2026-12-10-rules-fact-baseline.md`

**Interfaces:**
- Consumes: 仓库当前内容。
- Produces: 六节结构的基线文件；后续每个写手任务都引用其节号（如「读基线第 3 节」）。

- [ ] **Step 1: 采集运行基线**

```bash
cd /Users/kainyang/Downloads/bk-sops-3.34.19 && cat runtime.txt && grep -iE "^(django|djangorestframework|celery|bamboo-pipeline|blueapps)==" requirements.txt
```

- [ ] **Step 2: 采集路径与门禁**

```bash
cat config/urls_custom.py
python3 -c "import yaml;print(yaml.safe_load(open('gcloud/apigw/management/commands/data/api-resources.yml'))['swagger'])"
grep -E "line-length|max-line-length|max-complexity" .flake8 pyproject.toml
for f in scripts/check_sensitive_info.sh scripts/check_migrate/check_migrate.py; do test -e "$f" && echo "EXIST $f" || echo "MISSING $f"; done
```

预期：两条 `MISSING`，即 pre-commit 中两个 hook 引用的脚本不存在。

- [ ] **Step 3: 采集约定清单**

```bash
sed -n '20,40p' gcloud/err_code.py
grep -rn "logger = logging.getLogger" gcloud --include=*.py | awk -F'"' '{print $2}' | sort | uniq -c
grep -n "def paginate_list_data" -A 20 gcloud/apigw/views/utils.py
grep -n "class BasePluginService" pipeline_plugins/base/core.py
grep -n "def delete" -A 6 gcloud/template_base/models.py
```

- [ ] **Step 4: 采集前端清单**

```bash
python3 -c "import json;d=json.load(open('frontend/desktop/package.json'));print({k:d['dependencies'][k] for k in ('vue','vuex','vue-router','vue-i18n','axios')})"
grep -nE "'semi'|'indent'|'vue/html-quotes'" frontend/desktop/.eslintrc.js
ls frontend/mobile && ls frontend/mobile/src 2>/dev/null || echo "MOBILE_SRC_MISSING"
```

- [ ] **Step 5: 写入基线文件并按六节组织，每条附证据路径**

写入时对第 6 节执行：把 Step 2 与 Step 4 中所有 `MISSING` 结果逐条列出。

- [ ] **Step 6: 自检**

打开基线文件，确认：六节齐备；每条事实有 `file:line` 或命令；第 3、6 节明确写出不存在项；文件以单换行结尾。

---

### Task 1: `architecture.md`

**Files:**
- Modify: `docs/rules/architecture.md`
- Read: 基线第 2 节、第 4 节

**Interfaces:**
- Consumes: 基线第 2 节（模块表、挂载表）、第 4 节（dispatcher 目录、插件基类）。
- Produces: 分层表、依赖方向硬规则、业务模块速查表、模块内四层、扩展点表、架构变更门槛。**不产出**任何 lint 阈值或具体命令。

- [ ] **Step 1: 核对基线与现状**

打开 `docs/rules/architecture.md`，列出与基线冲突的段落；无冲突则记录「无」。

- [ ] **Step 2: 重写四层分层与依赖方向**

必须包含一条硬规则：引擎层（`pipeline_*`）不得反向 `import gcloud.*`。

- [ ] **Step 3: 重写业务模块速查表**

表内模块名必须与 `config/default.py` 的 `INSTALLED_APPS` 逐条对应；基线未列出的模块不得写。

- [ ] **Step 4: 重写模块内层次与扩展点**

扩展点表每行给「扩展点 / 位置 / 用途」，位置必须是基线中的真实路径。

- [ ] **Step 5: 写架构变更门槛**

列出必须先进 `docs/specs/` 的变更类型（新增 app、改依赖方向、新增引擎版本、换插件框架、改 APIGW 体系、引入新存储后端）。

- [ ] **Step 6: 自检**

`wc -l docs/rules/architecture.md` ≤ 400；无代码块语言缺失；无 lint 阈值（应指向 `backend.md`）。

---

### Task 2: `backend.md`

**Files:**
- Modify: `docs/rules/backend.md`
- Read: 基线第 1 节、第 3 节、第 4 节

**Interfaces:**
- Consumes: 基线第 1 节（版本）、第 3 节（门禁实际值）、第 4 节（错误码、异常、logger）。
- Produces: 版本表、分层速查（一段指针）、风格硬约束表、导入与文件头、错误码表、异常表、通用编码约定、提交规范、自查清单。

- [ ] **Step 1: 核对版本表**

版本值必须与基线第 1 节逐字一致；不得写「约」「以上」等模糊表述。

- [ ] **Step 2: 核对风格硬约束**

三个工具的行长与复杂度值必须与基线第 3 节一致；flake8 忽略项必须与 `.flake8` 的 `ignore` 逐项对应。

- [ ] **Step 3: 核对错误码表**

每个常量给出实际码值（含 `35` 前缀），`SUCCESS` 标注 `ignore_prefix=True`。

- [ ] **Step 4: 收缩交叉主题为指针**

APIGW、数据库、测试三节压缩为「3–5 条最常用约定 + 一行指向对应文档」，不得重写装饰器栈、迁移规则、测试目录表。

- [ ] **Step 5: 写提交规范**

只写 type 枚举与单据关联要求，指向 `.ai/rules/commit-message-convention.mdc`，不复制其全文。

- [ ] **Step 6: 自检**

`grep -c "^```" docs/rules/backend.md` 为偶数；无 `apigw/bk_apigw_resources` 字样；行数 ≤ 400。

---

### Task 3: `api-design.md`

**Files:**
- Modify: `docs/rules/api-design.md`
- Read: 基线第 2 节、第 4 节、第 6 节

**Interfaces:**
- Consumes: 基线第 2 节（`config/urls_custom.py` 挂载表、APIGW 资源路径）、第 4 节（返回结构、分页实现）、第 6 节（已知缺口）。
- Produces: 两类 API 表、URL/命名/方法约定、响应结构、分页表、校验分层、scope 规则、装饰器栈、变更同步清单、反模式、自查清单。

- [ ] **Step 1: 核对挂载路径表**

两类 API 的前缀必须与 `config/urls_custom.py` 一致（`/apigw/`、`/taskflow/`、`/template/`、`/common_template/`）。

- [ ] **Step 2: 核对命名前缀表**

每个前缀给一个仓库中真实存在的接口名作示例，示例必须能在 `gcloud/apigw/views/` 找到同名文件。

- [ ] **Step 3: 核对分页参数**

`offset` 默认 0、`limit` 默认 100、上限 200、`without_count` 返回 `count=-1`，与 `paginate_list_data` 实现一致。

- [ ] **Step 4: 写装饰器栈**

代码块中的装饰器顺序必须与 `gcloud/apigw/views/get_task_status.py` 一致；每个装饰器给一行作用说明。

- [ ] **Step 5: 写变更同步清单**

三条：中英文 apidoc、`api-resources.yml`/`api-definition.yml`、重新打包 `apigw-docs.tgz`。打包命令必须可直接执行，归档内目录为 `zh/`、`en/`。附一行：`.ai/rules/api-change-checklist.mdc` 中的根目录 YAML 路径不存在。

- [ ] **Step 6: 自检**

对文中所有路径执行 `test -e`；行数 ≤ 400。

---

### Task 4: `database.md`

**Files:**
- Modify: `docs/rules/database.md`
- Read: 基线第 4 节

**Interfaces:**
- Consumes: 基线第 4 节（软删除实现、分页、事务用法）。
- Produces: 模型/字段/软删除/索引约束/迁移/查询/事务/缓存/审计快照/数据修复/反模式/自查清单。

- [ ] **Step 1: 核对软删除实现**

代码块必须与 `gcloud/template_base/models.py` 的 `delete(self, real_delete=False)` 一致。

- [ ] **Step 2: 核对迁移检查现状**

明确写：`.pre-commit-config.yaml` 声明了 `check-migrate`，但脚本在本源码包中缺失，该 hook 实际不生效。不得写成「已启用」。

- [ ] **Step 3: 写查询与慢查询规则**

引用两阶段查询 spec 的文件名（不写章节号），并给出「先 EXPLAIN、区分缺索引与错计划」的判断顺序。

- [ ] **Step 4: 写事务规则**

必须含「远程调用放 `transaction.on_commit()`」「跨系统与本地写入非原子」两条。

- [ ] **Step 5: 写缓存规则**

key 含维度、写路径失效、先写库再删缓存。

- [ ] **Step 6: 自检**

无 `db_table` 误导性断言（基线显示仓库未自定义表名）；行数 ≤ 400。

---

### Task 5: `testing.md`

**Files:**
- Modify: `docs/rules/testing.md`
- Read: 基线第 2 节、第 3 节、第 6 节

**Interfaces:**
- Consumes: 基线第 2 节（测试目录）、第 3 节（CI workflow）、第 6 节（缺口）。
- Produces: 框架表、目录对应表、命名约定、运行命令、分层、Mock 规则、断言要求、必测变更表、环境边界、覆盖率说明、安全测试表、反模式、自查清单。

- [ ] **Step 1: 核对测试框架**

确认仓库使用 Django 内置 `unittest`（无 pytest），基类为 `SimpleTestCase` / `TestCase`，按实读结果写。

- [ ] **Step 2: 核对目录对应表**

每一行的源码目录与测试目录都必须 `test -d` 通过；不存在的组合不得写。

- [ ] **Step 3: 写运行命令**

命令必须可在仓库根执行；给「单文件」「多模块」「单用例」三种粒度。

- [ ] **Step 4: 写 Mock 与断言规则**

含「patch 指向被替换处的引用路径」「断言参数而不只是被调用」「修 bug 先写失败用例」。

- [ ] **Step 5: 写必测变更表**

每行给「变更类型 / 必测内容」，与 `api-design.md` 的变更清单呼应但不重复其内容。

- [ ] **Step 6: 自检**

安全测试三文件必须与 `gcloud/tests/security/` 实际文件名一致；行数 ≤ 400。

---

### Task 6: `security.md`

**Files:**
- Modify: `docs/rules/security.md`
- Read: 基线第 3 节、第 4 节、第 6 节

**Interfaces:**
- Consumes: 基线第 3 节（门禁）、第 4 节（审计脱敏、白名单实现）、第 6 节（缺口）。
- Produces: 权威位置表、认证鉴权、输入处理、Mako 沙箱（输入侧 + 运行时隔离）、敏感数据、越权、注入、传输部署、已知缺口、审查清单。

- [ ] **Step 1: 核对 Mako 配置项**

`MAKO_SANDBOX_IMPORT_MODULES`、`MAKO_SANDBOX_SHIELD_WORDS`、`MAKO_TEMPLATE_NAME_WHITELIST_MODE`、`BKAPP_MAKO_RENDER_*` 的默认值必须与 `config/default.py` 一致；写明导入表默认为空。

- [ ] **Step 2: 核对白名单实现**

描述 `EnvWhitelist` 的两级判断（`DEFAULT_APP_WHITELIST` + `EnvironmentVariables` 的 `APP_WHITELIST`），引用真实文件。

- [ ] **Step 3: 核对审计脱敏规则**

列出 `SENSITIVE_AUDIT_KEYWORDS` 的实际关键词，与 `gcloud/contrib/audit/utils.py` 一致。

- [ ] **Step 4: 写已知缺口**

四条必须原样保留：pre-commit 两个脚本缺失、无 `SECURITY.md`、无依赖漏洞扫描、`frontend/mobile/` 源码缺失。

- [ ] **Step 5: 写越权与注入防护**

越权表必须含「`project_inject` 注入的 project 参与后续全部查询」；注入表必须含「SQL 参数化」「禁止 shell 拼接」。

- [ ] **Step 6: 自检**

不得出现仓库不存在的路径；`grep -n "SECURITY.md"` 只出现在缺口表述中；行数 ≤ 400。

---

### Task 7: `plugins.md`

**Files:**
- Modify: `docs/rules/plugins.md`
- Read: 基线第 2 节、第 4 节

**Interfaces:**
- Consumes: 基线第 4 节（`BasePluginService` 位置与语义）、第 2 节（插件目录）。
- Produces: 插件三组成表、基类规则、版本化、执行与调度、输入输出、日志异常、表单、变量、远程插件、测试、反模式、自查清单。

- [ ] **Step 1: 核对基类要求**

必须写：Service 继承 `pipeline_plugins.base.core.BasePluginService`，不直接继承引擎 `Service`，并说明理由（Span 追踪）。

- [ ] **Step 2: 核对目录与命名**

`components/collections/`、`variables/collections/`、`tests/components/collections/<插件>/test_v1_0_0.py` 三处路径必须真实存在。

- [ ] **Step 3: 写执行与调度**

`plugin_execute` / `plugin_schedule` / `__need_schedule__` 各给约束；含「轮询必须有终止条件」。

- [ ] **Step 4: 写表单与变量**

含「表单 key 必须与 `inputs_format` 的 key 一致」「表单不承担全部校验，服务端重校」。

- [ ] **Step 5: 写日志与敏感值**

logger 用 `"celery"`；敏感入参不得写日志或 `ex_data`。

- [ ] **Step 6: 自检**

示例代码的 import 路径必须可从仓库解析；行数 ≤ 400。

---

### Task 8: `frontend.md`

**Files:**
- Modify: `docs/rules/frontend.md`
- Read: 基线第 5 节、第 6 节

**Interfaces:**
- Consumes: 基线第 5 节（依赖版本、ESLint 规则、目录、构建脚本）、第 6 节（`frontend/mobile` 源码缺失）。
- Produces: 技术栈表、目录树、ESLint 硬约束、忽略路径、请求层、Vuex、路由、构建、后端契约、移动端、自查清单。

- [ ] **Step 1: 核对依赖版本**

`vue` / `vuex` / `vue-router` / `vue-i18n` / `axios` 五项的版本必须与 `package.json` 一致。

- [ ] **Step 2: 核对 ESLint 关键规则**

4 空格缩进、`semi: never`、`vue/html-quotes: double`、无拖尾逗号、`eqeqeq` 除 null；每条给规则名。

- [ ] **Step 3: 核对忽略路径**

`static/**/*.js`、`src/assets/js/*.js`、`src/assets/bk-magic` 三条必须与 `.eslintignore` 一致。

- [ ] **Step 4: 写请求层约束**

统一走 `src/api/index.js`；`result` 判断；`traceparent` 注入；`bus.$emit('showErrMessage')` 收口。

- [ ] **Step 5: 写移动端小节**

按 `frontend/mobile/package.json` 写技术栈，并原样保留「该目录仅有 package.json，未包含源码与 lint 配置」的缺口说明。

- [ ] **Step 6: 自检**

不出现 `quotes` 规则的硬性断言（该规则由 `standard` 提供，配置未显式声明）；行数 ≤ 400。

---

### Task 9: `release.md`

**Files:**
- Modify: `docs/rules/release.md`
- Read: 基线第 2 节、第 6 节

**Interfaces:**
- Consumes: 基线第 2 节（版本号三处落点、归档路径）、第 6 节（脚本缺口）。
- Produces: 分支模型、版本号规则、三处落点、发布笔记格式、产物表、发布前检查、依赖升级、灰度回退、分支回移、自查清单。

- [ ] **Step 1: 核对版本号三处落点**

`config/default.py` 的 `STATIC_VERSION`、`app.yml` 的 `version`、`app_desc.yaml` 的 `app_version`，与 `scripts/start_new_version.sh` 的替换逻辑一致。

- [ ] **Step 2: 核对当前版本**

写出 `app_desc.yaml` 中的实际 `app_version`，不写占位符。

- [ ] **Step 3: 写发布前检查**

五步命令：pre-commit、全量测试、`makemigrations --check`、前端构建、打包 tgz。其中迁移检查需标注脚本缺失。

- [ ] **Step 4: 写灰度与回退**

含「回退路径必须实测」「平台功能变更分开灰度」。

- [ ] **Step 5: 自检**

`version_logs_md/` 格式示例必须与现有文件一致；行数 ≤ 400。

---

### Task 10: 交叉评审（3 个评审 Agent，按组分配）

**Files:**
- Read: 全部 `docs/rules/*.md`
- Modify: 无（评审只出结论，不改文件）

**Interfaces:**
- Consumes: 事实基线、被评审文档。
- Produces: 每个文档一份问题清单，格式 `文件:行号 | 问题类型 | 证据 | 建议`。

评审 Agent 与写手必须不同人。分组（每组不得包含自己写过的文档）：

| 评审 | 负责文档 |
| --- | --- |
| R1 | `architecture.md`、`backend.md`、`api-design.md` |
| R2 | `database.md`、`testing.md`、`security.md` |
| R3 | `plugins.md`、`frontend.md`、`release.md`、`README.md` |

- [ ] **Step 1: 路径存在性核验**

对每个用反引号包住的、看起来像仓库路径的字符串执行 `test -e`，不存在的列入清单。

- [ ] **Step 2: 事实与基线比对**

逐条对照基线，指出文档中与基线不一致的值（版本、阈值、码值、默认值）。

- [ ] **Step 3: 越界检查**

检查是否写了不属于自己的主题（对照主题所有权矩阵），是否把指针段落重写成了正文。

- [ ] **Step 4: 缺口保留检查**

确认「已知缺口」表述未被弱化为「已启用 / 已支持」。

- [ ] **Step 5: 输出问题清单**

按严重度排序：阻断（事实错误/死链） > 重复（违反所有权） > 表述。

---

### Task 11: 集成收口

**Files:**
- Modify: `docs/rules/README.md`
- Read: 全部 `docs/rules/*.md`

**Interfaces:**
- Consumes: 全部文档 + Task 10 的问题清单。
- Produces: 最终 `README.md`，含索引表、阅读路径、权威优先级、缺口汇总、维护方式。

- [ ] **Step 1: 应用阻断级问题**

先修 Task 10 标为「阻断」的问题；修复由原写手执行，集成 Agent 只做复核，避免多人同改一文件。

- [ ] **Step 2: 重写 README 索引表**

十行一行一文档，覆盖内容列与主题所有权矩阵一致。

- [ ] **Step 3: 汇总已知缺口**

五条：`.ai/rules` 根目录 YAML 路径错误、pre-commit 两个脚本缺失、无 `SECURITY.md`、`frontend/mobile/` 源码缺失、`AGENTS.md` 入口悬空。每条给出记录位置。

- [ ] **Step 4: 写阅读路径与维护方式**

阅读路径按角色给 5 条；维护方式写「随代码同 PR 更新、引用真实路径与行号、命令可复制」。

- [ ] **Step 5: 校验内部链接**

README 中每个 `xxx.md` 链接都必须能在同目录找到文件。

---

### Task 12: 机械校验

**Files:**
- Create: `/tmp/check_rules_docs.py`（临时脚本，不入库）
- Modify: 无

**Interfaces:**
- Consumes: `docs/rules/*.md`。
- Produces: 通过/失败报告。

- [ ] **Step 1: 写入校验脚本**

```python
import glob, re, os

bad = []
for f in sorted(glob.glob('docs/rules/*.md')):
    txt = open(f, encoding='utf-8').read()
    in_block = False
    for i, line in enumerate(txt.split('\n'), 1):
        if line.startswith('```'):
            if not in_block:
                if line.strip() == '```':
                    bad.append(f"{f}:{i} 代码块缺语言标识")
                in_block = True
            else:
                in_block = False
    if in_block:
        bad.append(f"{f} 代码块未闭合")
    if not txt.endswith('\n'):
        bad.append(f"{f} 缺文末换行")
    for m in re.finditer(r'\]\(([^)#]+\.md)\)', txt):
        target = os.path.join(os.path.dirname(f), m.group(1))
        if not os.path.exists(target):
            bad.append(f"{f} 死链 -> {m.group(1)}")
    if len(txt.split('\n')) > 400:
        bad.append(f"{f} 超过 400 行")

print('\n'.join(bad) if bad else 'ALL CHECKS PASSED')
```

- [ ] **Step 2: 运行**

```bash
python3 -I /tmp/check_rules_docs.py
```

预期：`ALL CHECKS PASSED`。

- [ ] **Step 3: 修复与复跑**

修复所有报错后重跑，直到通过。修复必须回到原写手或集成 Agent，不得由校验者顺手改内容。

---

## 并发与调度策略

| 阶段 | 任务 | 并发 | 依赖 |
| --- | --- | --- | --- |
| P0 | Task 0 事实基线 | 1（串行） | 无 |
| P1 | Task 1–9 写作 | 最多 4 | 全部依赖 P0 |
| P2 | Task 10 评审 | 3 | 依赖 P1 全部完成 |
| P3 | Task 11 集成 | 1 | 依赖 P2 |
| P4 | Task 12 校验 | 1 | 依赖 P3 |

P1 的调度顺序按「事实密度」分批，降低返工成本：

1. 第一批（基础面）：W2 `backend.md`、W3 `api-design.md`、W4 `database.md`、W5 `testing.md`
2. 第二批（专项面）：W1 `architecture.md`、W6 `security.md`、W7 `plugins.md`
3. 第三批（外围面）：W8 `frontend.md`、W9 `release.md`

理由：`backend.md` 是其他文档的指针目标，先写定它的边界，后写的文档才知道哪些内容该指过去。

## 失败处理

| 情况 | 处理 |
| --- | --- |
| 写手报告基线缺某条事实 | 暂停该写手，由 F0 补基线后继续；不得让写手自行推断 |
| 两个写手写了同一主题 | 由集成 Agent 判定归属，后者删除并改为指针 |
| 评审发现阻断问题 | 退回原写手修复，不允许评审者代改 |
| 校验脚本报死链 | 由引用方修复，不得删除目标文件 |
| 基线本身有误 | 修正基线并重跑受影响写手，记录在集成的缺口表 |

## 成本估算

| 阶段 | Agent 数 | 说明 |
| --- | --- | --- |
| P0 | 1 | 读仓库，产出基线 |
| P1 | 9 | 每文档一个，只读基线 + 自己文件 |
| P2 | 3 | 每组 3–4 文档 |
| P3 | 1 | 集成 |
| P4 | 0 | 脚本执行 |
| 合计 | 14 | 返工按失败处理表追加 |

## 自查（本计划对自身的检查）

- **覆盖**：10 份文档全部有对应写作任务（Task 1–9 覆盖 9 份，`README.md` 由 Task 11 覆盖），基线、评审、校验各有任务。
- **步骤粒度**：每个 Step 都是单一动作，带可检查结果（命令输出、行数、存在性）。
- **类型一致**：全文统一使用 W1–W9 / R1–R3 / F0 / I1 编号，Task 10 的分组表与 Task 1–9 的编号一一对应。
- **评审重点**：Review Focus 五条均落到具体任务——第 1 条落 Task 3/6/12，第 2 条落 Task 2/10，第 3 条落 Task 6/10，第 4 条落 Task 0，第 5 条落 Task 12。
- **篇幅比例**：计划本身不含文档正文，只给边界、证据与验收标准。