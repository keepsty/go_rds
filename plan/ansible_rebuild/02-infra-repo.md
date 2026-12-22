# 02 · <content-repo> 重建指南（Ansible 内容仓库）

> 前置阅读：[01-architecture.md](01-architecture.md)
> 定位：Ansible 内容唯一权威来源——playbooks / roles / inventory / group_vars / scripts / files。不含任何 Go 代码。改内容不动其他三仓；Go 服务发布不改变本仓内容。
> 消费方：三环境 ansible-agent 的本地 git 检出（`/opt/<content-repo>`，分支即环境）+ master 侧 `/opt/app/ansible-master/<content-repo>`。

---

## 1. 分支与消费模型

| 环境 | 分支 | agent 实例 | agent 端口 |
|------|------|-----------|-----------|
| dev | `dev` | dev-agent | :8081 |
| sit | `sit` | sit-agent | :8082 |
| prod | `master` | prod-agent | :8083 |

晋级链（与 [04-ops-pipeline.md](04-ops-pipeline.md) §9 联动）：feature（基于 master 基线）→ PR dev → 同分支同 SHA 晋级 sit → 同 SHA 晋级 master；合并事件触发 `TriggerAnsibleProjectSync` → master 驱动各 v2 agent `git pull`。

## 2. 目录结构（重建基线，数量为当前实况）

```text
<content-repo>/
├── ansible.cfg                      # §4 全文
├── .ansible-lint                    # §5 production profile
├── .pre-commit-config.yaml          # §5 四工具 + 通用检查
├── .ansible/
│   └── modules/zuul_return.py       # 兼容 mock（mock_modules 引用）
├── collections/requirements.yml      # §4.2
├── inventory/{dev,sit,prod}/hosts.yml
├── group_vars/{dev,sit,prod}/all.yml # §6 环境差异（prod 含 Kafka 集群映射等）
├── playbooks/
│   ├── sre/  (18 个)                 # 巡检/采集/重启：disk-usage、dns-query、http-request、
│   │                                 # restart-systemd-service、check-tcp-port、collect-host-info、
│   │                                 # install-node-exporter、install-loglistener、read-file、
│   │                                 # process-list、search-file、list-directory、workshop-*…
│   └── dba/ (24 个)                  # 中间件部署/运维：es-cluster-deploy、kafka-cluster-deploy、
│                                     # valkey-cluster-deploy、zk/etcd-cluster-deploy、
│                                     # kupo_* ES 慢日志/滚动重启/诊断系列…
├── roles/  (48 个)                   # init_ais / init_ansible-test / init_ats-{futures,spot}-* /
│                                     # init_kp-* / init_kufox-deploy-agent / init_kudev-om /
│                                     # kafka_cluster / kafka_topic / es_cluster / elasticsearch_index /
│                                     # etcd_cluster / jdk_install / node_exporter / loglistener /
│                                     # cwpp_install / env_init / system_environment /
│                                     # non_container_release / host_info / kclaser / kmlaser / laser_*…
├── scripts/                          # script 模块执行的原生脚本
│   ├── common/  config-diff.py  forced_stop_pod.sh  sys-info-collect.sh
│   ├── dba/     db-size-report.py  es-rolling-g1-snapshot.sh  etcd-cluster-health.sh  slow-query-analyze.sh
│   ├── network/ check-port-status.sh
│   └── sre/     check-disk-usage.sh  cleanup-logs.sh  cwpp_install.sh  health-check.py
└── docs/  common-operation-playbooks.md  workshop-guide.md
```

## 3. playbook 注释头元数据（catalog 协议，平台依赖）

每个 playbook 顶部注释是 ops-pipeline `GET /ansible/catalog` 的数据源（bitbucket catalog.go 的 `parsePlaybookMeta/parseCatalogInputs` 解析）：

```yaml
---
# @description: 在目标主机执行受约束的 du，查看指定路径磁盘占用
# @team: sre
# @inputs-begin
# - key: du_path
#   required: true
#   description: 要统计的绝对路径，不允许包含 .. 路径段
#   example: /var/log
# - key: du_max_depth
#   required: false
#   description: 展示目录深度，范围 0-2
#   default: 1
# @inputs-end
```

**契约**：`@description` 展示名、`@team` 分组（缺省 `inferPlaybookTeam` 按路径推断）、`@inputs-begin…@inputs-end` 生成 AnsibleExec 页的动态 extraVars 表单（required/default/example 驱动前端校验）。**重建时每个对外暴露的 playbook 都要带注释头**，否则目录树无名且表单为空。

## 4. ansible.cfg（全文照抄）

```ini
[defaults]
inventory          = inventory/
roles_path         = roles/
collections_path   = .ansible/collections:~/.ansible/collections:/usr/share/ansible/collections
host_key_checking  = False
retry_files_enabled = False
gathering          = smart
fact_caching       = jsonfile
fact_caching_connection = /tmp/ansible_facts
fact_caching_timeout  = 3600
forks              = 20
timeout            = 30

[privilege_escalation]
become       = True
become_method = sudo
become_user  = root

[ssh_connection]
pipelining      = True
ssh_args        = -o ControlMaster=auto -o ControlPersist=60s -o StrictHostKeyChecking=no
control_path    = /tmp/ansible-ssh-%%h-%%p-%%r
```

### 4.2 collections/requirements.yml

```yaml
---
collections:
  - name: amazon.aws          # 当前未锁版本；注释：确认 ansible-core 兼容矩阵后锁定
  - name: ansible.posix
    version: "1.5.4"           # 平台 ansible-core 2.11；posix 2.x 要求更新 core
```

**重建必改**：`amazon.aws` 立即锁版本（若升级 core 则两者都重评）。

## 5. Lint 配置（本地 = CI 同口径）

`.ansible-lint`：

```yaml
profile: production
skip_list: [yaml[line-length]]
warn_list: [experimental]
exclude_paths: [.git/, .cache/]
use_default_rules: true
mock_modules: [zuul_return]
offline: false
```

`.pre-commit-config.yaml`（钉死版本，与 CI 四工具一一对应）：

```yaml
ansible-lint v24.12.2   files: \.(yaml|yml)$          # playbooks/** roles/**
shellcheck v0.10.0      args: [-S, error]              # scripts/.*\.sh$
flake8 7.1.1            args: [--max-line-length=120] # scripts/.*\.py$
pre-commit-hooks v5.0.0: check-yaml / end-of-file-fixer / trailing-whitespace /
                        check-executables-have-shebangs / check-shebang-scripts-are-executable /
                        check-added-large-files [--maxkb=10240]
```

CI 分流口径（ops-pipeline 侧，[04-ops-pipeline.md](04-ops-pipeline.md) §7.4）：`files/**` ≤10 MiB 且无可执行位；任何 `error` 级 issue 阻断 PR 合并。

## 6. group_vars 环境差异

`group_vars/<env>/all.yml`（prod 实况节选）：

```yaml
env: prod
kafka_topic_cluster_map:            # 按域名解析 broker/zookeeper
  <kafka-domain-1>:
    bootstrap_server: "<broker-ip-1>:9092,<broker-ip-2>:9092,<broker-ip-3>:9092"
    zookeeper: "<zk-ip-1>:2181,<zk-ip-2>:2181,<zk-ip-3>:2181"
    group: "<consumer-group>"
mysql_bind_address: 127.0.0.1
mysql_max_connections: 500
```

（示例为 prod `group_vars/prod/all.yml` 的结构节选——键结构 `kafka_topic_cluster_map: 域名 → {bootstrap_server, zookeeper, group}` 与现网一致，值为占位符。）

`inventory/<env>/hosts.yml` 为静态 inventory（agent 本地手工执行用）；平台执行的主机清单不走这里——CMDB 选机 → inventory IP 列表直接传入 exec（[01-architecture.md](01-architecture.md) 链路 2）。

## 7. 分支保护与晋级约束（Bitbucket 侧配置）

- `dev` / `sit` / `master`：禁止直接 push，必须 PR。
- 合并门禁：Build Status `ansible-lint` = SUCCESSFUL。
- 变更分支必须从 master 稳定基线创建（`ValidateFeatureBase` bare 仓库包含性校验兜底）。
- 同一来源分支可追加 commit 开新一轮 Dev 验证；晋级必须同分支同 SHA；最新 SHA 开新验证轮。
- 合并**不勾选删除源分支**（晋级依赖源分支存在）。
- `dev → sit`、`sit → master` 整体晋级已被 `isSystemBranch` 禁用。

## 8. 重建步骤

1. 建仓：`ansible.cfg` / `.ansible-lint` / `.pre-commit-config.yaml` / `collections/requirements.yml`（锁版本）/ `.ansible/modules/zuul_return.py`。
2. 建环境分支 dev/sit/master + Bitbucket 分支保护（§7）。
3. 迁内容（按依赖排序）：`playbooks/sre`（无状态巡检，先通）→ `scripts/**`（四目录）→ `playbooks/dba`（中间件部署）→ `roles/init_*`（装机）→ 其余 roles。
4. 每个对外 playbook 补注释头元数据（§3 协议）。
5. `group_vars` 三环境 all.yml + inventory hosts.yml 按现网迁移（prod 集群映射表逐一核对）。
6. 验收（下节命令全绿）。
7. 通知 pipeline 侧：webhook secret / Build Status key / catalog 缓存目录（M3 联调项）。

## 9. 验收命令

```bash
pre-commit run --all-files                     # 四工具 + 通用检查全过
ansible-lint playbooks/ roles/                 # production profile 全绿
ansible-playbook playbooks/sre/print-hostname.yml -i inventory/dev/hosts.yml --check
# agent 侧检出后（每环境）
cd /opt/<content-repo> && git branch --show-current && git log -1 --oneline
ansible-playbook playbooks/sre/print-hostname.yml -i inventory/<env>/hosts.yml
# catalog 元数据可见性（经 pipeline）
curl -s "https://ops-pipeline.<prod-domain>/api/v1/ansible/catalog" | jq '.[] | select(.name|contains("disk-usage"))'
```

## 10. 已知风险

- `amazon.aws` 未锁版本：镜像/环境自动升级可能与 ansible-core 2.11 冲突——M1 立即锁。
- `forks=20`（ansible.cfg）与 exec 参数 `forks` / `cluster_sequential`（forks=1）语义分散两处：排障需同时看两处。
- `init_*` 角色 48 个、`kupo_*` ES 系列 14+ 个是历史业务积累——重建时按使用频率分批迁移，不必一次性全量。
- 注释头协议是"约定不是语法"：写错 key（如 `@input`）会静默丢失表单字段，catalog 接口回归时可抽查。