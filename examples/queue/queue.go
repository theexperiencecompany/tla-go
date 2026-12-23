// Package queue passes items between goroutines over a channel and closes it
// when the producers are done.
package queue

import "sync"

var got []int

//tla:calls 1
func Run() {
	items := make(chan int)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() { items <- i })
	}
	go func() {
		wg.Wait()
		close(items)
	}()
	for v := range items {
		got = append(got, v)
	}
	if len(got) != 2 {
		panic("lost an item")
	}
}

// InOrder does not hold: the producers race.
func InOrder() bool { return len(got) == 0 || got[0] == 0 }
