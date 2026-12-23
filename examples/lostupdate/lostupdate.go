// Package lostupdate has two requests that read a counter, pause, and write it
// back plus one. One of the two increments is lost.
package lostupdate

import "github.com/theexperiencecompany/tla-go/tla"

var count, finished int

//tla:calls 2
func Increment() {
	seen := count
	tla.Yield("waits for the network")
	count = seen + 1
	finished++
}

func CountsEveryIncrement() bool { return count == finished }
