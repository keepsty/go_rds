package services

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	commonModels "github.com/keepsty/go_rds/internal/common/models"
	"github.com/keepsty/go_rds/internal/database"
)

// ---------- Registry ----------

// TestGetRegistry 懒初始化：四种类型均已注册且幂等（重复获取同一实例）；
// das 尚无 Redis 端点，Redis 未注册。
func TestGetRegistry(t *testing.T) {
	r1 := getRegistry()
	require.NotNil(t, r1)
	r2 := getRegistry()
	assert.Same(t, r1, r2, "sync.Once 懒初始化应幂等")

	for _, dbType := range []database.DatabaseType{
		database.TypeMySQL, database.TypeTiDB, database.TypeClickHouse, database.TypeDoris,
	} {
		a, err := r1.Get(dbType)
		require.NoError(t, err, "dbType %s 应已注册", dbType)
		require.NotNil(t, a)
	}
	_, err := r1.Get(database.TypeRedis)
	assert.Error(t, err, "das 无 Redis 端点，Redis 不应注册")
}

// TestSQLAdapterFor 能力校验：das 执行链白名单内三类型可取到 SQLAdapter
// 且声明 CapSQLQuery；Doris 虽已预注册（凭 CapSQLQuery 会被放行），
// 但 hint/limit 重写链未在 Doris 验证，白名单显式拒绝并返回接入中文案；
// 未注册类型返回错误。
func TestSQLAdapterFor(t *testing.T) {
	for _, dbType := range []string{"MySQL", "TiDB", "ClickHouse"} {
		a, err := sqlAdapterFor(dbType)
		require.NoError(t, err, "dbType %s", dbType)
		assert.Equal(t, database.DatabaseType(dbType), a.Type())
		require.NoError(t, getRegistry().RequireCapability(a.Type(), database.CapSQLQuery))
	}

	// Doris 预注册（getRegistry 有 Doris），但 das 执行链白名单钉住不放行
	_, err := sqlAdapterFor("Doris")
	require.Error(t, err, "Doris das 端点落地前不得放行")
	assert.Contains(t, err.Error(), "Doris 查询通道接入中")

	_, err = sqlAdapterFor("doris")
	require.Error(t, err, "大小写不敏感拒绝")
	assert.Contains(t, err.Error(), "Doris 查询通道接入中")

	_, err = sqlAdapterFor("Redis")
	assert.Error(t, err, "未注册类型应报错")
	_, err = sqlAdapterFor("Oracle")
	assert.Error(t, err, "未知类型应报错")
}

// TestExecuteViaAdapterUnsupportedType 未注册/白名单外类型在解密/建连之前
// 即报错，不会触达目标数据库。
func TestExecuteViaAdapterUnsupportedType(t *testing.T) {
	for _, dbType := range []string{"Redis", "Oracle", "Doris"} {
		columns, rows, err := executeViaAdapter(
			context.Background(), dbType,
			commonModels.InsightInstances{}, "db", "select 1", "req-1", nil,
		)
		assert.Nil(t, columns, "dbType %s", dbType)
		assert.Nil(t, rows, "dbType %s", dbType)
		require.Error(t, err, "dbType %s", dbType)
		assert.Contains(t, err.Error(), dbType, "错误信息应含类型标识")
	}
}

// ---------- toResponseRows：das 响应契约对比单测 ----------
//
// 以下用例逐条对齐 das/dao/db.go Query（MySQL/TiDB）与 dao/clickhouse.go
// Query（ClickHouse）的行 map 构造行为，迁移前后对同一查询的响应 JSON
// 结构必须一致。

// TestToResponseRowsBasic 基础契约：列名/行按下标对齐、NULL→nil（JSON null）、
// 值保持适配层字符串化结果。
func TestToResponseRowsBasic(t *testing.T) {
	res := database.QueryResult{
		Columns: []string{"id", "name", "memo"},
		Rows: [][]any{
			{"1", "alice", "x"},
			{"2", nil, "y"}, // memo NULL
		},
	}
	columns, rows := toResponseRows(res)
	require.NotNil(t, columns)
	assert.Equal(t, []string{"id", "name", "memo"}, *columns)
	require.Len(t, *rows, 2)
	assert.Equal(t, map[string]interface{}{"id": "1", "name": "alice", "memo": "x"}, (*rows)[0])
	assert.Equal(t, map[string]interface{}{"id": "2", "name": nil, "memo": "y"}, (*rows)[1])

	// JSON 序列化：NULL → null（与原 dao RawBytes nil 分支一致）
	data, err := json.Marshal(*rows)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"id":"1","name":"alice","memo":"x"},{"id":"2","name":null,"memo":"y"}]`, string(data))
}

// TestToResponseRowsDuplicateColumns 重复列名自动加别名（对齐 dao/db.go:78-80）：
// 首个保留原生列名，重复列追加 "列名_UUID[别名]"；且重命名在列名切片上
// 累积、跨行生效（原 dao 逐行改写 columns 的行为）。
func TestToResponseRowsDuplicateColumns(t *testing.T) {
	res := database.QueryResult{
		Columns: []string{"id", "id", "name"},
		Rows: [][]any{
			{"1", "2", "alice"},
			{"3", "4", "bob"},
		},
	}
	columns, rows := toResponseRows(res)

	// 首个 "id" 保留原生列名；重复列获得别名
	require.Len(t, *columns, 3)
	assert.Equal(t, "id", (*columns)[0])
	alias := (*columns)[1]
	assert.True(t, strings.HasPrefix(alias, "id_"), "别名应以 id_ 开头，实际 %q", alias)
	assert.True(t, strings.HasSuffix(alias, "[别名]"), "别名应以 [别名] 结尾，实际 %q", alias)
	// 别名中间应含 uuid v4（36 字符：8-4-4-4-12）
	inner := strings.TrimSuffix(strings.TrimPrefix(alias, "id_"), "[别名]")
	assert.Len(t, inner, 36)
	_, parseErr := uuid.Parse(inner)
	assert.NoError(t, parseErr, "别名中段应为合法 uuid v4")
	assert.Equal(t, "name", (*columns)[2])

	// 第一行：原生列名与别名键共存
	assert.Equal(t, "1", (*rows)[0]["id"])
	assert.Equal(t, "2", (*rows)[0][alias])
	assert.Equal(t, "alice", (*rows)[0]["name"])

	// 第二行：重命名结果跨行累积生效，第二行的重复列沿用同一别名键
	assert.Equal(t, "3", (*rows)[1]["id"])
	assert.Equal(t, "4", (*rows)[1][alias], "重命名应在列名切片上累积，跨行生效")
	assert.Equal(t, "bob", (*rows)[1]["name"])
}

// TestToResponseRowsTripleDuplicate 三重重复列名：逐个追加不同别名。
func TestToResponseRowsTripleDuplicate(t *testing.T) {
	res := database.QueryResult{
		Columns: []string{"id", "id", "id"},
		Rows:    [][]any{{"1", "2", "3"}},
	}
	columns, rows := toResponseRows(res)

	c := *columns
	assert.Equal(t, "id", c[0])
	assert.NotEqual(t, c[0], c[1])
	assert.NotEqual(t, c[1], c[2])
	assert.NotEqual(t, c[0], c[2])
	assert.True(t, strings.HasPrefix(c[1], "id_") && strings.HasSuffix(c[1], "[别名]"))
	assert.True(t, strings.HasPrefix(c[2], "id_") && strings.HasSuffix(c[2], "[别名]"))

	assert.Equal(t, "1", (*rows)[0]["id"])
	assert.Equal(t, "2", (*rows)[0][c[1]])
	assert.Equal(t, "3", (*rows)[0][c[2]])
}

// TestToResponseRowsClickHousePreRenamed ClickHouse 适配器已在 stringifyRow
// 完成同规则重命名，toResponseRows 对其结果应幂等（不再二次重命名）。
func TestToResponseRowsClickHousePreRenamed(t *testing.T) {
	res := database.QueryResult{
		Columns: []string{"id", "id_3f2a1c0e-1111-4ccc-9ddd-eeeeffff0000[别名]", "name"},
		Rows: [][]any{
			{"1", "2", "alice"},
			{"3", "4", nil},
		},
	}
	columns, rows := toResponseRows(res)
	assert.Equal(t, []string{"id", "id_3f2a1c0e-1111-4ccc-9ddd-eeeeffff0000[别名]", "name"}, *columns)
	assert.Equal(t, "2", (*rows)[0]["id_3f2a1c0e-1111-4ccc-9ddd-eeeeffff0000[别名]"])
	assert.Nil(t, (*rows)[1]["name"])
}

// TestToResponseRowsEmptyResult 空结果集：返回非 nil 空切片，
// JSON 序列化为 [] 而非 null（与原 dao make(...,0) 行为一致）。
func TestToResponseRowsEmptyResult(t *testing.T) {
	_, rows := toResponseRows(database.QueryResult{Columns: []string{"id"}})
	require.NotNil(t, rows)
	assert.Empty(t, *rows)
	data, err := json.Marshal(*rows)
	require.NoError(t, err)
	assert.Equal(t, "[]", string(data))

	// Columns 为 nil（如执行路径无行集）时归一为空切片
	c2, r2 := toResponseRows(database.QueryResult{})
	assert.NotNil(t, c2)
	assert.Empty(t, *c2)
	assert.NotNil(t, r2)
	assert.Empty(t, *r2)
}

// TestToResponseRowsJSONShape 端到端 JSON 形状：与原 dao 返回值经 ResponseData
// 序列化后的结构一致（columns 数组 + data 对象数组）。
func TestToResponseRowsJSONShape(t *testing.T) {
	res := database.QueryResult{
		Columns: []string{"ID", "USER"},
		Rows: [][]any{
			{"1", "das_ro"},
			{"2", nil},
		},
	}
	columns, rows := toResponseRows(res)
	payload, err := json.Marshal(map[string]interface{}{
		"columns": *columns,
		"data":    *rows,
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"columns":["ID","USER"],"data":[{"ID":"1","USER":"das_ro"},{"ID":"2","USER":null}]}`, string(payload))
}
