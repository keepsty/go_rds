package clickhouse

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/keepsty/go_rds/internal/database"
	dbclickhouse "github.com/keepsty/go_rds/internal/database/clickhouse"
	"github.com/keepsty/go_rds/internal/orders/api/base"
)

// --- 测试辅助 ---

// fakeAdapter 实现 database.SQLAdapter，按 SQL 前缀返回预设行序列。
type fakeAdapter struct {
	mu        sync.Mutex
	responses map[string][][]database.QueryResult // SQL → 按调用次序弹出的结果序列
	errs      map[string][][]error                // SQL → 错误序列（优先于结果消费；nil 表示本轮不报错）
	calls     []string
}

func newFakeAdapter() *fakeAdapter {
	return &fakeAdapter{
		responses: make(map[string][][]database.QueryResult),
		errs:      make(map[string][][]error),
	}
}

// enqueue 为指定 SQL 预置结果序列（依次弹出，耗尽后重复最后一个）。
func (f *fakeAdapter) enqueue(sql string, results ...database.QueryResult) {
	f.responses[sql] = append(f.responses[sql], results)
}

// enqueueErr 为指定 SQL 预置错误序列（依次弹出，nil 表示本轮不报错，
// 耗尽后重复最后一个错误）。
func (f *fakeAdapter) enqueueErr(sql string, errs ...error) {
	f.errs[sql] = append(f.errs[sql], errs)
}

func (f *fakeAdapter) next(sql string) (database.QueryResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, sql)

	// 错误序列优先消费
	if seq := f.errs[sql]; len(seq) > 0 {
		e := seq[0][0]
		seq[0] = seq[0][1:]
		if len(seq[0]) == 0 {
			seq = seq[1:]
		}
		if len(seq) == 0 {
			seq = [][]error{{e}} // 耗尽后重复最后一个错误
		}
		f.errs[sql] = seq
		if e != nil {
			return database.QueryResult{}, e
		}
	}

	seq := f.responses[sql]
	if len(seq) == 0 {
		return database.QueryResult{}, errors.New("unexpected query: " + sql)
	}
	res := seq[0][0]
	seq[0] = seq[0][1:]
	if len(seq[0]) == 0 {
		seq = seq[1:]
	}
	if len(seq) == 0 {
		// 序列耗尽后最后一个结果无限重复（模拟持续 pending 等场景）
		seq = [][]database.QueryResult{{res}}
	}
	f.responses[sql] = seq
	return res, nil
}

func (f *fakeAdapter) Type() database.DatabaseType                           { return database.TypeClickHouse }
func (f *fakeAdapter) Capabilities() []database.Capability                   { return nil }
func (f *fakeAdapter) Ping(context.Context, database.ConnectionConfig) error { return nil }
func (f *fakeAdapter) Close() error                                          { return nil }

func (f *fakeAdapter) Query(_ context.Context, _ database.ConnectionConfig, req database.QueryRequest) (database.QueryResult, error) {
	return f.next(req.SQL)
}

func (f *fakeAdapter) Explain(context.Context, database.ConnectionConfig, database.QueryRequest) (database.QueryResult, error) {
	return database.QueryResult{}, errors.New("not implemented")
}

// shortPollEnv 缩短轮询参数（用后恢复），使超时场景可在毫秒级完成。
func shortPollEnv(t *testing.T) {
	t.Helper()
	oldInterval, oldTimeout := mutationPollInterval, mutationTrackTimeout
	mutationPollInterval = 5 * time.Millisecond
	mutationTrackTimeout = 200 * time.Millisecond
	t.Cleanup(func() {
		mutationPollInterval = oldInterval
		mutationTrackTimeout = oldTimeout
	})
}

func newTestTracker(qa database.SQLAdapter, log func(string)) *mutationTracker {
	tk := newMutationTracker(context.Background(), qa, database.ConnectionConfig{
		Schema: "order_db",
	}, "order-1", "task-1", log)
	tk.publishStatus = func(map[string]any) {} // 单测替换 Redis 推送为空操作
	return tk
}

// --- 测试 ---

// TestToConnectionConfig base.DBConfig → ConnectionConfig 字段映射。
func TestToConnectionConfig(t *testing.T) {
	cfg := toConnectionConfig(&base.DBConfig{
		Hostname: "10.0.0.1",
		Port:     9000,
		UserName: "ck_user",
		Password: "secret",
		Schema:   "order_db",
	})
	assert.Equal(t, "10.0.0.1", cfg.Host)
	assert.Equal(t, 9000, cfg.Port)
	assert.Equal(t, "ck_user", cfg.User)
	assert.Equal(t, "secret", cfg.Password)
	assert.Equal(t, "order_db", cfg.Schema)
	assert.LessOrEqual(t, cfg.Timeout, time.Duration(0), "工单链路不设语句级超时")
}

// TestNewExecutors 适配器经接口断言取得写执行能力，且能力声明不含写能力
// （das 只读边界不变）。
func TestNewExecutors(t *testing.T) {
	exec, qa, err := newExecutors()
	assert.NoError(t, err)
	assert.NotNil(t, exec)
	assert.NotNil(t, qa)

	assert.NotContains(t, qa.Capabilities(), database.CapDDL)
}

// TestTrackByIDDone 按 mutation_id 跟踪：is_done=1 → 确认完成。
func TestTrackByIDDone(t *testing.T) {
	shortPollEnv(t)
	f := newFakeAdapter()
	f.enqueue(dbclickhouse.BuildMutationStatusByIDQuery("m-1"), database.QueryResult{
		Columns: []string{"is_done", "latest_fail_reason"},
		Rows:    [][]any{{"1", nil}},
	})

	var logs []string
	res := newTestTracker(f, func(msg string) { logs = append(logs, msg) }).
		track("ALTER TABLE t DELETE WHERE 1", "order_db", "m-1")

	assert.True(t, res.Done)
	assert.True(t, res.Confirmed)
	assert.Empty(t, res.FailReason)
	assert.False(t, res.TimedOut)
}

// TestTrackByIDFail 按 mutation_id 跟踪：latest_fail_reason 非空 → 失败。
func TestTrackByIDFail(t *testing.T) {
	shortPollEnv(t)
	f := newFakeAdapter()
	f.enqueue(dbclickhouse.BuildMutationStatusByIDQuery("m-1"), database.QueryResult{
		Columns: []string{"is_done", "latest_fail_reason"},
		Rows:    [][]any{{"0", "Memory limit exceeded"}},
	})

	res := newTestTracker(f, func(string) {}).track("ALTER TABLE t DELETE WHERE 1", "order_db", "m-1")

	assert.False(t, res.Done)
	assert.True(t, res.Confirmed)
	assert.Equal(t, "Memory limit exceeded", res.FailReason)
}

// TestTrackByIDPendingThenDone 按 mutation_id 跟踪：首轮未完成、次轮完成。
func TestTrackByIDPendingThenDone(t *testing.T) {
	shortPollEnv(t)
	f := newFakeAdapter()
	q := dbclickhouse.BuildMutationStatusByIDQuery("m-1")
	f.enqueue(q, database.QueryResult{
		Columns: []string{"is_done", "latest_fail_reason"},
		Rows:    [][]any{{"0", nil}},
	})
	f.enqueue(q, database.QueryResult{
		Columns: []string{"is_done", "latest_fail_reason"},
		Rows:    [][]any{{"1", nil}},
	})

	res := newTestTracker(f, func(string) {}).track("ALTER TABLE t DELETE WHERE 1", "order_db", "m-1")

	assert.True(t, res.Done)
	assert.True(t, res.Confirmed)
	assert.Equal(t, 2, len(f.calls), "应轮询两次")
}

// TestTrackByIDTimeout 按 mutation_id 跟踪：始终未完成 → 超时，Confirmed=true
// （mutation 存在但未完成），上层按"状态待确认"处理。
func TestTrackByIDTimeout(t *testing.T) {
	shortPollEnv(t)
	f := newFakeAdapter()
	q := dbclickhouse.BuildMutationStatusByIDQuery("m-1")
	f.enqueue(q, database.QueryResult{
		Columns: []string{"is_done", "latest_fail_reason"},
		Rows:    [][]any{{"0", nil}},
	})

	res := newTestTracker(f, func(string) {}).track("ALTER TABLE t DELETE WHERE 1", "order_db", "m-1")

	assert.False(t, res.Done)
	assert.True(t, res.TimedOut)
	assert.True(t, res.Confirmed)
}

// TestTrackByIDNotFound 按 mutation_id 跟踪：system.mutations 查不到该行 →
// 超时且 Confirmed=false → 明确"状态待确认"。
func TestTrackByIDNotFound(t *testing.T) {
	shortPollEnv(t)
	f := newFakeAdapter()
	// 空 ResultSet：mutation 行不存在
	f.enqueue(dbclickhouse.BuildMutationStatusByIDQuery("m-404"), database.QueryResult{
		Columns: []string{"is_done", "latest_fail_reason"},
		Rows:    [][]any{},
	})

	res := newTestTracker(f, func(string) {}).track("ALTER TABLE t DELETE WHERE 1", "order_db", "m-404")

	assert.False(t, res.Done)
	assert.False(t, res.Confirmed)
	assert.True(t, res.TimedOut)

	// 错误信息明确"状态待确认"
	err := &MutationPendingError{Reason: "test"}
	assert.Contains(t, err.Error(), "状态待确认")
}

// TestTrackPending 按表兜底跟踪（未取到 mutation_id）：
// 未完成数量归零后复核最新 mutation 的 latest_fail_reason——
// 无失败记录 → 完成；数量始终 > 0 → 超时。
func TestTrackPending(t *testing.T) {
	shortPollEnv(t)

	// 归零 + 复核无失败 → 完成（SQL 无库前缀，兜底跟踪回退工单 schema：order_db）
	f := newFakeAdapter()
	f.enqueue(dbclickhouse.BuildPendingMutationQuery("order_db", "t"), database.QueryResult{
		Columns: []string{"count()"},
		Rows:    [][]any{{"0"}},
	})
	f.enqueue(dbclickhouse.BuildLatestMutationQuery("order_db", "t"), database.QueryResult{
		Columns: []string{"mutation_id", "command", "is_done", "latest_fail_reason"},
		Rows:    [][]any{{"m-1", "DELETE FROM t WHERE 1", "1", ""}},
	})
	res := newTestTracker(f, func(string) {}).track("ALTER TABLE t DELETE WHERE 1", "order_db", "")
	assert.True(t, res.Done)
	assert.True(t, res.Confirmed)
	assert.False(t, res.TimedOut)
	assert.Empty(t, res.FailReason)

	// 始终 pending → 超时
	f2 := newFakeAdapter()
	f2.enqueue(dbclickhouse.BuildPendingMutationQuery("order_db", "t"), database.QueryResult{
		Columns: []string{"count()"},
		Rows:    [][]any{{"1"}},
	})
	res2 := newTestTracker(f2, func(string) {}).track("ALTER TABLE t DELETE WHERE 1", "order_db", "")
	assert.False(t, res2.Done)
	assert.True(t, res2.TimedOut)
	assert.True(t, res2.Confirmed, "轮询观察到目标表 mutations 记录，Confirmed 应为 true")
}

// TestTrackPendingFailAttributed 按表兜底跟踪：计数归零但最新 mutation
// latest_fail_reason 非空，且 command 动作与本条 SQL 一致 → 归因本条，
// 返回失败而非误报完成。
func TestTrackPendingFailAttributed(t *testing.T) {
	shortPollEnv(t)
	f := newFakeAdapter()
	f.enqueue(dbclickhouse.BuildPendingMutationQuery("order_db", "t"), database.QueryResult{
		Columns: []string{"count()"},
		Rows:    [][]any{{"0"}},
	})
	f.enqueue(dbclickhouse.BuildLatestMutationQuery("order_db", "t"), database.QueryResult{
		Columns: []string{"mutation_id", "command", "is_done", "latest_fail_reason"},
		Rows:    [][]any{{"m-1", "DELETE FROM t WHERE id = 1", "1", "Memory limit exceeded"}},
	})

	var logs []string
	res := newTestTracker(f, func(msg string) { logs = append(logs, msg) }).
		track("ALTER TABLE t DELETE WHERE id = 1", "order_db", "")

	assert.False(t, res.Done, "失败不得误报为完成")
	assert.True(t, res.Confirmed)
	assert.False(t, res.TimedOut)
	assert.Equal(t, "Memory limit exceeded", res.FailReason)
	assert.Contains(t, strings.Join(logs, "\n"), "归因本条")
}

// TestTrackPendingFailUnattributed 按表兜底跟踪：latest_fail_reason 非空但
// command 动作与本条 SQL 不一致（可能为同表其他 mutation 的历史失败记录）→
// 语义不明，保守返回待确认（Done=false），不误报失败。
func TestTrackPendingFailUnattributed(t *testing.T) {
	shortPollEnv(t)
	f := newFakeAdapter()
	f.enqueue(dbclickhouse.BuildPendingMutationQuery("order_db", "t"), database.QueryResult{
		Columns: []string{"count()"},
		Rows:    [][]any{{"0"}},
	})
	f.enqueue(dbclickhouse.BuildLatestMutationQuery("order_db", "t"), database.QueryResult{
		Columns: []string{"mutation_id", "command", "is_done", "latest_fail_reason"},
		Rows:    [][]any{{"m-2", "MATERIALIZE INDEX idx IN t", "1", "Memory limit exceeded"}},
	})

	res := newTestTracker(f, func(string) {}).track("ALTER TABLE t DELETE WHERE id = 1", "order_db", "")

	assert.False(t, res.Done)
	assert.True(t, res.Confirmed)
	assert.Empty(t, res.FailReason, "归因不明时不得携带失败原因")
}

// TestTrackPendingConfirmAbnormal 计数归零但复核查询失败/查不到记录 →
// 保守返回待确认，不误判成功。
func TestTrackPendingConfirmAbnormal(t *testing.T) {
	shortPollEnv(t)

	// 复核查询报错（未预置复核查询结果 → fakeAdapter 返回 unexpected query 错误）
	f := newFakeAdapter()
	f.enqueue(dbclickhouse.BuildPendingMutationQuery("order_db", "t"), database.QueryResult{
		Columns: []string{"count()"},
		Rows:    [][]any{{"0"}},
	})
	res := newTestTracker(f, func(string) {}).track("ALTER TABLE t DELETE WHERE 1", "order_db", "")
	assert.False(t, res.Done)
	assert.True(t, res.Confirmed)

	// 复核查不到记录
	f2 := newFakeAdapter()
	f2.enqueue(dbclickhouse.BuildPendingMutationQuery("order_db", "t"), database.QueryResult{
		Columns: []string{"count()"},
		Rows:    [][]any{{"0"}},
	})
	f2.enqueue(dbclickhouse.BuildLatestMutationQuery("order_db", "t"), database.QueryResult{
		Columns: []string{"mutation_id", "command", "is_done", "latest_fail_reason"},
		Rows:    [][]any{},
	})
	res2 := newTestTracker(f2, func(string) {}).track("ALTER TABLE t DELETE WHERE 1", "order_db", "")
	assert.False(t, res2.Done)
	assert.True(t, res2.Confirmed)
}

// TestTrackPendingWithDBAndSchema 兜底跟踪的库名解析：
// SQL 含库前缀用库前缀，不含时回退工单 schema。
func TestTrackPendingWithDBAndSchema(t *testing.T) {
	shortPollEnv(t)
	f := newFakeAdapter()
	f.enqueue(dbclickhouse.BuildPendingMutationQuery("other_db", "t"), database.QueryResult{
		Columns: []string{"count()"},
		Rows:    [][]any{{"0"}},
	})
	f.enqueue(dbclickhouse.BuildLatestMutationQuery("other_db", "t"), database.QueryResult{
		Columns: []string{"mutation_id", "command", "is_done", "latest_fail_reason"},
		Rows:    [][]any{{"m-1", "DELETE FROM t WHERE 1", "1", ""}},
	})
	res := newTestTracker(f, func(string) {}).
		track("ALTER TABLE other_db.t DELETE WHERE 1", "order_db", "")
	assert.True(t, res.Done)
	assert.Contains(t, f.calls[0], "database = 'other_db'")
	assert.Contains(t, f.calls[1], "database = 'other_db'")

	f2 := newFakeAdapter()
	f2.enqueue(dbclickhouse.BuildPendingMutationQuery("order_db", "t"), database.QueryResult{
		Columns: []string{"count()"},
		Rows:    [][]any{{"0"}},
	})
	f2.enqueue(dbclickhouse.BuildLatestMutationQuery("order_db", "t"), database.QueryResult{
		Columns: []string{"mutation_id", "command", "is_done", "latest_fail_reason"},
		Rows:    [][]any{{"m-1", "DELETE FROM t WHERE 1", "1", ""}},
	})
	res2 := newTestTracker(f2, func(string) {}).
		track("ALTER TABLE t UPDATE x = 1 WHERE 1", "order_db", "")
	assert.True(t, res2.Done)
	assert.Contains(t, f2.calls[0], "database = 'order_db'")
}

// TestTrackByIDTimeoutEverFoundConfirmed 按 mutation_id 跟踪：首轮定位到目标
// 行、后续轮次持续查询失败 → 超时 Confirmed 仍为 true（found 跨轮保留）。
func TestTrackByIDTimeoutEverFoundConfirmed(t *testing.T) {
	shortPollEnv(t)
	f := newFakeAdapter()
	q := dbclickhouse.BuildMutationStatusByIDQuery("m-1")
	f.enqueueErr(q, nil, errors.New("boom")) // 首轮成功，次轮起持续报错
	f.enqueue(q, database.QueryResult{
		Columns: []string{"is_done", "latest_fail_reason"},
		Rows:    [][]any{{"0", nil}},
	})

	res := newTestTracker(f, func(string) {}).track("ALTER TABLE t DELETE WHERE 1", "order_db", "m-1")

	assert.False(t, res.Done)
	assert.True(t, res.TimedOut)
	assert.True(t, res.Confirmed, "曾定位到目标行，Confirmed 不得随单轮失败回退")
}

// TestTrackPendingTimeoutNoObservation 按表兜底跟踪：全程查询失败、从未观察到
// 该表的 mutations 记录 → 超时 Confirmed=false（状态待确认）。
func TestTrackPendingTimeoutNoObservation(t *testing.T) {
	shortPollEnv(t)
	f := newFakeAdapter()
	f.enqueueErr(dbclickhouse.BuildPendingMutationQuery("order_db", "t"), errors.New("boom"))

	res := newTestTracker(f, func(string) {}).track("ALTER TABLE t DELETE WHERE 1", "order_db", "")

	assert.False(t, res.Done)
	assert.True(t, res.TimedOut)
	assert.False(t, res.Confirmed, "从未观察到目标表 mutations 记录，Confirmed 应为 false")
}

// TestTrackUnresolvable 无 mutation_id 且解析不到表名：返回未确认结果
// （上层按"状态待确认"处理，本层不猜测）。
func TestTrackUnresolvable(t *testing.T) {
	shortPollEnv(t)
	f := newFakeAdapter()
	res := newTestTracker(f, func(string) {}).track("ALTER TABLE t", "order_db", "")
	assert.False(t, res.Done)
	assert.False(t, res.Confirmed)
	assert.Empty(t, f.calls, "不应发起任何跟踪查询")
}

// TestMutationPendingError 状态待确认错误文案。
func TestMutationPendingError(t *testing.T) {
	err := &MutationPendingError{Reason: "已提交但未确认完成"}
	assert.Contains(t, err.Error(), "ClickHouse mutation 执行状态待确认")
	assert.Contains(t, err.Error(), "已提交但未确认完成")
}

// TestMutationTargetDesc mutation 目标库表描述（用于待确认错误信息）。
func TestMutationTargetDesc(t *testing.T) {
	assert.Equal(t, "order_db.t", mutationTargetDesc("ALTER TABLE t DELETE WHERE 1", "order_db"))
	assert.Equal(t, "other_db.t", mutationTargetDesc("ALTER TABLE other_db.t DELETE WHERE 1", "order_db"))
	assert.Equal(t, "unknown", mutationTargetDesc("INSERT INTO t VALUES (1)", "order_db"))
}
