// Package condition checks sync.Once, RWMutex, Cond and atomics.
package condition

import (
	"sync"
	"sync/atomic"
)

var (
	once  sync.Once
	mu    sync.RWMutex
	ready bool
	ran   atomic.Int32
	seen  int32
)

//tla:calls 2
func Use() {
	once.Do(func() { ran.Add(1) })
	l := sync.NewCond(&mu)
	go func() {
		mu.Lock()
		ready = true
		mu.Unlock()
		l.Broadcast()
	}()
	mu.Lock()
	for !ready {
		l.Wait()
	}
	mu.Unlock()
	mu.RLock()
	seen = ran.Load()
	mu.RUnlock()
}

func OnlyOnce() bool { return seen <= 1 }
