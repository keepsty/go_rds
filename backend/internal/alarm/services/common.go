package services

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// 服务层公共工具（告警模块）

// isDuplicateEntry 判断 MySQL 唯一约束冲突
func isDuplicateEntry(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, gorm.ErrDuplicatedKey) ||
		strings.Contains(err.Error(), "Duplicate entry")
}

// datatypesJSON 空串转 NULL，避免空 JSON 列写入 ""
func datatypesJSON(s string) datatypes.JSON {
	if s == "" {
		return nil
	}
	return datatypes.JSON(s)
}

// nullInt64 → *uint64（路由 receiver_id 可空转换）
func toUint64Ptr(v sql.NullInt64) *uint64 {
	if !v.Valid {
		return nil
	}
	u := uint64(v.Int64)
	return &u
}

// formatErr 包装错误
func formatErr(action string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", action, err)
}
