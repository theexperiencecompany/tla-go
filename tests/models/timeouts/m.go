// Package timeouts races an answer against a deadline on the virtual clock.
package timeouts

import (
	"context"
	"errors"
	"time"
)

var result string

//tla:calls 1
func Ask() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	answer := make(chan string, 1)
	go func() {
		time.Sleep(5 * time.Second)
		answer <- "answered"
	}()
	select {
	case r := <-answer:
		result = r
	case <-ctx.Done():
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			panic(ctx.Err())
		}
		result = "timed out"
	}
}

// NeverAnswers holds: the deadline comes four seconds earlier.
func NeverAnswers() bool { return result != "answered" }

func NeverTimesOut() bool { return result != "timed out" }
