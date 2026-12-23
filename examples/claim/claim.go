// Package claim takes a lock in a store before doing a job. When the store
// answers too late, the job is never done and the claim is never given back.
package claim

import "github.com/theexperiencecompany/tla-go/tla"

type store struct{ keys map[string]bool }

func (s *store) SetNX(key string) (bool, error) {
	return tla.Call(tla.Write("SETNX", key), func() (bool, error) {
		if s.keys[key] {
			return false, nil
		}
		s.keys[key] = true
		return true, nil
	})
}

//tla:env
var redis = &store{keys: map[string]bool{}}

var done bool

// Deliver may be retried forever.
func Deliver() {
	won, err := redis.SetNX("job")
	if err != nil || !won {
		return
	}
	done = true
}

// JobGetsDone must stay possible: a retry has to be able to finish the job.
//
//tla:recoverable
func JobGetsDone() bool { return done }
