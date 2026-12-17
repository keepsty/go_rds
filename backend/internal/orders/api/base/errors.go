package base

// SQL执行失败
type SQLExecuteError struct {
	Err error
}

func (e SQLExecuteError) Error() string {
	return e.Err.Error()
}

// Unwrap 暴露内部错误（C4 质量加固）：使 errors.As/Is 可穿透 SQLExecuteError
// 解包内部错误（如 clickhouse.MutationPendingError），消除上层显式解包的脆弱耦合。
func (e SQLExecuteError) Unwrap() error {
	return e.Err
}

// 生成回滚SQL失败
type RollbackSQLError struct {
	Err error
}

func (e RollbackSQLError) Error() string {
	return e.Err.Error()
}
