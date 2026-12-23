// Package panics writes to a nil map in the second of two calls.
package panics

var m = map[string]int{}

func Forget() { m = nil }

func Set() { m["a"] = 1 }

func Fine() bool { return true }
