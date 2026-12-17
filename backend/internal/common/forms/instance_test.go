package forms

import (
	"testing"

	"github.com/gin-gonic/gin/binding"
	"github.com/stretchr/testify/assert"

	"github.com/keepsty/go_rds/internal/common/models"
)

// validateForm 使用 gin 的 binding 校验器（与路由层实际绑定为同一套 tag/规则）。
func validateForm(t *testing.T, form any) error {
	t.Helper()
	return binding.Validator.ValidateStruct(form)
}

// validCreateForm 返回除 DbType 外全部合法的创建实例表单。
func validCreateForm(dbType models.EnumType) AdminCreateInstancesForm {
	return AdminCreateInstancesForm{
		Hostname:        "test-host",
		Port:            3306,
		User:            "dbuser",
		Password:        "password123",
		UseType:         models.EnumType("查询"),
		DbType:          dbType,
		Environment:     1,
		OrganizationKey: []string{"org-key"},
		Remark:          "备注内容",
	}
}

// validUpdateForm 返回除 DbType 外全部合法的编辑实例表单（password 允许为空）。
func validUpdateForm(dbType models.EnumType) AdminUpdateInstancesForm {
	return AdminUpdateInstancesForm{
		Hostname:        "test-host",
		Port:            3306,
		User:            "dbuser",
		Password:        "",
		UseType:         models.EnumType("查询"),
		DbType:          dbType,
		Environment:     1,
		OrganizationKey: []string{"org-key"},
		Remark:          "备注内容",
	}
}

// TestAdminCreateInstancesForm_DbType_Enum 创建表单 db_type oneof 校验：
// Doris/Redis 为 B8 新增的合法取值；Oracle 拒绝。
func TestAdminCreateInstancesForm_DbType_Enum(t *testing.T) {
	allowed := []models.EnumType{"MySQL", "TiDB", "ClickHouse", "Doris", "Redis"}
	for _, dbType := range allowed {
		form := validCreateForm(dbType)
		assert.NoError(t, validateForm(t, &form), "db_type=%s 应通过校验", dbType)
	}

	form := validCreateForm("Oracle")
	assert.Error(t, validateForm(t, &form), "db_type=Oracle 应被拒绝")
}

// TestAdminUpdateInstancesForm_DbType_Enum 编辑表单 db_type oneof 校验：
// Doris/Redis 为 B8 新增的合法取值；Oracle 拒绝；password 为空合法（不修改密码）。
func TestAdminUpdateInstancesForm_DbType_Enum(t *testing.T) {
	allowed := []models.EnumType{"MySQL", "TiDB", "ClickHouse", "Doris", "Redis"}
	for _, dbType := range allowed {
		form := validUpdateForm(dbType)
		assert.NoError(t, validateForm(t, &form), "db_type=%s 应通过校验", dbType)
	}

	form := validUpdateForm("Oracle")
	assert.Error(t, validateForm(t, &form), "db_type=Oracle 应被拒绝")
}
