package rt

import (
	"context"
	"math"
	"math/bits"
	"reflect"
	"slices"
	"strings"
	"time"
	"unsafe"
)

// State hashing. A state's fingerprint is a 64-bit hash of its contents, the
// same in every worker process, so it never depends on an address or on map
// order. Each type gets a hashing function compiled once from its reflection
// data; reflection itself runs only for maps, interfaces and channels.

const (
	k0 = 0xa0761d6478bd642f
	k1 = 0xe7037ed1a0b428db
	k2 = 0x8ebc6af09c88c6e3
)

func mix(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a^k0, b^k1)
	return hi ^ lo ^ bits.RotateLeft64(a, 23)
}

func mix3(a, b, c uint64) uint64 { return mix(mix(a, b), c) }

func hashString(s string) uint64 {
	h := uint64(len(s)) * k2
	p := unsafe.StringData(s)
	n := len(s)
	for ; n >= 8; n -= 8 {
		h = mix(h, *(*uint64)(unsafe.Pointer(p)))
		p = (*byte)(unsafe.Add(unsafe.Pointer(p), 8))
	}
	var tail uint64
	for i := range n {
		tail = tail<<8 | uint64(*(*byte)(unsafe.Add(unsafe.Pointer(p), i)))
	}
	return mix(h, tail)
}

type walker struct {
	h uint64
	// seen numbers pointers in visiting order, so two names for one object
	// differ from two equal objects, and a cycle ends.
	seen map[unsafe.Pointer]uint64
	// stop holds objects hashed on their own (env variables): code that
	// points at them contributes the reference, not the contents.
	stop map[unsafe.Pointer]uint64
	// values: hashing what a call returned or was given, not the state, so a
	// lock found here keeps carrying its history.
	values bool
	// sync gathers which locks are held and what channels hold. Code learns
	// that only by using them, so it is part of the state but not of what a
	// goroutine is taken to have seen.
	sync uint64
}

// addSync adds the state of a lock, a wait group or a channel.
func (w *walker) addSync(v uint64) {
	if w.values {
		w.add(v)
	} else {
		w.sync = mix(w.sync, v)
	}
}

func (w *walker) add(v uint64) { w.h = mix(w.h, v) }

func (w *walker) reset() {
	w.h, w.sync = k2, k2
	clear(w.seen)
}

type hashFn func(w *walker, p unsafe.Pointer)

// Hashed is implemented by the runtime's own types (locks, wait groups) whose
// state is more than their fields.
type hashed interface{ tlaHash(w *walker) }

var (
	hashedType   = reflect.TypeFor[hashed]()
	timeType     = reflect.TypeFor[time.Time]()
	durationType = reflect.TypeFor[time.Duration]()
	contextType  = reflect.TypeFor[context.Context]()
	errorType    = reflect.TypeFor[error]()
	hashFns      = map[reflect.Type]hashFn{}
	pointers     = map[reflect.Type]bool{}
)

// ignored types never affect what the checked code does.
func ignoredType(t reflect.Type) bool {
	path := t.PkgPath()
	return path == "log/slog" || path == "log" || strings.HasPrefix(path, "github.com/prometheus/") ||
		path == "sync" && t.Name() == "Pool" || path == "github.com/jackc/pgx/v5/pgxpool"
}

func hasPointers(t reflect.Type) bool {
	if v, ok := pointers[t]; ok {
		return v
	}
	pointers[t] = true
	v := false
	switch t.Kind() {
	case reflect.Array:
		v = hasPointers(t.Elem())
	case reflect.Struct:
		for i := range t.NumField() {
			v = v || hasPointers(t.Field(i).Type)
		}
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		v = true
	}
	if t == timeType {
		v = false
	}
	pointers[t] = v
	return v
}

func hasherOf(t reflect.Type) hashFn {
	if f, ok := hashFns[t]; ok {
		return f
	}
	// A recursive type reaches itself through this indirection.
	hashFns[t] = func(w *walker, p unsafe.Pointer) { hashFns[t](w, p) }
	f := compileHasher(t)
	hashFns[t] = f
	return f
}

func compileHasher(t reflect.Type) hashFn {
	switch {
	case ignoredType(t):
		return func(*walker, unsafe.Pointer) {}
	case reflect.PointerTo(t).Implements(hashedType):
		return func(w *walker, p unsafe.Pointer) { reflect.NewAt(t, p).Interface().(hashed).tlaHash(w) }
	case t == timeType:
		return func(w *walker, p unsafe.Pointer) { w.add(uint64((*time.Time)(p).UnixNano())) }
	case t == contextType:
		return func(w *walker, p unsafe.Pointer) {
			c := *(*context.Context)(p)
			w.add(b2u(c != nil && c.Err() != nil))
		}
	}
	switch t.Kind() {
	case reflect.Bool, reflect.Int8, reflect.Uint8:
		return func(w *walker, p unsafe.Pointer) { w.add(uint64(*(*uint8)(p))) }
	case reflect.Int16, reflect.Uint16:
		return func(w *walker, p unsafe.Pointer) { w.add(uint64(*(*uint16)(p))) }
	case reflect.Int32, reflect.Uint32:
		return func(w *walker, p unsafe.Pointer) { w.add(uint64(*(*uint32)(p))) }
	case reflect.Int, reflect.Int64, reflect.Uint, reflect.Uint64:
		return func(w *walker, p unsafe.Pointer) { w.add(*(*uint64)(p)) }
	case reflect.Float32:
		return func(w *walker, p unsafe.Pointer) { w.add(floatBits(float64(*(*float32)(p)))) }
	case reflect.Float64:
		return func(w *walker, p unsafe.Pointer) { w.add(floatBits(*(*float64)(p))) }
	case reflect.Complex128:
		return func(w *walker, p unsafe.Pointer) {
			c := *(*complex128)(p)
			w.add(floatBits(real(c)))
			w.add(floatBits(imag(c)))
		}
	case reflect.String:
		return func(w *walker, p unsafe.Pointer) { w.add(hashString(*(*string)(p))) }
	case reflect.Slice:
		return sliceHasher(t)
	case reflect.Array:
		elem, size, n := hasherOf(t.Elem()), t.Elem().Size(), t.Len()
		return func(w *walker, p unsafe.Pointer) {
			for i := range n {
				elem(w, unsafe.Add(p, uintptr(i)*size))
			}
		}
	case reflect.Struct:
		return structHasher(t)
	case reflect.Pointer:
		return pointerHasher(t)
	case reflect.Map:
		return mapHasher(t)
	case reflect.Interface:
		return interfaceHasher(t)
	case reflect.Chan:
		return func(w *walker, p unsafe.Pointer) { hashChan(w, reflect.NewAt(t, p).Elem()) }
	}
	// Functions, uintptr and unsafe pointers: present or not is all that can
	// be compared across processes.
	return func(w *walker, p unsafe.Pointer) { w.add(b2u(!reflect.NewAt(t, p).Elem().IsZero())) }
}

func floatBits(f float64) uint64 {
	if f == 0 {
		return math.Float64bits(f) >> 63
	}
	if f != f {
		return k2
	}
	return math.Float64bits(f)
}

func b2u(b bool) uint64 {
	if b {
		return 1
	}
	return 2
}

func sliceHasher(t reflect.Type) hashFn {
	elem, size := hasherOf(t.Elem()), t.Elem().Size()
	if t.Elem().Kind() == reflect.Uint8 {
		return func(w *walker, p unsafe.Pointer) {
			b := *(*[]byte)(p)
			w.add(b2u(b == nil))
			w.add(hashString(unsafe.String(unsafe.SliceData(b), len(b))))
		}
	}
	return func(w *walker, p unsafe.Pointer) {
		h := (*struct {
			data unsafe.Pointer
			n, c int
		})(p)
		w.add(uint64(h.n)<<2 | b2u(h.data == nil))
		for i := range h.n {
			elem(w, unsafe.Add(h.data, uintptr(i)*size))
		}
	}
}

func structHasher(t reflect.Type) hashFn {
	type field struct {
		off uintptr
		fn  hashFn
	}
	var fields []field
	for i := range t.NumField() {
		if f := t.Field(i); f.Type.Size() > 0 && !ignoredType(f.Type) && f.Name != "_" {
			fields = append(fields, field{f.Offset, hasherOf(f.Type)})
		}
	}
	return func(w *walker, p unsafe.Pointer) {
		for i := range fields {
			fields[i].fn(w, unsafe.Add(p, fields[i].off))
		}
	}
}

func pointerHasher(t reflect.Type) hashFn {
	elem := hasherOf(t.Elem())
	if ignoredType(t.Elem()) {
		return func(*walker, unsafe.Pointer) {}
	}
	return func(w *walker, p unsafe.Pointer) {
		q := *(*unsafe.Pointer)(p)
		if q == nil {
			w.add(0)
			return
		}
		if id, ok := w.stop[q]; ok {
			w.add(id)
			return
		}
		if n, ok := w.seen[q]; ok {
			w.add(n<<8 | 3)
			return
		}
		w.seen[q] = uint64(len(w.seen))
		w.add(1)
		elem(w, q)
	}
}

func mapHasher(t reflect.Type) hashFn {
	key, val := hasherOf(t.Key()), hasherOf(t.Elem())
	ordered := hasPointers(t.Elem()) && t.Elem().Kind() != reflect.String
	return func(w *walker, p unsafe.Pointer) {
		m := reflect.NewAt(t, p).Elem()
		w.add(uint64(m.Len())<<2 | b2u(m.IsNil()))
		if m.Len() == 0 {
			return
		}
		k, v := reflect.New(t.Key()), reflect.New(t.Elem())
		it := m.MapRange()
		before := w.h
		if !ordered {
			var sum uint64
			for it.Next() {
				k.Elem().SetIterKey(it)
				v.Elem().SetIterValue(it)
				w.h = k1
				key(w, k.UnsafePointer())
				val(w, v.UnsafePointer())
				sum += w.h
			}
			w.h = mix(before, sum)
			return
		}
		// Values hold pointers, numbered in visiting order: visit by key.
		type entry struct {
			h uint64
			v reflect.Value
		}
		entries := make([]entry, 0, m.Len())
		for it.Next() {
			k.Elem().SetIterKey(it)
			w.h = k1
			key(w, k.UnsafePointer())
			e := entry{w.h, reflect.New(t.Elem())}
			e.v.Elem().SetIterValue(it)
			entries = append(entries, e)
		}
		slices.SortFunc(entries, func(a, b entry) int {
			if a.h < b.h {
				return -1
			}
			return int(b2u(a.h == b.h)) - 1
		})
		w.h = before
		for i := range entries {
			w.add(entries[i].h)
			val(w, entries[i].v.UnsafePointer())
		}
	}
}

func interfaceHasher(t reflect.Type) hashFn {
	return func(w *walker, p unsafe.Pointer) {
		v := reflect.NewAt(t, p).Elem()
		if v.IsNil() {
			w.add(0)
			return
		}
		v = v.Elem()
		dyn := v.Type()
		w.add(hashString(dyn.String()))
		if t.Implements(errorType) {
			// Errors compare by what they say; wrapped stacks do not matter.
			if err, ok := reflect.NewAt(t, p).Elem().Interface().(error); ok {
				w.add(hashString(err.Error()))
				return
			}
		}
		box := reflect.New(dyn)
		box.Elem().Set(v)
		hasherOf(dyn)(w, box.UnsafePointer())
	}
}

// hashChan hashes a channel's buffered values by taking each one out and
// putting it back; nothing else runs meanwhile.
func hashChan(w *walker, c reflect.Value) {
	if c.IsNil() {
		w.add(0)
		return
	}
	info := chanOf(c.UnsafePointer())
	if w.values {
		w.add(info.obj.hist)
	} else {
		info.obj.root = theSched.epoch
	}
	n := c.Len()
	w.addSync(uint64(n)<<2 | b2u(info.closed))
	if n == 0 || info.closed || c.Type().ChanDir() != reflect.BothDir {
		return
	}
	elem := hasherOf(c.Type().Elem())
	for range n {
		v, ok := c.TryRecv()
		if !ok {
			break
		}
		box := reflect.New(c.Type().Elem())
		box.Elem().Set(v)
		outer := w.h
		w.h = k1
		elem(w, box.UnsafePointer())
		held := w.h
		w.h = outer
		w.addSync(held)
		c.TrySend(v)
	}
}

// hashOf hashes one value on its own.
func hashOf[T any](w *walker, v *T) uint64 {
	w.reset()
	hasherOf(reflect.TypeFor[T]())(w, unsafe.Pointer(v))
	return w.h
}
