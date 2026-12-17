package tasks

import (
	"context"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"

	"github.com/keepsty/go_rds/internal/common/models"
	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/global"
)

// ---- 测试用 fake 适配器 ----

// fakeSQLAdapter 实现 database.SQLAdapter，返回预置结果/错误。
type fakeSQLAdapter struct {
	result database.QueryResult
	err    error
	gotSQL string
}

func (f *fakeSQLAdapter) Type() database.DatabaseType { return database.TypeDoris }
func (f *fakeSQLAdapter) Capabilities() []database.Capability {
	return []database.Capability{database.CapMetadata}
}
func (f *fakeSQLAdapter) Ping(context.Context, database.ConnectionConfig) error { return nil }
func (f *fakeSQLAdapter) Close() error                                          { return nil }
func (f *fakeSQLAdapter) Query(_ context.Context, _ database.ConnectionConfig, req database.QueryRequest) (database.QueryResult, error) {
	f.gotSQL = req.SQL
	return f.result, f.err
}
func (f *fakeSQLAdapter) Explain(_ context.Context, _ database.ConnectionConfig, _ database.QueryRequest) (database.QueryResult, error) {
	return database.QueryResult{}, nil
}

// fakeKVAdapter 实现 database.KVAdapter，记录命令并返回预置结果/错误。
type fakeKVAdapter struct {
	gotCmd []string
	value  string
	err    error
}

func (f *fakeKVAdapter) Type() database.DatabaseType { return database.TypeRedis }
func (f *fakeKVAdapter) Capabilities() []database.Capability {
	return []database.Capability{database.CapKVRead}
}
func (f *fakeKVAdapter) Ping(context.Context, database.ConnectionConfig) error { return nil }
func (f *fakeKVAdapter) Close() error                                          { return nil }
func (f *fakeKVAdapter) ExecuteCommand(_ context.Context, _ database.ConnectionConfig, cmd []string, _ database.KVOptions) (database.QueryResult, error) {
	f.gotCmd = append(f.gotCmd, cmd...)
	return database.QueryResult{Columns: []string{"DBSIZE"}, Rows: [][]any{{f.value}}}, f.err
}
func (f *fakeKVAdapter) ScanKeys(_ context.Context, _ database.ConnectionConfig, _ string, _ int64) ([]string, error) {
	return nil, nil
}

// ---- 测试辅助 ----

// withTestLog 为 global.App.Log 注入独立 logger，测试结束后还原。
func withTestLog(t *testing.T) {
	t.Helper()
	origin := global.App.Log
	global.App.Log = logrus.New()
	t.Cleanup(func() { global.App.Log = origin })
}

func testInstance(dbType models.EnumType) models.InsightInstances {
	return models.InsightInstances{
		Hostname: "test-host",
		Port:     3306,
		User:     "dbuser",
		DbType:   dbType,
	}
}

// ---- fetchSchemaData 分支测试 ----

// TestFetchSchemaData_Doris Doris 分支：经统一适配层执行与 mysql/tidb
// 同构的 information_schema.schemata 查询，并转换行集。
func TestFetchSchemaData_Doris(t *testing.T) {
	withTestLog(t)

	fake := &fakeSQLAdapter{
		result: database.QueryResult{
			Columns: []string{"TABLE_SCHEMA"},
			Rows:    [][]any{{"db1"}, {"db2"}},
		},
	}
	origin := newDorisAdapter
	newDorisAdapter = func() database.SQLAdapter { return fake }
	defer func() { newDorisAdapter = origin }()

	row := testInstance("Doris")
	data, err := fetchSchemaData(context.Background(), row, "plain-password")

	assert.NoError(t, err)
	assert.NotNil(t, data)
	assert.Len(t, *data, 2)
	assert.Equal(t, "db1", (*data)[0]["TABLE_SCHEMA"])
	assert.Equal(t, "db2", (*data)[1]["TABLE_SCHEMA"])
	assert.Equal(t, mysqlQuery, fake.gotSQL, "Doris 应复用与 mysql/tidb 同构的 schemata 查询")
}

// TestFetchSchemaData_Doris_QueryError Doris 查询失败时错误向上传递。
func TestFetchSchemaData_Doris_QueryError(t *testing.T) {
	withTestLog(t)

	fake := &fakeSQLAdapter{err: assert.AnError}
	origin := newDorisAdapter
	newDorisAdapter = func() database.SQLAdapter { return fake }
	defer func() { newDorisAdapter = origin }()

	data, err := fetchSchemaData(context.Background(), testInstance("Doris"), "plain-password")

	assert.Error(t, err)
	assert.Nil(t, data)
}

// TestFetchSchemaData_Redis_Skip Redis 分支：无 schema 概念，执行 DBSIZE
// 观测后跳过同步——返回 nil data 且不报错。
func TestFetchSchemaData_Redis_Skip(t *testing.T) {
	withTestLog(t)

	fake := &fakeKVAdapter{value: "42"}
	origin := newRedisAdapter
	newRedisAdapter = func() database.KVAdapter { return fake }
	defer func() { newRedisAdapter = origin }()

	data, err := fetchSchemaData(context.Background(), testInstance("Redis"), "plain-password")

	assert.NoError(t, err, "Redis 跳过 schema 同步不应报错")
	assert.Nil(t, data, "Redis 无 schema 概念，不应产生行集")
	assert.Equal(t, []string{"DBSIZE"}, fake.gotCmd, "应经 KVAdapter 执行 DBSIZE 观测")
}

// TestFetchSchemaData_Redis_DBSizeError DBSIZE 失败不影响跳过逻辑（best-effort）。
func TestFetchSchemaData_Redis_DBSizeError(t *testing.T) {
	withTestLog(t)

	fake := &fakeKVAdapter{err: assert.AnError}
	origin := newRedisAdapter
	newRedisAdapter = func() database.KVAdapter { return fake }
	defer func() { newRedisAdapter = origin }()

	data, err := fetchSchemaData(context.Background(), testInstance("Redis"), "plain-password")

	assert.NoError(t, err)
	assert.Nil(t, data)
}

// TestFetchSchemaData_UnsupportedType 不支持的类型：不报错、无行集。
func TestFetchSchemaData_UnsupportedType(t *testing.T) {
	withTestLog(t)

	data, err := fetchSchemaData(context.Background(), testInstance("Oracle"), "plain-password")

	assert.NoError(t, err)
	assert.Nil(t, data)
}

// ---- queryResultToSchemaRows 转换测试 ----

func TestQueryResultToSchemaRows(t *testing.T) {
	// 正常转换：仅保留 TABLE_SCHEMA 列
	result := database.QueryResult{
		Columns: []string{"TABLE_SCHEMA", "OTHER"},
		Rows:    [][]any{{"db1", "x"}, {"db2", "y"}},
	}
	rows := queryResultToSchemaRows(result)
	assert.Len(t, *rows, 2)
	assert.Equal(t, map[string]any{"TABLE_SCHEMA": "db1"}, (*rows)[0])

	// NULL 值跳过
	result = database.QueryResult{
		Columns: []string{"TABLE_SCHEMA"},
		Rows:    [][]any{{nil}, {"db3"}},
	}
	rows = queryResultToSchemaRows(result)
	assert.Len(t, *rows, 1)
	assert.Equal(t, "db3", (*rows)[0]["TABLE_SCHEMA"])

	// 缺少 TABLE_SCHEMA 列：空行集（不 panic）
	result = database.QueryResult{Columns: []string{"NAME"}, Rows: [][]any{{"x"}}}
	rows = queryResultToSchemaRows(result)
	assert.Empty(t, *rows)

	// 空结果
	rows = queryResultToSchemaRows(database.QueryResult{})
	assert.Empty(t, *rows)
}
