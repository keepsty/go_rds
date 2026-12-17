package services

import (
	"context"
	"fmt"

	"github.com/keepsty/go_rds/internal/global"

	"github.com/keepsty/go_rds/pkg/parser"
	"github.com/keepsty/go_rds/pkg/utils"

	commonModels "github.com/keepsty/go_rds/internal/common/models"
	"github.com/keepsty/go_rds/internal/inspect/checker"
	"github.com/keepsty/go_rds/internal/inspect/controllers"
	"github.com/keepsty/go_rds/internal/orders/forms"

	"github.com/gin-gonic/gin"
)

type InspectOrderSyntaxService struct {
	*forms.InspectOrderSyntaxForm
	C        *gin.Context
	Username string
}

// 获取实例配置
func (s *InspectOrderSyntaxService) getInstanceConfig() (commonModels.InsightInstances, error) {
	// 获取实例配置
	var config commonModels.InsightInstances
	tx := global.App.DB.Table("`insight_instances`").
		Where("instance_id=?", s.InstanceID).
		First(&config)
	if tx.RowsAffected == 0 {
		return config, fmt.Errorf("未找到实例ID为%s的记录", s.InstanceID)
	}
	return config, nil
}

// 审核SQL：通过统一审核入口 checker.AuditDetail 执行。
// 保留引擎原始 ReturnData 用于响应体渲染旧版前端审核表格（finger_id/query/
// type/affected_rows/summary），通过判定基于 AuditResult.Pass。
func (s *InspectOrderSyntaxService) inspectSQL(instanceCfg commonModels.InsightInstances) (checker.AuditResult, []checker.ReturnData, error) {
	// SELECT 族语句保持原拒绝语义（同 CreateOrderService.inspectSQL 口径）：
	// C2 仅在 das 工作台放开 SELECT 风险审核，工单路径 SELECT 仍不允许，
	// 文案与原 check.go 全局拒绝分支一致（UNION 同口径）。正常情况下
	// CheckSqlType 已拦截 SELECT 混入 DML/DDL 工单（分类为 EXPORT），此处为
	// 纵深防御兜底；ReturnData 同步携带摘要供旧版前端审核表格渲染。
	if hasSelectStatement(s.Content) {
		message := "发现SELECT语句，请删除SELECT语句后重新审核"
		return checker.AuditResult{
				Hits: []checker.RuleHit{{
					Level:  checker.LevelWarn,
					Object: s.Content,
					Reason: message,
				}},
				RiskLevel: checker.RiskLevelL2,
				Pass:      false,
			}, []checker.ReturnData{{
				Query: s.Content,
				Type:  "DML",
				Summary: []controllers.SummaryItem{{
					Level:   controllers.LevelWarn,
					Message: message,
				}},
			}}, nil
	}
	plainPassword, err := utils.Decrypt(instanceCfg.Password)
	if err != nil {
		return checker.AuditResult{}, nil, err
	}
	return checker.AuditDetail(context.Background(), checker.AuditRequest{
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

func (s *InspectOrderSyntaxService) Run() (any, error) {
	// 语法/语句类型检查（EXPORT 工单保留的唯一检查，CheckSqlType 解析失败
	// 即拒绝——失败关闭）
	err := parser.CheckSqlType(s.Content, string(s.SQLType))
	if err != nil {
		return nil, err
	}
	// 审核豁免口径统一判定（单一事实源 ShouldAudit，与 commit.go 共用；
	// 替代原"EXPORT 不审核/ClickHouse 不审核"两处散落分支）。每次豁免记
	// Info 日志（sql_type/db_type/原因，本链路尚无工单号故不携带），保证
	// "为什么没审核"审计可追溯。
	if audit, reason := ShouldAudit(string(s.SQLType), string(s.DBType)); !audit {
		LogAuditExemption("", s.Username, s.InstanceID, string(s.SQLType), string(s.DBType), reason, ExemptionSourceSyntaxCheck)
		return nil, nil
	}

	// 获取实例配置
	config, err := s.getInstanceConfig()
	if err != nil {
		return nil, err
	}

	// 审核
	auditResult, returnData, err := s.inspectSQL(config)
	if err != nil {
		return nil, err
	}

	// 检查语法检查是否通过（存在非 INFO 命中即不通过，与原判定等价）
	// status: 0表示语法检查通过，1表示语法检查不通过
	status := 0
	if !auditResult.Pass {
		status = 1
	}

	return map[string]any{"status": status, "data": returnData}, nil
}
