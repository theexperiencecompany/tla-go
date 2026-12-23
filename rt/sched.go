// Package rt runs a model's goroutines one at a time in an order the search
// chooses. Instrumented code and the shim packages call it; models use the
// tla package.
package rt

import (
	"errors"
	"fmt"
	"iter"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"
	"unsafe"
)

// Model is what the generated code hands the checker.
type Model struct {
	Name    string
	Vars    []Var
	Actions []Action
	Rules   []Rule
	// TryLocks is set when the code under check uses TryLock, which can see a
	// lock that is held and not yet used.
	TryLocks bool
	// Reset gives every state variable its declared initial value.
	Reset func()
	// Init, when set, finishes the initial state and may call Choose.
	Init func()
}

// Var is one state variable. Env marks one the code under check reaches only
// inside a Call, such as a stand-in database.
type Var struct {
	Name string
	Ptr  any
	Env  bool
	// Plain marks a variable without pointers whose every read in the code
	// goes through Read, so a goroutine knows only what it read of it.
	Plain bool
	// Clone copies the variable's value, for one whose type has a Clone method;
	// Set puts such a copy back.
	Clone func() any
	Set   func(any)
}

// Action is one function the checker may start, once per argument choice.
type Action struct {
	Name string
	Args []string
	Run  []func()
	// Calls limits how often it may start; 0 is unlimited.
	Calls int
	// Crash kills every running goroutine before the body runs.
	Crash bool
	// Single never overlaps another call of the same action.
	Single bool
	// External actions happen to the system; a Recoverable rule may not
	// count on them.
	External bool
}

// Rule is a function that must return true.
type Rule struct {
	Name  string
	Check func() bool
	// Recoverable rules need not hold now, but from every state the system
	// must be able to reach a state where they do.
	Recoverable bool
	// AtRest rules are checked only while no goroutine is running.
	AtRest bool
}

// Errors a failing Call returns.
var (
	// ErrUnavailable: the call failed and had no effect.
	ErrUnavailable = errors.New("injected: unavailable, the call did nothing")
	// ErrTimeout: the call took effect but its answer was lost.
	ErrTimeout = errors.New("injected: timeout, the call took effect")
)

type choice uint64

const (
	kindStart = 1
	kindRun   = 2
	kindClock = 3
	idMask    = 1<<52 - 1
)

func newChoice(kind, variant int, id uint64) choice {
	return choice(uint64(kind)<<60 | uint64(variant&0xff)<<52 | id&idMask)
}

func (c choice) kind() int    { return int(c >> 60) }
func (c choice) variant() int { return int(c >> 52 & 0xff) }
func (c choice) id() uint64   { return uint64(c) & idMask }

type parking struct {
	what string
	args []any
	// ready is nil when the goroutine can always go on.
	ready func() bool
	// variants counts the ways to go on; nil means one.
	variants func() int
	// faulty marks a Call: variant 1 fails before it, 2 after it.
	faulty bool
	read   bool
	// options describes each variant of a Choose.
	options func(int) string
	// maybe marks a Maybe: variant 1 is something from outside happening.
	maybe bool
	// exclusive: nothing else may run before this goroutine goes on.
	exclusive bool
	// inside: the goroutine is in the middle of a Call, so the stand-ins may
	// be half changed and no rule is checked.
	inside bool
}

type gor struct {
	// name is the action and its arguments, for the goroutine it started; n
	// tells apart calls running at once, or the children of one goroutine.
	name   string
	n      int
	id     uint64
	label  uint64
	action int // index of the action that started it, -1 for a child
	hist   uint64
	folded uint64
	kids   int
	parent *gor
	park   parking
	pick   int
	fn     func()
	co     *coroutine // nil until it first runs
	killed bool
	done   bool
	// atomic counts the Calls the goroutine is inside of.
	atomic int
	// locked is set between taking a lock and the next operation. Whatever
	// another goroutine does in between it could have done before the lock was
	// taken, so that operation needs no other order.
	locked bool
	// frames holds hist as it was when each function now running was called.
	frames []uint64
	// noted holds the stand-ins the model read directly in this step.
	noted []unsafe.Pointer
}

type killSignal struct{}

type limits struct {
	tasks, faults, clock int
	// deadlock reports goroutines that wait forever.
	deadlock bool
}

type sched struct {
	m      *Model
	lim    limits
	gs     []*gor
	idle   []*coroutine
	cur    *gor
	last   *gor
	epoch  uint64
	calls  []int
	faults int
	ticks  int
	now    int64
	timers []*Timer
	inited bool
	rule   bool

	// replaying skips all hashing: the item being replayed carries the
	// histories its run had.
	replaying bool
	regs      []register
	// proc is the memory of the code under check, env the stand-ins, plain
	// the variables read through Read.
	proc, env, plain uint64
	// sync is which locks of the process are held and what channels hold.
	sync   uint64
	w      walker
	vars   []hashFn
	varPtr []unsafe.Pointer
	varVal []reflect.Value
	// copies: every variable can be copied, so a state at rest can be too.
	copies bool
	// names and labels identify each action and argument choice.
	names  [][]string
	labels [][]uint64
	chans  map[unsafe.Pointer]*chanInfo

	crash *Failure
}

// Failure is a goroutine that panicked.
type Failure struct {
	What  string
	Stack string
}

// theSched is the only scheduler of the process: one goroutine runs at a time.
var theSched *sched

func newSched(m *Model, lim limits) *sched {
	s := &sched{m: m, lim: lim, chans: map[unsafe.Pointer]*chanInfo{}}
	s.w = walker{seen: map[unsafe.Pointer]uint64{}, stop: map[unsafe.Pointer]uint64{}}
	for _, v := range m.Vars {
		s.vars = append(s.vars, hasherOf(reflect.TypeOf(v.Ptr).Elem()))
		s.varPtr = append(s.varPtr, reflect.ValueOf(v.Ptr).UnsafePointer())
		s.varVal = append(s.varVal, reflect.ValueOf(v.Ptr).Elem())
	}
	for i := range m.Actions {
		a := &m.Actions[i]
		names, labels := make([]string, len(a.Args)), make([]uint64, len(a.Args))
		for j, args := range a.Args {
			names[j] = a.Name + "(" + args + ")"
			labels[j] = mix(hashString(names[j]), 7)
		}
		s.names, s.labels = append(s.names, names), append(s.labels, labels)
	}
	s.copies = !slices.ContainsFunc(m.Vars, func(v Var) bool { return !v.Plain && v.Clone == nil })
	theSched = s
	return s
}

// rest is a state in which no goroutine runs and every variable is plain
// data or can copy itself: copying it back replaces repeating the run that led to it.
type rest struct {
	vals          []reflect.Value
	clones        []any
	calls         []int
	faults, ticks int
	now           int64
}

// saveRest copies the state, or returns nil when that would miss something.
func (s *sched) saveRest() *rest {
	if !s.copies || len(s.gs) > 0 || len(s.timers) > 0 || !s.inited {
		return nil
	}
	r := &rest{vals: make([]reflect.Value, len(s.varPtr)), calls: slices.Clone(s.calls), faults: s.faults, ticks: s.ticks, now: s.now}
	r.clones = make([]any, len(r.vals))
	for i := range r.vals {
		if c := s.m.Vars[i].Clone; c != nil {
			r.clones[i] = c()
			continue
		}
		r.vals[i] = reflect.New(s.varVal[i].Type()).Elem()
		r.vals[i].Set(s.varVal[i])
	}
	return r
}

func (s *sched) loadRest(r *rest) {
	s.clear()
	for i, v := range r.vals {
		if set := s.m.Vars[i].Set; set != nil {
			set(r.clones[i])
			continue
		}
		s.varVal[i].Set(v)
	}
	copy(s.calls, r.calls)
	s.faults, s.ticks, s.now = r.faults, r.ticks, r.now
	s.inited = true
}

// start of the virtual clock.
var clockStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// reset starts a new run.
func (s *sched) reset() {
	s.clear()
	s.m.Reset()
}

func (s *sched) clear() {
	s.killAll()
	s.epoch++
	s.gs, s.cur, s.last = s.gs[:0], nil, nil
	clear(s.chans)
	s.calls = append(s.calls[:0], make([]int, len(s.m.Actions))...)
	s.faults, s.ticks, s.now = 0, 0, 0
	s.timers, s.regs = s.timers[:0], s.regs[:0]
	s.crash = nil
	s.inited = s.m.Init == nil
}

func (s *sched) killAll() {
	for _, g := range s.gs {
		g.killed = true
	}
	for _, g := range s.gs {
		s.kill(g)
	}
	s.gs, s.cur, s.last = s.gs[:0], nil, nil
	s.timers = s.timers[:0]
}

// register is a history a replay has to put back. One owned by a goroutine
// is not needed once that goroutine is done.
type register struct {
	p     *uint64
	owner *gor
}

func (s *sched) register(p *uint64, owner *gor) { s.regs = append(s.regs, register{p, owner}) }

// histories copies every history that still matters, in creation order.
func (s *sched) histories() []uint64 {
	out := make([]uint64, 0, len(s.regs))
	for _, r := range s.regs {
		if r.owner == nil || !r.owner.done {
			out = append(out, *r.p)
		}
	}
	for _, g := range s.gs {
		out = append(out, g.frames...)
	}
	return out
}

// restore puts histories back and reports whether the run had as many.
func (s *sched) restore(hs []uint64) bool {
	n := 0
	put := func(p *uint64) {
		if n < len(hs) {
			*p = hs[n]
		}
		n++
	}
	for _, r := range s.regs {
		if r.owner == nil || !r.owner.done {
			put(r.p)
		}
	}
	for _, g := range s.gs {
		for i := range g.frames {
			put(&g.frames[i])
		}
	}
	return n == len(hs)
}

func (s *sched) spawn(name string, n int, label uint64, action int, parent *gor, hist uint64, fn func()) *gor {
	id := mix3(label, uint64(n), 3)
	if parent != nil {
		id = mix3(parent.id, uint64(n), 5)
	}
	g := &gor{name: name, n: n, id: id & idMask, label: label, action: action, parent: parent, hist: hist}
	s.register(&g.hist, g)
	s.register(&g.folded, g)
	g.park.what = "starts"
	g.fn = fn
	s.gs = append(s.gs, g)
	return g
}

// coroutine is a real goroutine that runs one scheduled goroutine after
// another, so its stack grows once and not in every run.
type coroutine struct {
	g     *gor
	next  func() (struct{}, bool)
	yield func(struct{}) bool
}

func newCoroutine() *coroutine {
	c := &coroutine{}
	c.next, _ = iter.Pull(func(yield func(struct{}) bool) {
		c.yield = yield
		for {
			c.run()
			theSched.idle = append(theSched.idle, c)
			yield(struct{}{})
		}
	})
	return c
}

func (c *coroutine) run() {
	g := c.g
	defer func() {
		g.done = true
		r := recover()
		if _, killed := r.(killSignal); r == nil || killed || g.killed {
			return
		}
		theSched.crash = &Failure{What: fmt.Sprint(r), Stack: panicSite(string(debug.Stack()))}
	}()
	g.fn()
}

// proceed switches to g until it parks or ends.
func (s *sched) proceed(g *gor) {
	if g.co == nil {
		if n := len(s.idle); n > 0 {
			g.co, s.idle = s.idle[n-1], s.idle[:n-1]
		} else {
			g.co = newCoroutine()
		}
		g.co.g = g
	}
	g.co.next()
}

// kill unwinds g. Its deferred calls run, but nothing they do to locks,
// channels or stand-ins has an effect.
func (s *sched) kill(g *gor) {
	g.killed = true
	if g.co != nil && !g.done {
		s.cur = g
		s.proceed(g)
		s.cur = nil
	}
	g.done = true
}

// panicSite keeps the frames of the panicking code from a stack dump.
func panicSite(stack string) string {
	lines := strings.Split(stack, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "panic(") {
			lines = lines[min(i+2, len(lines)):]
			break
		}
	}
	var out []string
	for i := 0; i+1 < len(lines) && len(out) < 12; i += 2 {
		if strings.Contains(lines[i], "tla-go/rt.") || strings.Contains(lines[i], "iter.Pull") {
			break
		}
		at, _, _ := strings.Cut(strings.TrimSpace(lines[i+1]), " +0x")
		out = append(out, at)
	}
	return strings.Join(out, "\n")
}

// parkHere hands control back to the search until it picks this goroutine.
func (s *sched) parkHere(p parking) int {
	g := s.cur
	if g.killed {
		panic(killSignal{})
	}
	p.exclusive = p.exclusive || g.atomic > 0
	p.inside = g.atomic > 0
	g.park = p
	g.co.yield(struct{}{})
	if g.killed {
		panic(killSignal{})
	}
	return g.pick
}

// resume runs g until it parks again or ends.
func (s *sched) resume(g *gor, variant int) {
	if !s.replaying {
		// What g sees of shared memory is what it holds right now. What the
		// variant means is noted by the operation itself.
		g.hist = mix(g.hist, s.proc)
	}
	g.pick, g.noted = variant, g.noted[:0]
	s.cur, s.last = g, g
	s.proceed(g)
	s.cur = nil
	if !g.done {
		return
	}
	s.gs = slices.DeleteFunc(s.gs, func(o *gor) bool { return o == g })
	if p := g.parent; p != nil && !p.done && !s.replaying {
		p.folded += mix(g.label, g.hist)
	}
}

type option struct {
	c choice
	// cost counts what makes a run unusual: an interruption or a failure.
	cost int
}

func (s *sched) ready(g *gor) bool { return g.park.ready == nil || g.park.ready() }

// options lists every way to go on from here, the most ordinary one first.
func (s *sched) options(out []option) []option {
	out = out[:0]
	if s.crash != nil {
		return out
	}
	if !s.inited {
		if len(s.gs) > 0 {
			return s.runs(out, s.gs[0], 0)
		}
		return append(out, option{c: newChoice(kindStart, 0, idMask)})
	}
	if s.last != nil && !s.last.done && s.last.park.exclusive && s.ready(s.last) {
		return s.runs(out, s.last, 0)
	}
	lastReady := s.last != nil && !s.last.done && s.ready(s.last)
	if lastReady {
		out = s.runs(out, s.last, 0)
	}
	anyReady := lastReady
	for _, g := range s.gs {
		if g != s.last && s.ready(g) {
			anyReady = true
			out = s.runs(out, g, b2i(lastReady))
		}
	}
	tasks := 0
	for _, g := range s.gs {
		if g.action >= 0 {
			tasks++
		}
	}
	for i := range s.m.Actions {
		a := &s.m.Actions[i]
		if a.Calls > 0 && s.calls[i] >= a.Calls || !a.Crash && tasks >= s.lim.tasks ||
			a.Single && slices.ContainsFunc(s.gs, func(g *gor) bool { return g.action == i }) {
			continue
		}
		for j := range a.Run {
			out = append(out, option{c: newChoice(kindStart, 0, uint64(i)<<24|uint64(j)), cost: b2i(anyReady)})
		}
	}
	if s.nextTimer() != nil && s.ticks < s.lim.clock {
		out = append(out, option{c: newChoice(kindClock, 0, 0), cost: b2i(anyReady)})
	}
	return out
}

func (s *sched) runs(out []option, g *gor, cost int) []option {
	n := 1
	if g.park.variants != nil {
		n = g.park.variants()
	}
	for v := range n {
		out = append(out, option{c: newChoice(kindRun, v, g.id), cost: cost + b2i(g.park.maybe && v > 0)})
	}
	if g.park.faulty && s.faults < s.lim.faults {
		out = append(out, option{c: newChoice(kindRun, 1, g.id), cost: cost + 1})
		if !g.park.read {
			out = append(out, option{c: newChoice(kindRun, 2, g.id), cost: cost + 1})
		}
	}
	return out
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *sched) find(id uint64) *gor {
	for _, g := range s.gs {
		if g.id == id {
			return g
		}
	}
	return nil
}

// allowed reports whether c is one of the options right now.
func (s *sched) allowed(c choice, scratch []option) bool {
	return slices.ContainsFunc(s.options(scratch), func(o option) bool { return o.c == c })
}

// exec takes one step.
func (s *sched) exec(c choice) {
	switch c.kind() {
	case kindRun:
		g := s.find(c.id())
		if g.park.faulty && c.variant() > 0 {
			s.faults++
		}
		s.resume(g, c.variant())
	case kindClock:
		t := s.nextTimer()
		s.now = max(s.now, t.at)
		s.ticks++
		s.last = nil
		s.fire()
	case kindStart:
		if c.id() == idMask {
			s.resume(s.spawn("Init()", 1, 1, -1, nil, 1, func() {
				s.m.Init()
				s.inited = true
			}), 0)
			return
		}
		s.start(int(c.id()>>24), int(c.id()&0xffffff))
	}
}

func (s *sched) start(i, j int) {
	a := &s.m.Actions[i]
	if a.Crash {
		s.killAll()
	}
	name, label := s.names[i][j], s.labels[i][j]
	before := mix3(s.proc, s.env, s.plain)
	s.calls[i]++
	g := s.spawn(name, s.slot(label), label, i, nil, label, a.Run[j])
	s.resume(g, 0)
	if g.done && a.Calls > 0 && !a.Crash && !s.replaying && s.crash == nil {
		// A call that changed nothing was not allowed: it is not a step.
		s.hashVars()
		if mix3(s.proc, s.env, s.plain) == before {
			s.calls[i]--
		}
	}
}

// slot numbers calls of one action that run at the same time, from 1.
func (s *sched) slot(label uint64) int {
	for n := 1; ; n++ {
		if !slices.ContainsFunc(s.gs, func(g *gor) bool { return g.label == label && g.n == n }) {
			return n
		}
	}
}

func (s *sched) hashVars() {
	clear(s.w.stop)
	for i, v := range s.m.Vars {
		if v.Env {
			s.stopAt(i)
		}
	}
	stop := s.w.stop
	s.w.stop = nil
	s.env = mix(s.hashSome(func(v *Var) bool { return v.Env }), s.w.sync)
	s.w.stop = stop
	s.proc = s.hashSome(func(v *Var) bool { return !v.Env && !v.Plain })
	s.sync = s.w.sync
	s.plain = s.hashSome(func(v *Var) bool { return v.Plain })
}

func (s *sched) hashSome(which func(*Var) bool) uint64 {
	s.w.reset()
	for i := range s.m.Vars {
		if which(&s.m.Vars[i]) {
			s.vars[i](&s.w, s.varPtr[i])
		}
	}
	return s.w.h
}

// stopAt keeps the process part of the state from descending into env
// variable i, whether a variable holds the object or points at it.
func (s *sched) stopAt(i int) {
	id := uint64(i)<<8 | 5
	s.w.stop[s.varPtr[i]] = id
	if reflect.TypeOf(s.m.Vars[i].Ptr).Elem().Kind() == reflect.Pointer {
		if p := *(*unsafe.Pointer)(s.varPtr[i]); p != nil {
			s.w.stop[p] = id
		}
	}
}

// key fingerprints the whole state: variables, clock, budgets and what every
// running goroutine has seen so far, which decides what it does next.
func (s *sched) key() uint64 {
	s.hashVars()
	k := mix3(mix3(s.proc, s.plain, s.sync), s.env, uint64(s.now))
	k = mix3(k, uint64(s.faults)<<32|uint64(s.ticks), b2u(s.inited))
	for i, n := range s.calls {
		if s.m.Actions[i].Calls > 0 {
			k = mix(k, uint64(n))
		}
	}
	var gs uint64
	for _, g := range s.gs {
		if g.parent == nil || g.parent.done {
			gs += s.family(g)
		}
	}
	for _, t := range s.timers {
		gs += mix(uint64(t.at), 13)
	}
	k = mix(k, gs)
	if k == 0 {
		return 1
	}
	return k
}

// memory is everything a crash leaves behind for the action that follows it.
type memory struct {
	proc, env, plain, sync uint64
	now                    int64
	faults, ticks          int
}

func (s *sched) memory() memory {
	return memory{s.proc, s.env, s.plain, s.sync, s.now, s.faults, s.ticks}
}

func (s *sched) crashes(o option) bool {
	return o.c.kind() == kindStart && o.c.id() != idMask && s.m.Actions[o.c.id()>>24].Crash
}

// family fingerprints a goroutine with those it started: two requests may be
// alike and yet each wait for its own child.
func (s *sched) family(g *gor) uint64 {
	k := mix3(g.label, g.hist, g.folded)
	var kids uint64
	for _, c := range s.gs {
		if c.parent == g {
			kids += s.family(c)
		}
	}
	return mix(k, kids)
}

// describe names what choice c is about to do, before it runs.
func (s *sched) describe(c choice) string {
	switch c.kind() {
	case kindClock:
		return "time passes to +" + time.Duration(max(s.now, s.nextTimer().at)).String()
	case kindStart:
		if c.id() == idMask {
			return "Init()"
		}
		i, j := c.id()>>24, c.id()&0xffffff
		return fmt.Sprintf("%s [%d]", s.names[i][j], s.slot(s.labels[i][j]))
	}
	g := s.find(c.id())
	p := &g.park
	what := p.what
	for i, a := range p.args {
		sep := ", "
		if i == 0 {
			sep = "("
		}
		what += sep + show(reflect.ValueOf(a), 0)
	}
	if len(p.args) > 0 {
		what += ")"
	}
	if p.options != nil {
		what += " = " + p.options(c.variant())
	}
	if p.faulty {
		switch c.variant() {
		case 1:
			what += " FAILS, nothing happened"
		case 2:
			what += " TIMES OUT, it did take effect"
		}
	}
	return g.String() + ": " + what
}

// String names a goroutine in traces: "Poll() [1]", and "Poll() [1.2]" for the
// second one that call started.
func (g *gor) String() string {
	at := strconv.Itoa(g.n)
	for g.parent != nil {
		g = g.parent
		at = strconv.Itoa(g.n) + "." + at
	}
	return g.name + " [" + at + "]"
}

// judge checks the rules in the current state. It returns the first that is
// broken, or panics, and which Recoverable rules hold.
func (s *sched) judge() (bad *Violation, holds uint64) {
	if !s.inited || s.crash != nil || s.last != nil && !s.last.done && s.last.park.inside {
		return nil, 0
	}
	name := ""
	s.rule = true
	defer func() {
		s.rule = false
		if r := recover(); r != nil {
			bad = &Violation{Kind: "panic", Name: fmt.Sprintf("%v, in the rule %s", r, name), Detail: panicSite(string(debug.Stack()))}
		}
	}()
	bit := uint64(1)
	for i := range s.m.Rules {
		r := &s.m.Rules[i]
		name = r.Name
		switch {
		case r.Recoverable:
			if r.Check() {
				holds |= bit
			}
			bit <<= 1
		case r.AtRest && len(s.gs) > 0:
		case !r.Check():
			return &Violation{Kind: "rule", Name: name}, holds
		}
	}
	return nil, holds
}

// frozen reports whether goroutines are waiting and nothing at all can change
// that: none can go on, no timer runs, and every action that may start does
// nothing. It leaves the run one or more steps further on when it says no.
func (s *sched) frozen(opts []option) bool {
	if !s.lim.deadlock || len(s.gs) == 0 || !s.inited || s.crash != nil {
		return false
	}
	if s.cutShort() {
		return false
	}
	for _, o := range opts {
		if o.c.kind() != kindStart {
			return false
		}
	}
	key := s.key()
	for _, o := range opts {
		if s.exec(o.c); s.crash != nil || s.key() != key {
			return false
		}
	}
	return true
}

// cutShort reports whether a timer is due but the run may not move the clock
// any more, so what would happen next is not known.
func (s *sched) cutShort() bool { return s.nextTimer() != nil && s.ticks >= s.lim.clock }

// waitsOnly reports whether frozen would try the actions.
func waitsOnly(opts []option) bool {
	return !slices.ContainsFunc(opts, func(o option) bool { return o.c.kind() != kindStart })
}

// stuck lists goroutines that can never go on: nothing at all can happen.
func (s *sched) stuck() string {
	var out []string
	for _, g := range s.gs {
		out = append(out, g.String()+" waits forever: "+g.park.what)
	}
	return strings.Join(out, "; ")
}
