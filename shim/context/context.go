// Package context stands in for the standard context package in checked code:
// deadlines follow the virtual clock.
package context

import (
	real "context"
	"time"

	"github.com/theexperiencecompany/tla-go/rt"
)

type (
	Context         = real.Context
	CancelFunc      = real.CancelFunc
	CancelCauseFunc = real.CancelCauseFunc
)

var (
	Canceled         = real.Canceled
	DeadlineExceeded = real.DeadlineExceeded
)

func Background() Context                                  { return real.Background() }
func TODO() Context                                        { return real.TODO() }
func WithValue(p Context, k, v any) Context                { return real.WithValue(p, k, v) }
func WithoutCancel(p Context) Context                      { return real.WithoutCancel(p) }
func WithCancel(p Context) (Context, CancelFunc)           { return real.WithCancel(p) }
func WithCancelCause(p Context) (Context, CancelCauseFunc) { return real.WithCancelCause(p) }

func Cause(c Context) error {
	if c.Err() != nil && real.Cause(c) == errDeadline {
		return DeadlineExceeded
	}
	return real.Cause(c)
}

func AfterFunc(c Context, f func()) (stop func() bool) {
	done, stopped := c.Done(), make(chan struct{})
	ran, off := false, false
	rt.Go(func() {
		if rt.Select(false, rt.CaseRecv(done), rt.CaseRecv(stopped)) == 0 && !off {
			ran = true
			f()
		}
	})
	return func() bool {
		if ran || off {
			return false
		}
		off = true
		rt.Close(stopped)
		return true
	}
}

type deadlineError struct{}

func (deadlineError) Error() string { return "context deadline exceeded" }

var errDeadline error = deadlineError{}

// timerCtx is a cancellable context the virtual clock cancels.
type timerCtx struct {
	Context
	at time.Time
}

func (c *timerCtx) Deadline() (time.Time, bool) { return c.at, true }

func (c *timerCtx) Err() error {
	if c.Context.Err() != nil && real.Cause(c.Context) == errDeadline {
		return DeadlineExceeded
	}
	return c.Context.Err()
}

func WithTimeout(p Context, d time.Duration) (Context, CancelFunc) {
	return WithDeadline(p, rt.Now().Add(d))
}

func WithDeadline(p Context, at time.Time) (Context, CancelFunc) {
	if cur, ok := p.Deadline(); ok && cur.Before(at) {
		return WithCancel(p)
	}
	inner, cancel := real.WithCancelCause(p)
	t := rt.NewTimer(at.Sub(rt.Now()), func() { cancel(errDeadline) })
	return &timerCtx{inner, at}, func() {
		t.Stop()
		cancel(Canceled)
	}
}
