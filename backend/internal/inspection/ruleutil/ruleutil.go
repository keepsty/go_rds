// Package ruleutil 提供巡检规则实现的公共执行辅助（GORDS 阶段 E / E1 后补，
// 供 E3 三路并行规则复用）。
//
// 定位：规则通过 database.Adapter 执行 SQL/命令时的最小公共层——
//   - AsSQLAdapter 统一能力断言（含类型化 nil 拦截），失败由规则自行
//     返回 unknown（失败关闭语义：断言失败不是 ok）；
//   - QueryOne 统一单值指标查询，把"断言失败/查询错误/空结果/NULL"
//     四类不可信情形统一收敛为 error，规则据此返回 unknown。
//
// 红线呼应（plan 9.2）：指标缺失/采集失败必须 unknown，不得按正常计分——
// 本包保证任何"拿不到可信指标"的路径都以 error 结束，不会伪装出
// 空串/零值这类可能被规则误判为正常的返回。
package ruleutil

import (
	"context"
	"fmt"
	"reflect"

	"github.com/keepsty/go_rds/internal/database"
)

// AsSQLAdapter 断言 adapter 为 SQLAdapter。失败（含 nil、类型化 nil、
// 未实现 SQL 接口的适配器）返回 (nil, false)，规则据此返回 unknown。
func AsSQLAdapter(a database.Adapter) (database.SQLAdapter, bool) {
	if a == nil {
		return nil, false
	}
	sqlA, ok := a.(database.SQLAdapter)
	if !ok {
		return nil, false
	}
	// 类型化 nil 拦截：nil 指针实现 SQLAdapter 时类型断言会成功，
	// 调用其方法将 panic——与 database.Registry 的 isNilAdapter 同型防御。
	v := reflect.ValueOf(sqlA)
	switch v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func:
		if v.IsNil() {
			return nil, false
		}
	}
	return sqlA, true
}

// QueryOne 执行单值指标查询，返回首行首列的字符串化值。
//
// 语义定义（写死，规则实现按此消费）：
//
//   - 断言失败（a 未实现 SQLAdapter）→ error；
//   - 查询执行错误 → error（含底层原因，errors.Is 可追溯）；
//   - 空结果集（无行）或首行为空 → error（"查询无结果"）；
//   - 首行首列为 NULL → error（"指标值为 NULL"）——NULL 属"拿不到可信
//     指标"，与空集同收敛为 unknown 路径（失败关闭）。需要区分 NULL 与
//     空串语义的规则（如 Seconds_Behind_Master 的 NULL 是复制中断信号）
//     应直接使用 SQLAdapter.Query 自行解析，不走本函数；
//   - 多行结果取首行首列，多余行列忽略（单值指标查询约定）；
//   - 值字符串化：适配层约定统一字符串返回（见 database.QueryResult 注释），
//     非 string 值防御性按 %v 格式化。
//
// MaxRows 恒为 1；语句级超时不在此设置——engine 已按规则粒度施加
// context.WithTimeout，适配器透传取消。
func QueryOne(ctx context.Context, cfg database.ConnectionConfig, a database.Adapter, sql string) (string, error) {
	sqlA, ok := AsSQLAdapter(a)
	if !ok {
		return "", fmt.Errorf("ruleutil: adapter 未实现 SQLAdapter，无法执行查询 (sql=%s)", sql)
	}

	res, err := sqlA.Query(ctx, cfg, database.QueryRequest{SQL: sql, MaxRows: 1})
	if err != nil {
		return "", fmt.Errorf("ruleutil: 查询失败 (sql=%s): %w", sql, err)
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return "", fmt.Errorf("ruleutil: 查询无结果 (sql=%s)", sql)
	}

	v := res.Rows[0][0]
	if v == nil {
		return "", fmt.Errorf("ruleutil: 指标值为 NULL (sql=%s)", sql)
	}
	if s, isStr := v.(string); isStr {
		return s, nil
	}
	return fmt.Sprintf("%v", v), nil
}
