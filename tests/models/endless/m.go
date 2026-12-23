// Package endless has an action that never ends once the count is two.
package endless

var n int

func Add() {
	for n == 2 {
	}
	n++
}

func Fine() bool { return true }
