// Package atomic stands in for sync/atomic in checked code: every operation
// is a point where another goroutine may run first.
package atomic

import (
	real "sync/atomic"
	"unsafe"

	"github.com/theexperiencecompany/tla-go/rt"
)

type integer interface {
	~int32 | ~int64 | ~uint32 | ~uint64 | ~uintptr
}

func load[T any](p *T) T {
	rt.Atomic(unsafe.Pointer(p))
	rt.Saw(*p)
	return *p
}

func store[T any](p *T, v T) {
	rt.Atomic(unsafe.Pointer(p))
	*p = v
}

func swap[T any](p *T, v T) T {
	rt.Atomic(unsafe.Pointer(p))
	old := *p
	*p = v
	rt.Saw(old)
	return old
}

func cas[T comparable](p *T, old, v T) bool {
	rt.Atomic(unsafe.Pointer(p))
	ok := *p == old
	if ok {
		*p = v
	}
	rt.Saw(ok)
	return ok
}

func add[T integer](p *T, d T) T {
	rt.Atomic(unsafe.Pointer(p))
	*p += d
	rt.Saw(*p)
	return *p
}

func LoadInt32(p *int32) int32                         { return load(p) }
func LoadInt64(p *int64) int64                         { return load(p) }
func LoadUint32(p *uint32) uint32                      { return load(p) }
func LoadUint64(p *uint64) uint64                      { return load(p) }
func StoreInt32(p *int32, v int32)                     { store(p, v) }
func StoreInt64(p *int64, v int64)                     { store(p, v) }
func StoreUint32(p *uint32, v uint32)                  { store(p, v) }
func StoreUint64(p *uint64, v uint64)                  { store(p, v) }
func SwapInt32(p *int32, v int32) int32                { return swap(p, v) }
func SwapInt64(p *int64, v int64) int64                { return swap(p, v) }
func AddInt32(p *int32, d int32) int32                 { return add(p, d) }
func AddInt64(p *int64, d int64) int64                 { return add(p, d) }
func AddUint32(p *uint32, d uint32) uint32             { return add(p, d) }
func AddUint64(p *uint64, d uint64) uint64             { return add(p, d) }
func CompareAndSwapInt32(p *int32, o, n int32) bool    { return cas(p, o, n) }
func CompareAndSwapInt64(p *int64, o, n int64) bool    { return cas(p, o, n) }
func CompareAndSwapUint32(p *uint32, o, n uint32) bool { return cas(p, o, n) }
func CompareAndSwapUint64(p *uint64, o, n uint64) bool { return cas(p, o, n) }

type number[T integer] struct{ v T }

func (n *number[T]) Load() T                    { return load(&n.v) }
func (n *number[T]) Store(v T)                  { store(&n.v, v) }
func (n *number[T]) Swap(v T) T                 { return swap(&n.v, v) }
func (n *number[T]) Add(d T) T                  { return add(&n.v, d) }
func (n *number[T]) CompareAndSwap(o, v T) bool { return cas(&n.v, o, v) }

type (
	Int32   struct{ number[int32] }
	Int64   struct{ number[int64] }
	Uint32  struct{ number[uint32] }
	Uint64  struct{ number[uint64] }
	Uintptr struct{ number[uintptr] }
)

type Bool struct{ v bool }

func (b *Bool) Load() bool                    { return load(&b.v) }
func (b *Bool) Store(v bool)                  { store(&b.v, v) }
func (b *Bool) Swap(v bool) bool              { return swap(&b.v, v) }
func (b *Bool) CompareAndSwap(o, v bool) bool { return cas(&b.v, o, v) }

type Pointer[T any] struct{ p *T }

func (p *Pointer[T]) Load() *T                    { return load(&p.p) }
func (p *Pointer[T]) Store(v *T)                  { store(&p.p, v) }
func (p *Pointer[T]) Swap(v *T) *T                { return swap(&p.p, v) }
func (p *Pointer[T]) CompareAndSwap(o, v *T) bool { return cas(&p.p, o, v) }

// Value keeps the standard rules: one concrete type, never nil.
type Value struct {
	v   any
	std real.Value
}

func (x *Value) Load() any { return load(&x.v) }
func (x *Value) Store(v any) {
	x.std.Store(v)
	store(&x.v, v)
}
