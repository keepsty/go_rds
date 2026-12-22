# GoRDS 阶段 B+C 多 Agent 协作实现计划

> **面向 AI 代理的工作者：** 必需子技能：使用 superpowers:subagent-driven-development（推荐）或 superpowers:executing-plans 逐任务实现此计划。步骤使用复选框（`- [ ]`）语法来跟踪进度。

**目标：** 建成统一数据库适配层（TiDB/ClickHouse/Doris/Redis 按能力接入），并完成 SQL 审核统一与生产 DDL 受控（阶段 B + 阶段 C）。

**架构：** 新增 `backend/internal/database/` 包承载 Adapter 接口、Registry 与各数据库实现；das/orders 通过 Registry 获取 Adapter，替换散落的 db_type 分支；审核侧抽取统一审核入口，方言差异由 Adapter 提供。所有任务 TDD、独立 commit、按波次（Wave）并行调度。

**技术栈：** Go 1.23 / Gin / GORM / database/sql + go-sql-driver/mysql（Doris 复用，**零新增依赖**）+ clickhouse-go/v2 + go-redis/v9；前端 Vue3 + AntD4。

**基线依据：** docs/00-源码基线与差距报告.md（GORDS-000）+ docs/plans/plan.md（总控）。salt 相关测试问题按用户指示**忽略**（其他会话已清理 salt 代码）。

---

## 0. 多 Agent 协作模型

### 0.1 角色分工

| 角色 | 职责 | 实现 |
|---|---|---|
| Orchestrator（主会话） | 任务拆分、派发、冲突检查、波次集成验证 | 本会话 |
| Executor agent | 单任务实现（TDD），返回修改文件+测试结果 | general-purpose，每任务一个新 agent |
| Reviewer agent | 审查 executor 产出：越权路径/凭据泄漏/并发问题/测试真实性 | 每 Wave 结束派一个 |

### 0.2 隔离规则（防冲突）

1. **并行 agent 只允许写各自任务声明的文件**，提示词中显式列出"允许修改/禁止修改"清单；
2. **go.mod/go.sum 只允许 Wave 1 的 B1 任务修改一次**（本计划实际零新增依赖，若 executor 提议加依赖必须上报 Orchestrator）；
3. 每个 agent 在独立 git commit 上工作，提交前 `git pull --rebase` 同步主干分支 `yky-adapter`；
4. 波次间集成验证由 Orchestrator 统一执行：`go test ./...` + `gofmt` + `npm run build`，全绿才进入下一波。

### 0.3 波次依赖图

```
Wave 0（2 agent 并行）     W0-A das/dao 测试修复 | W0-B CH工单禁用+get_tasks bug
        ↓
Wave 1（1 agent 串行）     B1 类型/能力接口 → B2 Registry/连接工厂
        ↓
Wave 2（4 agent 并行）     B3 TiDB | B4 ClickHouse | B5 Doris | B6 Redis KV   ← 目录互不相交
        ↓
Wave 3（3 agent 并行）     B7 das接入 | B8 db_type枚举+迁移 | B9 前端实例表单/工作台
        ↓  （B8 的 ALTER 需人工批准）
Wave 4（Phase C）          C1 统一审核入口 → C2 SELECT审核 → {C3 CH执行器 | C4 DDL跟踪 | C5 失败关闭测试} 并行
        ↓
Wave 5（1 agent）          回归 + 文档同步 + 人工验收清单
```

---

## 1. 文件结构（新建/修改总览）

```text
backend/internal/database/            # 全部新建（Wave 1-2）
├── adapter.go          # DatabaseType/Capability 常量 + 接口定义（唯一权威）
├── errors.go           # 错误分类（ErrUnsupportedType/ErrCapabilityNotSupported/...）
├── registry.go         # 注册表 + 能力检查 + 连接工厂入口
├── registry_test.go
├── testing/            # 契约测试辅助（对 Adapter 实现做统一行为断言）
│   └── contract_test.go
├── tidb/adapter.go     # Wave 2 B3（MySQL 复用同一实现，类型区分）
├── tidb/adapter_test.go
├── clickhouse/adapter.go
├── clickhouse/adapter_test.go
├── doris/adapter.go
├── doris/adapter_test.go
└── redis/adapter.go    # KVAdapter
└── redis/adapter_test.go

backend/internal/das/                 # Wave 3 B7 修改
├── dao/            # 保留兜底，逐步退役；execute 链改调 Registry
└── services/execute_mysql.go / execute_clickhouse.go / execute.go

backend/internal/common/
├── models/models.go:28     # B8: 列 ENUM 扩展 'Doris','Redis'
├── forms/instance.go       # B8: oneof 校验扩展
└── tasks/tasks.go:140-159  # B8: 同步 switch 加分支

backend/internal/orders/              # Wave 0/4 修改
├── models/models.go:30,112 # B8: DBType ENUM 扩展
├── api/execute/execute.go  # W0-B 禁用 CH（临时）；C3 实现 CH 执行器
├── services/syntax.go + commit.go  # C5: 审核口径统一
├── services/get_tasks.go   # W0-B: 进度值 bug
└── models + services       # C4: UNKNOWN 状态 + DDL Job 跟踪

backend/internal/inspect/
├── checker/check.go        # C1/C2: 统一入口 + SELECT 审核
└── checker/select.go       # C2: 新建 SELECT 风险审核器

www/src/
├── views/admin/system/instances/InstanceFormModal.vue  # B9: dbTypes 增 Doris/Redis
├── views/das/console/      # B9: 按 db_type 显示能力入口
└── api/admin.js / das.js   # B9 配套
```

**关键决策（已确认的设计约束）：**

- **D1 — DatabaseType 沿用现有库中值** `'MySQL','TiDB','ClickHouse'`，新增 `'Doris','Redis'`。plan.md 4.2 示例中的小写 `"tidb"` **不采纳**，否则现有 insight_instances 数据全部失效。
- **D2 — Doris 复用 go-sql-driver/mysql**（Doris FE 兼容 MySQL 协议），零新增依赖。
- **D3 — ClickHouse 工单临时禁用**（Wave 0 先加守卫），真执行器在 C3 实现。
- **D4 — secret_key 拆分推迟到 P1 加固**，不阻塞 B/C。
- **D5 — MySQL 与 TiDB 共用一个 Adapter 实现**，`Type()` 分别返回，能力一致。

---

## 2. Wave 0：前置小修（2 agent 并行，互不相交）

### 任务 W0-A：修复 das/dao 环境依赖测试

**文件：** 修改 `backend/internal/das/dao/db_test.go`（init 在 :146 附近直连 127.0.0.1:3306 并 panic）

- [ ] **步骤 1**：将 `init()` 中的建连+建表逻辑移入 `TestMain`，无 MySQL 时跳过：

```go
func TestMain(m *testing.M) {
	dsn := os.Getenv("GORDS_TEST_MYSQL_DSN")
	if dsn == "" {
		fmt.Println("skip: GORDS_TEST_MYSQL_DSN 未设置，跳过 das/dao 集成测试")
		os.Exit(0)
	}
	// 原 init() 中的建连/建表代码移到这里，失败 t.Fatalf
	os.Exit(m.Run())
}
```

- [ ] **步骤 2**：`go test ./internal/das/dao/`，预期 PASS（无 DSN 时输出 skip）。
- [ ] **步骤 3**：commit `test: das/dao 集成测试支持无 DB 环境跳过`。

### 任务 W0-B：CH 工单守卫 + get_tasks 进度值修复

**文件：**
- 修改 `backend/internal/orders/api/execute/execute.go:29-40`（CH case 返回 nil）
- 修改 `backend/internal/orders/services/get_tasks.go:47-61`（中文进度值与 ENUM 不匹配）
- 测试：`backend/internal/orders/services/get_tasks_test.go`（新建）

- [ ] **步骤 1（失败测试）**：

```go
func TestPreviewTasksProgressMapping(t *testing.T) {
	got := mapProgressCount([]models.InsightOrderTasks{
		{Progress: "PENDING"}, {Progress: "EXECUTING"},
	})
	want := map[string]int64{"PENDING": 1, "EXECUTING": 1}
	assert.Equal(t, want, got) // 修复前返回中文 key，断言失败
}
```

- [ ] **步骤 2**：运行确认失败；将统计逻辑改为使用 `models` 中定义的英文枚举常量，删除硬编码中文串。
- [ ] **步骤 3**：execute.go 中 `case "ClickHouse"` 改为返回明确错误而非 nil：

```go
case "ClickHouse":
	return nil, base.NewSQLExecuteError(errors.New("ClickHouse 工单执行器暂未启用：请勿创建 ClickHouse 类型的 DDL/DML 工单"))
```

- [ ] **步骤 4**：`go test ./internal/orders/...` PASS；commit `fix: orders 进度统计枚举对齐 + 禁用未实现的 ClickHouse 工单执行`。

---

## 3. Wave 1：适配层地基（1 agent 串行，B1→B2）

### 任务 B1：DatabaseType/Capability/接口定义

**文件：** 新建 `backend/internal/database/adapter.go`、`errors.go`

- [ ] **步骤 1**：写入核心定义（结合基线 D1 决策，值与现有库一致）：

```go
package database

import "context"

type DatabaseType string

const (
	TypeMySQL      DatabaseType = "MySQL"      // 与 insight_instances.db_type 现有值一致
	TypeTiDB       DatabaseType = "TiDB"
	TypeClickHouse DatabaseType = "ClickHouse"
	TypeDoris      DatabaseType = "Doris"
	TypeRedis      DatabaseType = "Redis"
)

type Capability string

const (
	CapSQLQuery  Capability = "sql.query"
	CapExplain   Capability = "sql.explain"
	CapSQLAudit  Capability = "sql.audit"
	CapDDL       Capability = "ddl.execute"
	CapMetadata  Capability = "metadata.read"
	CapSlowLog   Capability = "slowlog.read"
	CapKVRead    Capability = "kv.read"
	CapKVWrite   Capability = "kv.write"
	CapBackup    Capability = "backup"
)

// ConnectionConfig 由业务服务层从受控凭据构造，密码为解密后的明文，仅内存传递
type ConnectionConfig struct {
	InstanceID uint
	Host       string
	Port       int
	User       string
	Password   string
	Schema     string
	Timeout    time.Duration // 拨号/连接超时
}

// QueryRequest/QueryResult 对齐 das 现有 forms 与 InsightDASRecords 字段
type QueryRequest struct {
	SQL        string
	Schema     string
	Timeout    time.Duration
	MaxRows    int64
	RequestID  string
	Operator   string
}

type QueryResult struct {
	Columns      []string
	Rows         [][]any
	AffectedRows int64
	DurationMS   int64
	QueryID      string
	Truncated    bool
}

type Adapter interface {
	Type() DatabaseType
	Capabilities() []Capability
	Ping(ctx context.Context, cfg ConnectionConfig) error
	Close() error
}

// SQLAdapter：MySQL/TiDB/ClickHouse/Doris 实现
type SQLAdapter interface {
	Adapter
	Query(ctx context.Context, cfg ConnectionConfig, req QueryRequest) (QueryResult, error)
	Explain(ctx context.Context, cfg ConnectionConfig, req QueryRequest) (QueryResult, error)
}

// KVAdapter：仅 Redis 实现
type KVAdapter interface {
	Adapter
	ExecuteCommand(ctx context.Context, cfg ConnectionConfig, cmd []string, opts KVOptions) (QueryResult, error)
	ScanKeys(ctx context.Context, cfg ConnectionConfig, pattern string, limit int64) ([]string, error)
}
```

`errors.go`：

```go
var (
	ErrUnsupportedDBType    = errors.New("unsupported database type")
	ErrCapabilityNotSupport = errors.New("capability not supported for this database type")
	ErrAdapterNotRegistered = errors.New("adapter not registered")
)
```

- [ ] **步骤 2**：`go build ./internal/database/` 通过；`gofmt -w` 该目录。
- [ ] **步骤 3**：commit `feat(database): 统一适配层类型常量与能力接口定义`。

### 任务 B2：Registry + 能力检查 + 契约测试骨架

**文件：** 新建 `backend/internal/database/registry.go`、`registry_test.go`、`testing/contract_test.go`

- [ ] **步骤 1（失败测试）**：

```go
func TestRegistryGetAndCapabilityCheck(t *testing.T) {
	reg := NewRegistry()
	reg.Register(&stubAdapter{dbType: TypeTiDB, caps: []Capability{CapSQLQuery}})

	a, err := reg.Get(TypeTiDB)
	assert.NoError(t, err)
	assert.Equal(t, TypeTiDB, a.Type())

	_, err = reg.Get(TypeDoris) // 未注册
	assert.ErrorIs(t, err, ErrAdapterNotRegistered)

	err = reg.RequireCapability(TypeTiDB, CapDDL) // 未声明
	assert.ErrorIs(t, err, ErrCapabilityNotSupport)
}
```

- [ ] **步骤 2**：运行确认失败 → 实现：

```go
type Registry struct {
	mu       sync.RWMutex
	adapters map[DatabaseType]Adapter
}

func NewRegistry() *Registry { ... }
func (r *Registry) Register(a Adapter)            // 重复注册 panic（启动期注册，fail-fast）
func (r *Registry) Get(t DatabaseType) (Adapter, error)
func (r *Registry) RequireCapability(t DatabaseType, c Capability) error
// global.App 层面提供 package-level 默认 Registry，bootstrap 时注册全部实现
```

- [ ] **步骤 3**：`testing/contract_test.go` 提供各实现共用的行为断言函数（`RunAdapterContract(t, a Adapter)`：能力非空、Type 一致、Ping 错误分类），Wave 2 四个 agent 直接调用。
- [ ] **步骤 4**：测试 PASS；commit `feat(database): Adapter Registry 与契约测试骨架`。

---

## 4. Wave 2：四个 Adapter（4 agent 并行，目录互不相交）

**共同约束（写入每个 agent 提示词）：**
- 只允许创建/修改 `backend/internal/database/<各自目录>/` 下文件；
- 禁止修改 go.mod、das、orders、inspect、common 的任何文件；
- 必须调用 `testing.RunAdapterContract`；实现基于对现有 dao 代码的抽取（das/dao/db.go、dao/clickhouse.go 的逻辑搬移，不改变行为）；
- 所有方法接收 `context.Context` 与 `ConnectionConfig`；连接参数含 `MaxOpenConns`、拨号超时（沿用现有 3-5s 值）。

### 任务 B3：TiDB/MySQL Adapter

- [ ] `tidb/adapter.go`：实现 `SQLAdapter`。Query/Explain 逻辑自 `internal/das/dao/db.go` 的 `Open/Query/Execute` 搬移；`Type()` 返回 `TypeTiDB`；`mysql/` 同实现注册为 `TypeMySQL`（同一 struct，两个注册入口）。
- [ ] 能力声明：`CapSQLQuery, CapExplain, CapSQLAudit, CapDDL, CapMetadata, CapSlowLog`。
- [ ] 单测：SQL 构造、max_execution_time hint 透传、行数截断（Truncated=true）、连接错误→`ErrAdapterNotRegistered` 之外的分类错误；契约测试 PASS。
- [ ] commit `feat(database): TiDB/MySQL SQL Adapter`。

### 任务 B4：ClickHouse Adapter

- [ ] `clickhouse/adapter.go`：自 `internal/das/dao/clickhouse.go` 搬移；**仅 Query，无 Execute**（保持现有只读边界，写能力待工单链路实现时扩展）。
- [ ] 能力声明：`CapSQLQuery, CapExplain, CapMetadata, CapSlowLog`（不声明 CapDDL/CapSQLAudit——审核失败关闭，见 C5）。
- [ ] 单测：explain format 剥离适配（对应现有 `parser/rewrite.go:125` 行为）、context 超时传播；契约测试 PASS。
- [ ] commit `feat(database): ClickHouse 只读 Adapter`。

### 任务 B5：Doris Adapter

- [ ] `doris/adapter.go`：复用 go-sql-driver/mysql（D2 决策）；Query/Explain/DDL 语句执行接口预留（Execute 走 SQLAdapter.Query 的非 SELECT 分支，工单链路 Wave 4 使用）。
- [ ] 能力声明：`CapSQLQuery, CapExplain, CapSQLAudit, CapDDL, CapMetadata`。
- [ ] 单测：MySQL 协议 DSN 构造、Explain 语句拼装（`EXPLAIN <sql>`）；契约测试 PASS。
- [ ] commit `feat(database): Doris Adapter（MySQL 协议复用）`。

### 任务 B6：Redis KV Adapter

- [ ] `redis/adapter.go`：实现 `KVAdapter`。`ExecuteCommand` 前置**命令白名单校验参数**（白名单数据由调用方传入，Adapter 只执行已校验命令——权限不落在 Adapter 层，遵循 plan.md 4.3）；ScanKeys 用 SCAN（禁 KEYS）；GetKeyInfo 返回 type/ttl/size。
- [ ] 能力声明：`CapKVRead, CapKVWrite`（写能力默认关闭，由业务层白名单决定放行）。
- [ ] 单测：命令白名单拒绝路径、SCAN limit、miniredis 或接口 mock；契约测试 PASS。
- [ ] commit `feat(database): Redis KV Adapter 与命令白名单执行接口`。

**Wave 2 集成验证（Orchestrator）：** `go test ./internal/database/... && go build ./... && gofmt -l internal/database/` 全绿。

---

## 5. Wave 3：业务接入（3 agent 并行）

### 任务 B7：das 查询链路接入适配层

**文件：** 修改 `backend/internal/das/services/execute_mysql.go`、`execute_clickhouse.go`、`execute.go`（ExecuteApi 接口层）、`dao/`（保留最终 SQL 执行兜底或直接退役）

- [ ] 步骤 1（失败测试）：现有 `das/services` 的 `ExecuteMySQLQueryService` 测试改造——mock Registry 返回 stub SQLAdapter，断言 Run() 走 Registry 路径且 Capability 校验失败时拒绝执行。
- [ ] 步骤 2：`execute.go` 的 `ExecuteApi` 重构为从 `database.Registry.Get(dbType)` 取 SQLAdapter，删除 `MySQLExecuteApi`/`ClickHouseExecuteApi` 的类型分支；审计记录、白名单、权限检查逻辑**保持不动**（它们留在 service 层）。
- [ ] 步骤 3：`go test ./internal/das/...` PASS；das/query/mysql 与 query/clickhouse 端点行为回归一致。
- [ ] 步骤 4：commit `refactor(das): 查询执行接入统一适配层`。

### 任务 B8：db_type 枚举扩展 + 元数据同步（**含需人工批准的 ALTER**）

**文件：** 修改 `internal/common/models/models.go:28`、`internal/common/forms/instance.go:22,35`、`internal/orders/models/models.go:30,112`、`internal/common/tasks/tasks.go:140-159`；新建 `docs/migrations/2026-12-xx-dbtype-enum.sql`

- [ ] 步骤 1（失败测试）：forms 校验测试——`DbType: "Doris"` 通过 binding、`"Oracle"` 拒绝。
- [ ] 步骤 2：扩展各处 oneof 与常量；tasks.go switch 增加 `TypeDoris`（查 `information_schema.schemata`）、`TypeRedis`（查 `DBSIZE`→记录为单库实例）分支。
- [ ] 步骤 3：生成迁移脚本（**执行前必须人工批准**，plan.md 第 20 节红线）：

```sql
-- 正向：扩展枚举。回滚：改回原 ENUM（要求新数据无 Doris/Redis 记录）
ALTER TABLE insight_instances
  MODIFY COLUMN db_type ENUM('MySQL','TiDB','ClickHouse','Doris','Redis') NOT NULL;
ALTER TABLE insight_order_records
  MODIFY COLUMN db_type ENUM('MySQL','TiDB','ClickHouse','Doris','Redis') NOT NULL;
```

- [ ] 步骤 4：`go test ./internal/common/... ./internal/orders/models/...` PASS；commit（脚本入库，**不执行**）`feat: db_type 扩展 Doris/Redis 与元数据同步分支`。

### 任务 B9：前端适配

**文件：** 修改 `www/src/views/admin/system/instances/InstanceFormModal.vue:120-122`（dbTypes 数组加 Doris/Redis）、`www/src/views/das/console/`（按实例 db_type 显示能力入口，Redis 显示 KV 工作台占位"暂不支持"）、`www/src/api/admin.js`

- [ ] 步骤 1：实例表单 db_type 下拉加 Doris/Redis 并做连接测试参数差异化（Redis 需 DB 编号字段，隐藏 schema 选择）。
- [ ] 步骤 2：工作台对 Redis 实例显示"KV 查询（建设中）"禁用态——不隐藏后端已支持的能力，不放行未实现的能力。
- [ ] 步骤 3：`npm run build` 通过；commit `feat(www): 实例管理与工作台适配 Doris/Redis 类型`。

**Wave 3 集成验证（Orchestrator）：** 全量 `go test ./...` + `npm run build`；Reviewer agent 审查 B7 是否残留类型分支、B8 迁移脚本是否已执行（应未执行）。

---

## 6. Wave 4：Phase C —— SQL 安全与工单统一（串行 C1→C2，再并行 C3/C4/C5）

### 任务 C1：统一审核入口

**文件：** 修改 `internal/inspect/checker/check.go:164` `SyntaxInspectService.Run()`、新建 `internal/inspect/checker/entry.go`

- [ ] 步骤 1：抽取 `Audit(ctx, req AuditRequest) AuditResult` 统一入口，AuditRequest 含 db_type/sql/schema/operator/request_id；AuditResult 含 `[]RuleHit{RuleID, Level, Object, Reason, Advice}` + `RiskLevel`（L1-L4，对齐 plan.md 5.3）。
- [ ] 步骤 2：das 工作台与 orders 工单提交（`commit.go:199 inspectSQL`）改调同一入口——**先 orders 接入，das SELECT 路径在 C2 接**。
- [ ] 步骤 3：审核结果落库关联 SQL 指纹（`pkg/query/finger.go`）与实例 ID。
- [ ] commit `feat(inspect): 统一审核入口 Audit 与风险分级`。

### 任务 C2：SELECT 风险审核（TiDB 先行）

**文件：** 修改 `internal/inspect/checker/check.go:213-217`（删除"SELECT不允许审核"短路）、新建 `internal/inspect/checker/select.go` + `select_test.go`

- [ ] 步骤 1（失败测试）：无 WHERE 全表扫→L2；跨库 JOIN→L2；`information_schema`/`mysql.*` 系统表→L3；多语句/注释混淆→L4 拒绝。
- [ ] 步骤 2：实现基于 TiDB parser AST 的检查器：ResultSetNode 提取表→库表权限比对→无边界检测（无 WHERE/无 LIMIT 且表行数不可知时 L2 提示）→敏感前缀表名单（可配置）。
- [ ] 步骤 3：das `execute_*.go` 的 SELECT 路径接入 Audit（替换现仅有的语句类型白名单单层防线）。
- [ ] 步骤 4：绕过测试：`SELECT /*!1234 ...*/`、`select/*x*/1`、注释尾缀、多语句分片——全部命中拒绝或降级规则。
- [ ] commit `feat(inspect): SELECT 风险审核与工作台接入`。

### 任务 C3：ClickHouse 工单执行器（解除 W0-B 禁用）

- [ ] 基于 Wave 2 CH Adapter 补 Execute 能力（`clickhouse/adapter.go` 增写路径，mutation 用 `system.mutations` 跟踪状态）；
- [ ] execute.go 恢复 `case "ClickHouse"` 分发；DML 生成回滚 SQL 不适用（CH mutation 不可逆）——工单表单层禁用 CH DML 回滚预期并在前端明示。
- [ ] commit `feat(orders): ClickHouse 工单执行器（mutation 跟踪）`。

### 任务 C4：DDL Job 状态跟踪 + UNKNOWN 状态

**文件：** 修改 `internal/orders/models/models.go:116`（任务 Progress ENUM 增 'UNKNOWN'）、`internal/orders/api/tidb/ddl.go:16-66`

- [ ] TiDB：执行后/超时后查询 `information_schema.ddl_jobs`（按 job_id）确认实际状态；查不到→UNKNOWN，禁止自动重试。
- [ ] 需迁移：`ALTER TABLE insight_order_tasks MODIFY progress ENUM('PENDING','EXECUTING','COMPLETED','FAILED','UNKNOWN')`（入库待人工批准，同 B8 脚本文件）。
- [ ] 工单九态增加对应展示，WebSocket 推送 UNKNOWN 提示"状态待确认"。
- [ ] commit `feat(orders): TiDB 原生 DDL Job 跟踪与 UNKNOWN 任务状态`。

### 任务 C5：审核口径统一 + 失败关闭

- [ ] `services/syntax.go:63-70` 删除 EXPORT/ClickHouse 跳过分支：EXPORT 走语法+白名单审核（不做 DML 规则），ClickHouse 走 C1 统一入口（CH 方言规则 Wave 2 后评估，暂按"可解析的最小规则集+默认拒绝未知语法"）；
- [ ] `commit.go:286` 与 syntax.go 口径对齐（提取公共 `shouldAudit(sqlType, dbType) (bool, error)` 函数，单一事实源）；
- [ ] 失败关闭测试：parser panic、审核服务不可用、未知方言——全部拒绝提交/执行。
- [ ] commit `fix(orders): 审核口径统一与失败关闭策略`。

**Wave 4 集成验证：** 全量测试 + Reviewer agent 按 plan.md 18.4 清单审查（越权路径/凭据/并发/审计）。

## 7. Wave 5：收尾

- [ ] 回归全量测试与前端构建；更新 `docs/00-源码基线与差距报告.md` 能力矩阵；按 plan.md 19.1/19.2 生成人工验收清单（不含生产操作）。
- [ ] 人工批准并执行 2 个迁移脚本（B8/C4），更新部署文档。

---

## 8. 自检记录

- **规格覆盖度**：plan.md 阶段 B 九项 checklist → B1-B9 全覆盖；阶段 C 九项 → C1-C5 + W0-B 覆盖（账号隔离/审计完善并入 C5 与既有审计链路，标注为后续 P1 项"凭据隔离专项"）。
- **占位符扫描**：无 TODO/待定步骤；所有任务含具体文件与可运行验证命令。
- **类型一致性**：`DatabaseType` 常量值统一为大写首字母串（`"TiDB"` 等），与库中现有数据一致；接口签名在各任务间一致（`Query(ctx, cfg, req)`）；`Audit/AuditRequest/AuditResult` 仅在 C1 定义、C2/C5 引用。
- **依赖零新增**：Doris 复用 go-sql-driver/mysql，Redis 复用 go-redis/v9。
