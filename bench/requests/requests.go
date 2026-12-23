// Package requests is requests.py for tla-go: three requests that each claim a
// key in a store, then write twice, with one call allowed to fail.
package requests

import "github.com/theexperiencecompany/tla-go/tla"

type store struct{ Keys map[string]int }

func (s *store) Incr(key string) (int, error) {
	return tla.Call(tla.Write("INCR", key), func() (int, error) {
		s.Keys[key]++
		return s.Keys[key], nil
	})
}

//tla:env
var db = &store{Keys: map[string]int{}}

//tla:calls 3
func Request() {
	n, err := db.Incr("claims")
	if err != nil || n > 2 {
		return
	}
	if _, err := db.Incr("started"); err != nil {
		return
	}
	_, _ = db.Incr("done")
}

func Bounded() bool { return db.Keys["done"] <= db.Keys["started"] }
