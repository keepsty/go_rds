package rules

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/models"
	"github.com/keepsty/go_rds/internal/inspection/ruleutil"
)

// TIDB-REPL-002（TiKV 副本健康）暂缺说明：information_schema.tikv_region_status
// 的列名（unavailable_peers 等）无法离线核实，按"不猜测列名"原则，
// 待真实 TiDB 环境验证列名与语义后补充实现（规则序号 TIDB-REPL-002
// 预留，届时经 DefaultRegistry 注册）。

// ---------- TIDB-DDL-001 running DDL ----------

// running DDL 阈值（条）。DDL 并发堆积会拖慢元数据变更并可能与大表
// add index 相互阻塞；阈值暂为代码常量，可配置化属后续演进。
const (
	ddlWarnCount = 3  // 预警阈值：running/queueing ≥3 条 warning
	ddlCritCount = 10 // 严重阈值：running/queueing ≥10 条 critical
)

// ddlJobsQuery TiDB DDL 任务查询。走 SQLAdapter.Query 直查而非 TiDB
// parser AST 解析（parser 依赖在规则层不引入）；state 列名以运行时
// 返回的 Columns 为准（大小写不敏感定位），不猜测列序。
const ddlJobsQuery = "ADMIN SHOW DDL JOBS"

// ddlJobsMaxRows ADMIN SHOW DDL JOBS 拉取行数上限（正常运行队列远小于
// 该值，防御异常膨胀的结果集；Truncated 时失败关闭，见 Check）。
const ddlJobsMaxRows = 1000

// ddlJobsRule TiDB running DDL 巡检规则。
//
// 口径：ADMIN SHOW DDL JOBS 结果中 state ∈ {running, queueing} 的条数
// （大小写不敏感）。state 列缺失（TiDB 版本差异导致列集变化）或查询
// 失败一律返回 error → unknown，不做列序猜测兜底。实例级指标：
// FindingKey 固定 "running_ddl"。
type ddlJobsRule struct{}

func (ddlJobsRule) ID() string { return "TIDB-DDL-001" }

func (ddlJobsRule) ApplyTo() []database.DatabaseType {
	return []database.DatabaseType{database.TypeTiDB}
}

func (ddlJobsRule) Check(ctx context.Context, cfg database.ConnectionConfig, adapter database.Adapter) (models.ItemResult, error) {
	if err := ctx.Err(); err != nil {
		return models.ItemResult{}, err
	}
	a, ok := ruleutil.AsSQLAdapter(adapter)
	if !ok {
		return models.ItemResult{}, fmt.Errorf("rules: adapter 未实现 SQLAdapter，running DDL 规则无法执行")
	}
	res, err := a.Query(ctx, cfg, database.QueryRequest{SQL: ddlJobsQuery, MaxRows: ddlJobsMaxRows})
	if err != nil {
		return models.ItemResult{}, fmt.Errorf("rules: ADMIN SHOW DDL JOBS 查询失败: %w", err)
	}
	// 结果集被 MaxRows 截断时计数不可信（running/queueing 条数会少算），
	// 按失败关闭返回 error → unknown（对齐 doris.go 的 Truncated 处理），
	// 不允许截断计数被误读为"队列空闲"。
	if res.Truncated {
		return models.ItemResult{}, fmt.Errorf("rules: ADMIN SHOW DDL JOBS 结果超过 %d 行被截断，DDL 计数不可信（失败关闭）", ddlJobsMaxRows)
	}

	// 按列名定位 state 列（TiDB 各版本列集可能有差异，以实际返回为准）。
	stateIdx := -1
	for i, c := range res.Columns {
		if strings.EqualFold(strings.TrimSpace(c), "state") {
			stateIdx = i
			break
		}
	}
	if stateIdx < 0 {
		return models.ItemResult{}, fmt.Errorf("rules: ADMIN SHOW DDL JOBS 未返回 state 列，无法统计 running DDL（columns=%v）", res.Columns)
	}

	running := 0
	for _, row := range res.Rows {
		// 逐行解析属纯计算循环，按契约检查 ctx（超时/取消及时退出）。
		if err := ctx.Err(); err != nil {
			return models.ItemResult{}, err
		}
		if stateIdx >= len(row) || row[stateIdx] == nil {
			continue
		}
		state := strings.ToLower(strings.TrimSpace(cellString(row[stateIdx])))
		switch state {
		case "running", "queueing":
			running++
		}
	}

	item := models.ItemResult{
		RuleID:     "TIDB-DDL-001",
		Category:   "ddl",
		FindingKey: "running_ddl",
		Value:      strconv.Itoa(running),
	}
	switch {
	case running >= ddlCritCount:
		item.Severity = models.SeverityCritical
		item.Threshold = strconv.Itoa(ddlCritCount)
		item.Detail = fmt.Sprintf("%d 个 DDL 任务处于 running/queueing 状态，已严重堆积", running)
		item.Advice = "暂停新 DDL 提交，检查是否存在卡住的 DDL（ADMIN SHOW DDL JOBS WHERE STATE != 'synced'）与大表 add index 进度，必要时重启异常 TiDB DDL owner"
	case running >= ddlWarnCount:
		item.Severity = models.SeverityWarning
		item.Threshold = strconv.Itoa(ddlWarnCount)
		item.Detail = fmt.Sprintf("%d 个 DDL 任务处于 running/queueing 状态，超过预警水位", running)
		item.Advice = "错峰提交 DDL，优先处理长时间未完成的大表变更，避免 DDL 队列阻塞业务元数据变更"
	default:
		item.Severity = models.SeverityOK
		item.Threshold = strconv.Itoa(ddlWarnCount)
		item.Detail = fmt.Sprintf("%d 个 DDL 任务处于 running/queueing 状态，处于健康水位", running)
		item.Advice = "DDL 队列健康，无需处理"
	}
	return item, nil
}
