package rt

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// The search. An item is a run to repeat up to a state plus one new choice to
// make there. A worker repeats the run, makes the choice, then keeps going
// along the most ordinary choice until it meets a state already seen, leaving
// an item behind for every other choice on the way. Items wait in buckets by
// cost (interruptions, failures and crashes so far); all of a bucket is
// searched before the next, so the first violation found is a simplest one.

type segment struct {
	up  *segment
	upN int
	ch  []choice
}

// appendTo rebuilds the first n choices of the run through this segment.
func (g *segment) appendTo(out []choice, n int) []choice {
	if g == nil {
		return out
	}
	if n <= g.upN {
		return g.up.appendTo(out, n)
	}
	out = g.up.appendTo(out, g.upN)
	return append(out, g.ch[:n-g.upN]...)
}

// snapshot is what a replay cannot recompute cheaply: the state's fingerprint
// and every history in it.
type snapshot struct {
	key   uint64
	hists []uint64
	rest  *rest
}

type item struct {
	seg  *segment
	n    int
	snap *snapshot
	// extra and next pick the choice: the next-th of those that cost extra
	// more than the run so far, not counting the one already followed.
	extra, next int
	// all: no choice was followed.
	all bool
}

// Violation is a broken rule and the choices that lead to it.
type Violation struct {
	Kind    string // "rule", "panic", "deadlock", "unrecoverable", "tool"
	Name    string
	Detail  string
	Choices []uint64
}

type worker struct {
	s       *sched
	t       *table
	buckets map[int][]item
	level   int
	buf     []choice
	opts    []option
	log     *stateLog
	hits    int
	found   *Violation
	// ruleChecks counts how often rules were seen to leave the state alone.
	ruleChecks int
	// beat is odd while a step runs; at and atN are the run before it.
	beat atomic.Uint64
	at   atomic.Pointer[segment]
	atN  atomic.Int64
}

// audited selects the states whose merging is double-checked afterwards: all
// of a small model's, a sample of a large one's.
func (w *worker) audited(key uint64) bool {
	return key%509 == 0 || w.t.head.distinct.Load() < 3000 || key == watched
}

// watched is one more state to audit, from TLA_GO_WATCH, for chasing a merge
// that two searches disagree on.
var watched, _ = strconv.ParseUint(os.Getenv("TLA_GO_WATCH"), 0, 64)

func (w *worker) push(cost int, it item) { w.buckets[cost] = append(w.buckets[cost], it) }

// seed queues the first state: the initial one, or the one a given run leads
// to. Exactly one worker calls it.
func (w *worker) seed(from []uint64) {
	s := w.s
	s.reset()
	s.replaying = false
	key := s.key()
	run := make([]choice, len(from))
	for i, u := range from {
		run[i] = choice(u)
		if !s.allowed(run[i], nil) {
			w.fail(&Violation{Kind: "tool", Name: "-from does not fit this model", Detail: fmt.Sprintf("step %d is not possible", i+1)}, run[:i])
			return
		}
		s.exec(run[i])
		key = s.key()
	}
	var seg *segment
	if len(run) > 0 {
		seg = &segment{ch: run}
	}
	w.t.add(key)
	if w.log.recoverable {
		w.log.path(key, seg, len(run))
	}
	if w.visit(key, seg, len(run)) {
		return
	}
	w.opts = s.options(w.opts)
	for _, o := range w.opts {
		// An item of the first state stands for every choice of one cost.
		if !slices.ContainsFunc(w.buckets[o.cost], func(it item) bool { return it.extra == o.cost }) {
			w.push(o.cost, item{seg: seg, n: len(run), snap: w.snap(key), extra: o.cost, all: true})
		}
	}
}

func (w *worker) snap(key uint64) *snapshot {
	return &snapshot{key: key, hists: w.s.histories(), rest: w.s.saveRest()}
}

// leave queues the choices other than the followed one, one item per cost.
func (w *worker) leave(seg *segment, n int, sn *snapshot, opts []option, followed int) {
	var costs uint64
	for i, o := range opts {
		if i != followed {
			costs |= 1 << o.cost
		}
	}
	for cost := range 64 {
		if costs&(1<<cost) != 0 {
			w.push(w.level+cost, item{seg: seg, n: n, snap: sn, extra: cost})
		}
	}
}

// ordinary is the index of the choice a run follows by itself.
func ordinary(opts []option) int {
	first := 0
	for i, o := range opts {
		if o.cost < opts[first].cost {
			first = i
		}
	}
	return first
}

// pick returns the choice it stands for and whether there are more like it.
func (it *item) pick(opts []option) (c choice, more bool) {
	followed := ordinary(opts)
	if it.all {
		followed = -1
	}
	k := 0
	for i, o := range opts {
		if i == followed || o.cost != it.extra {
			continue
		}
		if k == it.next {
			c = o.c
		} else if k > it.next {
			return c, true
		}
		k++
	}
	return c, false
}

// replay repeats a run and puts back its histories.
func (w *worker) replay(run []choice, sn *snapshot) error {
	s := w.s
	s.reset()
	s.replaying = true
	for i, c := range run {
		if c.kind() == kindRun && s.find(c.id()) == nil {
			return fmt.Errorf("step %d of a repeated run is gone", i+1)
		}
		s.exec(c)
	}
	s.replaying = false
	if !s.restore(sn.hists) {
		return errors.New("a repeated run created a different number of goroutines, locks or calls")
	}
	if key := s.key(); key != sn.key {
		return fmt.Errorf("a repeated run ended in a different state")
	}
	return nil
}

func (w *worker) fail(v *Violation, run []choice) {
	for _, c := range run {
		v.Choices = append(v.Choices, uint64(c))
	}
	w.found = v
}

const nondeterministic = "the same choices gave a different result, so something the code depends on is not under the checker's " +
	"control: a package variable outside the model, a goroutine or clock in a package that is not instrumented, or randomness"

// stepLimit is how long one step may take before it counts as endless.
const stepLimit = 30 * time.Second

// watch reports a step that does not end, with the run that leads to it and
// where the code is, and ends the process: such a step can't be interrupted.
func (w *worker) watch() {
	last, since := uint64(0), time.Now()
	for range time.Tick(time.Second) {
		n := w.beat.Load()
		if n != last || n%2 == 0 {
			last, since = n, time.Now()
			continue
		}
		if time.Since(since) < stepLimit {
			continue
		}
		stack := make([]byte, 1<<20)
		stack = stack[:runtime.Stack(stack, true)]
		fmt.Fprintf(os.Stderr, "tla-go: a step has not ended after %s: an endless loop, or a call that waits for something outside the model.\n"+
			"The run before it: -replay %s\nThe code is at:\n%s\n", stepLimit, encodeChoices(w.at.Load().appendTo(nil, int(w.atN.Load()))), busiest(string(stack)))
		os.Exit(exitError)
	}
}

// busiest picks the goroutine of a stack dump that runs model code.
func busiest(dump string) string {
	for g := range strings.SplitSeq(dump, "\n\n") {
		if strings.Contains(g, "rt.(*coroutine).run") && !strings.Contains(g, "[coroutine") {
			lines := strings.Split(g, "\n")
			return strings.Join(lines[:min(len(lines), 24)], "\n")
		}
	}
	return dump[:min(len(dump), 4000)]
}

// run searches one item.
func (w *worker) run(it item) {
	s := w.s
	if it.snap.rest != nil {
		s.loadRest(it.snap.rest)
		s.replaying = false
		s.hashVars()
		if s.key() != it.snap.key {
			w.fail(&Violation{Kind: "tool", Name: "a copy is not exact", Detail: "the Clone method of a //tla:env variable returned something different from what it copied, " +
				"such as an empty slice for a nil one, or a field it left out"}, it.seg.appendTo(nil, it.n))
			return
		}
	} else if err := w.replay(it.seg.appendTo(w.buf[:0], it.n), it.snap); err != nil {
		w.fail(&Violation{Kind: "tool", Name: "not repeatable", Detail: err.Error() + ": " + nondeterministic}, it.seg.appendTo(nil, it.n))
		return
	}
	w.opts = s.options(w.opts)
	c, more := it.pick(w.opts)
	if more {
		rest := it
		rest.next++
		w.push(w.level, rest)
	}
	seg := &segment{up: it.seg, upN: it.n}
	key := it.snap.key
	for n := it.n + 1; ; n++ {
		before := s.memory()
		from := key
		external := w.external(c)
		w.at.Store(seg)
		w.atN.Store(int64(n - 1))
		w.beat.Add(1)
		s.exec(c)
		w.beat.Add(1)
		seg.ch = append(seg.ch, c)
		key = s.key()
		w.t.head.generated.Add(1)
		if s.crash != nil {
			w.fail(&Violation{Kind: "panic", Name: s.crash.What, Detail: s.crash.Stack}, seg.appendTo(nil, n))
			return
		}
		if !w.t.add(key) {
			w.log.edge(from, key, external)
			if w.audited(key) && key != from {
				w.log.sample(key, seg.appendTo(nil, n), w.snap(key))
			}
			return
		}
		w.log.tree(from, key, external)
		if len(s.gs) == 0 {
			w.t.head.idle.Add(1)
		}
		if w.audited(key) {
			w.log.sample(key, seg.appendTo(nil, n), w.snap(key))
		}
		if w.log.recoverable {
			w.log.path(key, seg, n)
		}
		if w.visit(key, seg, n) {
			return
		}
		w.opts = s.options(w.opts)
		if c.kind() == kindRun && s.memory() == before {
			// A crash only sees what is stored. Nothing was stored since the
			// state before this one, so crashing there already covers it.
			w.opts = slices.DeleteFunc(w.opts, s.crashes)
		}
		if len(s.gs) > 0 && s.lim.deadlock && waitsOnly(w.opts) {
			sn, waits := w.snap(key), s.stuck()
			w.buf = seg.appendTo(w.buf[:0], n)
			if s.frozen(w.opts) {
				w.fail(&Violation{Kind: "deadlock", Name: "Deadlock", Detail: waits}, w.buf)
				return
			}
			if err := w.replay(w.buf, sn); err != nil {
				w.fail(&Violation{Kind: "tool", Name: "not repeatable", Detail: err.Error() + ": " + nondeterministic}, w.buf)
				return
			}
		}
		if len(w.opts) == 0 {
			return
		}
		first := ordinary(w.opts)
		if len(w.opts) > 1 {
			w.leave(seg, n, w.snap(key), w.opts, first)
		}
		c = w.opts[first].c
	}
}

// visit checks the rules in a new state; it reports a violation.
func (w *worker) visit(key uint64, seg *segment, n int) bool {
	bad, holds := w.s.judge()
	if w.ruleChecks < 200 {
		// A rule that writes to the state would send the search astray.
		w.ruleChecks++
		if w.s.key() != key {
			w.fail(&Violation{Kind: "tool", Name: "a rule changes the state", Detail: "a rule must only read: keep what it " +
				"remembers in another package"}, seg.appendTo(nil, n))
			return true
		}
	}
	if w.s.cutShort() {
		w.t.head.cut.Store(1)
		holds = ^uint64(0)
	}
	w.log.holds(key, holds)
	if bad == nil {
		return false
	}
	w.fail(bad, seg.appendTo(nil, n))
	return true
}

// external reports whether choice c is something a Recoverable rule may not
// rely on.
func (w *worker) external(c choice) bool {
	switch c.kind() {
	case kindRun:
		p := &w.s.find(c.id()).park
		return (p.faulty || p.maybe) && c.variant() > 0
	case kindStart:
		if c.id() == idMask {
			return false
		}
		a := &w.s.m.Actions[c.id()>>24]
		return a.External || a.Crash
	}
	return false
}

// stateLog is what one worker writes down for the checks made after the
// search: the state graph, when a Recoverable rule needs it, and samples of
// states reached in two ways.
type stateLog struct {
	recoverable bool
	graph       *bufio.Writer
	samples     []sample
	paths       []pathRecord
	file        *os.File
}

type sample struct {
	Key   uint64
	Run   []choice
	Hists []uint64
}

type pathRecord struct {
	key uint64
	seg *segment
	n   int
}

const (
	recEdge  = 1
	recHolds = 2
	recSize  = 17
)

func newStateLog(dir string, worker int, m *Model) (*stateLog, error) {
	l := &stateLog{recoverable: slices.ContainsFunc(m.Rules, func(r Rule) bool { return r.Recoverable })}
	if !l.recoverable {
		return l, nil
	}
	f, err := os.Create(filepath.Join(dir, fmt.Sprintf("graph-%d", worker)))
	if err != nil {
		return nil, err
	}
	l.file = f
	l.graph = bufio.NewWriterSize(f, 1<<20)
	return l, nil
}

func (l *stateLog) record(kind byte, a, b uint64) {
	var rec [recSize]byte
	rec[0] = kind
	binary.LittleEndian.PutUint64(rec[1:], a)
	binary.LittleEndian.PutUint64(rec[9:], b)
	_, _ = l.graph.Write(rec[:])
}

func (l *stateLog) edge(from, to uint64, external bool) {
	if l.recoverable && !external && from != to {
		l.record(recEdge, from, to)
	}
}

func (l *stateLog) tree(from, to uint64, external bool) {
	if from != 0 {
		l.edge(from, to, external)
	}
}

func (l *stateLog) holds(key, rules uint64) {
	if l.recoverable {
		l.record(recHolds, key, rules)
	}
}

func (l *stateLog) path(key uint64, seg *segment, n int) {
	l.paths = append(l.paths, pathRecord{key, seg, n})
}

const maxSamples = 6000

func (l *stateLog) sample(key uint64, run []choice, sn *snapshot) {
	if len(l.samples) < maxSamples || key == watched {
		l.samples = append(l.samples, sample{key, run, sn.hists})
	}
}

func (l *stateLog) close() error {
	if l.graph == nil {
		return nil
	}
	if err := l.graph.Flush(); err != nil {
		return err
	}
	return l.file.Close()
}

// shortest returns the shortest recorded run to one of the given states.
func (l *stateLog) shortest(keys map[uint64]bool) []choice {
	var best *pathRecord
	for i := range l.paths {
		if p := &l.paths[i]; keys[p.key] && (best == nil || p.n < best.n) {
			best = p
		}
	}
	if best == nil {
		return nil
	}
	return best.seg.appendTo(nil, best.n)
}

// successors fingerprints everything that can happen next from a sample, with
// a description of each.
func (w *worker) successors(sm sample) (map[uint64]string, error) {
	sn := &snapshot{key: sm.Key, hists: sm.Hists}
	if err := w.replay(sm.Run, sn); err != nil {
		return nil, err
	}
	opts := slices.Clone(w.s.options(nil))
	out := map[uint64]string{}
	for _, o := range opts {
		if err := w.replay(sm.Run, sn); err != nil {
			return nil, err
		}
		text := w.s.describe(o.c)
		w.s.exec(o.c)
		out[w.s.key()] = text
	}
	return out, nil
}

// onlyIn describes the futures a has and b lacks.
func onlyIn(a, b map[uint64]string) string {
	var out []string
	for k, text := range a {
		if _, ok := b[k]; !ok {
			out = append(out, text)
		}
	}
	slices.Sort(out)
	return strings.Join(out, "; ")
}

// audit compares states that were merged: two runs that reached one
// fingerprint must have the same futures. It returns how many pairs it
// compared and the first pair that differs.
func (w *worker) audit(samples []sample, budget int) (int, *Violation) {
	first := map[uint64]sample{}
	done := map[uint64]int{}
	pairs := 0
	for _, sm := range samples {
		a, ok := first[sm.Key]
		if !ok {
			first[sm.Key] = sm
			continue
		}
		if slices.Equal(a.Run, sm.Run) || done[sm.Key] >= 2 && sm.Key != watched {
			continue
		}
		if pairs >= budget {
			break
		}
		done[sm.Key]++
		pairs++
		x, err1 := w.successors(a)
		y, err2 := w.successors(sm)
		if err := errors.Join(err1, err2); err != nil {
			return pairs, &Violation{Kind: "tool", Name: "not repeatable", Detail: err.Error() + ": " + nondeterministic}
		}
		if onlyIn(x, y) == "" && onlyIn(y, x) == "" {
			continue
		}
		v := &Violation{Kind: "tool", Name: "states merged wrongly", Detail: "two runs the search took for the same state go on " +
			"differently: the code keeps state the checker cannot see, such as a variable shared by goroutines without a lock or an " +
			"env variable read outside tla.Call.\n" +
			"Steps that differ, reached one way: " + onlyIn(x, y) + "\nand the other way: " + onlyIn(y, x) +
			"\nThe other run: -replay " + encodeChoices(a.Run)}
		for _, c := range sm.Run {
			v.Choices = append(v.Choices, uint64(c))
		}
		return pairs, v
	}
	return pairs, nil
}

func encodeChoices(run []choice) string {
	out := make([]uint64, len(run))
	for i, c := range run {
		out[i] = uint64(c)
	}
	return encodeRun(out)
}

// encodeRun renders a run for -replay.
func encodeRun(run []uint64) string {
	parts := make([]string, len(run))
	for i, c := range run {
		parts[i] = fmt.Sprintf("%x", c)
	}
	return strings.Join(parts, ".")
}

func decodeRun(text string) ([]uint64, error) {
	var out []uint64
	for p := range strings.SplitSeq(text, ".") {
		var c uint64
		if _, err := fmt.Sscanf(p, "%x", &c); err != nil {
			return nil, fmt.Errorf("read replay step %q: %w", p, err)
		}
		out = append(out, c)
	}
	return out, nil
}
