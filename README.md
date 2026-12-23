# tla-go

**Find the bugs your Go tests miss.**

A test checks one order of events. tla-go runs your real, compiled Go code in *every* order: every order of calls, every goroutine interleaving, a failure at every call to a database or an API, a crash at every step. When a rule you wrote can break, it prints the steps that break it.

tla-go is the Go sibling of [tla-py](https://github.com/theexperiencecompany/tla-py) and [TLA-ts](https://github.com/aidenybai/tla-ts).

## Example

```go
// Package lostupdate has two requests that read a counter, pause, and write it back plus one.
package lostupdate

import "github.com/theexperiencecompany/tla-go/tla"

var count, finished int // the state

//tla:calls 2
func Increment() { // an action
	seen := count
	tla.Yield("waits for the network")
	count = seen + 1
	finished++
}

func CountsEveryIncrement() bool { return count == finished } // the rule
```

```text
$ tla-go ./examples/lostupdate
Error: Invariant CountsEveryIncrement is violated.
…
State 2: <Increment() [1]>
State 3: <Increment() [2]>
State 4: <Increment() [2]: waits for the network>
  count = 1
  finished = 1
State 5: <Increment() [1]: waits for the network>
  finished = 2  (was 1)
```

## Install

```shell
go install github.com/theexperiencecompany/tla-go/cmd/tla-go@latest
go get github.com/theexperiencecompany/tla-go   # in the module that holds the model
tla-go ./path/to/model
```

## Writing a model

A model is a Go package. tla-go reads three things from it.

| In the file | Means |
|---|---|
| Package variables | The state |
| Exported functions | Actions: tla-go starts them in every order, with every argument |
| Exported functions with no parameters that return `bool` | Rules, checked after every step |
| `func Init()` | Finishes the first state; may use `tla.Choose` |

Arguments take every value of their type: both booleans, a few numbers and strings, **every declared constant of a named type**, every combination of a struct's fields. `//tla:values n 99 100 101` lists them yourself.

| Directive | Means |
|---|---|
| `//tla:calls 2` | the action happens at most twice in a run |
| `//tla:single` | never two of these at once |
| `//tla:crash` | the process dies at any moment: every goroutine is killed, then this function runs |
| `//tla:external` | something a user or another system does |
| `//tla:recoverable` (on a rule) | the rule need not hold now, but the system must always be able to get to where it does, without failures or outside help |
| `//tla:atrest` (on a rule) | checked only when nothing is running |
| `//tla:outside` (above a package clause) | leave this package as it is: it is a helper that needs real goroutines, not code under check |
| `//tla:env` (on a variable) | a stand-in, such as a fake database: the code under check reaches it only inside `tla.Call` |

If a variable's type has a method `Clone() T` that copies everything it holds, tla-go saves states at rest with it instead of repeating the run that led to them. That is much faster for a model with a large state. A copy that is not exact is reported, never used.

### Real code

Import your code and call it. Goroutines, channels, `select`, `sync`, `sync/atomic`, `time` and `context` are put under tla-go's control when it builds the checker, through Go's build overlay. No file of yours changes.

Replace what is outside the process with a stand-in whose methods go through `tla.Call`:

```go
func (s *Store) SetNX(key string) (bool, error) {
	return tla.Call(tla.Write("SETNX", key), func() (bool, error) {
		if s.keys[key] {
			return false, nil
		}
		s.keys[key] = true
		return true, nil
	})
}
```

Each call happens in one step. Any other goroutine can run before it, and it can fail before it takes effect (`tla.ErrUnavailable`) or after (`tla.ErrTimeout`: it worked, but the answer was lost). `tla.Read` marks a call without an effect and `.Reliable()` one that never fails.

`tla.Maybe("the author pushed")` decides something from outside at the moment the code would notice it. That covers the same behaviours as an action of its own with far fewer states.

## How it works

1. **It runs the code, compiled.** There is no translation to get wrong. One goroutine runs at a time and hands over at each lock, channel operation, stand-in call or `tla.Yield`; the search picks who goes next.
2. **Simplest failure first.** Runs are searched by how unusual they are, counting interruptions, failures and crashes. The first violation is one of the simplest, and tla-go then drops every step it does not need.
3. **Equal states are searched once.** What a goroutine will do next depends on what it has seen, so its history is part of the state. When a function returns, what it saw is forgotten except through its results and arguments.
4. **Every core.** Workers are processes that share one table of seen states in memory.

### Why you can trust an answer

- A violation is a run of your real code, and `-replay` repeats it.
- Every run it repeats must reach the same state again. If something outside its control (a random number, a package variable the model doesn't know) changes the result, it stops and says so.
- After a pass it takes states it merged, continues from both ways of reaching them, and compares. A wrong merge fails the check.
- `internal/fuzz` writes random concurrent programs both as Go and as TLA+, and compares the verdict and every reachable state with TLC, the reference checker.

## Limits

- A pass covers the values, calls, failures and crashes you allowed (`tla-go -h`), and nothing beyond them.
- It switches goroutines only at synchronisation and stand-in calls. Two goroutines touching memory without either is a data race: use `go test -race` for those.
- It does not translate Go to TLA+, and it does not check TLA+ specs. tla-py and TLA-ts do.
- "Every request eventually finishes" can't be written directly yet; `//tla:recoverable` covers "it can always still finish".
- Map iteration follows one fixed order, so a bug that depends on Go's random order is not found.
- A package that starts goroutines or reads the clock itself must be named with `-instrument`.

## Developing

```shell
go test ./...                                                       # models with known answers
go run ./internal/fuzz -tlc tla2tools.jar -tool tla-go -to 150      # random programs against TLC
```

Every bug fix ships a test that failed before it. A change to `rt` or `internal/instrument` must keep the fuzzer at 0 disagreements. Three environment variables help find a wrong merge or a slow spot: `TLA_GO_WATCH=<fingerprint>` audits one state, `TLA_GO_KEEP_GRAPH=<dir>` keeps the state graph, `TLA_GO_CPUPROFILE=<file>` profiles one worker.

MIT licence.
