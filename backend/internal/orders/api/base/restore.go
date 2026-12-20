package base

// 恢复工单共享类型与恢复源备份记录加载（阶段 F3，plan.md 10.4 恢复安全）。
//
// 放在 base 包的原因：恢复源校验同时被创建链路（orders/services，校验备份
// 存在且 completed、目标实例 db_type 匹配）与执行链路（orders/api/mysql，
// 执行前二次确认备份产物）复用；api 包不能反向 import services
//（services → api/execute → api/mysql 会成环），故收敛在双方共同依赖的 base。
//
// 恢复元数据承载：恢复工单 Content / 任务 SQL 字段存 RestoreOrderMeta 的
// JSON（恢复工单没有 SQL 文本，gen_tasks 对 RESTORE 类型显式拦截——任务行
// 由创建服务单条生成）。执行链路解析该 JSON 后重新加载备份记录复核，
// 不信任创建时的路径快照（backup_path 以执行时库内最新值为准）。

import (
	"fmt"

	"github.com/keepsty/go_rds/internal/global"
)

// RestoreOrderMeta 恢复工单元数据（Content / 任务 SQL 承载的 JSON）
type RestoreOrderMeta struct {
	BackupRecordID int64  `json:"backup_record_id"` // 恢复源备份记录 ID（database_backup_record.id）
	RestoreScope   string `json:"restore_scope"`    // 恢复范围说明（注释字段，审批人可读）
	BackupTool     string `json:"backup_tool"`      // 备份工具（本期仅 mysqldump 逻辑恢复）
	BackupPath     string `json:"backup_path"`      // 创建时的产物路径快照（执行时以库内最新值为准）
}

// RestoreSourceRecord 备份记录恢复源投影（database_backup_record 行）
type RestoreSourceRecord struct {
	ID         int64  `gorm:"column:id"`
	TaskID     int64  `gorm:"column:task_id"`
	Tool       string `gorm:"column:tool"`
	BackupPath string `gorm:"column:backup_path"`
	Status     string `gorm:"column:status"`
	SizeBytes  int64  `gorm:"column:size_bytes"`
}

// LoadRestoreSourceRecord 加载恢复源备份记录（存在性校验）。
// database_backup_record 由 cluster 模块备份链路写入（同一 MySQL 库，
// gorm 直接读取，避免 orders → cluster dao 模块耦合）。
func LoadRestoreSourceRecord(recordID int64) (*RestoreSourceRecord, error) {
	if recordID <= 0 {
		return nil, fmt.Errorf("备份记录 ID 非法: %d", recordID)
	}
	var rec RestoreSourceRecord
	tx := global.App.DB.Table("database_backup_record").
		Select("id, task_id, tool, backup_path, status, size_bytes").
		Where("id = ?", recordID).
		Take(&rec)
	if tx.Error != nil {
		return nil, fmt.Errorf("备份记录 #%d 不存在或查询失败: %w", recordID, tx.Error)
	}
	return &rec, nil
}
