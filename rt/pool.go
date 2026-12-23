package rt

import (
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"time"
)

// Workers are processes, not threads: code under check may use package
// variables, and each process has its own. They share the state table through
// a mapped file and pass items through the parent over pipes.

type wireItem struct {
	Run         []choice
	Extra, Next int
	All         bool
	Key         uint64
	Hists       []uint64
}

type toWorker struct {
	Items []wireItem
	Level int
	Seed  bool
	From  []uint64
	// Report ends the search: the worker writes its graph and answers Final.
	Report bool
	// Find asks for the shortest run to one of these states.
	Find map[uint64]bool
}

type toParent struct {
	// Idle: the bucket of this level is empty; Next is the worker's cheapest
	// waiting cost, -1 when it has none.
	Idle      bool
	Next      int
	Waiting   int
	Give      []wireItem
	Violation *Violation
	// Final answers Report, Found answers Find.
	Final   bool
	Samples []sample
	Found   bool
	Run     []choice
}

func wire(it item) wireItem {
	return wireItem{it.seg.appendTo(nil, it.n), it.extra, it.next, it.all, it.snap.key, it.snap.hists}
}

func (wi wireItem) item() item {
	it := item{n: len(wi.Run), snap: &snapshot{key: wi.Key, hists: wi.Hists}, extra: wi.Extra, next: wi.Next, all: wi.All}
	if len(wi.Run) > 0 {
		it.seg = &segment{ch: wi.Run}
	}
	return it
}

// serve is a worker process's life.
func serve(m *Model, lim limits, tablePath string, slots, id int, in io.Reader, out io.Writer) error {
	// Collect rarely while small, often once a worker holds half a gigabyte.
	debug.SetGCPercent(400)
	debug.SetMemoryLimit(512 << 20)
	if path := os.Getenv("TLA_GO_SAMPLE"); path != "" && id == 0 {
		debugSample, _ = os.Create(path)
	}
	t, err := openTable(tablePath, slots)
	if err != nil {
		return err
	}
	log, err := newStateLog(filepath.Dir(tablePath), id, m)
	if err != nil {
		return err
	}
	w := &worker{s: newSched(m, lim), t: t, buckets: map[int][]item{}, log: log}
	dec, enc := gob.NewDecoder(in), gob.NewEncoder(out)
	for {
		var msg toWorker
		if err := dec.Decode(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read from the parent: %w", err)
		}
		switch {
		case msg.Report:
			w.s.killAll()
			if err := log.close(); err != nil {
				return err
			}
			if err := enc.Encode(toParent{Final: true, Samples: log.samples}); err != nil {
				return err
			}
			continue
		case msg.Find != nil:
			if err := enc.Encode(toParent{Found: true, Run: log.shortest(msg.Find)}); err != nil {
				return err
			}
			continue
		}
		w.level = msg.Level
		if msg.Seed {
			w.seed(msg.From)
		}
		for _, wi := range msg.Items {
			w.push(w.level, wi.item())
		}
		if err := w.drain(enc); err != nil {
			return err
		}
		next, waiting := -1, 0
		for cost, b := range w.buckets {
			waiting += len(b)
			if len(b) > 0 && (next < 0 || cost < next) {
				next = cost
			}
		}
		if err := enc.Encode(toParent{Idle: true, Next: next, Waiting: waiting}); err != nil {
			return err
		}
	}
}

// drain searches the current bucket, sharing it when another worker is idle.
func (w *worker) drain(enc *gob.Encoder) error {
	h := w.t.head
	for {
		if w.found != nil {
			h.stop.Store(1)
			v := w.found
			w.found = nil
			return enc.Encode(toParent{Violation: v})
		}
		b := w.buckets[w.level]
		if len(b) == 0 || h.stop.Load() != 0 {
			return nil
		}
		if n := h.hungry.Load(); n > 0 && len(b) > 1 && h.hungry.CompareAndSwap(n, n-1) {
			// The oldest items sit nearest the start and hold the most work.
			give := min(len(b)/2, 256)
			msg := toParent{Give: make([]wireItem, give)}
			for i := range give {
				msg.Give[i] = wire(b[i])
			}
			w.buckets[w.level] = slices.Delete(b, 0, give)
			if err := enc.Encode(msg); err != nil {
				return err
			}
			continue
		}
		it := b[len(b)-1]
		b[len(b)-1] = item{}
		w.buckets[w.level] = b[:len(b)-1]
		w.run(it)
	}
}

// outcome is what the whole search established.
type outcome struct {
	violation *Violation
	samples   []sample
	distinct  int64
	generated int64
	waiting   int
	level     int
	reason    string // why the search stopped early, "" when it finished
	took      time.Duration
	cpu       time.Duration // of all workers
	// trapped holds the states a Recoverable rule can't be reached from.
	trapped map[uint64]bool
}

type conn struct {
	cmd *exec.Cmd
	enc *gob.Encoder
	in  io.WriteCloser
}

type event struct {
	from int
	msg  toParent
	err  error
}

// search runs the workers until every state is seen, a rule breaks or a
// budget runs out.
func search(dir string, cfg *config, m *Model) (*outcome, error) {
	start := time.Now()
	slots := tableSize(cfg.maxStates)
	path := filepath.Join(dir, "states")
	t, err := openTable(path, slots)
	if err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	events := make(chan event, cfg.workers*4)
	conns := make([]*conn, cfg.workers)
	o := &outcome{}
	done := make(chan struct{})
	defer func() {
		close(done)
		// A worker ends when its input does; one that is stuck is killed.
		for _, c := range conns {
			if c == nil {
				continue
			}
			_ = c.in.Close()
			stuck := time.AfterFunc(5*time.Second, func() { _ = c.cmd.Process.Kill() })
			_ = c.cmd.Wait()
			stuck.Stop()
			if st := c.cmd.ProcessState; st != nil {
				o.cpu += st.UserTime() + st.SystemTime()
			}
		}
	}()
	for i := range conns {
		cmd := exec.Command(self, append([]string{"-worker", fmt.Sprint(i), "-table", path}, cfg.args()...)...)
		cmd.Env = append(os.Environ(), "GOMAXPROCS=2", "GODEBUG=gcshrinkstackoff=1")
		cmd.Stderr = os.Stderr
		in, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		conns[i] = &conn{cmd, gob.NewEncoder(in), in}
		go func() {
			dec := gob.NewDecoder(out)
			for {
				var m toParent
				err := dec.Decode(&m)
				select {
				case events <- event{i, m, err}:
				case <-done:
					return
				}
				if err != nil {
					return
				}
			}
		}()
	}

	h := t.head
	busy := make([]bool, len(conns))
	next, waiting := make([]int, len(conns)), make([]int, len(conns))
	send := func(i int, m toWorker) error {
		busy[i] = true
		return conns[i].enc.Encode(m)
	}
	idle := func() []int {
		var out []int
		for i, b := range busy {
			if !b {
				out = append(out, i)
			}
		}
		return out
	}
	for i := range next {
		next[i] = -1
	}
	if err := send(0, toWorker{Seed: true, From: cfg.start}); err != nil {
		return nil, err
	}
	h.hungry.Store(int64(len(conns) - 1))

	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	deadline := time.After(cfg.budget)
	for running := true; running; {
		select {
		case <-deadline:
			o.reason = "the time budget of " + cfg.budget.String() + " ran out"
			h.stop.Store(1)
			deadline = nil
		case <-tick.C:
			fmt.Fprintf(os.Stderr, "Progress: %d states generated, %d distinct (%d at rest), %d interruptions or failures deep, %s\n",
				h.generated.Load(), h.distinct.Load(), h.idle.Load(), o.level, time.Since(start).Round(time.Second))
		case e := <-events:
			if e.err != nil {
				return nil, fmt.Errorf("worker %d stopped: %w", e.from, e.err)
			}
			switch {
			case e.msg.Violation != nil:
				if o.violation == nil {
					o.violation = e.msg.Violation
				}
			case len(e.msg.Give) > 0:
				free := idle()
				if len(free) == 0 {
					return nil, fmt.Errorf("worker %d gave work nobody asked for", e.from)
				}
				if err := send(free[0], toWorker{Level: o.level, Items: e.msg.Give}); err != nil {
					return nil, err
				}
			case e.msg.Idle:
				busy[e.from], next[e.from], waiting[e.from] = false, e.msg.Next, e.msg.Waiting
				if len(idle()) < len(conns) {
					h.hungry.Add(1)
					continue
				}
				h.hungry.Store(0)
				level := -1
				for _, n := range next {
					if n >= 0 && (level < 0 || n < level) {
						level = n
					}
				}
				if level < 0 || h.stop.Load() != 0 {
					running = false
					continue
				}
				o.level = level
				h.level.Store(int64(level))
				for i := range conns {
					if next[i] == level {
						if err := send(i, toWorker{Level: level}); err != nil {
							return nil, err
						}
					}
				}
				h.hungry.Store(int64(len(idle())))
			}
		}
	}
	o.distinct, o.generated, o.took = h.distinct.Load(), h.generated.Load(), time.Since(start)
	for _, n := range waiting {
		o.waiting += n
	}
	if h.full.Load() != 0 {
		o.reason = fmt.Sprintf("it reached -max-states (%d)", cfg.maxStates)
	}
	if o.violation != nil || o.reason != "" {
		return o, nil
	}
	// ask sends one message to every worker and handles each answer.
	ask := func(msg toWorker, answer func(toParent)) error {
		for _, c := range conns {
			if err := c.enc.Encode(msg); err != nil {
				return err
			}
		}
		for range conns {
			e := <-events
			if e.err != nil {
				return fmt.Errorf("worker %d stopped: %w", e.from, e.err)
			}
			answer(e.msg)
		}
		return nil
	}
	if err := ask(toWorker{Report: true}, func(a toParent) { o.samples = append(o.samples, a.Samples...) }); err != nil {
		return nil, err
	}
	rule, keys, err := trapped(dir, m)
	if err != nil || len(keys) == 0 {
		return o, err
	}
	var best []choice
	if err := ask(toWorker{Find: keys}, func(a toParent) {
		if a.Run != nil && (best == nil || len(a.Run) < len(best)) {
			best = a.Run
		}
	}); err != nil {
		return nil, err
	}
	o.trapped = keys
	o.violation = &Violation{Kind: "unrecoverable", Name: rule}
	for _, c := range best {
		o.violation.Choices = append(o.violation.Choices, uint64(c))
	}
	return o, nil
}
