// Package crash moves money in two writes with a crash allowed between them.
package crash

import "github.com/theexperiencecompany/tla-go/tla"

//tla:env
var bank = &struct{ A, B int }{A: 1}

//tla:calls 1
func Transfer() {
	_ = tla.Do(tla.Write("debit"), func() error { bank.A--; return nil })
	_ = tla.Do(tla.Write("credit"), func() error { bank.B++; return nil })
}

//tla:crash
//tla:calls 1
func Restart() {}

//tla:atrest
func NothingLost() bool { return bank.A+bank.B == 1 }
