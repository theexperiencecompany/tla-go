package rt

import (
	"cmp"
	"iter"
	"reflect"
	"slices"
	"unsafe"
)

// running reports whether the caller is a goroutine under the scheduler. Rules
// and variable initialisers are not: for them every operation is immediate.
func running() bool { return theSched != nil && theSched.cur != nil && !theSched.rule }

func dying() bool { return running() && theSched.cur.killed }

func outside(op string) string {
	return "tla-go: " + op + " would block outside any goroutine the checker runs"
}

// Go starts fn as a goroutine the search schedules.
func Go(fn func()) {
	if !running() {
		panic("tla-go: go statement outside an action")
	}
	s, p := theSched, theSched.cur
	if p.killed {
		panic(killSignal{})
	}
	p.kids++
	label := mix3(p.label, uint64(p.kids), 11)
	hist := label
	if !s.replaying {
		hist = mix(p.hist, label)
	}
	s.spawn("", p.kids, label, -1, p, hist, fn)
}

// Yield is a point where any other goroutine may run.
func Yield(what string, args ...any) {
	if running() && theSched.cur.atomic == 0 {
		theSched.parkHere(parking{what: what, args: args, exclusive: theSched.cur.afterLock()})
	}
}

// afterLock reports, once, that the goroutine has just taken a lock.
func (g *gor) afterLock() bool {
	v := g.locked && !theSched.m.TryLocks
	g.locked = false
	return v
}

// Call runs one operation of a stand-in: other goroutines may run before it,
// it takes effect in one step, and the search may make it fail.
func Call[T any](what string, args []any, read, reliable bool, fn func() (T, error)) (T, error) {
	if !running() || theSched.cur.atomic > 0 {
		return fn()
	}
	s, g := theSched, theSched.cur
	var zero T
	switch s.parkHere(parking{what: what, args: args, read: read, faulty: !reliable, exclusive: g.afterLock()}) {
	case 1:
		s.saw(g, 1)
		return zero, ErrUnavailable
	case 2:
		s.inCall(func() { _, _ = fn() })
		s.saw(g, 2)
		return zero, ErrTimeout
	}
	var v T
	var err error
	s.inCall(func() { v, err = fn() })
	if !s.replaying {
		s.saw(g, hashOf(&s.w, &v))
		if err != nil {
			s.saw(g, hashString(err.Error()))
		}
	}
	return v, err
}

// inCall runs a stand-in's body as one step: only Choose hands over control,
// and only to come back here.
func (s *sched) inCall(fn func()) {
	g := s.cur
	g.atomic++
	defer func() { g.atomic-- }()
	fn()
}

func (s *sched) saw(g *gor, h uint64) {
	if !s.replaying {
		g.hist = mix(g.hist, h)
	}
}

// Choose returns one of the options; the search tries each.
func Choose[T any](what string, options []T) T {
	if !running() || len(options) == 1 {
		return options[0]
	}
	i := theSched.parkHere(parking{
		what: what, exclusive: true, variants: func() int { return len(options) },
		options: func(i int) string { return show(reflect.ValueOf(&options[i]).Elem(), 0) },
	})
	theSched.saw(theSched.cur, uint64(i)+1)
	return options[i]
}

// Maybe reports whether something from outside happened: the search tries
// both. Yes counts as an interruption, and a Recoverable rule may not rely on
// it.
func Maybe(what string, args []any) bool {
	if !running() {
		return false
	}
	i := theSched.parkHere(parking{
		what: what, args: args, exclusive: true, maybe: true, variants: func() int { return 2 },
		options: func(i int) string { return [2]string{"no", "yes"}[i] },
	})
	theSched.saw(theSched.cur, uint64(i)+1)
	return i == 1
}

// Sync is the history a synchronisation object carries between goroutines. A
// goroutine that takes a lock learns what the previous holder did. An object
// inside the state is compared by content instead, so its history is dropped.
type Sync struct {
	epoch uint64
	hist  uint64
	// root is the run in which the object was last found inside the state.
	root uint64
}

// fresh reports whether the object was last used in another run.
func (o *Sync) fresh() bool {
	if theSched == nil || o.epoch == theSched.epoch {
		return false
	}
	o.epoch, o.hist = theSched.epoch, 0
	theSched.register(&o.hist, nil)
	return true
}

// found notes where the hashing met the object.
func (o *Sync) found(w *walker) {
	if w.values {
		w.add(o.hist)
	} else {
		o.root = theSched.epoch
	}
}

// learn passes the object's history to the running goroutine and back.
func (o *Sync) learn() {
	s := theSched
	if s.cur == nil {
		return
	}
	o.fresh()
	if s.replaying || o.root == s.epoch {
		return
	}
	s.cur.hist = mix(s.cur.hist, o.hist)
	o.hist = s.cur.hist
}

// Lock is a mutual exclusion lock with readers.
type Lock struct {
	obj     Sync
	writer  bool
	readers int
}

func (l *Lock) tlaHash(w *walker) {
	l.obj.found(w)
	if l.obj.epoch != theSched.epoch {
		w.addSync(b2u(false))
		return
	}
	w.addSync(uint64(l.readers)<<2 | b2u(l.writer))
}

func (l *Lock) touch() {
	if l.obj.fresh() {
		l.writer, l.readers = false, 0
	}
}

func (l *Lock) free(write bool) bool { return !l.writer && (!write || l.readers == 0) }

// Acquire blocks until the lock is free.
func (l *Lock) Acquire(write bool) {
	l.touch()
	if running() && theSched.cur.atomic == 0 {
		theSched.cur.locked = false
		theSched.parkHere(parking{what: "takes a lock", ready: func() bool { return l.free(write) }})
	} else if !l.free(write) {
		panic(outside("a lock"))
	}
	l.take(write)
}

func (l *Lock) take(write bool) {
	if write {
		l.writer = true
	} else {
		l.readers++
	}
	if running() {
		theSched.cur.locked = true
		l.obj.learn()
	}
}

// Try takes the lock only if it is free now.
func (l *Lock) Try(write bool) bool {
	l.touch()
	Yield("tries a lock")
	if !l.free(write) {
		if running() {
			l.obj.learn()
		}
		return false
	}
	l.take(write)
	return true
}

// Release frees the lock.
func (l *Lock) Release(write bool) {
	if dying() {
		return
	}
	l.touch()
	if write && !l.writer || !write && l.readers == 0 {
		panic("sync: unlock of unlocked mutex")
	}
	if running() {
		l.obj.learn()
	}
	if running() {
		theSched.cur.locked = false
	}
	if write {
		l.writer = false
	} else {
		l.readers--
	}
}

// Counter is what a wait group waits on.
type Counter struct {
	obj Sync
	n   int
}

func (c *Counter) tlaHash(w *walker) {
	c.obj.found(w)
	if c.obj.epoch != theSched.epoch {
		w.addSync(0)
		return
	}
	w.addSync(uint64(c.n))
}

func (c *Counter) touch() {
	if c.obj.fresh() {
		c.n = 0
	}
}

func (c *Counter) Add(n int) {
	if dying() {
		return
	}
	c.touch()
	c.n += n
	if c.n < 0 {
		panic("sync: negative WaitGroup counter")
	}
	if running() {
		c.obj.learn()
	}
}

func (c *Counter) Wait() {
	c.touch()
	if running() {
		theSched.cur.locked = false
		theSched.parkHere(parking{what: "waits for a WaitGroup", ready: func() bool { return c.n == 0 }})
		c.obj.learn()
	} else if c.n != 0 {
		panic(outside("WaitGroup.Wait"))
	}
}

// Atomic is a point where another goroutine may run before an atomic
// operation on the value at p.
func Atomic(p unsafe.Pointer) {
	Yield("atomic operation")
}

// Saw records a value an atomic operation read or left behind.
func Saw[T any](v T) {
	if running() && !theSched.replaying {
		theSched.saw(theSched.cur, hashOf(&theSched.w, &v))
	}
}

type waiter struct {
	g   *gor
	val reflect.Value // what a sender offers
	sel *selection
	i   int
}

// served marks a waiting goroutine's operation done by the other side, which
// took its value or gave it v. Which of several waiters was served is
// part of the state before the waiter itself runs again.
func (w *waiter) served(v reflect.Value) {
	w.sel.done, w.sel.chosen = true, w.i
	s := theSched
	if s.replaying {
		return
	}
	h := uint64(w.i) + 1
	if v.IsValid() {
		h = mix(h, s.hashValue(v))
	}
	s.saw(w.g, h)
}

// hashValue hashes a value reflection holds.
func (s *sched) hashValue(v reflect.Value) uint64 {
	box := reflect.New(v.Type())
	box.Elem().Set(v)
	s.w.reset()
	hasherOf(v.Type())(&s.w, box.UnsafePointer())
	return s.w.h
}

type chanInfo struct {
	obj    Sync
	closed bool
	send   []waiter
	recv   []waiter
}

func chanOf(p unsafe.Pointer) *chanInfo {
	c, ok := theSched.chans[p]
	if !ok {
		c = &chanInfo{}
		theSched.chans[p] = c
	}
	return c
}

func (c *chanInfo) learn(v reflect.Value) {
	s := theSched
	c.obj.learn()
	if s.cur != nil && !s.replaying && c.obj.root == s.epoch && v.IsValid() {
		s.saw(s.cur, s.hashValue(v))
	}
}

// selection is one goroutine waiting on one or more channel operations.
type selection struct {
	cases []Case
	// done is set when the other side completed case chosen.
	done   bool
	chosen int
}

// Case is one channel operation of a select.
type Case interface {
	ch() reflect.Value
	sends() bool
	value() reflect.Value
	deliver(v reflect.Value, ok bool)
	// got is the value received.
	got() reflect.Value
}

// RecvCase receives from C.
type RecvCase[T any] struct {
	c  <-chan T
	v  T
	ok bool
}

func CaseRecv[T any](c <-chan T) *RecvCase[T] { return &RecvCase[T]{c: c} }

func (r *RecvCase[T]) ch() reflect.Value    { return reflect.ValueOf(r.c) }
func (r *RecvCase[T]) sends() bool          { return false }
func (r *RecvCase[T]) value() reflect.Value { return reflect.Value{} }
func (r *RecvCase[T]) got() reflect.Value   { return reflect.ValueOf(&r.v).Elem() }
func (r *RecvCase[T]) Got() T               { return r.v }
func (r *RecvCase[T]) Got2() (T, bool)      { return r.v, r.ok }
func (r *RecvCase[T]) deliver(v reflect.Value, ok bool) {
	r.ok = ok
	if ok {
		reflect.ValueOf(&r.v).Elem().Set(v)
	}
}

// SendCase sends V to C.
type SendCase[T any] struct {
	c chan<- T
	v T
}

func CaseSend[T any](c chan<- T) func(T) *SendCase[T] {
	return func(v T) *SendCase[T] { return &SendCase[T]{c, v} }
}

func (s *SendCase[T]) ch() reflect.Value           { return reflect.ValueOf(s.c) }
func (s *SendCase[T]) sends() bool                 { return true }
func (s *SendCase[T]) value() reflect.Value        { return reflect.ValueOf(&s.v).Elem() }
func (s *SendCase[T]) deliver(reflect.Value, bool) {}
func (s *SendCase[T]) got() reflect.Value          { return reflect.Value{} }

// move is one way a select can go on: case i, and on an unbuffered channel the
// goroutine on the other end. i is -1 for the default case.
type move struct {
	i    int
	with *waiter
}

// moves lists every way to go on now. A goroutine that waits is only about to
// use the channel, so any of several may be the one that gets there first, and
// a select with a default may still find none of them there.
func (sel *selection) moves(hasDefault bool) []move {
	var out []move
	sure := false
	for i, c := range sel.cases {
		ch := c.ch()
		if ch.IsNil() {
			continue
		}
		info := chanOf(ch.UnsafePointer())
		others := info.send
		now := ch.Len() > 0
		if c.sends() {
			others, now = info.recv, ch.Len() < ch.Cap()
		}
		// A channel closed by code that is not instrumented, such as a
		// context's Done, is seen by trying it.
		if !info.closed && !now && !c.sends() && closedNow(ch) {
			info.closed = true
		}
		if now || info.closed {
			out, sure = append(out, move{i: i}), true
			continue
		}
		if ch.Cap() > 0 {
			continue
		}
		for k := range others {
			if w := others[k]; w.sel != sel && !w.sel.done && !w.g.killed && !w.g.done {
				out = append(out, move{i, &w})
			}
		}
	}
	if hasDefault && !sure {
		out = append(out, move{i: -1})
	}
	return out
}

// closedNow distinguishes an empty open channel from a closed one.
func closedNow(ch reflect.Value) bool {
	v, ok := ch.TryRecv()
	return !ok && v.IsValid()
}

// complete performs a move.
func (sel *selection) complete(m move) {
	c := sel.cases[m.i]
	ch := c.ch()
	info := chanOf(ch.UnsafePointer())
	switch {
	case c.sends() && info.closed:
		panic("send on closed channel")
	case c.sends():
		if m.with != nil {
			m.with.sel.cases[m.with.i].deliver(c.value(), true)
			m.with.served(c.value())
		} else {
			ch.TrySend(c.value())
		}
		info.learn(c.value())
	case m.with != nil:
		c.deliver(m.with.val, true)
		m.with.served(reflect.Value{})
		info.learn(m.with.val)
	case ch.Len() > 0:
		v, ok := ch.TryRecv()
		c.deliver(v, ok)
		info.learn(v)
	default:
		c.deliver(reflect.Value{}, false)
		info.learn(reflect.Value{})
	}
}

// Select performs one of the cases, or none (-1) when it may not block.
func Select(hasDefault bool, cases ...Case) int {
	sel := &selection{cases: cases}
	if !running() {
		moves := sel.moves(hasDefault)
		if len(moves) == 0 {
			panic(outside("a channel operation"))
		}
		if moves[0].i >= 0 {
			sel.complete(moves[0])
		}
		return moves[0].i
	}
	s, g := theSched, theSched.cur
	if g.killed {
		panic(killSignal{})
	}
	g.locked = false
	if !hasDefault {
		sel.enlist(g)
		defer sel.leave()
	}
	pick := s.parkHere(parking{
		what:  selectName(cases, hasDefault),
		ready: func() bool { return sel.done || len(sel.moves(hasDefault)) > 0 },
		variants: func() int {
			if sel.done {
				return 1
			}
			return len(sel.moves(hasDefault))
		},
	})
	if sel.done {
		c := sel.cases[sel.chosen]
		chanOf(c.ch().UnsafePointer()).learn(c.got())
		s.saw(g, uint64(sel.chosen))
		return sel.chosen
	}
	m := sel.moves(hasDefault)[pick]
	s.saw(g, uint64(m.i+1))
	if m.i >= 0 {
		sel.complete(m)
	}
	return m.i
}

func (sel *selection) enlist(g *gor) {
	for i, c := range sel.cases {
		if c.ch().IsNil() {
			continue
		}
		info := chanOf(c.ch().UnsafePointer())
		w := waiter{g: g, val: c.value(), sel: sel, i: i}
		if c.sends() {
			info.send = append(info.send, w)
		} else {
			info.recv = append(info.recv, w)
		}
	}
}

func (sel *selection) leave() {
	for _, c := range sel.cases {
		if c.ch().IsNil() {
			continue
		}
		info := chanOf(c.ch().UnsafePointer())
		mine := func(w waiter) bool { return w.sel == sel }
		info.send = slices.DeleteFunc(info.send, mine)
		info.recv = slices.DeleteFunc(info.recv, mine)
	}
}

func selectName(cases []Case, hasDefault bool) string {
	switch {
	case len(cases) != 1 || hasDefault:
		return "select"
	case cases[0].sends():
		return "sends on a channel"
	}
	return "receives from a channel"
}

func Recv[T any](c <-chan T) T {
	r := CaseRecv(c)
	Select(false, r)
	return r.v
}

func Recv2[T any](c <-chan T) (T, bool) {
	r := CaseRecv(c)
	Select(false, r)
	return r.v, r.ok
}

// Send returns the function that sends, so the value converts to the
// channel's element type as it does in a send statement.
func Send[T any](c chan<- T) func(T) {
	return func(v T) { Select(false, CaseSend(c)(v)) }
}

func Close[T any](c chan<- T) {
	if dying() {
		return
	}
	info := chanOf(reflect.ValueOf(c).UnsafePointer())
	close(c)
	info.closed = true
	info.learn(reflect.Value{})
}

// RangeChan is `for v := range c`.
func RangeChan[T any](c <-chan T) iter.Seq[T] {
	return func(yield func(T) bool) {
		for {
			v, ok := Recv2(c)
			if !ok || !yield(v) {
				return
			}
		}
	}
}

// RangeMap is `for k, v := range m` in one fixed order, so a run can be
// repeated. Go's own order is random; code that depends on it is not explored.
func RangeMap[M ~map[K]V, K comparable, V any](m M) iter.Seq2[K, V] {
	return func(yield func(K, V) bool) {
		keys := make([]K, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		switch ks := any(keys).(type) {
		case []string:
			slices.Sort(ks)
		case []int:
			slices.Sort(ks)
		case []int64:
			slices.Sort(ks)
		default:
			slices.SortFunc(keys, compareKeys[K])
		}
		for _, k := range keys {
			if v, ok := m[k]; ok && !yield(k, v) {
				return
			}
		}
	}
}

func compareKeys[K comparable](a, b K) int {
	w := &walker{seen: map[unsafe.Pointer]uint64{}}
	return cmp.Compare(hashOf(w, &a), hashOf(w, &b))
}

// Frame marks a call of an instrumented function. What the function sees while
// it runs is forgotten when it returns, except through what it returns and
// what it can reach from its arguments: nothing else of it can still influence
// the caller. State variables it changed are compared on their own.
//
// args holds pointers to the parameters, and the returned function takes
// pointers to the results.
func Frame(args ...any) func(results ...any) {
	if !running() {
		return func(...any) {}
	}
	g := theSched.cur
	g.frames = append(g.frames, g.hist)
	return func(results ...any) {
		if g.killed {
			return
		}
		s := theSched
		before := g.frames[len(g.frames)-1]
		g.frames = g.frames[:len(g.frames)-1]
		if s.replaying {
			return
		}
		if g.hist == before {
			return
		}
		s.w.reset()
		s.w.values = true
		for _, set := range [2][]any{results, args} {
			for _, p := range set {
				v := reflect.ValueOf(p)
				hasherOf(v.Type().Elem())(&s.w, v.UnsafePointer())
			}
		}
		s.w.values = false
		g.hist = mix3(before, s.w.h, 17)
	}
}

// Env notes the contents of a stand-in where a model uses it directly instead
// of through a Call, and returns the variable.
func Env[T any](p *T) *T {
	// Within one step nothing else runs, so what the variable holds later in it
	// follows from what it held at first.
	if s := theSched; running() && !s.replaying && !slices.Contains(s.cur.noted, unsafe.Pointer(p)) {
		s.cur.noted = append(s.cur.noted, unsafe.Pointer(p))
		s.w.reset()
		stop := s.w.stop
		s.w.stop = nil
		hasherOf(reflect.TypeFor[T]())(&s.w, unsafe.Pointer(p))
		s.w.stop = stop
		s.saw(s.cur, mix(s.w.h, s.w.sync))
	}
	return p
}

// Read notes the value of a plain state variable where code reads it.
func Read[T any](p *T) T {
	if running() && !theSched.replaying {
		theSched.saw(theSched.cur, hashOf(&theSched.w, p))
	}
	return *p
}
