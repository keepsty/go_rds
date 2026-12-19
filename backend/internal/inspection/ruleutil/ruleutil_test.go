package ruleutil

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/keepsty/go_rds/internal/database"
)

// ---------- 测试替身 ----------

// fakeAdapter 仅实现 Adapter（非 SQL）。
type fakeAdapter struct{}

func (fakeAdapter) Type() database.DatabaseType                           { return database.TypeRedis }
func (fakeAdapter) Capabilities() []database.Capability                   { return nil }
func (fakeAdapter) Ping(context.Context, database.ConnectionConfig) error { return nil }
func (fakeAdapter) Close() error                                          { return nil }

// sqlStub SQLAdapter 替身：Query 返回可配置结果/错误。
type sqlStub struct {
	fakeAdapter
	res database.QueryResult
	err error
}

func (s *sqlStub) Query(context.Context, database.ConnectionConfig, database.QueryRequest) (database.QueryResult, error) {
	return s.res, s.err
}

func (s *sqlStub) Explain(context.Context, database.ConnectionConfig, database.QueryRequest) (database.QueryResult, error) {
	return s.res, s.err
}

// nilSQLStub 类型化 nil：实现了 SQLAdapter 的 nil 指针（断言需拦截）。
type nilSQLStub struct{}

func (*nilSQLStub) Type() database.DatabaseType                           { return database.TypeMySQL }
func (*nilSQLStub) Capabilities() []database.Capability                   { return nil }
func (*nilSQLStub) Ping(context.Context, database.ConnectionConfig) error { return nil }
func (*nilSQLStub) Close() error                                          { return nil }
func (*nilSQLStub) Query(context.Context, database.ConnectionConfig, database.QueryRequest) (database.QueryResult, error) {
	return database.QueryResult{}, nil
}
func (*nilSQLStub) Explain(context.Context, database.ConnectionConfig, database.QueryRequest) (database.QueryResult, error) {
	return database.QueryResult{}, nil
}

// ---------- AsSQLAdapter ----------

func TestAsSQLAdapter(t *testing.T) {
	cases := []struct {
		name string
		a    database.Adapter
		ok   bool
	}{
		{"nil 接口", nil, false},
		{"类型化 nil", (*nilSQLStub)(nil), false},
		{"非 SQL 适配器", fakeAdapter{}, false},
		{"合法 SQLAdapter", &sqlStub{}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := AsSQLAdapter(tc.a)
			if ok != tc.ok {
				t.Fatalf("ok = %v, 期望 %v", ok, tc.ok)
			}
			if !tc.ok && got != nil {
				t.Fatal("失败时适配器应为 nil")
			}
			if tc.ok && got == nil {
				t.Fatal("成功时适配器不应为 nil")
			}
		})
	}
}

// ---------- QueryOne ----------

func TestQueryOneOK(t *testing.T) {
	a := &sqlStub{res: database.QueryResult{
		Columns: []string{"@@version"},
		Rows:    [][]any{{"8.0.32"}},
	}}
	got, err := QueryOne(context.Background(), database.ConnectionConfig{}, a, "SELECT @@version")
	if err != nil {
		t.Fatalf("QueryOne 返回错误: %v", err)
	}
	if got != "8.0.32" {
		t.Fatalf("value = %q, 期望 %q", got, "8.0.32")
	}
}

func TestQueryOneNonStringValue(t *testing.T) {
	// 适配层约定统一字符串化，但防御：非 string 值按 %v 格式化。
	a := &sqlStub{res: database.QueryResult{Rows: [][]any{{42}}}}
	got, err := QueryOne(context.Background(), database.ConnectionConfig{}, a, "SELECT 42")
	if err != nil {
		t.Fatalf("QueryOne 返回错误: %v", err)
	}
	if got != "42" {
		t.Fatalf("value = %q, 期望 %q", got, "42")
	}
}

func TestQueryOneErrors(t *testing.T) {
	cases := []struct {
		name string
		a    database.Adapter
		want string // 错误信息需包含的片段
	}{
		{"断言失败（非 SQL 适配器）", fakeAdapter{}, "SQLAdapter"},
		{"查询执行错误", &sqlStub{err: errors.New("连接被拒绝")}, "连接被拒绝"},
		{"空结果集", &sqlStub{res: database.QueryResult{Columns: []string{"v"}}}, "无结果"},
		{"NULL 值", &sqlStub{res: database.QueryResult{Rows: [][]any{{nil}}}}, "NULL"},
		{"空行", &sqlStub{res: database.QueryResult{Rows: [][]any{{}}}}, "无结果"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := QueryOne(context.Background(), database.ConnectionConfig{}, tc.a, "SELECT 1")
			if err == nil {
				t.Fatalf("期望错误，实际返回值 %q", got)
			}
			if !errors.Is(err, err) || got != "" {
				t.Fatalf("失败时值应为空串, got %q", got)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误信息 %q 未包含 %q", err.Error(), tc.want)
			}
		})
	}
}
