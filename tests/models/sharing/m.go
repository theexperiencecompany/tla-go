// Package sharing has goroutines share a captured map under a lock.
package sharing

import "sync"

var total int

//tla:calls 2
func Sum() {
	var mu sync.Mutex
	var wg sync.WaitGroup
	seen := map[int]bool{}
	for i := range 3 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			mu.Lock()
			defer mu.Unlock()
			seen[n] = true
		}(i)
	}
	wg.Wait()
	total = len(seen)
}

func AllCounted() bool { return total == 0 || total == 3 }
