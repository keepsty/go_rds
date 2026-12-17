package services

import (
	"strings"
	"testing"

	"github.com/sirupsen/logrus"

	"github.com/keepsty/go_rds/internal/global"
)

// TestShouldAudit_FullMatrix 审核口径全矩阵（sql_type × db_type）：
//
//	EXPORT   × MySQL/TiDB/ClickHouse → 免审核（AuditReasonExport）
//	DML/DDL  × ClickHouse            → 免审核（AuditReasonClickHouse）
//	DML/DDL  × MySQL/TiDB            → 审核
//	未知组合（表单 binding 已限定，纵深防御）→ 审核（失败关闭）
func TestShouldAudit_FullMatrix(t *testing.T) {
	dbTypes := []string{"MySQL", "TiDB", "ClickHouse"}
	sqlTypes := []string{"DML", "DDL", "EXPORT"}

	for _, sqlType := range sqlTypes {
		for _, dbType := range dbTypes {
			audit, reason := ShouldAudit(sqlType, dbType)
			switch {
			case sqlType == "EXPORT":
				if audit {
					t.Errorf("EXPORT×%s 应豁免审核，实际需要审核", dbType)
				}
				if reason != AuditReasonExport {
					t.Errorf("EXPORT×%s 豁免原因应为 AuditReasonExport，实际 %q", dbType, reason)
				}
			case dbType == "ClickHouse":
				if audit {
					t.Errorf("ClickHouse×%s 应豁免审核，实际需要审核", sqlType)
				}
				if reason != AuditReasonClickHouse {
					t.Errorf("ClickHouse×%s 豁免原因应为 AuditReasonClickHouse，实际 %q", sqlType, reason)
				}
			default:
				// MySQL/TiDB DML/DDL 必须审核
				if !audit {
					t.Errorf("%s×%s 必须审核，实际豁免（reason=%q）", sqlType, dbType, reason)
				}
				if reason != "" {
					t.Errorf("%s×%s 需要审核时豁免原因应为空，实际 %q", sqlType, dbType, reason)
				}
			}
		}
	}
}

// TestShouldAudit_UnknownCombosFailClosed 未知 sql_type/db_type 组合不放豁免
// （失败关闭）：表单 binding 已限定取值范围，此为纵深防御——未知组合交给
// 审核引擎处理，引擎对未识别语句/连接失败均拒绝，不会误放行。
func TestShouldAudit_UnknownCombosFailClosed(t *testing.T) {
	cases := []struct {
		name    string
		sqlType string
		dbType  string
	}{
		{"未知db类型", "DML", "Oracle"},
		{"空db类型", "DDL", ""},
		{"未知sql类型", "EXPORT2", "MySQL"},
		{"全空", "", ""},
	}
	for _, c := range cases {
		audit, reason := ShouldAudit(c.sqlType, c.dbType)
		if !audit {
			t.Errorf("%s（%s×%s）未知组合应失败关闭（需审核），实际豁免 reason=%q",
				c.name, c.sqlType, c.dbType, reason)
		}
		if reason != "" {
			t.Errorf("%s：需要审核时豁免原因应为空，实际 %q", c.name, reason)
		}
	}
}

// TestShouldAudit_CaseInsensitive 大小写不敏感（db_type 取自 ENUM，正常不会
// 出现变体大小写；豁免判定从宽，防止"clickhouse"变体绕过口径）。
func TestShouldAudit_CaseInsensitive(t *testing.T) {
	if audit, _ := ShouldAudit("DML", "clickhouse"); audit {
		t.Errorf("clickhouse 小写变体应豁免审核")
	}
	if audit, _ := ShouldAudit("export", "MySQL"); audit {
		t.Errorf("export 小写变体应豁免审核")
	}
}

// TestLogAuditExemption 豁免日志：global.App.Log 未初始化（测试场景）时静默
// 跳过不 panic；初始化后正常记录（工单号/操作人/实例/sql_type/db_type/原因/
// 来源），不 panic 即视为记录成功（日志内容断言依赖日志实现，属实现细节）。
func TestLogAuditExemption(t *testing.T) {
	// nil Log（global.App 为空 Application）不应 panic
	LogAuditExemption("", "zhangsan", "0197inst-1111-4ccc-8ddd-000000000001",
		"EXPORT", "MySQL", AuditReasonExport, ExemptionSourceSyntaxCheck)

	// 初始化 Log 后不应 panic，空/非空工单号均覆盖
	origLog := global.App.Log
	global.App.Log = logrus.New()
	t.Cleanup(func() { global.App.Log = origLog })

	LogAuditExemption("0197aaaa-bbbb-4ccc-8ddd-eeeeffff0000", "zhangsan",
		"0197inst-1111-4ccc-8ddd-000000000001", "DML", "ClickHouse",
		AuditReasonClickHouse, ExemptionSourceOrderCommit)
	LogAuditExemption("", "lisi", "0197inst-1111-4ccc-8ddd-000000000002",
		"EXPORT", "TiDB", AuditReasonExport, ExemptionSourceSyntaxCheck)

	if AuditReasonExport == "" || AuditReasonClickHouse == "" {
		t.Errorf("豁免原因常量不应为空串")
	}
	if ExemptionSourceSyntaxCheck == "" || ExemptionSourceOrderCommit == "" {
		t.Errorf("豁免来源常量不应为空串")
	}
	if !strings.Contains(AuditReasonClickHouse, "ClickHouse") {
		t.Errorf("CH 豁免原因应可自解释，实际 %q", AuditReasonClickHouse)
	}
}
