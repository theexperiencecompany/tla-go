// Command tla-go checks a model written in Go against every order of its
// actions, every interleaving of its goroutines and every injected failure.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/theexperiencecompany/tla-go/internal/build"
)

const usage = `tla-go checks Go code against every order of calls, goroutines and failures.

  tla-go [flags] ./path/to/model

  -instrument pattern   also control goroutines, locks and time in these packages
                        (the main module's packages always are)
  -keep dir             write the rewritten source to dir
  -explain              list the state, actions and rules, and check nothing

  -max-tasks 2          actions running at once
  -max-faults 1         failing calls in one run
  -max-clock 3          times the clock may move in one run
  -max-states 20000000  stop after this many distinct states
  -time 1h              stop searching after this long
  -deadlock=false       don't report goroutines that wait forever
  -workers N            worker processes (default: every core)
  -replay run           repeat the run a violation printed
  -from run             search onward from where a printed run ends
  -full-state           print every variable at every step

Exit codes: 0 no error, 1 a rule is broken, 2 the check could not run, 3 it did not finish.
`

func main() {
	opts := build.Options{}
	var pass []string
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		a := args[i]
		value := func() string {
			i++
			if i >= len(args) {
				fatal(fmt.Errorf("%s needs a value", a))
			}
			return args[i]
		}
		switch {
		case a == "-h" || a == "-help" || a == "--help":
			fmt.Print(usage)
			return
		case a == "-instrument":
			opts.Instrument = append(opts.Instrument, value())
		case a == "-keep":
			opts.Keep = value()
		case a == "-explain":
			opts.Explain = true
		case a == "-full-state":
			pass = append(pass, a)
		case strings.HasPrefix(a, "-") && strings.Contains(a, "="):
			pass = append(pass, a)
		case strings.HasPrefix(a, "-"):
			pass = append(pass, a, value())
		case opts.Model == "":
			opts.Model = a
		default:
			fatal(fmt.Errorf("one model at a time: %s and %s", opts.Model, a))
		}
	}
	if opts.Model == "" {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	bin, cleanup, err := build.Build(opts)
	if err != nil {
		fatal(err)
	}
	if opts.Explain {
		return
	}
	cmd := exec.Command(bin, pass...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	cleanup()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		os.Exit(exit.ExitCode())
	case err != nil:
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "tla-go:", err)
	os.Exit(2)
}
