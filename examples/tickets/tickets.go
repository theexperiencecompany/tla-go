// Package tickets sells one ticket to buyers who arrive together. The lock is
// held across the payment, so it is never sold twice.
package tickets

import (
	"sync"

	"github.com/theexperiencecompany/tla-go/tla"
)

var (
	mu      sync.Mutex
	tickets = 1
	sold    int
)

//tla:calls 3
func Buy() {
	mu.Lock()
	defer mu.Unlock()
	if tickets == 0 {
		return
	}
	if err := tla.Do(tla.Write("charge the card"), func() error { return nil }); err != nil {
		return
	}
	tickets--
	sold++
}

func NeverOversold() bool { return sold <= 1 && tickets >= 0 }
