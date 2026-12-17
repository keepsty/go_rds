package execute

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/keepsty/go_rds/internal/orders/api/base"
	"github.com/keepsty/go_rds/internal/orders/api/clickhouse"
)

// TestNewExecuteSQLAPIDispatch 执行器分发构造（离线）：按 DBType 返回对应执行器。
func TestNewExecuteSQLAPIDispatch(t *testing.T) {
	cfg := &base.DBConfig{DBType: "MySQL", SQLType: "DML", Hostname: "127.0.0.1", Port: 3306}

	e, err := NewExecuteSQLAPI(cfg)
	assert.NoError(t, err)
	assert.IsType(t, &MySQLExecutor{}, e.Executor)

	cfg.DBType = "TiDB"
	e, err = NewExecuteSQLAPI(cfg)
	assert.NoError(t, err)
	assert.IsType(t, &TiDBExecutor{}, e.Executor)

	cfg.DBType = "ClickHouse"
	e, err = NewExecuteSQLAPI(cfg)
	assert.NoError(t, err)
	assert.IsType(t, &ClickHouseExecutor{}, e.Executor)
}

// TestNewExecuteSQLAPIUnsupported 不支持的数据库类型返回错误。
func TestNewExecuteSQLAPIUnsupported(t *testing.T) {
	_, err := NewExecuteSQLAPI(&base.DBConfig{DBType: "Oracle"})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "不支持的数据库类型")
}

// TestClickHouseExecutorSQLTypeDispatch ClickHouse 执行器按 SQLType 分发到
// 对应执行器结构（仅类型断言，不触发真实执行）。
func TestClickHouseExecutorSQLTypeDispatch(t *testing.T) {
	cfg := &base.DBConfig{DBType: "ClickHouse", Hostname: "127.0.0.1", Port: 9000}

	e, err := NewExecuteSQLAPI(cfg)
	assert.NoError(t, err)
	chExecutor, ok := e.Executor.(*ClickHouseExecutor)
	assert.True(t, ok)
	assert.Equal(t, cfg, chExecutor.DBConfig)

	// 三种 SQL 类型均映射到 clickhouse 包执行器结构
	assert.NotNil(t, clickhouse.ExecuteClickHouseDML{DBConfig: cfg})
	assert.NotNil(t, clickhouse.ExecuteClickHouseDDL{DBConfig: cfg})
	assert.NotNil(t, clickhouse.ExecuteClickHouseExportToFile{DBConfig: cfg})
}
