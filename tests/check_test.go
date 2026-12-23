// Package tests runs the command on small models whose answers are known.
package tests

import (
	"bytes"
	"errors"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var tool string

func TestMain(m *testing.M) {
	dir, err := filepath.Abs(filepath.Join("..", "dist"))
	if err != nil {
		panic(err)
	}
	tool = filepath.Join(dir, "tla-go")
	if out, err := exec.Command("go", "build", "-o", tool, "../cmd/tla-go").CombinedOutput(); err != nil {
		panic(string(out))
	}
	m.Run()
}

func check(t *testing.T, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(tool, append([]string{"-workers", "2"}, args...)...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return out.String(), cmd.ProcessState.ExitCode()
}

func TestVerdicts(t *testing.T) {
	const pass = "No error has been found"
	for _, c := range []struct {
		model string
		args  []string
		code  int
		want  []string
	}{
		{model: "../examples/counter", code: 1, want: []string{"Invariant Small is violated", "State 4: <Increment() [1]>"}},
		{model: "../examples/lostupdate", code: 1, want: []string{"Invariant CountsEveryIncrement is violated"}},
		{model: "../examples/tickets", want: []string{pass}},
		{model: "../examples/claim", code: 1, want: []string{"Property JobGetsDone is violated", "TIMES OUT, it did take effect"}},
		{model: "../examples/claim", args: []string{"-max-faults", "0"}, want: []string{pass}},
		{model: "../examples/queue", code: 1, want: []string{"Invariant InOrder is violated"}},
		{model: "models/selects", code: 1, want: []string{"Invariant NeverStops is violated"}},
		{model: "models/timeouts", code: 1, want: []string{"Invariant NeverTimesOut is violated", "time passes to +1s"}},
		{model: "models/panics", code: 1, want: []string{"Panic: assignment to entry in nil map", "panics/m.go:8"}},
		{model: "models/crash", args: []string{"-max-faults", "0"}, code: 1, want: []string{"Invariant NothingLost is violated", "<Restart()"}},
		{model: "models/values", want: []string{pass}},
		{model: "models/sharing", args: []string{"-max-tasks", "1"}, want: []string{pass}},
		{model: "models/condition", want: []string{pass}},
		{model: "models/clockcut", want: []string{pass, "Warning: some runs had timers left"}},
		{model: "models/clockcut", args: []string{"-max-clock", "20"}, want: []string{pass}},
		{model: "models/endless", code: 2, want: []string{"a step has not ended after", "endless.Add"}},
		{model: "models/badclone", code: 2, want: []string{"a copy is not exact"}},
		{model: "models/clone", want: []string{pass, " 64 distinct states"}},
		{model: "models/direct", want: []string{pass}},
	} {
		t.Run(c.model+strings.Join(c.args, ""), func(t *testing.T) {
			t.Parallel()
			out, code := check(t, append(c.args, "./"+c.model)...)
			if code != c.code {
				t.Errorf("exit code %d, want %d", code, c.code)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("output lacks %q", w)
				}
			}
			if t.Failed() {
				t.Log(out)
			}
		})
	}
}

var replayLine = regexp.MustCompile(`-replay (\S+)`)

func TestReplayRepeatsTheViolation(t *testing.T) {
	out, _ := check(t, "./../examples/lostupdate")
	m := replayLine.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no replay line in:\n%s", out)
	}
	again, code := check(t, "-replay", m[1], "./../examples/lostupdate")
	if code != 1 || !strings.Contains(again, "Invariant CountsEveryIncrement is violated") {
		t.Fatalf("replay exited %d:\n%s", code, again)
	}
}

func TestWorkersAgree(t *testing.T) {
	states := regexp.MustCompile(`(\d+) distinct states`)
	count := map[string]bool{}
	for _, n := range []string{"1", "3"} {
		out, code := check(t, "-workers", n, "./models/sharing")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		count[states.FindStringSubmatch(out)[1]] = true
	}
	if len(count) != 1 {
		t.Fatalf("1 and 3 workers found different numbers of states: %v", count)
	}
}
