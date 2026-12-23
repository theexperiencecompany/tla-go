// Package clockcut polls on a timer more often than the clock may move. That
// is a run cut short, not a deadlock.
package clockcut

import "time"

var polls int

//tla:calls 1
func Watch() {
	for range 10 {
		<-time.After(time.Second)
		polls++
	}
}

func Few() bool { return polls <= 10 }

//tla:recoverable
func Finishes() bool { return polls == 10 }
