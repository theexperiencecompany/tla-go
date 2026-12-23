package rt

import (
	"fmt"
	"slices"
	"time"
)

// Timer is something that happens at a moment of the virtual clock.
type Timer struct {
	at     int64
	fn     func()
	active bool
	epoch  uint64
}

// Now is the virtual time. It moves only when the search moves it.
func Now() time.Time {
	if theSched == nil {
		return clockStart
	}
	if running() {
		theSched.saw(theSched.cur, uint64(theSched.now))
	}
	return clockStart.Add(time.Duration(theSched.now))
}

// NewTimer arranges for fn to run in the scheduler once d has passed. fn must
// not block.
func NewTimer(d time.Duration, fn func()) *Timer {
	t := &Timer{fn: fn}
	t.Reset(d)
	return t
}

// AfterFunc runs fn in its own goroutine once d has passed.
func AfterFunc(d time.Duration, fn func()) *Timer {
	if !running() {
		panic(outside("time.AfterFunc"))
	}
	s, p := theSched, theSched.cur
	p.kids++
	label := mix3(p.label, uint64(p.kids), 11)
	path := fmt.Sprintf("%s.%d", p.path, p.kids)
	runs := 0
	return NewTimer(d, func() {
		runs++
		s.spawn(fmt.Sprintf("%s:%d", path, runs), label, -1, nil, mix(label, uint64(runs)), fn)
	})
}

func (t *Timer) tlaHash(w *walker) {
	w.add(uint64(t.at))
	w.add(b2u(t.active))
}

// Reset arms the timer again and reports whether it was armed.
func (t *Timer) Reset(d time.Duration) bool {
	s := theSched
	was := t.Stop()
	if dying() {
		return was
	}
	t.at, t.active, t.epoch = s.now+int64(max(d, 0)), true, s.epoch
	s.timers = append(s.timers, t)
	return was
}

// Stop disarms the timer and reports whether it was armed.
func (t *Timer) Stop() bool {
	s := theSched
	was := t.active && t.epoch == s.epoch
	t.active = false
	s.timers = slices.DeleteFunc(s.timers, func(o *Timer) bool { return o == t })
	return was
}

func (s *sched) nextTimer() *Timer {
	var next *Timer
	for _, t := range s.timers {
		if next == nil || t.at < next.at {
			next = t
		}
	}
	return next
}

// fire runs every timer that is due.
func (s *sched) fire() {
	for {
		t := s.nextTimer()
		if t == nil || t.at > s.now {
			return
		}
		t.Stop()
		t.fn()
	}
}

// Advance moves the virtual clock forward; for models of a deadline that code
// reads from the clock rather than waits for.
func Advance(d time.Duration) {
	s := theSched
	s.now += int64(d)
	s.fire()
}

// Sleep blocks until d has passed.
func Sleep(d time.Duration) {
	if d <= 0 {
		Yield("sleeps")
		return
	}
	if !running() {
		panic(outside("time.Sleep"))
	}
	theSched.cur.locked = false
	woken := false
	NewTimer(d, func() { woken = true })
	theSched.parkHere(parking{what: "sleeps " + d.String(), ready: func() bool { return woken }})
}

// Zero gives a variable without an initialiser its zero value.
func Zero[T any](p *T) {
	var zero T
	*p = zero
}
