package database

import "errors"

// 适配层统一错误。调用方使用 errors.Is 判断，不解析错误文本。
var (
	ErrUnsupportedDBType    = errors.New("unsupported database type")
	ErrCapabilityNotSupport = errors.New("capability not supported for this database type")
	ErrAdapterNotRegistered = errors.New("adapter not registered")
)
