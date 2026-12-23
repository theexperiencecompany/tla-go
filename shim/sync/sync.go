// Package sync stands in for the standard sync package in checked code:
// blocking hands control to the search.
package sync

import (
	real "sync"

	"github.com/theexperiencecompany/tla-go/rt"
)

type (
	Locker = real.Locker
	Pool   = real.Pool
	Map    = real.Map
)

type Mutex struct{ l rt.Lock }

func (m *Mutex) Lock()         { m.l.Acquire(true) }
func (m *Mutex) TryLock() bool { return m.l.Try(true) }
func (m *Mutex) Unlock()       { m.l.Release(true) }

type RWMutex struct{ l rt.Lock }

func (m *RWMutex) Lock()          { m.l.Acquire(true) }
func (m *RWMutex) TryLock() bool  { return m.l.Try(true) }
func (m *RWMutex) Unlock()        { m.l.Release(true) }
func (m *RWMutex) RLock()         { m.l.Acquire(false) }
func (m *RWMutex) TryRLock() bool { return m.l.Try(false) }
func (m *RWMutex) RUnlock()       { m.l.Release(false) }
func (m *RWMutex) RLocker() Locker {
	return rlocker{m}
}

type rlocker struct{ m *RWMutex }

func (r rlocker) Lock()   { r.m.RLock() }
func (r rlocker) Unlock() { r.m.RUnlock() }

type WaitGroup struct{ c rt.Counter }

func (w *WaitGroup) Add(n int) { w.c.Add(n) }
func (w *WaitGroup) Done()     { w.c.Add(-1) }
func (w *WaitGroup) Wait()     { w.c.Wait() }
func (w *WaitGroup) Go(f func()) {
	w.Add(1)
	rt.Go(func() {
		defer w.Done()
		f()
	})
}

type Once struct {
	m    Mutex
	done bool
}

func (o *Once) Do(f func()) {
	o.m.Lock()
	defer o.m.Unlock()
	if !o.done {
		defer func() { o.done = true }()
		f()
	}
}

func OnceFunc(f func()) func() {
	var o Once
	return func() { o.Do(f) }
}

func OnceValue[T any](f func() T) func() T {
	var o Once
	var v T
	return func() T {
		o.Do(func() { v = f() })
		return v
	}
}

func OnceValues[A, B any](f func() (A, B)) func() (A, B) {
	var o Once
	var a A
	var b B
	return func() (A, B) {
		o.Do(func() { a, b = f() })
		return a, b
	}
}

// Cond wakes waiters in the order they came, as the standard one does.
type Cond struct {
	L       Locker
	waiters []chan struct{}
}

func NewCond(l Locker) *Cond { return &Cond{L: l} }

func (c *Cond) Wait() {
	woken := make(chan struct{}, 1)
	c.waiters = append(c.waiters, woken)
	c.L.Unlock()
	rt.Recv(woken)
	c.L.Lock()
}

func (c *Cond) Signal() {
	if len(c.waiters) > 0 {
		rt.Send(c.waiters[0])(struct{}{})
		c.waiters = c.waiters[1:]
	}
}

func (c *Cond) Broadcast() {
	for len(c.waiters) > 0 {
		c.Signal()
	}
}
