package rt

import (
	"fmt"
	"os"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// table is the set of fingerprints seen so far, in memory every worker
// process maps. Inserting is one compare-and-swap; nothing is ever removed.
type table struct {
	mem   []byte
	head  *header
	slots []uint64
	mask  uint64
}

type header struct {
	hungry    atomic.Int64
	distinct  atomic.Int64
	generated atomic.Int64
	stop      atomic.Int64
	full      atomic.Int64
	level     atomic.Int64
	idle      atomic.Int64
	// cut is set when -max-clock ended a run that had more to do.
	cut atomic.Int64
}

const headerSize = 4096

func tableSize(maxStates int) int {
	n := 1 << 16
	for n*3/4 < maxStates {
		n <<= 1
	}
	return n
}

// openTable maps the file at path, sized for slots entries.
func openTable(path string, slots int) (*table, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	size := headerSize + slots*8
	if err := f.Truncate(int64(size)); err != nil {
		return nil, err
	}
	mem, err := syscall.Mmap(int(f.Fd()), 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("map the state table: %w", err)
	}
	return &table{
		mem: mem, head: (*header)(unsafe.Pointer(&mem[0])),
		slots: unsafe.Slice((*uint64)(unsafe.Pointer(&mem[headerSize])), slots), mask: uint64(slots - 1),
	}, nil
}

// add inserts k and reports whether it was new.
func (t *table) add(k uint64) bool {
	for i := (k * k1) & t.mask; ; i = (i + 1) & t.mask {
		p := &t.slots[i]
		v := atomic.LoadUint64(p)
		if v == k {
			return false
		}
		if v == 0 {
			if atomic.CompareAndSwapUint64(p, 0, k) {
				if n := t.head.distinct.Add(1); n > int64(len(t.slots))*3/4 {
					t.head.full.Store(1)
					t.head.stop.Store(1)
				}
				return true
			}
			if atomic.LoadUint64(p) == k {
				return false
			}
		}
	}
}
