package database

import (
	"fmt"
	"reflect"
	"sync"
)

// Registry 适配器注册中心。仅在启动阶段注册，读取并发安全。
// nil 或重复注册直接 panic（启动期 fail-fast，避免运行期静默路由到错误适配器）。
type Registry struct {
	mu       sync.RWMutex
	adapters map[DatabaseType]Adapter
}

// NewRegistry 创建空注册中心。
func NewRegistry() *Registry {
	return &Registry{adapters: make(map[DatabaseType]Adapter)}
}

// Register 注册适配器。a 为 nil（含类型化 nil）或类型已注册时 panic。
func (r *Registry) Register(a Adapter) {
	if isNilAdapter(a) {
		panic("database: register nil adapter")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.adapters == nil {
		r.adapters = make(map[DatabaseType]Adapter)
	}

	t := a.Type()
	if _, exists := r.adapters[t]; exists {
		panic("database: adapter already registered for type " + string(t))
	}

	r.adapters[t] = a
}

// Get 返回指定类型的适配器，未注册返回包装了 ErrAdapterNotRegistered 的错误
// （errors.Is 兼容）。
func (r *Registry) Get(t DatabaseType) (Adapter, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	a, ok := r.adapters[t]
	if !ok {
		return nil, fmt.Errorf("database: adapter %q not registered: %w", t, ErrAdapterNotRegistered)
	}

	return a, nil
}

// RequireCapability 校验指定类型已注册且声明了能力 c。
// Get 失败时透传其错误；能力未声明返回包装了 ErrCapabilityNotSupport 的错误
// （errors.Is 兼容）。
func (r *Registry) RequireCapability(t DatabaseType, c Capability) error {
	a, err := r.Get(t)
	if err != nil {
		return err
	}

	for _, has := range a.Capabilities() {
		if has == c {
			return nil
		}
	}

	return fmt.Errorf("database: adapter %q does not declare capability %q: %w", t, c, ErrCapabilityNotSupport)
}

// isNilAdapter 判断接口值为 nil 或持有 nil 指针（避免类型化 nil 通过 == nil 检查）。
func isNilAdapter(a Adapter) bool {
	if a == nil {
		return true
	}

	v := reflect.ValueOf(a)
	switch v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func:
		return v.IsNil()
	default:
		return false
	}
}
