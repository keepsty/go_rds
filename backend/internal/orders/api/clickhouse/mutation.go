// mutation.go 实现 ClickHouse mutation 跟踪：提交后轮询 system.mutations
// 确认完成/失败状态（轮询模式对齐 tidb 执行器的 processlist 轮询）。
//
// 跟踪策略：
//   - 适配层 Execute 返回了 mutation_id → 按 mutation_id 精确跟踪（全局唯一，
//     无需库表过滤）；
//   - 未取到 mutation_id → 按表跟踪未完成 mutation 数量（数量归零即完成）；
//   - 超时仍未确认完成 → 返回 MutationPendingError（"状态待确认"），
//     本层不猜测最终结果，由上层标记、人工核查 system.mutations。
package clickhouse

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cast"

	"github.com/keepsty/go_rds/internal/database"
	dbclickhouse "github.com/keepsty/go_rds/internal/database/clickhouse"
	"github.com/keepsty/go_rds/internal/orders/api/base"
	"github.com/keepsty/go_rds/pkg/utils"
)

// 轮询参数：间隔对齐 tidb processlist 轮询节奏；总时长覆盖常规 mutation。
// 包级变量以便单测缩短时长（勿并发修改）。
var (
	mutationPollInterval = 1 * time.Second
	mutationTrackTimeout = 5 * time.Minute
	mutationQueryTimeout = 10 * time.Second
)

// MutationPendingError mutation 已提交但在跟踪超时时间内未确认完成（或未能在
// system.mutations 中定位）。上层据此将任务标记为"状态待确认"。
type MutationPendingError struct {
	Reason string
}

func (e *MutationPendingError) Error() string {
	return "ClickHouse mutation 执行状态待确认：" + e.Reason
}

// MutationTrackResult mutation 跟踪结果。
type MutationTrackResult struct {
	// Done mutation 已确认执行完成
	Done bool
	// FailReason system.mutations.latest_fail_reason（非空即失败）
	FailReason string
	// Confirmed 跟踪期内是否定位到目标 mutation 相关记录（跨轮次保留：
	// 曾定位到即 true，即使后续轮次查询失败）。false = 状态待确认：
	// 未取到标识且未解析到表名，或按 id 全程未查到该行
	Confirmed bool
	// TimedOut 跟踪超时（Done=false 时上层按状态待确认处理）
	TimedOut bool
}

// mutationTracker mutation 跟踪器：经适配器 Query 轮询 system.mutations，
// 每次轮询经 Redis 推送状态（processlist 渲染流，对齐 tidb 轮询推送）。
type mutationTracker struct {
	ctx     context.Context
	qa      database.SQLAdapter
	cfg     database.ConnectionConfig
	orderID string
	taskID  string
	log     func(string)
	// publishStatus 状态推送钩子（默认经 RedisPublisher 推送，单测可替换）
	publishStatus func(status map[string]any)
}

func newMutationTracker(ctx context.Context, qa database.SQLAdapter, cfg database.ConnectionConfig,
	orderID, taskID string, log func(string)) *mutationTracker {
	publisher := base.NewRedisPublisher()
	return &mutationTracker{
		ctx:     ctx,
		qa:      qa,
		cfg:     cfg,
		orderID: orderID,
		taskID:  taskID,
		log:     log,
		publishStatus: func(status map[string]any) {
			publisher.Publish(orderID, taskID, utils.RenderProcessListStream, status)
		},
	}
}

// track 统一入口：优先按 mutation_id 精确跟踪；未取到标识时按表兜底跟踪；
// 两者皆不可得时直接返回未确认结果。
func (t *mutationTracker) track(sql, schema, mutationID string) MutationTrackResult {
	if mutationID != "" {
		return t.trackByID(mutationID)
	}
	db, table, ok := dbclickhouse.ExtractAlterTable(sql)
	if !ok || table == "" {
		t.log("未能从SQL中解析目标表名，无法跟踪 mutation 状态")
		return MutationTrackResult{}
	}
	if db == "" {
		db = schema
	}
	return t.trackPending(db, table, sql)
}

// trackByID 按 mutation_id 精确跟踪：is_done=1 完成；latest_fail_reason 非空失败。
// found 跨轮次保留（曾定位到目标行即记为 Confirmed），单轮查询失败不回退。
func (t *mutationTracker) trackByID(mutationID string) MutationTrackResult {
	query := dbclickhouse.BuildMutationStatusByIDQuery(mutationID)
	deadline := time.Now().Add(mutationTrackTimeout)
	var everFound bool

	for {
		found, done, failReason, err := t.queryStatus(query)
		if err != nil {
			// 查询失败不代表 mutation 失败：记录后继续轮询直至超时
			t.log(fmt.Sprintf("查询 system.mutations 失败：%s", err.Error()))
		} else {
			if found {
				everFound = true
			}
			t.publishMutationStatus(mutationID, found, done, failReason)
			if found {
				if failReason != "" {
					return MutationTrackResult{Confirmed: true, FailReason: failReason}
				}
				if done {
					return MutationTrackResult{Confirmed: true, Done: true}
				}
			}
		}
		if time.Now().After(deadline) {
			t.log("mutation 状态跟踪超时")
			return MutationTrackResult{Confirmed: everFound, TimedOut: true}
		}
		time.Sleep(mutationPollInterval)
	}
}

// trackPending 按表兜底跟踪：未完成 mutation 数量归零即全部提交侧完成。
// 注意：CH 失败 mutation 的 is_done 同样置 1，仅凭计数归零会误判成功——
// 归零后须复核该表最新一条 mutation 的失败原因并归因（见 confirmPending）。
// Confirmed 语义：跟踪期内至少一轮查询成功（观察到该表的 mutations 记录）即为 true。
func (t *mutationTracker) trackPending(db, table, sql string) MutationTrackResult {
	query := dbclickhouse.BuildPendingMutationQuery(db, table)
	deadline := time.Now().Add(mutationTrackTimeout)
	var everObserved bool

	for {
		res, err := t.qa.Query(t.ctx, t.cfg, database.QueryRequest{
			SQL:     query,
			Timeout: mutationQueryTimeout,
			MaxRows: 1,
		})
		if err != nil {
			t.log(fmt.Sprintf("查询 system.mutations 失败：%s", err.Error()))
		} else if len(res.Rows) > 0 && len(res.Rows[0]) > 0 {
			everObserved = true
			pending := cast.ToInt64(res.Rows[0][0])
			t.publishMutationStatus(fmt.Sprintf("%s.%s", db, table), true, pending == 0, "")
			if pending == 0 {
				return t.confirmPending(db, table, sql)
			}
		}
		if time.Now().After(deadline) {
			t.log("mutation 状态跟踪超时")
			return MutationTrackResult{Confirmed: everObserved, TimedOut: true}
		}
		time.Sleep(mutationPollInterval)
	}
}

// confirmPending 计数归零后复核该表最新一条 mutation 的 latest_fail_reason：
//   - 无失败记录 → 视为执行完成；
//   - latest_fail_reason 非空且 command 动作与本条 SQL 一致 → 归因于本条，返回失败；
//   - latest_fail_reason 非空但动作不一致（可能为同表其他 mutation 的历史失败
//     记录，非本条语义不明）→ 保守返回待确认（Done=false），上层标记人工核查；
//   - 复核查询失败或查不到记录（异常）→ 同样保守返回待确认。
//
// 局限声明：按表取"最新一条"与动作关键字归因均为启发式——并发同表提交多个
// mutation 时可能取到非本条记录，此时宁可保守待确认，不误判成功、不误报失败。
func (t *mutationTracker) confirmPending(db, table, sql string) MutationTrackResult {
	res, err := t.qa.Query(t.ctx, t.cfg, database.QueryRequest{
		SQL:     dbclickhouse.BuildLatestMutationQuery(db, table),
		Timeout: mutationQueryTimeout,
		MaxRows: 1,
	})
	if err != nil {
		t.log(fmt.Sprintf("复核 system.mutations 最新 mutation 失败：%s", err.Error()))
		return MutationTrackResult{Confirmed: true}
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) < 4 {
		t.log("未在 system.mutations 中查到最新 mutation 记录，状态不明")
		return MutationTrackResult{Confirmed: true}
	}
	row := res.Rows[0]
	failReason := cast.ToString(row[3])
	if failReason == "" {
		return MutationTrackResult{Confirmed: true, Done: true}
	}

	// 失败归因：command 为不含 ALTER TABLE 前缀的动作文本（如
	// "DELETE FROM t WHERE ..."），动作关键字与本条 SQL 一致才归因于本条
	commandAction := dbclickhouse.MutationCommandAction(cast.ToString(row[1]))
	if commandAction != "" && commandAction == dbclickhouse.MutationActionOf(sql) {
		t.log(fmt.Sprintf("mutation 执行失败（归因本条）：%s", failReason))
		return MutationTrackResult{Confirmed: true, FailReason: failReason}
	}
	t.log("检测到失败 mutation 但无法归因于本条，状态待确认")
	return MutationTrackResult{Confirmed: true}
}

// queryStatus 执行单条 mutation 状态查询（is_done, latest_fail_reason）。
func (t *mutationTracker) queryStatus(query string) (found, done bool, failReason string, err error) {
	res, err := t.qa.Query(t.ctx, t.cfg, database.QueryRequest{
		SQL:     query,
		Timeout: mutationQueryTimeout,
		MaxRows: 1,
	})
	if err != nil {
		return false, false, "", err
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return false, false, "", nil
	}
	row := res.Rows[0]
	done = cast.ToString(row[0]) == "1"
	if len(row) > 1 && row[1] != nil {
		failReason = cast.ToString(row[1])
	}
	return true, done, failReason, nil
}

// publishMutationStatus 经 Redis 推送 mutation 轮询状态（对齐 tidb 的
// processlist 推送，前端实时展示跟踪进展）。
func (t *mutationTracker) publishMutationStatus(target string, found, done bool, failReason string) {
	t.publishStatus(map[string]any{
		"target":             target,
		"found_in_mutations": found,
		"is_done":            done,
		"latest_fail_reason": failReason,
	})
}
