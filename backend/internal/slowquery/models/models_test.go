package models

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSlowQueryJSONKeys 断言 SlowQuery 序列化 key 全部为 snake_case 且覆盖
// 全字段——检索 API 直接返回该模型，wire format 由本测试锁定。
func TestSlowQueryJSONKeys(t *testing.T) {
	r := SlowQuery{}
	b, err := json.Marshal(r)
	require.NoError(t, err)

	var m map[string]interface{}
	require.NoError(t, json.Unmarshal(b, &m))

	want := []string{
		"id", "instance_id", "db_type", "db_name", "fingerprint",
		"sql_text", "user_host", "duration_us", "scan_rows", "return_rows",
		"err_msg", "query_start_ts", "first_seen_ts", "source", "source_id",
		"collect_batch", "created_at",
	}
	got := make([]string, 0, len(m))
	for k := range m {
		got = append(got, k)
	}
	assert.ElementsMatch(t, want, got, "JSON key 必须与模型字段一一对应（snake_case）")
}
