package database

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

type stubAdapter struct {
	dbType DatabaseType
	caps   []Capability
}

func (s *stubAdapter) Type() DatabaseType                               { return s.dbType }
func (s *stubAdapter) Capabilities() []Capability                       { return s.caps }
func (s *stubAdapter) Ping(_ context.Context, _ ConnectionConfig) error { return nil }
func (s *stubAdapter) Close() error                                     { return nil }

func TestRegistryGetAndCapabilityCheck(t *testing.T) {
	reg := NewRegistry()
	reg.Register(&stubAdapter{dbType: TypeTiDB, caps: []Capability{CapSQLQuery}})

	a, err := reg.Get(TypeTiDB)
	assert.NoError(t, err)
	assert.Equal(t, TypeTiDB, a.Type())

	_, err = reg.Get(TypeDoris) // 未注册
	assert.ErrorIs(t, err, ErrAdapterNotRegistered)

	err = reg.RequireCapability(TypeTiDB, CapDDL) // 未声明该能力
	assert.ErrorIs(t, err, ErrCapabilityNotSupport)

	err = reg.RequireCapability(TypeTiDB, CapSQLQuery) // 已声明该能力
	assert.NoError(t, err)

	err = reg.RequireCapability(TypeDoris, CapSQLQuery) // 未注册类型透传 Get 错误
	assert.ErrorIs(t, err, ErrAdapterNotRegistered)
}

func TestRegistryDuplicateRegisterPanics(t *testing.T) {
	reg := NewRegistry()
	reg.Register(&stubAdapter{dbType: TypeMySQL, caps: []Capability{CapSQLQuery}})

	assert.Panics(t, func() {
		reg.Register(&stubAdapter{dbType: TypeMySQL, caps: []Capability{CapSQLQuery}})
	}, "duplicate registration must panic at startup (fail-fast)")
}

func TestRegistryNilRegisterPanics(t *testing.T) {
	reg := NewRegistry()

	assert.Panics(t, func() {
		reg.Register(nil)
	}, "nil registration must panic at startup (fail-fast)")

	// 类型化 nil 指针同样必须 panic（守护 isNilAdapterValue 的 reflect 路径）
	assert.Panics(t, func() {
		reg.Register((*stubAdapter)(nil))
	}, "typed-nil registration must panic at startup (fail-fast)")
}

func TestRegistryZeroValueUsable(t *testing.T) {
	// 零值 Registry（未经过 NewRegistry）直接使用也应安全：
	// Get 未注册类型返回错误，Register 自动初始化 map
	var reg Registry

	_, err := reg.Get(TypeMySQL)
	assert.ErrorIs(t, err, ErrAdapterNotRegistered)

	assert.NotPanics(t, func() {
		reg.Register(&stubAdapter{dbType: TypeMySQL, caps: []Capability{CapSQLQuery}})
	})

	a, err := reg.Get(TypeMySQL)
	assert.NoError(t, err)
	assert.Equal(t, TypeMySQL, a.Type())
}
