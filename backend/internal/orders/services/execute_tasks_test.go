package services

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/keepsty/go_rds/internal/orders/api/base"
	"github.com/keepsty/go_rds/internal/orders/api/clickhouse"
	"github.com/keepsty/go_rds/internal/orders/api/tidb"
)

// ---------- C4：执行错误分类（UNKNOWN/状态待确认路径） ----------

// TestClassifyTaskError 验证执行错误分类：
//   - DDL 状态待确认错误 → 落库安全值 FAILED + pendingConfirm=true
//     （progress 列 ENUM 未含 'UNKNOWN'，直接写入会被 ENUM 校验拒绝，
//     列扩展脚本 docs/migrations/2026-12-17-task-progress-unknown.sql
//     执行后切换真枚举）
//   - CH mutation 状态待确认错误（C3 执行器以 SQLExecuteError 包装返回）
//     → 同等处理：FAILED + pendingConfirm=true
//   - SQLExecuteError → FAILED
//   - RollbackSQLError → COMPLETED（W0-B 既有语义）
func TestClassifyTaskError(t *testing.T) {
	cases := []struct {
		name         string
		err          error
		wantProgress string
		wantPending  bool
	}{
		{"DDL状态待确认", tidb.DDLStatePendingConfirmError{Err: errors.New("DDL 状态待确认")}, "FAILED", true},
		// C3 执行器实际返回形态：MutationPendingError 包装在 SQLExecuteError.Err 内
		{"CH mutation待确认(包装)", base.SQLExecuteError{Err: &clickhouse.MutationPendingError{Reason: "已提交但未确认完成"}}, "FAILED", true},
		// 防御：若未来执行器直接返回裸 MutationPendingError 也应识别
		{"CH mutation待确认(裸)", &clickhouse.MutationPendingError{Reason: "未定位到mutation"}, "FAILED", true},
		{"SQL执行失败", base.SQLExecuteError{Err: errors.New("Duplicate column")}, "FAILED", false},
		{"回滚SQL失败", base.RollbackSQLError{Err: errors.New("rollback fail")}, "COMPLETED", false},
		{"其他错误", errors.New("some error"), "FAILED", false},
	}

	for _, c := range cases {
		progress, pending := classifyTaskError(c.err)
		if progress != c.wantProgress || pending != c.wantPending {
			t.Errorf("%s: classifyTaskError = (%q, %v), want (%q, %v)",
				c.name, progress, pending, c.wantProgress, c.wantPending)
		}
	}
}

// TestMarkPendingConfirm 验证 result JSON 追加 pending_confirm:true 标记：
// 原有键保留、标记可被解析；JSON 解析失败时原样返回（不得产生畸形 JSON）。
func TestMarkPendingConfirm(t *testing.T) {
	// 正常：追加标记且保留原有键
	origin := `{"execute_log":"ok","error":"DDL 状态待确认","affected_rows":0}`
	marked := markPendingConfirm(origin)

	var m map[string]any
	if err := json.Unmarshal([]byte(marked), &m); err != nil {
		t.Fatalf("marked result is not valid json: %v\n%s", err, marked)
	}
	if v, ok := m["pending_confirm"].(bool); !ok || !v {
		t.Errorf("pending_confirm missing or not true: %s", marked)
	}
	if m["execute_log"] != "ok" {
		t.Errorf("original key lost: %s", marked)
	}
	if m["error"] != "DDL 状态待确认" {
		t.Errorf("original error lost: %s", marked)
	}

	// 非法 JSON：原样返回
	bad := `not-a-json`
	if got := markPendingConfirm(bad); got != bad {
		t.Errorf("invalid json should be returned as-is, got %q", got)
	}

	// 标记幂等：重复调用不产生重复键
	if got := markPendingConfirm(markPendingConfirm(origin)); strings.Count(got, "pending_confirm") != 1 {
		t.Errorf("markPendingConfirm should be idempotent, got %s", got)
	}
}
