package execute

import (
	"errors"
	"fmt"

	"github.com/keepsty/go_rds/internal/orders/api/base"
	"github.com/keepsty/go_rds/internal/orders/api/mysql"
	"github.com/keepsty/go_rds/internal/orders/api/tidb"
)

type Executor interface {
	Run() (base.ReturnData, error)
}

type ExecuteSQLAPI struct {
	*base.DBConfig
	Executor
}

func (e *ExecuteSQLAPI) Run() (data base.ReturnData, err error) {
	data, err = e.Executor.Run()
	if err != nil {
		data.Error = err.Error()
	}
	return
}

func NewExecuteSQLAPI(config *base.DBConfig) (*ExecuteSQLAPI, error) {
	switch config.DBType {
	case "MySQL":
		return &ExecuteSQLAPI{config, &MySQLExecutor{config}}, nil
	case "TiDB":
		return &ExecuteSQLAPI{config, &TiDBExecutor{config}}, nil
	case "ClickHouse":
		return nil, errors.New("ClickHouse 工单执行器暂未启用：请勿创建 ClickHouse 类型的 DDL/DML 工单")
	}
	return nil, fmt.Errorf("不支持的数据库类型：%s", config.DBType)
}

// MySQL
type MySQLExecutor struct {
	*base.DBConfig
}

func (m *MySQLExecutor) Run() (data base.ReturnData, err error) {
	switch m.SQLType {
	case "DML":
		execute := mysql.ExecuteMySQLDML{DBConfig: m.DBConfig}
		return execute.Run()
	case "DDL":
		execute := mysql.ExecuteMySQLDDL{DBConfig: m.DBConfig}
		return execute.Run()
	case "EXPORT":
		execute := mysql.ExecuteMySQLExportToFile{DBConfig: m.DBConfig}
		return execute.Run()
	default:
		data.Error = fmt.Sprintf("不支持的SQL类型：%s", m.SQLType)
		err = errors.New(data.Error)
		return
	}
}

// TiDBExecutor 结构体用于执行TiDB数据库操作
type TiDBExecutor struct {
	// 继承自 DBConfig 结构体，包含数据库连接信息
	*base.DBConfig
}

// Run 方法根据 SQL 类型执行 TiDB 操作并返回结果和错误信息
func (m *TiDBExecutor) Run() (data base.ReturnData, err error) {
	switch m.SQLType {
	case "DML":
		execute := tidb.ExecuteTiDBDML{DBConfig: m.DBConfig}
		return execute.Run()
	case "DDL":
		execute := tidb.ExecuteTiDBDDL{DBConfig: m.DBConfig}
		return execute.Run()
	case "EXPORT":
		execute := tidb.ExecuteTiDBExportToFile{DBConfig: m.DBConfig}
		return execute.Run()
	default:
		data.Error = fmt.Sprintf("不支持的SQL类型：%s", m.SQLType)
		err = errors.New(data.Error)
		return
	}
}
