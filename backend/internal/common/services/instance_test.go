package services

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/keepsty/go_rds/internal/common/models"
	"github.com/keepsty/go_rds/internal/database"
)

func intPtr(n int) *int {
	return &n
}

// TestNormalizeDBNumber 验证 db_number 持久化前的规范化：
// 仅 Redis 类型保留传入编号；非 Redis 类型一律置 0（含类型从 Redis
// 改为其他时清零的场景）；Redis 未传时兜底置 0。
func TestNormalizeDBNumber(t *testing.T) {
	assert.Equal(t, 0, normalizeDBNumber(models.EnumType(database.TypeMySQL), nil), "MySQL 未传应置 0")
	assert.Equal(t, 0, normalizeDBNumber(models.EnumType(database.TypeMySQL), intPtr(5)), "MySQL 传入值应被忽略置 0")
	assert.Equal(t, 0, normalizeDBNumber(models.EnumType(database.TypeTiDB), intPtr(3)), "TiDB 传入值应被忽略置 0")
	assert.Equal(t, 0, normalizeDBNumber(models.EnumType(database.TypeClickHouse), intPtr(3)), "ClickHouse 传入值应被忽略置 0")
	assert.Equal(t, 0, normalizeDBNumber(models.EnumType(database.TypeDoris), intPtr(3)), "Doris 传入值应被忽略置 0")

	assert.Equal(t, 0, normalizeDBNumber(models.EnumType(database.TypeRedis), nil), "Redis 未传应兜底置 0（表单层已拦截）")
	assert.Equal(t, 0, normalizeDBNumber(models.EnumType(database.TypeRedis), intPtr(0)), "Redis 边界 0 应保留")
	assert.Equal(t, 15, normalizeDBNumber(models.EnumType(database.TypeRedis), intPtr(15)), "Redis 边界 15 应保留")
	assert.Equal(t, 7, normalizeDBNumber(models.EnumType(database.TypeRedis), intPtr(7)), "Redis 0-15 内的值应保留")

	// 类型从 Redis 改为其他：原 12 应被清零
	assert.Equal(t, 0, normalizeDBNumber(models.EnumType(database.TypeMySQL), intPtr(12)), "类型改为非 Redis 时应清零")
}
