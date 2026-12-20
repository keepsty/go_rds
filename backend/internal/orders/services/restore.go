package services

// 恢复工单创建服务（阶段 F3，plan.md 10.4 恢复安全）。
//
// 设计要点：
//   - 专用入口：RESTORE 不走通用创建端点（CreateOrderForm 的 sql_type oneof
//     保持 DML/DDL/EXPORT），仅管理员经 POST /api/v1/orders/restore 创建
//     （路由挂 middleware.HasAdminPermission）；
//   - 恢复源校验：备份记录必须存在且状态为 success（产物已过执行器校验）、
//     本期仅接受 mysqldump 逻辑备份（物理备份/Redis RDB 恢复需停库，属后续
//     演进，显式拒绝）；
//   - 目标校验：目标实例必须存在且 db_type 与备份源实例一致（禁止跨类型恢复），
//     本期仅 MySQL 可恢复；
//   - 审批复用：走现有 ApprovalFlow 绑定（generateApprovalRecordsForUser），
//     生产恢复人工批准由审批流承载，AI 不参与（10.4）；
//   - 任务单条生成：恢复工单没有 SQL 文本，Content/任务 SQL 承载恢复元数据
//     JSON（base.RestoreOrderMeta），gen_tasks 对 RESTORE 显式拦截；
//   - 全链路审计：操作日志（WriteOrderLog）+ 通知复用现有 notifier 工单消息。

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/keepsty/go_rds/internal/global"

	"github.com/keepsty/go_rds/pkg/notifier"
	"github.com/keepsty/go_rds/pkg/utils"

	commonModels "github.com/keepsty/go_rds/internal/common/models"
	"github.com/keepsty/go_rds/internal/orders/api/base"
	"github.com/keepsty/go_rds/internal/orders/forms"
	"github.com/keepsty/go_rds/internal/orders/models"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// restoreLogicalTool 本期逻辑恢复唯一支持的备份工具（mysqldump 产物 →
// mysql 客户端导入；与 cluster/services RestoreExecutor 范围裁定一致）
const restoreLogicalTool = "mysqldump"

// validateRestoreSource 校验备份记录可作恢复源（离线纯函数，单测覆盖）：
// 状态必须为 success（备份执行器产物校验通过）、工具为本期支持的逻辑备份
// mysqldump、产物路径非空。
func validateRestoreSource(src *base.RestoreSourceRecord) error {
	if src == nil {
		return fmt.Errorf("备份记录不存在")
	}
	if src.Status != "success" {
		return fmt.Errorf("备份记录 #%d 状态为 %s，仅已成功（success）的备份可发起恢复", src.ID, src.Status)
	}
	if strings.ToLower(strings.TrimSpace(src.Tool)) != restoreLogicalTool {
		return fmt.Errorf("备份记录 #%d 备份工具为 %s，本期仅支持 mysqldump 逻辑备份恢复（物理备份 xtrabackup/br 恢复需停库、Redis RDB 替换需重启，均属后续演进）",
			src.ID, src.Tool)
	}
	if strings.TrimSpace(src.BackupPath) == "" {
		return fmt.Errorf("备份记录 #%d 缺少产物路径，无法发起恢复", src.ID)
	}
	return nil
}

// validateRestoreTarget 校验恢复目标实例（离线纯函数，单测覆盖）：
// db_type 必须与备份源实例一致（禁止跨类型恢复），且本期仅 MySQL 可恢复。
func validateRestoreTarget(sourceDbType, targetDbType string) error {
	src := strings.ToLower(strings.TrimSpace(sourceDbType))
	tgt := strings.ToLower(strings.TrimSpace(targetDbType))
	if src == "" || tgt == "" {
		return fmt.Errorf("备份源或目标实例 db_type 为空，禁止恢复")
	}
	if src != tgt {
		return fmt.Errorf("目标实例 db_type（%s）与备份源实例 db_type（%s）不一致，禁止跨类型恢复", targetDbType, sourceDbType)
	}
	if tgt != "mysql" {
		return fmt.Errorf("db_type %s 恢复本期不支持（TiDB 产物需 Lightning 导入、Redis 需停库替换 RDB、物理恢复需停库，均属后续演进）", targetDbType)
	}
	return nil
}

// 提交恢复工单
type CreateRestoreOrderService struct {
	*forms.CreateRestoreOrderForm
	C        *gin.Context
	Username string
}

func (s *CreateRestoreOrderService) Run() error {
	// 1. 恢复源：备份记录存在且状态/工具/产物路径合规
	src, err := base.LoadRestoreSourceRecord(s.BackupRecordID)
	if err != nil {
		return err
	}
	if err := validateRestoreSource(src); err != nil {
		return err
	}

	// 2. 备份任务 → 备份源实例 db_type（恢复点归属）
	var backupTask struct {
		DbType     string
		InstanceID string
	}
	tx := global.App.DB.Table("database_backup_task").
		Select("db_type, instance_id").
		Where("id = ?", src.TaskID).
		Take(&backupTask)
	if tx.Error != nil {
		return fmt.Errorf("备份记录 #%d 关联的备份任务 #%d 不存在或查询失败: %w", src.ID, src.TaskID, tx.Error)
	}

	// 3. 目标实例：存在且 db_type 与备份源一致（本期仅 MySQL）
	var target commonModels.InsightInstances
	tx = global.App.DB.Table("insight_instances").
		Where("instance_id = ?", s.TargetInstanceID).
		Take(&target)
	if tx.Error != nil {
		return fmt.Errorf("目标实例 %s 不存在或查询失败: %w", s.TargetInstanceID, tx.Error)
	}
	if err := validateRestoreTarget(backupTask.DbType, string(target.DbType)); err != nil {
		return err
	}

	// 解析目标实例 UUID（工单 InstanceID 列）
	targetUUID, err := utils.ParserUUID(s.TargetInstanceID)
	if err != nil {
		return err
	}

	// 恢复元数据（Content / 任务 SQL 承载；执行链路解析后复核并执行）
	meta := base.RestoreOrderMeta{
		BackupRecordID: src.ID,
		RestoreScope:   s.RestoreScope,
		BackupTool:     strings.ToLower(strings.TrimSpace(src.Tool)),
		BackupPath:     src.BackupPath,
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("序列化恢复元数据失败: %w", err)
	}

	// 目标实例所属环境名（工单 Environment 列）
	var env commonModels.InsightInstanceEnvironments
	if target.Environment > 0 {
		global.App.DB.Table("insight_instance_environments").
			Select("name").Where("id = ?", target.Environment).Take(&env)
	}

	// 4. 建单：工单记录 + 审批流（现有 ApprovalFlow 绑定）+ 单条执行任务 + 操作日志
	orderID := uuid.New()
	timeStr := time.Now().Format("2006-01-02 15:04:05")
	title := fmt.Sprintf("%s_[%s] ", s.Title, timeStr)
	ccData, err := json.Marshal(s.CC)
	if err != nil {
		return err
	}
	record := models.InsightOrderRecords{
		Title:        title,
		OrderID:      orderID,
		Remark:       s.Remark,
		SQLType:      models.SQLTypeRestore,
		DBType:       target.DbType,
		Environment:  env.Name,
		InstanceID:   targetUUID,
		Applicant:    s.Username,
		Organization: getUserOrgForUser(s.Username),
		CC:           ccData,
		Content:      string(metaJSON),
	}
	err = global.App.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.InsightOrderRecords{}).Create(&record).Error; err != nil {
			global.App.Log.Error(err)
			return err
		}
		// 复用现有审批流绑定（生产恢复人工批准由审批流承载）
		claimUsers, err := generateApprovalRecordsForUser(tx, s.Username, orderID)
		if err != nil {
			return err
		}
		if err := tx.Model(&models.InsightOrderRecords{}).
			Where("order_id = ?", orderID).
			Update("claim_users", claimUsers).Error; err != nil {
			return err
		}
		// 单条执行任务：恢复工单没有 SQL 文本，不走 gen_tasks（SplitSQLText
		// 对元数据 JSON 无意义），任务 SQL 字段承载恢复元数据 JSON
		task := models.InsightOrderTasks{
			OrderID: orderID,
			TaskID:  uuid.New(),
			DBType:  target.DbType,
			SQLType: models.SQLTypeRestore,
			SQL:     string(metaJSON),
		}
		if err := tx.Model(&models.InsightOrderTasks{}).Create(&task).Error; err != nil {
			global.App.Log.Error(err)
			return err
		}
		// 全链路审计：恢复为整库覆盖操作，日志注明影响范围
		return WriteOrderLog(tx, orderID.String(), s.Username,
			fmt.Sprintf("用户%s提交了恢复工单：备份记录#%d（%s）恢复至目标实例 %s:%d（整库覆盖操作），恢复范围: %s",
				s.Username, src.ID, src.BackupPath, target.Hostname, target.Port, s.RestoreScope))
	})
	if err != nil {
		return err
	}

	// 5. 事务提交成功后发送消息（复用现有工单通知链路）
	var latestRecord models.InsightOrderRecords
	if err := global.App.DB.Where("order_id = ?", orderID).Take(&latestRecord).Error; err != nil {
		global.App.Log.Error("查询恢复工单记录失败:", err)
		return err
	}
	receiver := []string{latestRecord.Applicant}
	receiver = append(receiver, s.CC...)
	notifier.SendOrderMessage(receiver, notifier.MsgTypeOrderSubmitted, notifier.MessageParams{
		Order:    &latestRecord,
		Username: s.Username,
	})
	var approvalRecords []models.InsightApprovalRecords
	global.App.DB.Table("insight_approval_records").
		Where("order_id = ? AND stage = ?", orderID, 1).
		Find(&approvalRecords)
	var approvers []string
	for _, appr := range approvalRecords {
		approvers = append(approvers, appr.Approver)
	}
	notifier.SendOrderMessage(approvers, notifier.MsgTypeOrderPendingApproval, notifier.MessageParams{
		Order:     &latestRecord,
		Approvers: approvers,
	})
	return nil
}
