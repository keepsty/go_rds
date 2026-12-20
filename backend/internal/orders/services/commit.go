package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/keepsty/go_rds/internal/global"

	"github.com/keepsty/go_rds/pkg/notifier"
	"github.com/keepsty/go_rds/pkg/pagination"
	"github.com/keepsty/go_rds/pkg/parser"
	"github.com/keepsty/go_rds/pkg/utils"

	commonModels "github.com/keepsty/go_rds/internal/common/models"
	"github.com/keepsty/go_rds/internal/inspect/checker"
	"github.com/keepsty/go_rds/internal/orders/forms"
	"github.com/keepsty/go_rds/internal/orders/models"
	usersModels "github.com/keepsty/go_rds/internal/users/models"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/pingcap/tidb/pkg/parser/ast"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// 获取环境
type GetOrderEnvironmentsService struct {
	C *gin.Context
}

func (s *GetOrderEnvironmentsService) Run() ([]commonModels.InsightInstanceEnvironments, error) {
	var results []commonModels.InsightInstanceEnvironments
	global.App.DB.Table("`insight_instance_environments` a").
		Select("a.`name`, a.id").
		Scan(&results)
	return results, nil
}

// 获取指定环境的实例
type GetOrderInstancesService struct {
	*forms.GetOrderInstancesForm
	C        *gin.Context
	Username string
}

type userOrganizationBinding struct {
	Key  string         `gorm:"column:key"`
	Path datatypes.JSON `gorm:"column:path"`
}

func collectAccessibleOrganizationKeys(bindings []userOrganizationBinding) ([]string, error) {
	if len(bindings) == 0 {
		return nil, nil
	}

	keySet := make(map[string]struct{}, len(bindings)*2)
	for _, binding := range bindings {
		if binding.Key == "" {
			continue
		}

		var pathKeys []string
		if len(binding.Path) > 0 {
			if err := json.Unmarshal(binding.Path, &pathKeys); err != nil {
				return nil, fmt.Errorf("解析组织路径失败: %w", err)
			}
		}

		for _, key := range pathKeys {
			if key != "" {
				keySet[key] = struct{}{}
			}
		}
		keySet[binding.Key] = struct{}{}
	}

	keys := make([]string, 0, len(keySet))
	for key := range keySet {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys, nil
}

func (s *GetOrderInstancesService) Run() (responseData interface{}, total int64, err error) {
	var bindings []userOrganizationBinding
	if err := global.App.DB.Table("`insight_orgs` a").
		Select("a.key, a.path").
		Joins("join insight_org_users b on a.key = b.organization_key").
		Joins("join insight_users c on c.uid = b.uid").
		Where("c.username=?", s.Username).
		Scan(&bindings).Error; err != nil {
		return nil, 0, err
	}

	organizationKeys, err := collectAccessibleOrganizationKeys(bindings)
	if err != nil {
		return nil, 0, err
	}

	var instances []commonModels.InsightInstances
	if len(organizationKeys) == 0 {
		return &instances, 0, nil
	}

	tx := global.App.DB.Table("insight_instances").
		Where("environment=? and db_type=? and use_type='工单' and organization_key in ?", s.ID, s.DbType, organizationKeys)
	total = pagination.Pager(&s.PaginationQ, tx, &instances)
	return &instances, total, nil
}

// 获取指定实例的Schemas
type GetOrderSchemasService struct {
	*forms.GetOrderSchemasForm
	C *gin.Context
}

func (s *GetOrderSchemasService) Run() (responseData interface{}, total int64, err error) {
	var roles []commonModels.InsightInstanceSchemas
	tx := global.App.DB.Table("insight_instance_schemas").Where("instance_id=?", s.InstanceID)
	total = pagination.Pager(&s.PaginationQ, tx, &roles)
	return &roles, total, nil
}

// 获取审核/复核/抄送人
type GetOrderUsersService struct {
	*forms.GetOrderUsersForm
	C *gin.Context
}

func (s *GetOrderUsersService) Run() (responseData interface{}, total int64, err error) {
	var roles []usersModels.InsightUsers
	tx := global.App.DB.Table("insight_users").Where("is_active=1")
	total = pagination.Pager(&s.PaginationQ, tx, &roles)
	return &roles, total, nil
}

// 提交工单
type CreateOrderService struct {
	*forms.CreateOrderForm
	C        *gin.Context
	Username string
	Audit    *parser.TiStmt
}

func (s *CreateOrderService) generateApprovalRecords(tx *gorm.DB, orderID uuid.UUID) (datatypes.JSON, error) {
	return generateApprovalRecordsForUser(tx, s.Username, orderID)
}

// generateApprovalRecordsForUser 按用户绑定的审批流为工单生成审批记录。
// 包级函数：通用创建入口（CreateOrderService）与恢复工单专用入口
// （CreateRestoreOrderService，阶段 F3）共用同一审批流绑定逻辑。
func generateApprovalRecordsForUser(tx *gorm.DB, username string, orderID uuid.UUID) (datatypes.JSON, error) {
	type FlowStage struct {
		Type      string   `json:"type"`
		Stage     int      `json:"stage"`
		StageName string   `json:"stage_name"`
		Approvers []string `json:"approvers"`
	}

	var record models.InsightApprovalFlows
	flow := tx.Table("insight_approval_flow_users a").Select(`b.definition, b.claim_users`).
		Joins("inner join insight_approval_flow b on a.approval_id = b.approval_id").
		Where("a.username = ?", username).Take(&record)
	if flow.Error != nil || flow.RowsAffected == 0 {
		return nil, fmt.Errorf("未找到您的审批流配置，请联系管理员设置")
	}

	claimUsers, err := parseClaimUsers(record.ClaimUsers)
	if err != nil {
		return nil, err
	}
	claimUsersJSON, err := marshalClaimUsers(claimUsers)
	if err != nil {
		return nil, err
	}
	// [{"type": "OR", "stage": 1, "approvers": ["zhangsan", "lisi"], "stage_name": "安全组审批"}, {"type": "AND", "stage": 1, "approvers": ["admin"], "stage_name": "部门负责人审批"}]
	var stages []FlowStage
	if err = json.Unmarshal(record.Definition, &stages); err != nil {
		return nil, fmt.Errorf("解析审批流JSON失败: %w", err)
	}

	for _, s := range stages {
		for _, approver := range s.Approvers {
			audit := models.InsightApprovalRecords{
				OrderID:        orderID,
				Stage:          s.Stage,
				StageName:      s.StageName,
				Approver:       approver,
				ApprovalStatus: "PENDING",
				ApprovalType:   commonModels.EnumType(s.Type),
			}
			if err := tx.Create(&audit).Error; err != nil {
				return nil, fmt.Errorf("创建审批记录失败: %w", err)
			}
		}
	}
	return claimUsersJSON, nil
}

// 审核SQL：通过统一审核入口 checker.Audit 执行，拒绝判断基于 AuditResult.Pass
func (s *CreateOrderService) inspectSQL(instanceCfg commonModels.InsightInstances) (checker.AuditResult, error) {
	// SELECT 族语句保持原拒绝语义（质量审查裁定）：C2 仅在 das 工作台放开
	// SELECT 风险审核，工单路径（DDL/DML）SELECT 仍不允许，文案与原
	// check.go 全局拒绝分支一致。正常情况下 CheckSqlType 已拦截 SELECT 混入
	// DML/DDL 工单（分类为 EXPORT），此处为纵深防御兜底（UNION 同口径）。
	if hasSelectStatement(s.Content) {
		return checker.AuditResult{
			Hits: []checker.RuleHit{{
				Level:  checker.LevelWarn,
				Object: s.Content,
				Reason: "发现SELECT语句，请删除SELECT语句后重新审核",
			}},
			RiskLevel: checker.RiskLevelL2,
			Pass:      false,
		}, nil
	}
	plainPassword, err := utils.Decrypt(instanceCfg.Password)
	if err != nil {
		return checker.AuditResult{}, err
	}
	return checker.Audit(context.Background(), checker.AuditRequest{
		DBType:     string(s.DBType),
		SQL:        s.Content,
		Schema:     s.Schema,
		Operator:   s.Username,
		InstanceID: instanceCfg.InstanceID,
		DbUser:     instanceCfg.User,
		DbPassword: plainPassword,
		DbHost:     instanceCfg.Hostname,
		DbPort:     instanceCfg.Port,
		C:          s.C,
	})
}

// hasSelectStatement 检测 SQL 内容是否包含 SELECT 族语句（SELECT/UNION）。
// 解析与类型口径复用 pkg/parser（与 CheckSqlType 的 EXPORT 分类一致：
// SelectStmt/SetOprStmt 均视为 SELECT 族）。
//
// 失败关闭结论（C5 审计）：解析失败返回 false（放行至审核链路）不构成绕过
// ——提交链为多层纵深防御，解析失败在更早环节已被拒绝：
//  1. Run() 入口 parser.CheckSqlType/CheckMaxAllowedSQLNums 先行解析，解析
//     失败直接返回错误拒绝提交，根本到不了本函数；
//  2. 即使到不了 CheckSqlType（理论上不可达），false 后走 checker.Audit，
//     审核引擎 SyntaxInspectService.parser() 再次解析，失败同样返回错误
//     拒绝（checker/check.go parser()，失败关闭）。
//
// 故"解析失败返回 false"的实际语义是交给后续必然拒绝的审核链路，不会放行。
func hasSelectStatement(sqltext string) bool {
	stmts, err := parser.NewParse(sqltext, "", "")
	if err != nil {
		return false
	}
	for _, stmt := range stmts {
		switch stmt.(type) {
		case *ast.SelectStmt, *ast.SetOprStmt:
			return true
		}
	}
	return false
}

// getUserOrgForUser 获取用户组织，没有返回空值。
// 包级函数：通用创建入口与恢复工单专用入口（阶段 F3）共用。
func getUserOrgForUser(username string) (organization string) {
	type org struct {
		Organization string
	}
	var record org
	tx := global.App.DB.Table("insight_users a").Select(`
			ifnull(
				GROUP_CONCAT(
					ifnull(
						concat(
							(
								SELECT
									GROUP_CONCAT(
										ia.name
										ORDER BY
											ia.name ASC SEPARATOR '/'
									) AS concatenated_names
								FROM
									insight_orgs ia
								WHERE
									EXISTS (
										SELECT
											1
										FROM
											insight_orgs
										WHERE
											JSON_CONTAINS(c.path, CONCAT('\"', ia.key, '\"'))
									)
							),
							'/',
							c.name
						),
						c.name
					) ORDER BY b.organization_key ASC SEPARATOR '; '
				),
				''
			) as organization`).
		Joins("left join insight_org_users b on a.uid = b.uid").
		Joins("left join insight_orgs c on b.organization_key = c.key").
		Where("a.username = ?", username).
		Group("a.username").
		Take(&record)
	if tx.Error != nil || tx.RowsAffected == 0 {
		return
	}
	return record.Organization
}

func (s *CreateOrderService) Run() error {
	// 判断SQL类型是否匹配，DML工单仅允许提交DML语句，DDL工单仅允许提交DDL语句
	err := parser.CheckSqlType(s.Content, string(s.SQLType))
	if err != nil {
		return err
	}
	// 判断SQL条数
	err = parser.CheckMaxAllowedSQLNums(s.Content)
	if err != nil {
		return err
	}
	// 获取实例配置
	var config commonModels.InsightInstances
	global.App.DB.Table("`insight_instances`").
		Where("instance_id=?", s.InstanceID).
		First(&config)

	// 生成工单ID（提前至审核豁免判定之前：豁免审计日志需携带工单号以便
	// 追溯；uuid 生成无副作用，后续建单沿用同一 ID）
	orderID := uuid.New()
	// 审核豁免口径统一判定（单一事实源 ShouldAudit，与 syntax.go 共用；
	// 替代原"EXPORT 不审核"散落分支，ClickHouse DML/DDL 同口径豁免并记
	// Info 豁免日志）。豁免前 CheckSqlType/CheckMaxAllowedSQLNums 已完成
	// 语法与语句类型检查（解析失败即拒绝——失败关闭）。
	if audit, reason := ShouldAudit(string(s.SQLType), string(s.DBType)); !audit {
		LogAuditExemption(orderID.String(), s.Username, s.InstanceID, string(s.SQLType), string(s.DBType), reason, ExemptionSourceOrderCommit)
	} else {
		// 检查DDL/DML工单语法检查是否通过（MySQL/TiDB）
		auditResult, err := s.inspectSQL(config)
		if err != nil {
			return err
		}

		// 存在非 INFO 命中即不通过（AuditResult.Pass 与原 status 判定等价）
		if !auditResult.Pass {
			return fmt.Errorf("SQL语法检查不通过，请先执行【语法检查】")
		}
	}
	// 解析UUID
	instance_id, err := utils.ParserUUID(s.InstanceID)
	if err != nil {
		return err
	}
	// 抄送人
	ccData, err := json.Marshal(s.CC)
	if err != nil {
		return err
	}
	cc := datatypes.JSON(ccData)
	// 获取工单环境名称
	var env commonModels.InsightInstanceEnvironments
	global.App.DB.Table("`insight_instance_environments` a").
		Select("a.`name`, a.id").
		Where("a.id=?", s.Environment).
		Take(&env)
	// 创建工单
	timeStr := time.Now().Format("2006-01-02 15:04:05")
	title := fmt.Sprintf("%s_[%s] ", s.Title, timeStr)
	record := models.InsightOrderRecords{
		Title:            title,
		OrderID:          orderID,
		Remark:           s.Remark,
		SQLType:          s.SQLType,
		DBType:           s.DBType,
		Environment:      env.Name,
		InstanceID:       instance_id,
		Schema:           s.Schema,
		Applicant:        s.Username,
		Organization:     getUserOrgForUser(s.Username),
		CC:               cc,
		Content:          s.Content,
		ExportFileFormat: s.ExportFileFormat,
	}
	err = global.App.DB.Transaction(func(tx *gorm.DB) error {
		// 插入工单记录
		if err := tx.Model(&models.InsightOrderRecords{}).Create(&record).Error; err != nil {
			var mysqlErr *mysql.MySQLError
			if errors.As(err, &mysqlErr) {
				switch mysqlErr.Number {
				case 1062:
					return fmt.Errorf("记录已存在，错误:%s", err.Error())
				}
			}
			global.App.Log.Error(err)
			return err
		}
		// 生成审批流
		claimUsers, err := s.generateApprovalRecords(tx, orderID)
		if err != nil {
			return err
		}
		if err := tx.Model(&models.InsightOrderRecords{}).
			Where("order_id=?", orderID).
			Update("claim_users", claimUsers).Error; err != nil {
			return err
		}
		// 记录操作日志
		if err := WriteOrderLog(tx, orderID.String(), s.Username, fmt.Sprintf("用户%s提交了工单", s.Username)); err != nil {
			global.App.Log.Error("CreateOrderService.Run error:", err.Error())
			return err
		}
		return nil
	})

	if err != nil {
		return err
	}

	// 事务提交成功后，重新查询最新记录后发送消息
	var latestRecord models.InsightOrderRecords
	if err := global.App.DB.Where("order_id = ?", orderID).Take(&latestRecord).Error; err != nil {
		global.App.Log.Error("查询工单记录失败:", err)
		return err
	}

	// 发送消息给工单申请人
	receiver := []string{latestRecord.Applicant}
	receiver = append(receiver, s.CC...)
	notifier.SendOrderMessage(receiver, notifier.MsgTypeOrderSubmitted, notifier.MessageParams{
		Order:    &latestRecord,
		Username: s.Username,
	})

	// 发送消息，发送给第一阶段的审批人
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
