package forms

// 恢复工单表单（阶段 F3，plan.md 10.4 恢复安全）。
//
// 决策：RESTORE 工单不走通用创建入口（CreateOrderForm 的 sql_type oneof
// 保持 DML/DDL/EXPORT 三值不变），专用端点 POST /api/v1/orders/restore
// 创建，仅管理员可达（路由挂 middleware.HasAdminPermission）。
// 恢复范围/恢复点由 restore_scope 注释字段 + 备份记录（恢复点）承载，
// 目标实例/恢复范围在审批流中人工批准。

type CreateRestoreOrderForm struct {
	Title string `form:"title" json:"title" binding:"required,min=3,max=196"`
	// BackupRecordID 恢复源备份记录 ID（database_backup_record.id，
	// 必须存在且状态为 success——备份产物已完成校验）
	BackupRecordID int64 `form:"backup_record_id" json:"backup_record_id" binding:"required,min=1"`
	// TargetInstanceID 恢复目标实例（insight_instances.instance_id，
	// 必须与备份源实例 db_type 一致）
	TargetInstanceID string `form:"target_instance_id" json:"target_instance_id" binding:"required,uuid"`
	// RestoreScope 恢复范围说明（注释字段，写入工单元数据供审批人确认影响范围）
	RestoreScope string   `form:"restore_scope" json:"restore_scope" binding:"max=1024"`
	Remark       string   `form:"remark" json:"remark" binding:"max=1024"`
	CC           []string `form:"cc" json:"cc"`
}
