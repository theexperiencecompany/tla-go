// Package main checks tla-go against TLC, the reference TLA+ checker. It
// writes random concurrent programs twice, as a Go model and as a TLA+ spec,
// and compares what each says: the verdict and every reachable state.
package main

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
)

// A program has shared variables x and y (0..2), one lock and one channel.
// Processes are actions or goroutines an action starts and waits for.

type opKind int

const (
	opRead   opKind = iota // a = v
	opWrite                // v = (a + c) % 3
	opAdd                  // v = (v + c) % 3
	opLock                 // lock
	opUnlock               // unlock
	opLeave                // if a == c { return }
	opSend                 // ch <- a
	opRecv                 // a = <-ch
	opCall                 // a call that sets v = c and may fail; on error a = 2
	opSpawn                // start the children
	opWait                 // wait for the children
)

type op struct {
	kind opKind
	v    string
	c    int
}

type proc struct {
	name     string
	ops      []op
	children []*proc
	// helpers are stretches of ops the Go version moves into a function.
	helpers []helper
}

// helper is one such function. It gets the local a as a value and returns it,
// or a pointer to it.
type helper struct {
	from, to int
	pointer  bool
}

type program struct {
	actions  []*proc
	calls    []int
	badX     int
	badY     int
	buffered int
	faults   int
}

type generator struct {
	r       *rand.Rand
	channel bool
}

func generate(seed uint64) *program {
	g := &generator{r: rand.New(rand.NewPCG(seed, 1))}
	g.channel = g.r.IntN(2) == 0
	p := &program{badX: g.r.IntN(3), badY: 1 + g.r.IntN(2), buffered: g.r.IntN(2), faults: g.r.IntN(2)}
	for i := range 2 {
		p.actions = append(p.actions, g.proc(fmt.Sprintf("P%d", i), true))
		p.calls = append(p.calls, 1+g.r.IntN(2))
	}
	return p
}

func (g *generator) v() string { return [2]string{"x", "y"}[g.r.IntN(2)] }

func (g *generator) proc(name string, top bool) *proc {
	p := &proc{name: name}
	n := 1 + g.r.IntN(3)
	if top {
		n++
	}
	for range n {
		from := len(p.ops)
		p.ops = append(p.ops, g.ops(p, top)...)
		if g.r.IntN(2) == 0 && !slices.ContainsFunc(p.ops[from:], ownFrame) {
			p.helpers = append(p.helpers, helper{from, len(p.ops), g.r.IntN(2) == 0})
		}
	}
	return p
}

// ownFrame reports whether an op only works in its process's own function.
func ownFrame(o op) bool { return o.kind == opLeave || o.kind == opSpawn || o.kind == opWait }

func (g *generator) ops(p *proc, top bool) []op {
	plain := func() op {
		return op{[]opKind{opRead, opWrite, opAdd}[g.r.IntN(3)], g.v(), g.r.IntN(3)}
	}
	switch k := g.r.IntN(12); {
	case k < 5:
		return []op{plain()}
	case k < 7:
		return []op{{kind: opLock}, plain(), plain(), {kind: opUnlock}}
	case k == 7:
		return []op{{kind: opLeave, c: g.r.IntN(3)}, plain()}
	case k == 8:
		return []op{{kind: opCall, v: g.v(), c: g.r.IntN(3)}, plain()}
	case k < 11 && g.channel:
		return []op{{kind: []opKind{opSend, opRecv}[g.r.IntN(2)]}}
	case top && len(p.children) == 0:
		for i := range 1 + g.r.IntN(2) {
			p.children = append(p.children, g.proc(fmt.Sprintf("%sc%d", p.name, i), false))
		}
		// A child that leaves must still be waited for, which Done handles.
		return []op{{kind: opSpawn}, plain(), {kind: opWait}}
	}
	return []op{plain()}
}

// goSource writes the program as a tla-go model.
func (p *program) goSource(name string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `package %s

import (
	"sync"

	"github.com/theexperiencecompany/tla-go/internal/fuzz/reach"
	"github.com/theexperiencecompany/tla-go/tla"
)

var (
	x, y int
	mu   sync.Mutex
	ch   = make(chan int, %d)
)

var _, _, _ = mu.Lock, ch, tla.Yield

func Good() bool { return reach.IgnoreGood || !(x == %d && y == %d) }

func Reached() bool { return reach.Record(x, y) }
`, name, p.buffered, p.badX, p.badY)
	for i, a := range p.actions {
		fmt.Fprintf(&b, "\n//tla:calls %d\nfunc %s() {\n", p.calls[i], a.name)
		var after strings.Builder
		a.goBody(&b, &after, "\t")
		b.WriteString("}\n" + after.String())
	}
	return b.String()
}

func (p *proc) goBody(b, after *strings.Builder, in string) {
	line := func(format string, args ...any) { fmt.Fprintf(b, in+format+"\n", args...) }
	line("a := 0")
	line("_ = a")
	if len(p.children) > 0 {
		line("var wg sync.WaitGroup")
	}
	for i := 0; i < len(p.ops); i++ {
		if k := slices.IndexFunc(p.helpers, func(h helper) bool { return h.from == i }); k >= 0 {
			h := p.helpers[k]
			name := strings.ToLower(fmt.Sprintf("%shelp%d", p.name, k))
			part := &proc{name: name, ops: p.ops[h.from:h.to]}
			if h.pointer {
				line("%s(&a)", name)
				fmt.Fprintf(after, "\nfunc %s(out *int) {\n\ta := *out\n\tdefer func() { *out = a }()\n", name)
			} else {
				line("a = %s(a)", name)
				fmt.Fprintf(after, "\nfunc %s(a int) int {\n", name)
			}
			part.goOps(after, "\t")
			if !h.pointer {
				after.WriteString("\treturn a\n")
			}
			after.WriteString("}\n")
			i = h.to - 1
			continue
		}
		o := p.ops[i]
		if o.kind == opSpawn {
			for _, c := range p.children {
				line("wg.Go(func() {")
				c.goBody(b, after, in+"\t")
				line("})")
			}
			continue
		}
		(&proc{ops: []op{o}}).goOps(b, in)
	}
}

// goOps writes operations that need nothing but the local a.
func (p *proc) goOps(b *strings.Builder, in string) {
	line := func(format string, args ...any) { fmt.Fprintf(b, in+format+"\n", args...) }
	for _, o := range p.ops {
		switch o.kind {
		case opRead:
			line("tla.Yield(\"read\")")
			line("a = %s", o.v)
		case opWrite:
			line("tla.Yield(\"write\")")
			line("%s = (a + %d) %% 3", o.v, o.c)
		case opAdd:
			line("tla.Yield(\"add\")")
			line("%s = (%s + %d) %% 3", o.v, o.v, o.c)
		case opLock:
			line("mu.Lock()")
		case opUnlock:
			line("mu.Unlock()")
		case opLeave:
			line("if a == %d {", o.c)
			line("\treturn")
			line("}")
		case opSend:
			line("ch <- a")
		case opRecv:
			line("a = <-ch")
		case opCall:
			line("if err := tla.Do(tla.Write(\"set\"), func() error { %s = %d; return nil }); err != nil {", o.v, o.c)
			line("\ta = 2")
			line("}")
		case opWait:
			line("wg.Wait()")
		}
	}
}

// tlaSource writes the program as a TLA+ spec with one step per operation.
func (p *program) tlaSource() string {
	var procs []*proc
	var ids []string
	children := map[string][]string{}
	add := func(pr *proc, id string) {
		procs, ids = append(procs, pr), append(ids, id)
	}
	start := map[string]string{}
	for i, a := range p.actions {
		for n := range p.calls[i] {
			id := fmt.Sprintf("%s_%d", a.name, n)
			add(a, id)
			start[id] = "0"
			for _, c := range a.children {
				cid := fmt.Sprintf("%s_%d", c.name, n)
				add(c, cid)
				start[cid] = "-1"
				children[id] = append(children[id], cid)
			}
		}
	}
	var b strings.Builder
	quoted := make([]string, len(ids))
	for i, id := range ids {
		quoted[i] = fmt.Sprintf("%q", id)
	}
	fmt.Fprintf(&b, `---- MODULE Spec ----
EXTENDS Integers, Sequences, TLC
VARIABLES x, y, pc, a, lock, buf, faults
vars == <<x, y, pc, a, lock, buf, faults>>
Procs == {%s}
Goto(p, n) == pc' = [pc EXCEPT ![p] = n]
`, strings.Join(quoted, ", "))
	b.WriteString("Init == /\\ x = 0 /\\ y = 0 /\\ lock = \"\" /\\ buf = <<>> /\\ faults = 0\n        /\\ a = [p \\in Procs |-> 0]\n        /\\ pc = [p \\in Procs |-> CASE ")
	for i, id := range ids {
		if i > 0 {
			b.WriteString(" [] ")
		}
		fmt.Fprintf(&b, "p = %q -> %s", id, start[id])
	}
	b.WriteString("]\n")
	var steps []string
	step := func(format string, args ...any) { steps = append(steps, fmt.Sprintf(format, args...)) }
	const done = 99
	for i, pr := range procs {
		id := ids[i]
		for n, o := range pr.ops {
			next := n + 1
			if next == len(pr.ops) {
				next = done
			}
			at := fmt.Sprintf("pc[%q] = %d", id, n)
			other := map[string]string{"x": "y", "y": "x"}[o.v]
			a := fmt.Sprintf("a[%q]", id)
			setA := func(v string) string { return fmt.Sprintf("a' = [a EXCEPT ![%q] = %s]", id, v) }
			move := fmt.Sprintf("Goto(%q, %d)", id, next)
			switch o.kind {
			case opRead:
				step("%s /\\ %s /\\ %s /\\ UNCHANGED <<x, y, lock, buf, faults>>", at, setA(o.v), move)
			case opWrite:
				step("%s /\\ %s' = (%s + %d) %% 3 /\\ %s /\\ UNCHANGED <<%s, a, lock, buf, faults>>", at, o.v, a, o.c, move, other)
			case opAdd:
				step("%s /\\ %s' = (%s + %d) %% 3 /\\ %s /\\ UNCHANGED <<%s, a, lock, buf, faults>>", at, o.v, o.v, o.c, move, other)
			case opLock:
				step("%s /\\ lock = \"\" /\\ lock' = %q /\\ %s /\\ UNCHANGED <<x, y, a, buf, faults>>", at, id, move)
			case opUnlock:
				step("%s /\\ lock' = \"\" /\\ %s /\\ UNCHANGED <<x, y, a, buf, faults>>", at, move)
			case opLeave:
				step("%s /\\ Goto(%q, IF %s = %d THEN %d ELSE %d) /\\ UNCHANGED <<x, y, a, lock, buf, faults>>", at, id, a, o.c, done, next)
			case opSend:
				if p.buffered > 0 {
					step("%s /\\ Len(buf) < %d /\\ buf' = Append(buf, %s) /\\ %s /\\ UNCHANGED <<x, y, a, lock, faults>>", at, p.buffered, a, move)
					continue
				}
				for j, q := range procs {
					for m, r := range q.ops {
						if r.kind != opRecv || ids[j] == id {
							continue
						}
						to := m + 1
						if to == len(q.ops) {
							to = done
						}
						step("%s /\\ pc[%q] = %d /\\ pc' = [pc EXCEPT ![%q] = %d, ![%q] = %d] /\\ a' = [a EXCEPT ![%q] = %s] /\\ UNCHANGED <<x, y, lock, buf, faults>>",
							at, ids[j], m, id, next, ids[j], to, ids[j], a)
					}
				}
			case opRecv:
				if p.buffered > 0 {
					step("%s /\\ Len(buf) > 0 /\\ %s /\\ buf' = Tail(buf) /\\ %s /\\ UNCHANGED <<x, y, lock, faults>>", at, setA("Head(buf)"), move)
				}
			case opCall:
				step("%s /\\ %s' = %d /\\ %s /\\ UNCHANGED <<%s, a, lock, buf, faults>>", at, o.v, o.c, move, other)
				step("%s /\\ faults < %d /\\ faults' = faults + 1 /\\ %s /\\ %s /\\ UNCHANGED <<x, y, lock, buf>>", at, p.faults, setA("2"), move)
				step("%s /\\ faults < %d /\\ faults' = faults + 1 /\\ %s' = %d /\\ %s /\\ %s /\\ UNCHANGED <<%s, lock, buf>>", at, p.faults, o.v, o.c, setA("2"), move, other)
			case opSpawn:
				up := fmt.Sprintf("![%q] = %d", id, next)
				for _, c := range children[id] {
					up += fmt.Sprintf(", ![%q] = 0", c)
				}
				step("%s /\\ pc' = [pc EXCEPT %s] /\\ UNCHANGED <<x, y, a, lock, buf, faults>>", at, up)
			case opWait:
				cond := ""
				for _, c := range children[id] {
					cond += fmt.Sprintf(" /\\ pc[%q] = %d", c, done)
				}
				step("%s%s /\\ %s /\\ UNCHANGED <<x, y, a, lock, buf, faults>>", at, cond, move)
			}
		}
	}
	// Ending normally is not a deadlock. A child that was never started, whose
	// parent left early, has not blocked anyone.
	step("(\\A p \\in Procs : pc[p] \\in {-1, %d}) /\\ UNCHANGED vars", done)
	b.WriteString("Next ==\n")
	for _, s := range steps {
		b.WriteString("  \\/ " + s + "\n")
	}
	fmt.Fprintf(&b, "Spec == Init /\\ [][Next]_vars\nGood == ~(x = %d /\\ y = %d)\n====\n", p.badX, p.badY)
	return b.String()
}
