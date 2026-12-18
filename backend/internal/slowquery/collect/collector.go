// Package collect 定义慢查询采集框架：Collector 契约、原始行标准化
// 与批量收集缓冲。
//
// 本包是各数据库采集器实现（collect/mysql、collect/tidb、collect/redis 等
// 子包）的公共契约层，签名稳定性优先——修改 Collector 接口必须同步评审
// 所有已注册采集器实现。
package collect

import (
	"context"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/slowquery/models"
)

// Collector 每种数据库的慢查询采集器实现
// Fetch 拉取自上次游标以来的慢查询事件，返回标准化记录与新游标；
// 游标语义由各实现自定义（时间戳/文件偏移/递增序号），首次采集 cursor 为空串。
// 实现要求：context 超时与取消必须生效；单次 Fetch 内部行数受 batchLimit 约束；
// 连接使用完必须关闭（无状态每次建连，与 database.Adapter 约定一致）。
type Collector interface {
	Type() database.DatabaseType
	Fetch(ctx context.Context, cfg database.ConnectionConfig, cursor string, batchLimit int) (events []models.SlowQuery, nextCursor string, err error)
}
