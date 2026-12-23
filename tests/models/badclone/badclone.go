// Package badclone has a stand-in whose Clone does not copy exactly.
package badclone

type shelf struct {
	Items []string
	N     int
}

func (s *shelf) Clone() *shelf {
	return &shelf{Items: append([]string{}, s.Items...), N: s.N}
}

//tla:env
var stock = &shelf{}

func Count() {
	if stock.N < 3 {
		stock.N++
	}
}

func Put() {
	if len(stock.Items) < 2 {
		stock.Items = append(stock.Items, "a")
	}
}

func Within() bool { return stock.N <= 3 }
