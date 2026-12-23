// Package clone has a stand-in that can copy itself; saved states must not
// share anything with the one that goes on.
package clone

type shelf struct{ Items map[string]int }

func (s *shelf) Clone() *shelf {
	c := &shelf{Items: map[string]int{}}
	for k, v := range s.Items {
		c.Items[k] = v
	}
	return c
}

//tla:env
var stock = &shelf{Items: map[string]int{}}

func Put(what string) {
	if stock.Items[what] < 3 {
		stock.Items[what]++
	}
}

func Within() bool { return stock.Items["a"] <= 3 && stock.Items["b"] <= 3 }
