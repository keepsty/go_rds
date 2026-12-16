package services

import (
	"fmt"

	"github.com/keepsty/go_rds/internal/global"

	"github.com/keepsty/go_rds/pkg/pagination"

	"github.com/keepsty/go_rds/internal/orders/forms"
	ordersModels "github.com/keepsty/go_rds/internal/orders/models"

	"github.com/gin-gonic/gin"
)

// 获取任务列表
type GetTasksServices struct {
	*forms.GetTasksForm
	C        *gin.Context
	OrderID  string `json:"order_id"`
	Username string
}

func (s *GetTasksServices) Run() (responseData any, total int64, err error) {
	var records []ordersModels.InsightOrderTasks
	tx := global.App.DB.Table("`insight_order_tasks`").Where("order_id=?", s.OrderID).Scan(&records)
	if tx.RowsAffected == 0 {
		return records, total, fmt.Errorf("记录`%s`不存在", s.OrderID)
	}
	// 搜索
	if s.Search != "" {
		tx = tx.Where("`sql` like ?", "%"+s.Search+"%")
	}
	if s.Progress != "" {
		tx = tx.Where("progress=?", s.Progress)
	}
	total = pagination.Pager(&s.PaginationQ, tx, &records)
	return &records, total, nil
}

// 预览任务统计
type PreviewTasksServices struct {
	*forms.PreviewTasksForm
	C *gin.Context
}

// 任务进度统计结构
// 注意：completed_with_rollback_failure / paused 在 InsightOrderTasks.Progress
// 的 ENUM('PENDING','EXECUTING','COMPLETED','FAILED') 中不存在，恒为 0，
// 保留字段是为了兼容前端已有的 JSON 结构
type taskProgressStat struct {
	Total                        int `json:"total"`
	Unexecuted                   int `json:"unexecuted"`
	Processing                   int `json:"processing"`
	Completed                    int `json:"completed"`
	CompletedWithRollbackFailure int `json:"completed_with_rollback_failure"`
	Failed                       int `json:"failed"`
	Paused                       int `json:"paused"`
}

// 按英文枚举值统计任务进度
func countTaskProgress(tasks []ordersModels.InsightOrderTasks) taskProgressStat {
	var stat taskProgressStat
	stat.Total = len(tasks)
	for _, task := range tasks {
		switch task.Progress {
		case ordersModels.TaskProgressPending:
			stat.Unexecuted++
		case ordersModels.TaskProgressExecuting:
			stat.Processing++
		case ordersModels.TaskProgressCompleted:
			stat.Completed++
		case ordersModels.TaskProgressFailed:
			stat.Failed++
		}
	}
	return stat
}

func (s *PreviewTasksServices) Run() (responseData any, err error) {
	var tasks []ordersModels.InsightOrderTasks
	tx := global.App.DB.Table("`insight_order_tasks`").
		Select("progress").
		Where("order_id=?", s.OrderID).
		Find(&tasks)
	if tx.Error != nil {
		return taskProgressStat{}, tx.Error
	}

	return countTaskProgress(tasks), nil
}
