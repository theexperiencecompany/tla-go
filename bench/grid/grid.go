// Package grid is a state space of 21^4 = 194,481 states with nothing to find:
// it measures the search itself.
package grid

var a, b, c, d int

const top = 20

func A() {
	if a < top {
		a++
	}
}

func B() {
	if b < top {
		b++
	}
}

func C() {
	if c < top {
		c++
	}
}

func D() {
	if d < top {
		d++
	}
}

func Fine() bool { return a <= top }
