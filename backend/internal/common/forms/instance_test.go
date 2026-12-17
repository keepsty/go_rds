package forms

import (
	"encoding/json"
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
// Redis 分支需带上 db_number（B10 起为必填项，专项测试见
// TestAdminCreateInstancesForm_DbNumber_Redis）。
func TestAdminCreateInstancesForm_DbType_Enum(t *testing.T) {
	allowed := []models.EnumType{"MySQL", "TiDB", "ClickHouse", "Doris", "Redis"}
	for _, dbType := range allowed {
		form := validCreateForm(dbType)
		if dbType == "Redis" {
			form.DBNumber = intPtr(0)
		}
		assert.NoError(t, validateForm(t, &form), "db_type=%s 应通过校验", dbType)
	}

	form := validCreateForm("Oracle")
	assert.Error(t, validateForm(t, &form), "db_type=Oracle 应被拒绝")
}

// TestAdminUpdateInstancesForm_DbType_Enum 编辑表单 db_type oneof 校验：
// Doris/Redis 为 B8 新增的合法取值；Oracle 拒绝；password 为空合法（不修改密码）。
// Redis 分支需带上 db_number（B10 起为必填项）。
func TestAdminUpdateInstancesForm_DbType_Enum(t *testing.T) {
	allowed := []models.EnumType{"MySQL", "TiDB", "ClickHouse", "Doris", "Redis"}
	for _, dbType := range allowed {
		form := validUpdateForm(dbType)
		if dbType == "Redis" {
			form.DBNumber = intPtr(0)
		}
		assert.NoError(t, validateForm(t, &form), "db_type=%s 应通过校验", dbType)
	}

	form := validUpdateForm("Oracle")
	assert.Error(t, validateForm(t, &form), "db_type=Oracle 应被拒绝")
}

func intPtr(n int) *int {
	return &n
}

// TestAdminCreateInstancesForm_DbNumber_Redis 创建表单 db_type=Redis 时
// db_number 必填且为 0-15 整数：nil 拒绝，0 与 15 边界通过，16/-1 拒绝。
func TestAdminCreateInstancesForm_DbNumber_Redis(t *testing.T) {
	form := validCreateForm("Redis")
	assert.Error(t, validateForm(t, &form), "Redis 时 db_number 未传应被拒绝")

	form = validCreateForm("Redis")
	form.DBNumber = intPtr(0)
	assert.NoError(t, validateForm(t, &form), "Redis 时 db_number=0（边界）应通过")

	form = validCreateForm("Redis")
	form.DBNumber = intPtr(15)
	assert.NoError(t, validateForm(t, &form), "Redis 时 db_number=15（边界）应通过")

	form = validCreateForm("Redis")
	form.DBNumber = intPtr(16)
	assert.Error(t, validateForm(t, &form), "Redis 时 db_number=16 应被拒绝")

	form = validCreateForm("Redis")
	form.DBNumber = intPtr(-1)
	assert.Error(t, validateForm(t, &form), "Redis 时 db_number=-1 应被拒绝")
}

// TestAdminUpdateInstancesForm_DbNumber_Redis 编辑表单 db_type=Redis 时
// db_number 必填且为 0-15 整数，规则同创建表单。
func TestAdminUpdateInstancesForm_DbNumber_Redis(t *testing.T) {
	form := validUpdateForm("Redis")
	assert.Error(t, validateForm(t, &form), "Redis 时 db_number 未传应被拒绝")

	form = validUpdateForm("Redis")
	form.DBNumber = intPtr(0)
	assert.NoError(t, validateForm(t, &form), "Redis 时 db_number=0（边界）应通过")

	form = validUpdateForm("Redis")
	form.DBNumber = intPtr(15)
	assert.NoError(t, validateForm(t, &form), "Redis 时 db_number=15（边界）应通过")

	form = validUpdateForm("Redis")
	form.DBNumber = intPtr(16)
	assert.Error(t, validateForm(t, &form), "Redis 时 db_number=16 应被拒绝")

	form = validUpdateForm("Redis")
	form.DBNumber = intPtr(-1)
	assert.Error(t, validateForm(t, &form), "Redis 时 db_number=-1 应被拒绝")
}

// TestInstancesForm_DbNumber_NonRedis db_type 非 Redis 时 db_number 可不传
// 也可传值（校验层不拒绝，由服务层规范化置 0）。
func TestInstancesForm_DbNumber_NonRedis(t *testing.T) {
	nonRedis := []models.EnumType{"MySQL", "TiDB", "ClickHouse", "Doris"}
	for _, dbType := range nonRedis {
		createForm := validCreateForm(dbType)
		assert.NoError(t, validateForm(t, &createForm), "db_type=%s 未传 db_number 应通过", dbType)

		createForm.DBNumber = intPtr(5)
		assert.NoError(t, validateForm(t, &createForm), "db_type=%s 传 db_number=5 校验层应放行", dbType)

		updateForm := validUpdateForm(dbType)
		assert.NoError(t, validateForm(t, &updateForm), "db_type=%s 未传 db_number 应通过", dbType)

		updateForm.DBNumber = intPtr(5)
		assert.NoError(t, validateForm(t, &updateForm), "db_type=%s 传 db_number=5 校验层应放行", dbType)
	}
}

// TestInstancesForm_DbNumber_Decimal 小数拒绝：JSON 反序列化到 *int 时直接报错
// （gin ShouldBind 阶段即 400，不会进入校验器）。
func TestInstancesForm_DbNumber_Decimal(t *testing.T) {
	for _, payload := range []string{`{"db_number": 1.5}`, `{"db_number": 0.0}`} {
		var form AdminCreateInstancesForm
		err := json.Unmarshal([]byte(payload), &form)
		assert.Error(t, err, "db_number=%s 应被 JSON 反序列化拒绝", payload)
	}
}
