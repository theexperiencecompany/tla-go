package rt

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"runtime"
	"runtime/pprof"
	"slices"
	"time"
)

// Exit codes, the same as tla-py's.
const (
	exitPass       = 0
	exitViolation  = 1
	exitError      = 2
	exitUnfinished = 3
)

type config struct {
	workers, tasks, faults, clock, maxStates int
	budget                                   time.Duration
	replay, from                             string
	start                                    []uint64
	audit                                    int
	verbose, deadlock                        bool
}

func (c *config) flags(fs *flag.FlagSet) {
	fs.IntVar(&c.workers, "workers", runtime.NumCPU(), "worker processes")
	fs.IntVar(&c.tasks, "max-tasks", 2, "actions running at once")
	fs.IntVar(&c.faults, "max-faults", 1, "failing calls in one run")
	fs.IntVar(&c.clock, "max-clock", 3, "times the clock may move in one run")
	fs.IntVar(&c.maxStates, "max-states", 20_000_000, "stop after this many distinct states")
	fs.DurationVar(&c.budget, "time", time.Hour, "stop searching after this long")
	fs.StringVar(&c.replay, "replay", "", "repeat the run a violation printed")
	fs.StringVar(&c.from, "from", "", "search onward from where this printed run ends")
	fs.IntVar(&c.audit, "audit", 1000, "merged state pairs to double-check after a pass (0: none)")
	fs.BoolVar(&c.deadlock, "deadlock", true, "report goroutines that wait forever")
	fs.BoolVar(&c.verbose, "full-state", false, "print every variable at every step, not only changes")
}

// args passes the bounds on to a worker.
func (c *config) args() []string {
	return []string{
		"-max-tasks", fmt.Sprint(c.tasks), "-max-faults", fmt.Sprint(c.faults),
		"-max-clock", fmt.Sprint(c.clock), "-max-states", fmt.Sprint(c.maxStates),
		"-deadlock=" + fmt.Sprint(c.deadlock),
	}
}

func (c *config) limits() limits {
	return limits{tasks: c.tasks, faults: c.faults, clock: c.clock, deadlock: c.deadlock}
}

// Main checks the model; the generated main package calls it.
func Main(m *Model) {
	var c config
	workerID := flag.Int("worker", -1, "internal")
	tablePath := flag.String("table", "", "internal")
	c.flags(flag.CommandLine)
	flag.Parse()
	// What the checked code logs would drown the result.
	slog.SetDefault(slog.New(slog.DiscardHandler))
	for i := range m.Actions {
		if len(m.Actions[i].Run) == 0 {
			fmt.Fprintf(os.Stderr, "tla-go: action %s has no argument values to try\n", m.Actions[i].Name)
			os.Exit(exitError)
		}
	}
	if *workerID >= 0 {
		out := os.Stdout
		os.Stdout = os.Stderr
		if path := os.Getenv("TLA_GO_CPUPROFILE"); path != "" && *workerID == 0 {
			if f, err := os.Create(path); err == nil && pprof.StartCPUProfile(f) == nil {
				defer pprof.StopCPUProfile()
			}
		}
		if err := serve(m, c.limits(), *tablePath, tableSize(c.maxStates), *workerID, os.Stdin, out); err != nil {
			fmt.Fprintln(os.Stderr, "tla-go worker:", err)
			os.Exit(exitError)
		}
		return
	}
	code, err := run(m, &c)
	if err != nil {
		fmt.Fprintln(os.Stderr, "tla-go:", err)
		os.Exit(exitError)
	}
	os.Exit(code)
}

func run(m *Model, c *config) (int, error) {
	if c.replay != "" {
		choices, err := decodeRun(c.replay)
		if err != nil {
			return exitError, err
		}
		s := newSched(m, c.limits())
		_, broken := s.trace(choices, os.Stdout, c)
		if broken == nil {
			fmt.Println("No rule was broken in this run.")
			return exitPass, nil
		}
		fmt.Printf("Error: %s\n", headline(broken))
		return exitViolation, nil
	}
	if c.from != "" {
		var err error
		if c.start, err = decodeRun(c.from); err != nil {
			return exitError, err
		}
	}
	dir, err := os.MkdirTemp("", "tla-go-")
	if err != nil {
		return exitError, err
	}
	if keep := os.Getenv("TLA_GO_KEEP_GRAPH"); keep != "" {
		defer func() { _ = os.Rename(dir, keep) }()
	} else {
		defer os.RemoveAll(dir)
	}
	fmt.Printf("Checking %s: %d state variables, %d actions, %d rules, on %d workers.\n",
		m.Name, len(m.Vars), len(m.Actions), len(m.Rules), c.workers)
	o, err := search(dir, c, m)
	if err != nil {
		return exitError, err
	}
	s := newSched(m, c.limits())
	v := o.violation
	audited := 0
	if (v == nil || watched != 0) && o.reason == "" && c.audit > 0 {
		w := &worker{s: s, buckets: map[int][]item{}, log: &stateLog{}}
		audited, v = w.audit(o.samples, c.audit)
	}
	counts := fmt.Sprintf("%d states generated, %d distinct states found, %d left to search. Finished in %s (%s of CPU).",
		o.generated, o.distinct, o.waiting, o.took.Round(time.Millisecond), o.cpu.Round(10*time.Millisecond))
	if v != nil {
		if v.Kind != "tool" {
			v = s.shrink(v, o.trapped)
		}
		fmt.Printf("Error: %s\n", headline(v))
		if v.Detail != "" {
			fmt.Println(v.Detail)
		}
		fmt.Println("The steps that lead there:")
		s.trace(v.Choices, os.Stdout, c)
		fmt.Printf("\nReplay it: -replay %s\n%s\n", encodeRun(v.Choices), counts)
		if v.Kind == "tool" {
			return exitError, nil
		}
		return exitViolation, nil
	}
	if o.reason != "" {
		fmt.Printf("No error found, but the search did not finish: %s.\n%s\n", o.reason, counts)
		return exitUnfinished, nil
	}
	fmt.Printf("Model checking completed. No error has been found.\n%s\n", counts)
	fmt.Printf("Chance that two states shared a fingerprint: %.1g. Merged states double-checked: %d pairs.\n",
		float64(o.distinct)*float64(o.distinct)/3.7e19, audited)
	for _, name := range s.unreached(o) {
		fmt.Println("Warning: " + name)
	}
	return exitPass, nil
}

// unreached is a hook for vacuity warnings.
func (s *sched) unreached(o *outcome) []string {
	if o.distinct < 20 {
		return []string{fmt.Sprintf("only %d distinct states: this proves little; widen the inputs", o.distinct)}
	}
	return nil
}

func headline(v *Violation) string {
	switch v.Kind {
	case "rule":
		return "Invariant " + v.Name + " is violated."
	case "panic":
		return "Panic: " + v.Name
	case "deadlock":
		return "Deadlock reached."
	case "unrecoverable":
		return "Property " + v.Name + " is violated: from the last state below it can never hold again."
	}
	return "tla-go can't trust this check: " + v.Name + "."
}

// lenient repeats a run, skipping steps that are not possible, and stops at
// the first violation. It returns the steps taken.
func (s *sched) lenient(run []uint64, keys map[uint64]bool, each func(before string, c choice)) ([]uint64, *Violation) {
	s.reset()
	s.replaying = false
	var opts []option
	taken := []uint64{}
	s.key()
	at := func() *Violation {
		key := s.key()
		if s.crash != nil {
			return &Violation{Kind: "panic", Name: s.crash.What, Detail: s.crash.Stack}
		}
		if bad, _ := s.judge(); bad != nil {
			return bad
		}
		if keys[key] {
			return &Violation{Kind: "unrecoverable"}
		}
		if opts := s.options(nil); len(s.gs) > 0 && s.lim.deadlock && waitsOnly(opts) {
			waits := s.stuck()
			if s.frozen(opts) {
				return &Violation{Kind: "deadlock", Name: "Deadlock", Detail: waits}
			}
			// Trying the actions moved the run on: repeat it up to here.
			s.reset()
			s.key()
			for _, u := range taken {
				s.exec(choice(u))
				s.key()
			}
		}
		return nil
	}
	if v := at(); v != nil {
		return nil, v
	}
	for _, u := range run {
		c := choice(u)
		if !s.allowed(c, opts) {
			continue
		}
		text := ""
		if each != nil {
			text = s.describe(c)
		}
		s.exec(c)
		taken = append(taken, u)
		v := at()
		if each != nil {
			each(text, c)
		}
		if v != nil {
			return taken, v
		}
	}
	return taken, nil
}

// shrink drops every step the violation does not need.
func (s *sched) shrink(v *Violation, keys map[uint64]bool) *Violation {
	best := *v
	try := func(run []uint64) bool {
		taken, got := s.lenient(run, keys, nil)
		if got == nil || got.Kind != v.Kind || got.Kind == "rule" && got.Name != v.Name || len(taken) >= len(best.Choices) {
			return false
		}
		got.Name = v.Name
		got.Choices = taken
		best = *got
		return true
	}
	deadline := time.Now().Add(20 * time.Second)
	for size := max(len(best.Choices)/2, 1); size >= 1; {
		improved := false
		for i := 0; i < len(best.Choices) && time.Now().Before(deadline); {
			end := min(i+size, len(best.Choices))
			if try(slices.Delete(slices.Clone(best.Choices), i, end)) {
				improved = true
				continue
			}
			i++
		}
		if !improved || size > 1 {
			if size == 1 {
				break
			}
			size /= 2
		}
	}
	return &best
}

// trace prints a run: each step and what it changed. Steps that changed
// nothing are counted, not shown, unless they are a call starting, a failure,
// a choice or the clock.
func (s *sched) trace(run []uint64, out *os.File, c *config) ([]uint64, *Violation) {
	before := &picture{}
	n, quiet := 1, 0
	step := func(title string, notable bool) {
		now := s.picture()
		lines := changes(before, now)
		before = now
		if len(lines) == 0 && !c.verbose && !notable {
			quiet++
			n++
			return
		}
		if quiet > 0 {
			fmt.Fprintf(out, "\n  … %d steps that only read or wait\n", quiet)
			quiet = 0
		}
		fmt.Fprintf(out, "\nState %d: <%s>\n", n, title)
		for _, l := range lines {
			fmt.Fprintf(out, "  %s\n", l)
		}
		n++
	}
	s.reset()
	step("initial state", true)
	taken, v := s.lenient(run, nil, func(text string, c choice) { step(text, c.kind() != kindRun || c.variant() > 0) })
	if quiet > 0 {
		fmt.Fprintf(out, "\n  … %d more steps that only read or wait\n", quiet)
	}
	return taken, v
}

func (s *sched) picture() *picture {
	p := &picture{leaves: map[string]string{}, elems: map[string]string{}, names: map[uintptr]string{}}
	for i, v := range s.m.Vars {
		if t := reflect.TypeOf(v.Ptr).Elem(); v.Env && t.Kind() == reflect.Pointer {
			p.names[reflect.NewAt(t, s.varPtr[i]).Elem().Pointer()] = v.Name
		}
	}
	for i, v := range s.m.Vars {
		p.add(v.Name, reflect.NewAt(reflect.TypeOf(v.Ptr).Elem(), s.varPtr[i]).Elem(), 0)
	}
	return p
}
