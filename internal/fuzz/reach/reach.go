// Package reach writes down the states a fuzzed model visits. It lives outside
// the model, so its memory is not part of the model's state.
package reach

import (
	"fmt"
	"os"
)

// IgnoreGood turns the fuzzed rule off, to look for deadlocks alone.
var IgnoreGood = os.Getenv("IGNORE_GOOD") != ""

var seen = map[[2]int]bool{}

// Record appends a state to the file $REACHED once per process.
func Record(x, y int) bool {
	if s := [2]int{x, y}; !seen[s] {
		seen[s] = true
		f, err := os.OpenFile(os.Getenv("REACHED"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			panic(err)
		}
		fmt.Fprintln(f, x, y)
		if err := f.Close(); err != nil {
			panic(err)
		}
	}
	return true
}
