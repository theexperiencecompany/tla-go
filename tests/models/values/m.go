// Package values takes one argument of most kinds.
package values

type Level int

const (
	Low Level = iota + 1
	High
)

type Order struct {
	Level Level
	Rush  bool
}

var (
	last  Order
	names []string
	pick  int
)

func Place(o Order)    { last = o }
func Name(ns []string) { names = ns }

//tla:values n 10 20
func Pick(n int) { pick = n }

func KnownLevels() bool { return last.Level >= 0 && last.Level <= High }
func ShortLists() bool  { return len(names) <= 2 }
func OnlyListed() bool  { return pick == 0 || pick == 10 || pick == 20 }
