package dbtesting

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/keepsty/go_rds/internal/database"
)

// compliantAdapter 满足基线契约的验证桩。
type compliantAdapter struct{}

func (s *compliantAdapter) Type() database.DatabaseType { return database.TypeTiDB }
func (s *compliantAdapter) Capabilities() []database.Capability {
	return []database.Capability{database.CapSQLQuery, database.CapExplain}
}
func (s *compliantAdapter) Ping(_ context.Context, _ database.ConnectionConfig) error {
	return assert.AnError
}
func (s *compliantAdapter) Close() error { return nil }

// duplicateCapAdapter 故意声明重复能力的违规桩。
type duplicateCapAdapter struct{}

func (s *duplicateCapAdapter) Type() database.DatabaseType { return database.TypeDoris }
func (s *duplicateCapAdapter) Capabilities() []database.Capability {
	return []database.Capability{database.CapSQLQuery, database.CapSQLQuery}
}
func (s *duplicateCapAdapter) Ping(_ context.Context, _ database.ConnectionConfig) error {
	return assert.AnError
}
func (s *duplicateCapAdapter) Close() error { return nil }

// TestRunAdapterContractSkeleton 验证契约骨架自身：
// 合规桩通过；违规桩（重复能力）能被检出。
func TestRunAdapterContractSkeleton(t *testing.T) {
	// 合规桩：全部断言通过，不污染外层 t
	RunAdapterContract(t, &compliantAdapter{})

	// 违规桩：通过 fake T 捕获失败而非让真实测试失败
	fake := &fakeTestingT{}
	runAdapterContract(fake, &duplicateCapAdapter{})
	assert.True(t, fake.failed, "duplicate capability in stub must be detected")

	// nil 适配器能被检出
	fakeNil := &fakeTestingT{}
	runAdapterContract(fakeNil, nil)
	assert.True(t, fakeNil.failed, "nil adapter must be detected")
}

// fakeTestingT 实现 contractT（含 testify 所需 Errorf），仅记录失败状态，
// 供骨架自验证使用。
type fakeTestingT struct {
	failed bool
}

func (f *fakeTestingT) Helper()               {}
func (f *fakeTestingT) Fatal(...any)          { f.failed = true }
func (f *fakeTestingT) Fatalf(string, ...any) { f.failed = true }
func (f *fakeTestingT) Errorf(string, ...any) { f.failed = true }
