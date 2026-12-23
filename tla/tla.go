// Package tla is what a tla-go model imports.
//
// A model is a Go package. Its package variables are the state, its exported
// functions that change them are the actions, and its exported functions with
// no parameters that return bool are the rules. tla-go starts the actions in
// every order, with every argument, and checks the rules after every step.
package tla

import (
	"time"

	"github.com/theexperiencecompany/tla-go/rt"
)

// Errors an injected failure returns.
var (
	ErrUnavailable = rt.ErrUnavailable
	ErrTimeout     = rt.ErrTimeout
)

// Op names one operation of a stand-in, for traces.
type Op struct {
	what           string
	args           []any
	read, reliable bool
}

// Write is an operation with an effect. It may fail before the effect
// (ErrUnavailable) or after it (ErrTimeout).
func Write(what string, args ...any) Op { return Op{what: what, args: args} }

// Read is an operation without an effect. It may fail with ErrUnavailable.
func Read(what string, args ...any) Op { return Op{what: what, args: args, read: true} }

// Reliable is op without injected failures.
func (o Op) Reliable() Op {
	o.reliable = true
	return o
}

// Call performs one operation of a stand-in in a single step. Any other
// goroutine may run before it.
func Call[T any](op Op, fn func() (T, error)) (T, error) {
	return rt.Call(op.what, op.args, op.read, op.reliable, fn)
}

// Do is Call for an operation that returns only an error.
func Do(op Op, fn func() error) error {
	_, err := rt.Call(op.what, op.args, op.read, op.reliable, func() (struct{}, error) { return struct{}{}, fn() })
	return err
}

// Yield is a point where any other goroutine may run.
func Yield(what string, args ...any) { rt.Yield(what, args...) }

// Choose returns one of the options; tla-go tries each. It may be used inside
// a Call, which still happens in one step.
func Choose[T any](what string, options ...T) T { return rt.Choose(what, options) }

// Maybe reports whether something outside the system happened, such as a user
// pushing a commit; tla-go tries both. Call it where the code would notice,
// inside a stand-in's Call, rather than as an action of its own: the same
// behaviours are covered with far fewer states.
func Maybe(what string, args ...any) bool { return rt.Maybe(what, args) }

// Advance moves the virtual clock, for deadlines code reads with time.Now.
func Advance(d time.Duration) { rt.Advance(d) }
