package forms

import (
	"github.com/keepsty/go_rds/pkg/pagination"

	"github.com/keepsty/go_rds/internal/common/models"
	"github.com/keepsty/go_rds/internal/database"

	"github.com/gin-gonic/gin/binding"
	validator "github.com/go-playground/validator/v10"
)

// instanceFormWithDBNumber 提取创建/编辑实例表单共有的 db_type 与 db_number，
// 供结构体级校验复用同一套规则。方法用值接收者：validator 结构体级回调中
// sl.Current().Interface() 返回的是结构体值，值接收者才能让断言成功。
type instanceFormWithDBNumber interface {
	GetDbType() models.EnumType
	GetDBNumber() *int
}

func init() {
	// 结构体级校验：db_type=Redis 时 db_number 必填（指针 nil 即未传）。
	// 0-15 的范围校验由字段 tag omitempty,gte=0,lte=15 承担，二者互补。
	if engine, ok := binding.Validator.Engine().(*validator.Validate); ok {
		engine.RegisterStructValidation(instanceStructValidation,
			AdminCreateInstancesForm{}, AdminUpdateInstancesForm{})
	}
}

func instanceStructValidation(sl validator.StructLevel) {
	form, ok := sl.Current().Interface().(instanceFormWithDBNumber)
	if !ok {
		return
	}
	if form.GetDbType() == models.EnumType(database.TypeRedis) && form.GetDBNumber() == nil {
		sl.ReportError(form.GetDBNumber(), "DBNumber", "db_number", "redis_db_number_required", "db_type=Redis 时 db_number 必填（0-15）")
	}
}

type AdminGetInstancesForm struct {
	PaginationQ pagination.Pagination
	Search      string `form:"search"`
	Environment string `form:"environment"`
	DbType      string `form:"db_type"`
}

type AdminCreateInstancesForm struct {
	Hostname string          `form:"hostname"  json:"hostname" binding:"required,min=2,max=128"`
	Port     int             `form:"port"  json:"port" binding:"required"`
	User     string          `form:"user"  json:"user" binding:"required,min=3,max=32"`
	Password string          `form:"password"  json:"password" binding:"required,min=8,max=64"`
	UseType  models.EnumType `form:"use_type"  json:"use_type" binding:"required,oneof=查询 工单"`
	//DbType 的 oneof 取值与 insight_instances.db_type 列（ENUM）保持一致。
	//注意「代码先于表结构」：Doris/Redis 在代码侧先行放开，而 DB 列的
	//ENUM 扩展由 docs/migrations/2026-12-17-dbtype-enum.sql 在发布窗口
	//执行（写入顺序要求：迁移脚本 → 新代码）。迁移脚本执行前，新值写入
	//仍会被 MySQL 的 ENUM 列校验拒绝，属开发/测试阶段（代码已合入、迁移
	//未执行时）的预期行为，生产按部署顺序不存在该窗口。
	DbType models.EnumType `form:"db_type"  json:"db_type" binding:"required,oneof=MySQL TiDB ClickHouse Doris Redis"`
	// DBNumber 为指针以区分「未传」与「传 0」：Redis 类型时必填 0-15
	// （结构体级校验）；非 Redis 类型校验层放行，由服务层规范化置 0。
	DBNumber        *int     `form:"db_number" json:"db_number" binding:"omitempty,gte=0,lte=15"`
	Environment     int      `form:"environment"  json:"environment" binding:"required"`
	OrganizationKey []string `form:"organization_key"  json:"organization_key" binding:"required"`
	Remark          string   `form:"remark"  json:"remark" binding:"required,min=2,max=256"`
}

func (f AdminCreateInstancesForm) GetDbType() models.EnumType {
	return f.DbType
}

func (f AdminCreateInstancesForm) GetDBNumber() *int {
	return f.DBNumber
}

type AdminUpdateInstancesForm struct {
	Hostname string `form:"hostname"  json:"hostname" binding:"required,min=2,max=128"`
	Port     int    `form:"port"  json:"port" binding:"required"`
	User     string `form:"user"  json:"user" binding:"required,min=3,max=32"`
	// 编辑时 password 允许不传/为空：不修改原密码；当传入非空值时才会更新
	Password string          `form:"password"  json:"password" binding:"omitempty,min=8,max=64"`
	UseType  models.EnumType `form:"use_type"  json:"use_type" binding:"required,oneof=查询 工单"`
	// DbType 取值说明同 AdminCreateInstancesForm.DbType（代码先于表结构）。
	DbType models.EnumType `form:"db_type"  json:"db_type" binding:"required,oneof=MySQL TiDB ClickHouse Doris Redis"`
	// DBNumber 规则同 AdminCreateInstancesForm.DBNumber。
	DBNumber        *int     `form:"db_number" json:"db_number" binding:"omitempty,gte=0,lte=15"`
	Environment     int      `form:"environment"  json:"environment" binding:"required"`
	OrganizationKey []string `form:"organization_key"  json:"organization_key" binding:"required"`
	Remark          string   `form:"remark"  json:"remark" binding:"required,min=2,max=256"`
}

func (f AdminUpdateInstancesForm) GetDbType() models.EnumType {
	return f.DbType
}

func (f AdminUpdateInstancesForm) GetDBNumber() *int {
	return f.DBNumber
}

type AdminGetInstanceInspectParamsForm struct {
	PaginationQ pagination.Pagination
	Search      string `form:"search"`
	InstanceID  string `form:"instance_id" json:"instance_id" binding:"required,uuid"`
}

type AdminCreateInstanceInspectParamsForm struct {
	Title      string `form:"title" json:"title" binding:"required,min=3,max=256"`
	Type       string `form:"type"  json:"type"  binding:"required,oneof=string number boolean"`
	Key        string `form:"key" json:"key" binding:"required,min=3,max=256"`
	Value      string `form:"value" json:"value" binding:"required,min=1,max=256"`
	InstanceID string `form:"instance_id" json:"instance_id" binding:"required,uuid"`
}

type AdminUpdateInstanceInspectParamsForm struct {
	Title      string `form:"title" json:"title" binding:"required,min=3,max=256"`
	Type       string `form:"type"  json:"type"  binding:"required,oneof=string number boolean"`
	Key        string `form:"key" json:"key" binding:"required,min=3,max=256"`
	Value      string `form:"value" json:"value" binding:"required,min=1,max=256"`
	InstanceID string `form:"instance_id" json:"instance_id" binding:"required,uuid"`
}
