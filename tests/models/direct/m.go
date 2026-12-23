// Package direct has an action read a stand-in without tla.Call and act on it
// later. "a taken, b dropped" and "b taken, a dropped" look the same from the
// outside, and must still be told apart.
package direct

import "github.com/theexperiencecompany/tla-go/tla"

type inbox struct{ Waiting []string }

func (i *inbox) take() string {
	if len(i.Waiting) == 0 {
		return ""
	}
	m := i.Waiting[0]
	i.Waiting = i.Waiting[1:]
	return m
}

//tla:env
var mail = &inbox{Waiting: []string{"a", "b"}}

var last string

func Handle() {
	m := mail.take()
	if m == "" || tla.Choose("drop it", false, true) {
		return
	}
	tla.Yield("thinks")
	last = m
}

func Known() bool { return last == "" || last == "a" || last == "b" }
