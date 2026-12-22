# DB Upgrade 平台重建手册（Rebuild Runbook）

> 适用场景：db-upgrade 平台（含上游 rds-restore、traffic-mirror）在部分或全部组件丢失后需要重建。
> 目标：照着本文档从零可落地执行，每个要点附详细说明。
>
> ⚠️ **本手册已脱敏**：不含账号 ID / ARN / 角色名 / 安全组 ID / 实例 ID / 内网地址 / git 地址 / 专项目录名 / AWS 资源名等实际值，
> 正文一律用 `<占位符>` 表示；执行前按 **附录 B 占位符对照表** 到对应内部文档/配置文件取实际值。
>
| 维护日期 | 说明 |
|---|---|
| 2026-11-23 | 初版，基于代码库实际配置整理 |
| 2026-11-24 | 脱敏：移除账号 ID/ARN/角色名/安全组 ID/实例 ID/内网地址，改占位符（附录 B） |
| 2026-11-24 | 二次脱敏：git 仓库地址、专项目录名、账号别名、IAM 文档文件名中的角色名、AWS 资源名，改占位符 |

---

## 目录

1. [全景架构](#1-全景架构)
2. [组件清单与重建优先级](#2-组件清单与重建优先级)
3. [仓库与代码获取](#3-仓库与代码获取)
4. [IAM 完整配置](#4-iam-完整配置)
5. [db-upgrade 本体重建](#5-db-upgrade-本体重建)
6. [rds-restore 重建](#6-rds-restore-重建)
7. [traffic-mirror 重建](#7-traffic-mirror-重建)
8. [三方集成联调](#8-三方集成联调)
9. [数据持久化与备份恢复](#9-数据持久化与备份恢复)
10. [三种典型重建场景](#10-三种典型重建场景)
11. [验证清单](#11-验证清单)
12. [常见问题排查](#12-常见问题排查)

---

## 1. 全景架构

```
                        ┌──────────────────────────────────────────────────┐
                        │  浏览器                                          │
                        └───────────────┬──────────────────────────────────┘
                                        │ HTTP
                ┌───────────────────────▼───────────────────────┐
                │  db-upgrade-frontend (nginx:80)               │
                │  静态资源 + /api/ → backend 反代                │
                └───────────────────────┬───────────────────────┘
                                        │
        ┌───────────────────────────────▼───────────────────────────────┐
        │  db-upgrade-backend (FastAPI :8000, uvicorn 2 workers)       │
        │  SQLite {data_dir}/db_upgrade.sqlite                          │
        └──────┬──────────────────────┬─────────────────────┬──────────┘
               │ STS:AssumeRole        │ HTTP 代理            │ HTTP 代理
               ▼                       ▼                     ▼
    ┌────────────────────┐   ┌──────────────────┐   ┌──────────────────────┐
    │ 各目标账号          │   │ rds-restore      │   │ traffic-mirror       │
    │ 跨账号升级角色       │   │ (FastAPI+nginx,  │   │ controlplane (Go,   │
    │ (占位符)            │   │  docker compose) │   │ NLB :8090/:4789)    │
    │ RDS/ElastiCache    │   │ 快照恢复+SQL对比 │   │ VXLAN→Kafka→PG/S3   │
    └────────────────────┘   └──────────────────┘   └──────────────────────┘

    部署位置：全部在 abcdedd 账号的 dbms EC2 上（标识已脱敏，见附录 B）
    （traffic-mirror 的 ASG/NLB/RDS/MSK 由 terraform 独立管理）
```

**职责划分**：

| 组件 | 职责 | 存储 |
|------|------|------|
| db-upgrade | EOL 扫描、升级向导（RDS 蓝绿 / EC 原地）、升级测试工作流入口、CMDB 富化、审计、排期 | SQLite（实例快照、任务历史、binlog 坐标、加密配置、用户、审计日志） |
| rds-restore | 快照跨账号复制/恢复、影子库创建、SQL 快照与对比、差异 SQL 执行 | SQLite `data/rds_restore.db`（restore 记录、SQL 快照、执行日志） |
| traffic-mirror | 生产 MySQL 流量旁路抓取（VPC Traffic Mirror → VXLAN/4789）、解析入 Kafka、落 PG/S3、回放 | Aurora PostgreSQL（集群注册表、账号、用户、任务）+ MSK + S3 + Athena |

**依赖关系**：db-upgrade 不直接碰 AWS 做升级测试——restore/SQL 对比全部代理到 rds-restore，流量镜像/回放全部代理到 traffic-mirror controlplane。三个服务任何一个挂了，db-upgrade 的"升级测试"工作流相应环节就不可用（采集/升级/回滚主流程不受影响）。

---

## 2. 组件清单与重建优先级

### 2.1 每个组件"是什么/在哪/怎么丢"

| 组件 | 物理位置 | 丢失后果 | 重建成本 |
|------|---------|---------|---------|
| db-upgrade 代码 | 内部代码仓库（见附录 B） | 无法发版 | 低：git clone |
| db-upgrade 镜像 | dbms EC2 本地 docker images（tarball 导入） | 无法启动 | 低：build.sh 重建 |
| db-upgrade 数据（SQLite） | EC2 `./data/db_upgrade.sqlite`（compose 挂载） | **任务历史/binlog 坐标/用户/审计全丢**（见 §9） | 高：不可再生，只能靠备份 |
| rds-restore 代码/镜像 | 内部代码仓库（见附录 B）+ EC2 镜像 | 升级测试恢复环节不可用 | 中 |
| rds-restore 数据 | EC2 `./data/rds_restore.db` | 恢复记录、SQL 快照丢 | 中（可重新发起 restore） |
| traffic-mirror 代码 | 内部代码仓库（见附录 B） | 无法发版 | 低 |
| traffic-mirror terraform | 内部 terraform 仓库（见附录 B） | 基础设施不可管理 | 低 |
| traffic-mirror infra | abcdedd 账号：ASG×3（controlplane/ingress/worker）、NLB、MSK、Aurora PG、S3×2、SQS、Athena、Secrets | 流量抓取/回放全停 | 高：terraform 重建（见 §7） |
| traffic-mirror PG 数据 | Aurora PG（集群 ID 见附录 B） | 账号注册表、用户、历史 SQL 丢 | 高（Secrets Manager 有主密码） |
| IAM 跨账号配置 | 各目标账号 + abcdedd | 采集/升级全部 AccessDenied | 高（§4 有完整命令） |

### 2.2 重建优先级（全部丢失时）

1. **IAM**（§4）——一切的前提
2. **db-upgrade 本体**（§5）——核心平台，恢复数据备份
3. **rds-restore**（§6）——升级测试依赖
4. **traffic-mirror**（§7）——升级测试依赖，terraform 重建周期最长
5. **集成联调**（§8）——Settings 页配 URL/凭证

---

## 3. 仓库与代码获取

共 4 个仓库（应用仓库 ×3 + terraform 仓库 ×1，均 main 分支）。git 地址已脱敏为占位符，按 **附录 B** 取实际地址：

```bash
cd /path/to/workdir
git clone <db-upgrade-repo-url>
git clone <rds-restore-repo-url>
git clone <traffic-mirror-repo-url>
git clone <tm-terraform-repo-url>
```

---

## 4. IAM 完整配置

> 本章是全量配置。详细策略文档（含完整 JSON）另见：
> - db-upgrade 仓库 `docs/` 下 IAM 设置文档（db-upgrade 视角）
> - `docs/upgrade-permissions.md`（架构+权限矩阵+排查）
> - rds-restore 仓库 `docs/` 下跨账号恢复环境文档（rds-restore 视角）
>
> 本章给出每步的关键命令与策略骨架；执行时优先复制上列文档中的完整 JSON（与代码同步维护）。

### 4.1 账号全景

**abcdedd（平台账号，服务部署位置）**：账号 ID `<abcdedd-account-id>`，dbms EC2 绑定 `<abcdedd-ec2-role>`（instance profile 名见 rds-restore 文档"abcdedd 账号 EC2 实例"节）。

**db-upgrade 目标账号**（ 个，需创建跨账号升级角色 `<upgrade-role-name>`）：分 Exchange / BigData / Others 三组；完整账号 ID 清单见 `backend/config/portals.yaml`（`portals[].target_accounts`）或 db-upgrade docs/ 下 IAM 设置文档 "Account overview"。

> abcdedd 账号本身不走 AssumeRole，用 EC2 profile 直连。

**rds-restore 源账号**（3 个，需 `<restore-role-name>`）：账号 ID 清单见 rds-restore 仓库 docs/ 下跨账号恢复环境文档的"当前环境信息"表。

> 注意三个源账号中有两个同时在 db-upgrade 的  个目标账号里，两份文档中叫法不同——以账号 ID 为准。

**traffic-mirror 外部镜像账号**：按需 onboard（见 §7.6），每个账号一个 controlplane 可 Assume 的角色 `<tm-cp-role-name>`。

### 4.2 db-upgrade：目标账号策略 + 角色

**Step 1 — 每个目标账号创建 `db-upgrade-policy`（标准版，推荐生产）**：

权限骨架（Sid → 用途）：

| Sid | 权限 | 用途 |
|-----|------|------|
| DbUpgradeCollect | rds:Describe*（实例/集群/版本/参数/参数组/快照/事件）、elasticache:Describe* | 采集 |
| DbUpgradeExecute | rds:CreateBlueGreenDeployment、DescribeBlueGreenDeployments、SwitchoverBlueGreenDeployment、CreateDBCluster、CreateDBInstance、CreateDBInstanceReadReplica、ModifyDBCluster、ModifyDBInstance、AddTagsToResource、Create/ModifyDBParameterGroup、Create/ModifyDBClusterParameterGroup、PromoteReadReplica(DBCluster)、FailoverDBCluster、elasticache:ModifyReplicationGroup/ModifyCacheCluster/BatchApplyUpdateAction/Create/ModifyCacheParameterGroup | 升级执行 |
| CloudWatchReadOnly | cloudwatch:GetMetricStatistics | 复制延迟/QPS 指标 |
| OrganizationsReadOnly | organizations:ListAccounts | payer 账号枚举 |
| IamPassRoleForRds | iam:PassRole on RDS 监控角色（角色名见 db-upgrade docs/ 下 IAM 设置文档） | B/G 建部署传监控角色 |

**完整版**（额外支持回滚+清理，测试环境用）：在 DbUpgradeExecute 追加 `rds:DeleteBlueGreenDeployment`、`rds:DeleteDBCluster`、`rds:DeleteDBInstance`、`rds:DeleteDBParameterGroup`、`rds:DeleteDBClusterParameterGroup`、`rds:RemoveTagsFromResource`、`elasticache:DeleteCacheParameterGroup`。缺删除权限时系统自动跳过对应步骤并在前端提示，主流程不受影响。

批量创建（每个账号用对应 admin SSO profile 执行，profile→账号映射与完整 JSON 见 db-upgrade docs/ 下 IAM 设置文档 Step 1/2）：

```bash
for ACCOUNT_PROFILE in <各目标账号的 admin SSO profile>; do
  ACCOUNT_ID=$(aws sts get-caller-identity --profile "$ACCOUNT_PROFILE" --query Account --output text)
  # POLICY_DOC 内容从 db-upgrade docs/ 下 IAM 设置文档 Step 1 复制
  aws iam create-policy --policy-name db-upgrade-policy \
    --policy-document "$POLICY_DOC" --profile "$ACCOUNT_PROFILE" --region ap-northeast-1 \
  || aws iam create-policy-version \
    --policy-arn "arn:aws:iam::${ACCOUNT_ID}:policy/db-upgrade-policy" \
    --policy-document "$POLICY_DOC" --set-as-default \
    --profile "$ACCOUNT_PROFILE" --region ap-northeast-1
done
```

> managed policy 最多 5 个版本，超限先删最老的非默认版本。

**Step 2 — 每个目标账号创建角色 `<upgrade-role-name>`**（信任 abcdedd 的 `<abcdedd-ec2-role>`）：

```bash
TRUST_POLICY='{
  "Version": "2012-10-",
  "Statement": [{
    "Effect": "Allow",
    "Principal": { "AWS": "arn:aws:iam::<abcdedd-account-id>:role/<abcdedd-ec2-role>" },
    "Action": "sts:AssumeRole"
  }]
}'

for ACCOUNT_PROFILE in <同上账号列表>; do
  ACCOUNT_ID=$(aws sts get-caller-identity --profile "$ACCOUNT_PROFILE" --query Account --output text)
  aws iam create-role --role-name <upgrade-role-name> --path /opsss/ \
    --assume-role-policy-document "$TRUST_POLICY" \
    --profile "$ACCOUNT_PROFILE" --region ap-northeast-1 \
    || echo "role may exist"
  aws iam attach-role-policy --role-name <upgrade-role-name> \
    --policy-arn "arn:aws:iam::${ACCOUNT_ID}:policy/db-upgrade-policy" \
    --profile "$ACCOUNT_PROFILE" --region ap-northeast-1
done
```

> 角色 path 必须是 `/opsss/`——代码里 `role_path: /opsss/` 拼接 ARN 用。

**Step 3 — abcdedd 账号给 `<abcdedd-ec2-role>` 加 `db-upgrade-source-policy`（inline）**：

覆盖两件事：(a) AssumeRole 到  个目标账号角色；(b) 平台账号本账号资源的完整采集+升级权限（不走 AssumeRole）；外加 SecretsManager 读（平台账号的 secret，如数据库凭证）和 `iam:PassRole` on 平台账号的 RDS 监控角色。

```bash
aws iam put-role-policy \
  --role-name <abcdedd-ec2-role> \
  --policy-name db-upgrade-source-policy \
  --policy-document '<完整 JSON 见 db-upgrade docs/ 下 IAM 设置文档 Step 3 标准版>' \
  --profile abcdedd-admin --region ap-northeast-1
```

> inline policy 是整体覆盖——更新时必须带全量 policy 文档重新 put，不能只追加语句。

**验证**（db-upgrade docs/ 下 IAM 设置文档 Verification 节的循环脚本）：

```bash
for ACCOUNT_ID in < 个目标账号 ID，清单见 portals.yaml>; do
  aws sts assume-role \
    --role-arn "arn:aws:iam::${ACCOUNT_ID}:role/opsss/<upgrade-role-name>" \
    --role-session-name db-upgrade-test --profile abcdedd --region ap-northeast-1 \
    --query 'Credentials.[AccessKeyId,Expiration]' --output text \
    && echo "OK $ACCOUNT_ID" || echo "FAIL $ACCOUNT_ID"
done
```

### 4.3 rds-restore：源账号策略 + abcdedd 策略

**操作 1/3/4 — 三个源账号各创建 `<restore-role-name>`（path `/opsss/`）**，信任同上；权限策略 `<restore-policy-name>`（path `/opsss/`，策略名见 rds-restore 文档操作 1）：

| Sid | 权限 |
|-----|------|
| RDSSnapshotOperations | rds:CreateDBClusterSnapshot、DescribeDBClusterSnapshots、CopyDBClusterSnapshot、ModifyDBClusterSnapshotAttribute、DescribeDBClusterSnapshotAttributes、DescribeDBClusters、DescribeDBClusterParameters、DescribeDBClusterParameterGroups、DescribeDBInstances、DescribeDBParameters、DescribeDBParameterGroups、DeleteDBClusterSnapshot、DeleteDBSnapshot、ListTagsForResource |
| KMSKeyUsage | kms:Encrypt/Decrypt/ReEncryptFrom/ReEncryptTo/GenerateDataKey(WithoutPlaintext)/DescribeKey/CreateGrant/RetireGrant |

**KMS 前置**：跨账号复制加密快照需要源账号 CMK policy 允许 abcdedd 账号 decrypt/describe/grant（各账号现状见 rds-restore 文档"现有 CMK 详情"节；用 `scripts/setup-iam.py --account <name> --update-kms-policy` 可半自动更新）。

**操作 2 — abcdedd 账号给 `<abcdedd-ec2-role>` 挂 `rds-restore-policy`（managed policy）**：

| Sid | 权限 |
|-----|------|
| RDSRestoreOperations | rds:CopyDBClusterSnapshot、Describe/ModifyDBClusterSnapshot*、RestoreDBClusterFromSnapshot、DescribeDBClusters、CreateDBInstance、DescribeDBInstances、ModifyDBInstance、CreateDBClusterSnapshot、Create/Describe/Modify/Delete DB(Cluster)ParameterGroup、DescribeDB(Cluster)Parameters、ModifyDBCluster、Add/Remove/ListTags、DeleteDBCluster、DeleteDBInstance、DeleteDBClusterSnapshot、DeleteDBSnapshot |
| KMSKeyUsage | 同上 KMS 全套 |
| CrossAccountAssumeRole | sts:AssumeRole on 三个源账号的 `role/opsss/<restore-role-name>` |

```bash
# 创建并挂载（完整 JSON 见 rds-restore 仓库 docs/ 下跨账号恢复环境文档操作 2）
aws --profile xxxx-admin iam create-policy --policy-name rds-restore-policy --policy-document "$POLICY_DOC"
aws --profile abcdedd-admin iam attach-role-policy \
  --role-name <abcdedd-ec2-role> \
  --policy-arn arn:aws:iam::<abcdedd-account-id>:policy/rds-restore-policy
# 已存在则 create-policy-version --set-as-default 更新
```

**操作 2.5 — abcdedd 创建 `rds-restore-sg` 安全组**（恢复集群用，入站 3306 from dbms SG `<dbms-sg-id>`；见 rds-restore 文档操作 2.5）。

**SCP 标签要求**：abcdedd 账号 CreateDBInstance 必须带 `business-line=opsss`、`managed-by=dba`、`Name=<cluster-id>`，否则被 SCP 拒绝（rds-restore 代码已内置）。

### 4.4 traffic-mirror：terraform 管理的 IAM + 外部账号 onboarding

abcdedd 侧 IAM 全部在 terraform 里（`iam.tf`），apply 即建，无需手工 CLI：

| 模块 | 关键 Sid | 说明 |
|------|---------|------|
| ingress/worker 共用 IAM 模块 | allowS3GetAssets、allowS3RecordBucketRW、allowSecretsManagerGetRdsPassword | 从 S3 拉二进制/配置、写记录桶、读 PG 密码 |
| controlplane IAM 模块 | allowRDSDescribe、allowEC2DescribeENI、allowSQSConsume、allowTrafficMirrorManagement、allowSpotManagement、allowPassRole、allowAthenaQuery、allowGlueCatalog、allowReplayTargetsSecret(Read)、allowControlplaneAuthSecretRead | controlplane 全部自身职能 |
| controlplane IAM 模块（跨账号四条） | allowAssumeIntoExternalAccounts（sts:AssumeRole on `arn:aws:iam::*:role/*`）、allowRAMShareCreate（ram:CreateResourceShare，条件 tag）、allowRAMShareManageOwn、allowRAMShareList | 假设进外部账号 + 管理 RAM 共享 |

外部账号 onboarding（发给账号 owner 的步骤，详见 traffic-mirror 仓库 docs/ 下 onboarding 文档）：

1. 账号 owner 创建角色，信任 `arn:aws:iam::<abcdedd-account-id>:role/opsss/<tm-cp-role-name>`（建议带 ExternalId 条件），权限：rds:DescribeDBInstances/DescribeDBClusters、ec2:DescribeNetworkInterfaces、ec2:Create/DeleteTrafficMirrorSession、Create/DeleteTrafficMirrorFilter(+Rule)、DescribeTrafficMirrorSessions/Filters/Targets、CreateTags、ram:AcceptResourceShareInvitation/GetResourceShareInvitations/GetResourceShares
2. 网络打通：VPC peering/TGW 到 abcdedd VPC，NLB SG 放行源 RDS 子网 CIDR 的 UDP/4789
3. controlplane `/admin/accounts` 页填入 role ARN + ExternalId + region

生产平台侧固定值（平台账号 ID、controlplane role ARN、worker SG ID、ExternalId）在 traffic-mirror 仓库 docs/ 下 onboarding 文档开头的 cheat sheet 表——本手册已脱敏，实际值以该文档为准。

---

## 5. db-upgrade 本体重建

### 5.1 前置条件

| 项 | 要求 | 检查 |
|----|------|------|
| 主机 | abcdedd 账号 dbms EC2（或任何能拿到 EC2 profile 的 Linux x86_64） | `curl -s http://169.254.169.254/latest/meta-data/iam/security-credentials/` |
| Docker | ≥ 20.10，docker compose v2 | `docker compose version` |
| 构建 IAM | 构建机需要 SSO profile（profile 名见 `build.sh` 内 `AWS_PROFILE`）跑 sync_config | `aws sso login --profile <sync-profile>` |
| Node | 构建机上 Node ≥ 18（前端宿主机构建） | `node -v` |
| 网络 | 构建机能访问 npm registry、pypi、AWS API | — |

### 5.2 构建（build.sh 逐环节）

```bash
cd db-upgrade
./build.sh v1.0.0 --push     # --push 导出 tarball 到 dist/
```

build.sh 实际做 4 件事（[build.sh](../build.sh)）：

1. **sync_config**：`cd backend && AWS_PROFILE=<sync-profile> python3 -m scripts.sync_config --versions` —— 从 AWS API + 官方文档页刷新 `backend/config/eol/*.yaml`（7 个引擎文件）与 `lts_versions.yaml`。需要该 profile 的 SSO 登录有效（profile 名见 build.sh）；不刷新也能构建（用仓库内现存数据），但 EOL 日期是旧的。
2. **后端镜像**：`docker buildx build --platform linux/amd64`，python:3.12-slim 基础，pip install 后 COPY 代码，uvicorn 2 workers 启动。
3. **前端宿主机构建**：`npm install && npm run build`（tsc + vite），产物 `frontend/dist`。**在宿主机跑而不是 Docker 里**——macOS Docker Desktop 的 buildkit DNS 有问题。
4. **前端镜像**：nginx:alpine，把 dist COPY 进去；容器启动时 sed 替换 nginx.conf 里的 BACKEND_PORT。

导出产物：`dist/db-upgrade-backend-<tag>.tar.gz`、`dist/db-upgrade-frontend-<tag>.tar.gz`（linux/amd64）。

### 5.3 部署（EC2 上）

目录布局（EC2 上约定）：

```
/home/ec2-user/db-upgrade/         # compose 项目目录
├── docker-compose.yaml
├── .env
├── data/                          # SQLite 挂载（备份这个目录！）
└── dist/                          # tarball 存放
```

发布步骤（同 [restart.sh](../restart.sh)）：

```bash
# 1. 传 tarball 到 EC2
scp dist/db-upgrade-*.tar.gz ec2-user@<dbms>:/home/ec2-user/db-upgrade/dist/

# 2. EC2 上执行
cd /home/ec2-user/db-upgrade
docker-compose down
docker images | grep upgrade | awk '{print $3}' | xargs -r docker rmi   # 清旧镜像
rm -f dist/*
mv /home/ec2-user/db-upgrade-*.tar.gz dist/ 2>/dev/null || true        # scp 可能落在 home
docker load < dist/db-upgrade-frontend-latest.tar.gz
docker load < dist/db-upgrade-backend-latest.tar.gz
docker-compose up -d
```

compose 关键点（[docker-compose.yaml](../docker-compose.yaml)）：

- backend 挂载 `./data:/app/backend/data`（SQLite 持久化在这个目录）
- backend 通过 `env_file: .env` 读全部环境变量
- frontend 容器里通过 `BACKEND_HOST=backend` 反代到 backend 容器
- 固定子网 `192.168.105.0/24`（rds-restore 用 104 段，避免冲突）

### 5.4 配置（.env 全量参考）

从 `.env.example` 复制后按需修改。**注意优先级与文档坑**：

> ⚠️ README 写的是 `DBU_` 前缀，但 [config.py](../backend/app/config.py) 的 `model_config = {"env_prefix": ""}` 实际**无前缀**——`.env.example` 里的 `AUTH_MODE`/`API_KEY` 等写法才是对的。DB_*（存储库连接）是 [storage/db.py](../backend/app/storage/db.py) 直接 `os.environ.get` 读的，同样无前缀。

| 变量 | 默认 | 说明 |
|------|------|------|
| `BACKEND_PORT` / `FRONTEND_PORT` | 8000 / 80 | 端口 |
| `AUTH_MODE` | prod | `prod`=EC2 跨账号 AssumeRole；`local`=本机 SSO profiles（仅开发用） |
| `AWS_DEFAULT_REGION` | ap-northeast-1 | |
| `CROSS_ACCOUNT_ROLE_NAME` | （见 portals.yaml） | 跨账号角色名 |
| `CROSS_ACCOUNT_ROLE_PATH` | （空→portals.yaml 的 `/opsss/`） | 角色路径 |
| `CROSS_ACCOUNT_EXTERNAL_ID` | （空） | AssumeRole ExternalId |
| `DB_TYPE` | sqlite | sqlite / mysql / postgresql（后两者需 DB_HOST 等） |
| `DB_HOST` / `DB_PORT` / `DB_NAME` / `DB_USER` / `DB_PASSWORD` | | DB_TYPE≠sqlite 时必填 |
| `PASSWORD_FETCH_METHOD` | （空） | `aws_sm`=从 Secrets Manager 取 DB 凭证 |
| `AWS_SECRET_ID` / `AWS_REGION` / `AWS_KMS_KEY_ID` | | aws_sm 时用；secret 需含 `{"username": "...", "password": "..."}` |
| `API_KEY` | （空） | 非空时所有变更类端点校验 `X-API-Key` 头；空=不校验。生产必设 |
| `MAX_COLLECTOR_WORKERS` | 10 | 每账号并行采集 worker 数 |
| `ENABLE_OIDC` + OIDC_* + `SECRET_KEY` | false | OIDC SSO（ ENABLE_OIDC 由 [auth.py](../backend/app/auth.py) 读 `ENABLE_OIDC` 环境变量判断） |
| `INITIAL_ADMIN_PASSWORD` | （空） | 首次启动且库内无 admin 时创建初始 admin；仅生效一次，之后密码存 users 表 bcrypt hash |
| `CONFIG_ENCRYPTION_KEY` | （自动） | 覆盖 Settings 页密码的 Fernet 加密 key；默认首启自动生成存 app_config 表。多副本部署必须显式设 |
| `DOCKER_PLATFORM` | （空） | compose 用，linux/amd64 交叉构建 |

**配置解析优先级**（跨账号相关）：`.env` 环境变量 > `portals.yaml` cross_account > 代码默认值（[cross_account.py](../backend/app/cross_account.py) `resolve_cross_account_config`）。

**首次启动会自动**：建 SQLite 全部表（instances/upgrade_tasks/switchover_binlog_positions/app_config/audit_logs/users/…）、生成 Fernet key 存 app_config。

### 5.5 首启后初始化

1. （可选）`.env` 里设过 `INITIAL_ADMIN_PASSWORD` → 用该密码登录创建 admin
2. 登录 Settings 页（`/settings`）逐项配置（见 §8.1）
3. 触发一次采集：首页"采集"→ 三个 portal 组
4. 验证：`curl -s http://localhost:8000/api/health` 返回 `{"status": "ok", "auth_mode": "prod"}`

---

## 6. rds-restore 重建

### 6.1 构建

```bash
cd rds-restore
./build.sh v1.0.0 --push
```

与 db-upgrade 同构：后端 python:3.12-slim（`run.py serve`），前端宿主机 npm build 后打 nginx:alpine 镜像，`--push` 导出 `dist/rds-restore-{backend,frontend}-<tag>.tar.gz`。构建脚本内置应用自检（起 FastAPI create_app）。

### 6.2 部署

compose（[docker-compose.yaml](../../rds-restore/docker-compose.yaml)）与 db-upgrade 几乎一致，差异：

| 项 | 值 |
|----|----|
| 容器 | `rds-restore-backend`（默认 8000）、`rds-restore-frontend`（默认 80） |
| 数据挂载 | `./data:/app/data`，SQLite 固定 `RDS_RESTORE_DB=/app/data/rds_restore.db` |
| 子网 | 192.168.104.0/24（与 db-upgrade 的 105 段错开） |
| AWS 凭证 | 不配 key，靠 EC2 instance profile（`<abcdedd-ec2-role>` 上的 `rds-restore-policy`） |

**同机共存时端口规划**（示例，按需调整）：

```bash
# rds-restore/.env
BACKEND_PORT=8010
FRONTEND_PORT=8091
```

> db-upgrade 通过 `rds_restore_url` 访问的是**后端 API**（`/api/...`），不是前端页。同机部署时 URL 填 `http://<host>:8010`（backend 端口）。

发布步骤与 db-upgrade 相同（down → rmi → load → up）。

### 6.3 .env 参考

关键项（完整见 `env.example`）：

| 变量 | 说明 |
|------|------|
| `RDS_RESTORE_DEFAULT_PASSWORD` | 所有恢复集群统一重置的密码（空=跳过重置） |
| `SQL_SOURCE_USER/PASSWORD`、`SQL_TARGET_USER/PASSWORD` | SQL 快照对源库/影子库的采集凭证 |
| `DB_TYPE` 等 | 存储库（默认 sqlite，挂载在 ./data） |
| `ENABLE_OIDC` + OIDC_* + `SECRET_KEY` | SSO（可选） |
| `INITIAL_ADMIN_PASSWORD` | 首个 admin 引导（同 db-upgrade 机制） |
| `TRANSIT_ACCOUNT_ID` / `TRANSIT_KMS_KEY_ID` / `TRANSIT_SUBNET_GROUP` | 平台账号恢复目标（subnet group 现用 `<restore-subnet-group>`，见附录 B） |

### 6.4 首启初始化

1. `INITIAL_ADMIN_PASSWORD` 登录建 admin（或用 OIDC）
2. 登录页建服务账号给 db-upgrade 用（用户名/密码填入 db-upgrade Settings 页的 rds-restore 组）——db-upgrade 代理调用时会以该账号调 `/api/auth/password-login` 拿 `rds_restore_session` cookie（12h 有效，自动续）
3. 验证：`curl -s http://<host>:8010/api/health`

---

## 7. traffic-mirror 重建

### 7.1 架构与基础设施清单

```
外部账号 RDS ENI ──TrafficMirrorSession──▶ abcdedd NLB (UDP/4789)
                                            │ VXLAN
                                            ▼
                              ingress ASG (spot, 1-3台, t3.medium)
                              worker-linux -config config.ingress.yaml
                                            │ Kafka (MSK, topic mirror.parsed)
                                            ▼
                    ┌───────────────────────┴───────────────────────┐
                    ▼                                               ▼
          worker ASG (1-2台)                              controlplane ASG (0-1台)
          worker-linux (process 角色)                       controlplane-linux (:8090)
          → PG / S3 / stdout / replay                      Web UI + 注册表 + 调度
                    │                                               ▲
                    ▼                                               │ HTTP :8090
          Aurora PG (traffic_mirror 库) ◀────────────────────────────┘
          S3 记录桶 → Athena/Glue (sql_events 表)
          SQS (RDS 事件) ← EventBridge
          Secrets: replay_targets, controlplane_auth
```

terraform 里的资源（全部在平台账号，tm terraform 仓库，见附录 B）：

| 资源 | terraform 位置 | 说明 |
|------|---------------|------|
| ingress ASG | ingress.tf | spot，user_data 从 S3 拉二进制+配置，systemd `ingress.service` |
| worker ASG | worker.tf | 同上，`worker.service`，消费 Kafka 写 PG/S3 |
| controlplane ASG | controlplane.tf | min 0 max 1，systemd `controlplane.service` |
| NLB | nlb.tf | 内部 NLB：UDP/4789→ingress，TCP/8090→controlplane（健康检查 HTTP /stats:8081、/health） |
| MSK | msk.tf | Kafka 3.9.x，3 broker，TLS，topic `mirror.parsed` 16 分区 |
| Aurora PG | rds.tf | `<tm-pg-cluster-id>`（见附录 B），aurora-postgresql .7，serverless v2 (0.5-4)，master 密码 Secrets Manager 托管+15 天轮换 |
| S3 ×2 | s3.tf | 资产桶（二进制/配置）+ 记录桶（SQL 事件 parquet） |
| Athena/Glue | athena.tf | `traffic_mirror` 库 `sql_events` 表，partition projection 免 MSCK |
| SQS + EventBridge | sqs.tf | RDS 事件 → controlplane 感知拓扑变化 |
| Secrets | secrets.tf | `replay_targets`（回放目标）、`controlplane_auth`（cookie_secret + azure client_secret） |
| SG ×3 | sg.tf | cluster（跳板机 `<jump-host-ip>` ×2 全端口）、lb（UDP/4789 from 内网网段、TCP/8090 from 集群 SG 及另一运营 SG，具体见 sg.tf）、rds（TCP/5432 from 集群 SG；TCP/3306 from dbms SG `<dbms-sg-id>` 及其两台 IP） |

### 7.2 发布机制（理解这一步才能正确重建）

**无镜像仓库**。流程是（`make deploy` = `make build-linux` + `terraform apply`）：

1. 本地交叉编译：`GOOS=linux GOARCH=amd64 go build` 出 `terraform/bin/worker-linux` 和 `terraform/bin/controlplane-linux`（web UI 先 `npm run build` 静态导出打进 controlplane 二进制）
2. terraform `aws_s3_object` 把二进制和渲染后的 yaml 配置传到资产桶（key 带 `random_id.server.hex`）
3. binary/config 的 md5 变化 → launch template user_data 里的 S3 key 变化 → ASG instance refresh 滚动替换实例
4. 实例 cloud-init：`aws s3 cp` 拉二进制+配置 → 写 systemd unit → 启动

**terraform state 是本地文件**（backend.tf 只有 provider 块，无 remote backend；`.terraform/` 和 `*.tfstate` 都 gitignore）。state 丢了用 `terraform import` 逐资源导入，或对照 `traffic-mirror/terraform/terraform.tfstate.*.backup`（最近一次 apply 的本地快照，214 个资源）。

**重要约束**：
- `enable_local_deploy=true`（生产默认）要求 apply 前 `bin/worker-linux`、`bin/controlplane-linux` 已存在于 terraform 目录，否则 `data.external.build` 直接报错
- Azure SSO 参数走 `TF_VAR_azure_client_secret`（不进 tfvars/state）；`azure_tenant_id`/`azure_client_id` 有默认值；redirect URL `https://<tm-external-domain>/azure/callback`
- 模块源用私有 registry：`<tfe-registry-host>/default/{iam,security-group}/<org>`（host/组织路径见 tm terraform 各 module `source`；需要网络可达 + terraform login）

### 7.3 重建步骤（terraform 全新 apply）

```bash
# 1. 构建（在 traffic-mirror 应用仓库根目录）
make build-linux          # 产出 terraform/bin/{worker-linux,controlplane-linux}

# 2. 切到 terraform 工作目录（独立 clone 的 tm terraform 仓库，
#    或应用仓库内嵌的 terraform/ 目录——两者内容相同）
cd <tm-terraform-repo-dir>   # 或 traffic-mirror/terraform
mkdir -p bin && cp <app-repo>/terraform/bin/* bin/   # 独立 clone 时同步二进制

# 3. 初始化 + 计划
terraform init
terraform plan

# 4. 应用（Azure secret 走环境变量）
TF_VAR_azure_client_secret='<secret>' terraform apply
```

已有基础设施、只发新版本：同上，apply 只滚动 ASG（binary/config hash 变化触发 instance refresh）。

**全新重建 vs state 丢失**：

- 基础设施还在、state 丢了：优先 `terraform import`（按 outputs.tf 资源清单）或用 app 仓库里的 tfstate backup 恢复 state，再 apply——直接盲 apply 会试图重建一切并因资源已存在而报错
- 基础设施也丢了（账号级灾难）：直接 apply 即可全量重建；Aurora PG 数据不可恢复（skip_final_snapshot=true 且无跨账号复制），账号注册表/用户需重新 /setup

### 7.4 基础设施验证

```bash
# controlplane 起来了（NLB 8090）
curl -s http://<nlb-dns>:8090/health

# ingress 收包（SSH 到 ingress 实例）
curl -s localhost:8081/stats | python3 -m json.tool
# 关注 packets_received_total / tcp_segments_total 在涨

# worker 消费（SSH 到 worker 实例）
curl -s localhost:8080/stats | python3 -m json.tool

# PG 可写（用 README 末尾的连接方法）
PASS=$(aws secretsmanager get-secret-value --secret-id '<rds-secret-arn>' \
  --query SecretString --output text | python3 -c "import json,sys; print(json.load(sys.stdin)['password'])")
PGPASSWORD=$PASS psql -h <tm-pg-endpoint> \
  -U <pg-user> -d <pg-db> -c 'select count(*) from traffic;'
```

### 7.5 controlplane 首启初始化

1. 浏览器打开 `http://<nlb-dns>:8090`（或外部域名）→ 无 admin 时自动进入 `/setup` 建首个 admin（本地账号；admin 被删光后 /setup 会重新可用）
2. `/admin/accounts` 添加要镜像的外部账号（role ARN + ExternalId + region）
3. 给 db-upgrade 建一个服务账号（或复用 admin），用户名/密码填 db-upgrade Settings 页"流量镜像服务"组——db-upgrade 调 `/local/login` 拿 `cp_session` cookie（8h，自动续期）

### 7.6 外部账号 onboarding

发给账号 owner：traffic-mirror 仓库 docs/ 下的 onboarding 文档（自包含，含 trust policy + 权限 policy JSON）。owner 建好角色、网络放行 UDP/4789 后，把 role ARN/ExternalId/region 填进 `/admin/accounts`。一分钟内 controlplane 开始在该账号创建 TrafficMirrorSession（tag `project=rds-traffic-mirror`）。

---

## 8. 三方集成联调

### 8.1 db-upgrade Settings 页配置（/settings）

全部存 `app_config` 表（Fernet 加密，密钥首启自动生成）。7 组：

| 组 | 键 | 用途 |
|----|----|------|
| CMDB 数据库连接 | `cmdb_db_host/port/user/name/password/secret_id` | 富化实例的应用/负责人/业务线（预检+详情页）。CMDB 是内部 MySQL |
| 源端数据库只读账号 | `db_readonly_user/password/secret_id` | SQL 快照采集（源库 SELECT） |
| 源端数据库管理员账号 | `db_admin_user/password` | kill 连接 / 只读切换（`mysql.rds_kill()`、`pg_terminate_backend()`） |
| 过滤规则 | `db_system_users/ip_prefixes/databases` | 内部连接过滤白名单 |
| 排期过滤 | `schedule_exclude_accounts` | 排期生成排除账号 |
| rds-restore 服务 | `rds_restore_url/username/password` | URL 指**后端 API**（如 `http://127.0.0.1:8010`），账密是 rds-restore 里的用户；proxy 登录端点 `/api/auth/password-login` |
| 流量镜像服务 | `tm_url/tm_username/tm_password` | URL 指 controlplane（如 `http://<nlb>:8090` 或外部域名），proxy 登录端点 `/local/login` |

每页有"测试连接"按钮（`/api/settings/test-cmdb|test-readonly|test-traffic-mirror`）。

### 8.2 联调验证

```bash
# 1. db-upgrade 后端可达
curl -s http://localhost:8000/api/health

# 2. 三方代理通（后端不需要上游真的完成操作，502 也证明代理转发正常）
SMOKE_API_KEY=<your-api-key> ./scripts/smoke-test.sh http://localhost:8000
# 期望：health PASS；GET /upgrade-test/* 返回 502（上游未配）；无 key 的变更请求 401/403

# 3. Settings 配好后端到端
#    前端 /upgrade-test/rds：
#    - "选择配置"能列出 rds-restore 的 source-accounts/snapshots → rds-restore 集成 OK
#    - "流量镜像"步骤能列出 mirror/instances → traffic-mirror 集成 OK
```

### 8.3 自签证书上游

内网部署的上游可能用自签证书。db-upgrade 默认**不校验**上游证书；要强制校验设 `RDS_RESTORE_VERIFY_SSL=1` / `TM_VERIFY_SSL=1`。

---

## 9. 数据持久化与备份恢复

### 9.1 各服务数据资产

| 服务 | 数据 | 位置 | 可否再生 |
|------|------|------|---------|
| db-upgrade | 实例快照（采集结果） | `data/db_upgrade.sqlite` instances 表 | ✅ 重新采集即有 |
| db-upgrade | 任务历史 + binlog 坐标 | 同库 upgrade_tasks、switchover_binlog_positions | ❌ 不可再生 |
| db-upgrade | 加密配置 + Fernet key | 同库 app_config | ❌ 丢了 Settings 全部重配 |
| db-upgrade | 用户/审计/SQL 快照 | 同库 users、audit_logs、sql_snapshots 等 | ❌（审计合规相关） |
| rds-restore | restore 记录/SQL 快照/执行日志 | `data/rds_restore.db` | 半可（restore 重发起，历史对比丢） |
| traffic-mirror | 账号注册表/用户/任务 | Aurora PG traffic_mirror 库 | ❌（用户/账号要重建） |
| traffic-mirror | SQL 事件历史 | S3 记录桶（parquet） | ✅（S3 版本化策略见桶配置） |
| traffic-mirror | terraform state | 本地 `terraform.tfstate` | ❌（丢则逐资源 import） |

### 9.2 为什么 binlog 坐标重要

`switchover_binlog_positions` 表记录每次切换时 green 集群的 binlog 位点——这是快速回滚后差异 SQL 定位的锚点。表丢了：30 天内的任务行还在时能从任务行兜底；更早的集群靠 `ensure_legacy_rollback_handle` 探测 AWS `-old1` 集群重建句柄，但**位点本身找不回来**，前端会提示"该回滚句柄为自动重建，且无切换记录佐证"。

### 9.3 备份策略（建议）

```bash
# db-upgrade SQLite —— EC2 上每日（SQLite 热备，WAL 模式下 .backup 安全）
sqlite3 /home/ec2-user/db-upgrade/data/db_upgrade.sqlite ".backup '/backup/db_upgrade-$(date +%F).sqlite'"
# 或直接停容器后冷拷整个 data/ 目录
docker-compose -f /home/ec2-user/db-upgrade/docker-compose.yaml stop backend
cp -a /home/ec2-user/db-upgrade/data /backup/db-upgrade-data-$(date +%F)
docker-compose -f /home/ec2-user/db-upgrade/docker-compose.yaml start backend

# rds-restore 同理
cp -a /home/ec2-user/rds-restore/data /backup/rds-restore-data-$(date +%F)

# traffic-mirror terraform state —— 每次 apply 后
cp terraform.tfstate /backup/tm-tfstate-$(date +%F-%H%M)

# Aurora PG —— 开启自动备份（terraform 已配 7 天）+ 定期 pg_dump 到 S3
```

### 9.4 恢复

```bash
# db-upgrade：把备份的 data/ 放回 compose 目录再 up
systemctl stop docker  # 或 docker-compose down
rm -rf /home/ec2-user/db-upgrade/data
cp -a /backup/db-upgrade-data-<date> /home/ec2-user/db-upgrade/data
cd /home/ec2-user/db-upgrade && docker-compose up -d
```

> Fernet key 在 app_config 表里，跟库一起恢复——**单独恢复库不恢复 key 的场景不存在**（key 就在库里）；但若设了 `CONFIG_ENCRYPTION_KEY` 环境变量，恢复时必须用同一个值，否则 Settings 密码全部解不开。

---

## 10. 三种典型重建场景

### 场景 A：只重发版本（日常发布）

代码在、数据在、基础设施在。就是 §5.2→§5.3 的循环：

```bash
# 构建机
./build.sh v1.2.3 --push
scp dist/db-upgrade-*.tar.gz ec2-user@<dbms>:/home/ec2-user/db-upgrade/dist/
# EC2
cd /home/ec2-user/db-upgrade && ./restart.sh   # 或按 §5.3 手动执行
```

涉及上游变更时同理发 rds-restore / traffic-mirror（后者走 `make deploy` 滚动 ASG）。

### 场景 B：主机丢失/重装，数据有备份

1. 新 EC2 装 docker + compose（§5.1）
2. IAM 不动（绑定 profile 即生效；确认实例绑的还是 `<abcdedd-ec2-role>`）
3. clone 仓库或直接取 tarball：tarball 若丢失则构建机重跑 build.sh
4. 恢复 `data/` 目录（§9.4）
5. 恢复 `.env`（从密码管理器/备份取——`.env` 不在 git 里！）
6. traffic-mirror：terraform apply 只需在构建机做一次发布（ASG 云端不受 EC2 丢失影响）；本机若也曾是 terraform 执行机，恢复 tfstate 备份
7. 验证清单 §11

### 场景 C：全新从零（最坏情况）

按 §2.2 优先级：

1. §3 clone 四个仓库
2. §4.2 db-upgrade IAM（ 目标账号 + abcdedd）→ §4.3 rds-restore IAM（3 源账号 + abcdedd + rds-restore-sg）→ §4.4 traffic-mirror IAM（terraform 会建 abcdedd 侧；外部账号按需 onboard）
3. §5 db-upgrade 构建→部署→.env→首启
4. §6 rds-restore 构建→部署→首启建账号
5. §7 traffic-mirror `make deploy`（全新 apply 全套基础设施）→ controlplane /setup → 外部账号 onboard
6. §8 Settings 页配 URL/凭证 → smoke test → 端到端验证
7. §9.3 立刻建备份任务

---

## 11. 验证清单

部署完成后逐项打勾：

**db-upgrade**
- [ ] `curl http://localhost:8000/api/health` → `{"status":"ok","auth_mode":"prod"}`
- [ ] 前端 `http://<host>/` 可打开
- [ ] `SMOKE_API_KEY=<key> ./scripts/smoke-test.sh http://localhost:8000` 全 PASS
- [ ] 无 API key 的变更请求被拒（401/403）
- [ ] 首页采集：三个 portal 组全部成功，实例列表非空
- [ ] 实例详情能看到 CMDB 富化信息（应用/负责人）
- [ ] Settings 页三组"测试连接"全绿

**rds-restore**
- [ ] `curl http://<host>:8010/api/health` → ok
- [ ] 前端可登录
- [ ] db-upgrade 升级测试页能列出 source-accounts / snapshots

**traffic-mirror**
- [ ] `curl http://<nlb>:8090/health` → ok
- [ ] controlplane `/setup` 或登录页可访问
- [ ] `/admin/accounts` 里已 onboarding 账号 RAM share=accepted、session 正常
- [ ] ingress `/stats` packets_received_total 在涨（有镜像流量时）
- [ ] PG traffic 表行数在涨；Athena 能查 sql_events
- [ ] db-upgrade 升级测试页能列出 mirror/instances

**IAM 抽查**
- [ ] §4.2 的  账号 assume-role 循环全 OK
- [ ] 升级预检不报权限错误（CloudWatch GetMetricStatistics 有权限——见 upgrade-permissions.md §10）

---

## 12. 常见问题排查

| 症状 | 定位 | 处理 |
|------|------|------|
| 采集报 `无法访问目标账号 …` AssumeRole AccessDenied | 目标账号角色缺失/trust 不对，或 abcdedd EC2 role 缺 sts:AssumeRole | §4.2 Verification 循环找出失败账号；db-upgrade docs/ 下 IAM 设置文档 Troubleshooting 节 |
| switchover 报 `not authorized to perform: rds:CreateBlueGreenDeployment`（caller 是 `<abcdedd-ec2-role>`） | 平台账号本账号资源不走 AssumeRole，`db-upgrade-source-policy` 缺升级权限 | 平台账号重 put `db-upgrade-source-policy`（含 PromoteReadReplicaDBCluster） |
| 日志 WARNING `AccessDenied … GetMetricStatistics` | 目标账号 policy 缺 CloudWatchReadOnly | 不阻断主流程；按 upgrade-permissions.md §10 补 |
| 升级测试页"流量镜像/恢复"报 502 | 上游 URL/凭证未配或上游挂了 | Settings 页配 rds_restore_url / tm_url + 账密；"测试连接"逐个验证 |
| 升级测试页 401 反复出现 | 上游改了密码 / cookie 过期且续期失败 | db-upgrade 会自动重登一次；持续 401 检查上游账号是否被禁用 |
| Settings 页密码保存后功能报解密失败 | 多副本部署但没设 `CONFIG_ENCRYPTION_KEY`，两个副本生成了不同 key | 停一个副本；固定设 `CONFIG_ENCRYPTION_KEY`；重配密码 |
| rds-restore 恢复集群报 SCP 拒绝 | CreateDBInstance 缺 business-line/managed-by/Name 标签 | rds-restore 代码自动带标签；若仍报错检查 SCP 规则版本 |
| rds-restore 跨账号复制快照报 KMS AccessDenied | 源账号 CMK policy 未放行 abcdedd | `scripts/setup-iam.py --account <name> --update-kms-policy` |
| traffic-mirror terraform plan 报 `bin/worker-linux not found` | 没先 build | `make build-linux`（产物须在 terraform 目录的 bin/ 下） |
| traffic-mirror terraform plan 全是 create 且资源实际存在 | state 丢了 | §7.3"state 丢失"分支：import 或恢复 tfstate backup |
| NLB 8090 不通 | controlplane ASG desired=0 或实例 unhealthy | ASG 临时起 1 台；看 /health 与 NLB target health |
| ingress /stats packets=0 | mirror session ENI 不对 / filter 缺方向规则 / SG 未放行 UDP/4789 | traffic-mirror README 排查决策树 + docs/superpowers/specs/2026-04-29-ingress-capture-debugging-playbook.md |
| worker 抓到 SQL 重复 | 同一 ENI 被多条 mirror session 覆盖 | `aws ec2 describe-traffic-mirror-sessions` 核对去重 |
| compose up 报子网冲突 | db-upgrade(105) / rds-restore(104) 固定子网与已有网络冲突 | 修改 compose 的 ipam 子网段 |
| 前端页面白屏但 /api/health 正常 | 前端容器 BACKEND_PORT 与实际不符 | 检查 .env 的 FRONTEND_PORT/BACKEND_PORT 和 compose 传参 |

---

## 附录 A：端口规划参考（dbms EC2 同机三套服务）

| 服务 | 前端 | 后端/API |
|------|------|---------|
| db-upgrade | 80 | 8000 |
| rds-restore | 8091（建议） | 8010（建议） |
| traffic-mirror | —（controlplane 自带 UI） | 8090（NLB） |

## 附录 B：占位符对照表

本手册已脱敏，正文中的 `<占位符>` 按下表到对应内部文档/配置文件取实际值（均在对应私有仓库内，与代码同步维护）：

| 占位符 | 含义 | 实际值来源 |
|--------|------|-----------|
| `<db-upgrade-repo-url>` / `<rds-restore-repo-url>` / `<traffic-mirror-repo-url>` / `<tm-terraform-repo-url>` | 4 个代码仓库 git 地址 | 团队内部代码平台检索仓库名；terraform 仓库为专项工作目录对应仓库 |
| `<tm-terraform-repo-dir>` | tm terraform 仓库 clone 后的本地目录名 | clone 后的目录名 |
| `<tm-pg-cluster-id>` | tm Aurora PG 集群 ID | tm terraform outputs / rds.tf |
| `<restore-subnet-group>` | rds-restore 恢复集群用子网组 | rds-restore 文档操作 2.5 |
| `<abcdedd-account-id>` | 平台账号 ID | `docs/upgrade-permissions.md` §2.1、`backend/config/portals.yaml` |
| `<abcdedd-ec2-role>` | dbms EC2 绑定的 role（含 instance profile 名） | `docs/upgrade-permissions.md` §3、rds-restore 仓库 docs/ 下文档"transit 账号 EC2 实例"节 |
|  个目标账号 ID | db-upgrade 采集/升级目标 | `backend/config/portals.yaml` `portals[].target_accounts`、db-upgrade docs/ 下 IAM 设置文档 "Account overview" |
| `<upgrade-role-name>` | db-upgrade 跨账号角色名（path `/opsss/`） | `backend/config/portals.yaml` `cross_account.role_name`、`.env.example` |
| 3 个源账号 ID / `<restore-role-name>` / `<restore-policy-name>` | rds-restore 源账号、跨账号角色及权限策略 | rds-restore 仓库 docs/ 下跨账号恢复环境文档"当前环境信息"表 |
| `<tm-cp-role-name>` | traffic-mirror controlplane 跨账号角色 | traffic-mirror 仓库 docs/ 下 onboarding 文档 cheat sheet |
| `<dbms-sg-id>` | dbms 安全组（RDS 恢复库入站源） | rds-restore 文档操作 2.5 |
| `<jump-host-ip>` | 跳板机 IP（tm cluster SG 白名单） | tm terraform `sg.tf`（cluster SG ingress） |
| `<tm-pg-endpoint>` / `<pg-user>` / `<pg-db>` | tm Aurora PG 连接信息 | traffic-mirror README"链接到数据库"节、tm terraform outputs |
| `<tfe-registry-host>` / `<org>` | 私有 terraform registry 及组织路径 | tm terraform 各 module `source`、同级 TFE 仓库 `backend.tf` |
| `<tm-external-domain>` | traffic-mirror 外部域名（Azure 回调） | tm terraform `variables.tf`（`azure_redirect_url` 默认值） |
| `<各目标账号的 admin SSO profile>` | 批量 IAM 命令用的 profile 名 | db-upgrade docs/ 下 IAM 设置文档 Step 2 的 profile→账号映射表 |