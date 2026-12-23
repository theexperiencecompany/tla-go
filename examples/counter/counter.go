// Package counter is the smallest model: one variable, one action, one rule.
package counter

var count = 0

func Increment() {
	if count == 5 {
		return
	}
	count++
}

func Small() bool { return count < 3 }
