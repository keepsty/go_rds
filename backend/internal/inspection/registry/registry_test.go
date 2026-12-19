package registry

import (
	"context"
	"testing"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/inspection/models"
)

// fakeRule 可配置行为的规则替身。
type fakeRule struct {
	id      string
	applyTo []database.DatabaseType
}

func (f *fakeRule) ID() string                       { return f.id }
func (f *fakeRule) ApplyTo() []database.DatabaseType { return f.applyTo }
func (f *fakeRule) Check(_ context.Context, _ database.ConnectionConfig, _ database.Adapter) (models.ItemResult, error) {
	return models.ItemResult{RuleID: f.id, Severity: models.SeverityOK}, nil
}

func newRule(id string, types ...database.DatabaseType) Rule {
	return &fakeRule{id: id, applyTo: types}
}

func assertPanic(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s: 期望 panic，实际未触发", name)
		}
	}()
	fn()
}

func TestRegisterAndByType(t *testing.T) {
	r := NewRegistry()
	r.Register(newRule("MYSQL-B-002", database.TypeMySQL))
	r.Register(newRule("MYSQL-A-001", database.TypeMySQL, database.TypeTiDB))
	r.Register(newRule("TIDB-C-001", database.TypeTiDB))
	r.Register(newRule("REDIS-D-001", database.TypeRedis))

	mysqlRules := r.ByType(database.TypeMySQL)
	if len(mysqlRules) != 2 {
		t.Fatalf("MySQL 规则数 = %d, 期望 2", len(mysqlRules))
	}
	if mysqlRules[0].ID() != "MYSQL-A-001" || mysqlRules[1].ID() != "MYSQL-B-002" {
		t.Fatalf("ByType 未按 ID 字典序: %s, %s", mysqlRules[0].ID(), mysqlRules[1].ID())
	}

	tidbRules := r.ByType(database.TypeTiDB)
	if len(tidbRules) != 2 || tidbRules[0].ID() != "MYSQL-A-001" || tidbRules[1].ID() != "TIDB-C-001" {
		t.Fatalf("TiDB 过滤/排序不符: %+v", tidbRules)
	}

	if got := r.ByType(database.TypeClickHouse); len(got) != 0 {
		t.Fatalf("ClickHouse 规则数 = %d, 期望 0", len(got))
	}
	if got := r.ByType(database.TypeMySQL); got == nil {
		t.Fatal("ByType 空结果应返回空切片而非 nil")
	}
}

func TestByTypeReturnsCopy(t *testing.T) {
	r := NewRegistry()
	r.Register(newRule("MYSQL-A-001", database.TypeMySQL))

	got := r.ByType(database.TypeMySQL)
	got[0] = newRule("HACK", database.TypeMySQL)

	if r.ByType(database.TypeMySQL)[0].ID() != "MYSQL-A-001" {
		t.Fatal("ByType 应返回拷贝，外部修改不得污染注册中心")
	}
}

func TestRegisterPanics(t *testing.T) {
	cases := []struct {
		name string
		rule Rule
	}{
		{"nil 规则", nil},
		{"类型化 nil", (*fakeRule)(nil)},
		{"空 ID", newRule("", database.TypeMySQL)},
		{"空 ApplyTo", newRule("MYSQL-A-001")},
		{"ApplyTo 含空元素", newRule("MYSQL-A-001", database.TypeMySQL, "")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry()
			assertPanic(t, tc.name, func() { r.Register(tc.rule) })
		})
	}

	t.Run("重复 ID", func(t *testing.T) {
		r := NewRegistry()
		r.Register(newRule("MYSQL-A-001", database.TypeMySQL))
		assertPanic(t, "重复 ID", func() {
			r.Register(newRule("MYSQL-A-001", database.TypeTiDB))
		})
	})
}

func TestVersion(t *testing.T) {
	r := NewRegistry()
	if got := r.Version(); got != DefaultRuleVersion {
		t.Fatalf("Version() = %q, 期望 %q", got, DefaultRuleVersion)
	}
	if DefaultRuleVersion == "" {
		t.Fatal("DefaultRuleVersion 不能为空")
	}
}
