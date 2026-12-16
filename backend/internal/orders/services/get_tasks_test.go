package services

import (
	"testing"

	ordersModels "github.com/keepsty/go_rds/internal/orders/models"
)

func TestCountTaskProgress(t *testing.T) {
	tasks := []ordersModels.InsightOrderTasks{
		{Progress: ordersModels.TaskProgressPending},
		{Progress: ordersModels.TaskProgressPending},
		{Progress: ordersModels.TaskProgressExecuting},
		{Progress: ordersModels.TaskProgressCompleted},
		{Progress: ordersModels.TaskProgressCompleted},
		{Progress: ordersModels.TaskProgressCompleted},
		{Progress: ordersModels.TaskProgressFailed},
	}

	stat := countTaskProgress(tasks)

	if stat.Total != 7 {
		t.Errorf("total = %d, want 7", stat.Total)
	}
	if stat.Unexecuted != 2 {
		t.Errorf("unexecuted = %d, want 2", stat.Unexecuted)
	}
	if stat.Processing != 1 {
		t.Errorf("processing = %d, want 1", stat.Processing)
	}
	if stat.Completed != 3 {
		t.Errorf("completed = %d, want 3", stat.Completed)
	}
	if stat.Failed != 1 {
		t.Errorf("failed = %d, want 1", stat.Failed)
	}
	// '已暂停' 状态在 InsightOrderTasks.Progress 的 ENUM 中不存在，应恒为 0
	if stat.Paused != 0 {
		t.Errorf("paused = %d, want 0", stat.Paused)
	}
	// 回滚失败完成状态同样不在 ENUM 中，应恒为 0
	if stat.CompletedWithRollbackFailure != 0 {
		t.Errorf("completed_with_rollback_failure = %d, want 0", stat.CompletedWithRollbackFailure)
	}
}

func TestCountTaskProgressEmpty(t *testing.T) {
	stat := countTaskProgress(nil)

	if stat.Total != 0 {
		t.Errorf("total = %d, want 0", stat.Total)
	}
	if stat.Unexecuted != 0 || stat.Processing != 0 || stat.Completed != 0 || stat.Failed != 0 {
		t.Errorf("all counters should be 0 for empty tasks, got: %+v", stat)
	}
}
