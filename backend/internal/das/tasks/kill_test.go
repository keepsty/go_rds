package tasks

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keepsty/go_rds/internal/database"
)

// ---------- killTiDB 适配层辅助 ----------

// TestGetKillTiDBRegistry 懒初始化幂等，仅注册 TiDB 适配器。
func TestGetKillTiDBRegistry(t *testing.T) {
	r1 := getKillTiDBRegistry()
	require.NotNil(t, r1)
	r2 := getKillTiDBRegistry()
	assert.Same(t, r1, r2, "sync.Once 懒初始化应幂等")

	a, err := r1.Get(database.TypeTiDB)
	require.NoError(t, err)
	assert.Equal(t, database.TypeTiDB, a.Type())
	assert.NoError(t, r1.RequireCapability(database.TypeTiDB, database.CapSQLQuery))
}

// TestKillTiDBAdapter 能力校验通过并返回 SQLAdapter。
func TestKillTiDBAdapter(t *testing.T) {
	a, err := killTiDBAdapter()
	require.NoError(t, err)
	assert.Equal(t, database.TypeTiDB, a.Type())
}

// TestQueryResultToMaps processlist 行 map 转换：键为列名、值按下标对齐、
// NULL 保持 nil（与原 dao.DB.Query 的 RawBytes 行为一致）。
func TestQueryResultToMaps(t *testing.T) {
	res := database.QueryResult{
		Columns: []string{"ID", "USER", "INFO"},
		Rows: [][]any{
			{"1", "das_ro", "select sleep(10)"},
			{"2", nil, nil}, // NULL 列
		},
	}
	columns, data := queryResultToMaps(res)
	require.NotNil(t, columns)
	assert.Equal(t, []string{"ID", "USER", "INFO"}, *columns)
	require.Len(t, *data, 2)
	assert.Equal(t, map[string]interface{}{"ID": "1", "USER": "das_ro", "INFO": "select sleep(10)"}, (*data)[0])
	assert.Equal(t, map[string]interface{}{"ID": "2", "USER": nil, "INFO": nil}, (*data)[1])
}

// TestKillTiDBConnCfg 连接配置构造：schema 固定 information_schema，
// 拨号超时 3s（对齐原 dao.DB.Open）。
func TestKillTiDBConnCfg(t *testing.T) {
	row := tidbQueryRecord{Hostname: "tidb-1.internal", Port: 4000, User: "das_ro"}
	cfg := killTiDBConnCfg(row, "plain")
	assert.Equal(t, "tidb-1.internal", cfg.Host)
	assert.Equal(t, 4000, cfg.Port)
	assert.Equal(t, "das_ro", cfg.User)
	assert.Equal(t, "plain", cfg.Password)
	assert.Equal(t, "information_schema", cfg.Schema)
	assert.EqualValues(t, 3e9, int64(cfg.Timeout))
}
