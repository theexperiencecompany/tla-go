package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type answer struct {
	verdict string // "ok", "Good", "deadlock", or an error
	reached []string
}

func main() {
	from := flag.Uint64("from", 0, "first seed")
	to := flag.Uint64("to", 40, "seed after the last")
	jobs := flag.Int("jobs", 4, "programs checked at once")
	jar := flag.String("tlc", os.Getenv("TLA2TOOLS"), "path to tla2tools.jar")
	tool := flag.String("tool", "tla-go", "the tla-go command")
	keep := flag.String("keep", "", "directory to leave disagreeing programs in")
	flag.Parse()
	if *jar == "" {
		fmt.Fprintln(os.Stderr, "fuzz: set -tlc or TLA2TOOLS to tla2tools.jar")
		os.Exit(2)
	}
	seeds := make(chan uint64)
	var wg sync.WaitGroup
	var bad atomic.Int64
	var mu sync.Mutex
	verdicts := map[string]int{}
	for range *jobs {
		wg.Go(func() {
			for seed := range seeds {
				text, verdict := compare(seed, *tool, *jar, *keep)
				mu.Lock()
				verdicts[verdict]++
				if text != "" {
					bad.Add(1)
					fmt.Printf("seed %d: DISAGREE\n%s\n", seed, text)
				}
				mu.Unlock()
			}
		})
	}
	for s := *from; s < *to; s++ {
		seeds <- s
	}
	close(seeds)
	wg.Wait()
	fmt.Printf("%d programs, %d disagreements, TLC's verdicts: %v\n", *to-*from, bad.Load(), verdicts)
	if bad.Load() > 0 {
		os.Exit(1)
	}
}

// compare checks one program both ways and describes any difference.
func compare(seed uint64, tool, jar, keep string) (diff, verdict string) {
	p := generate(seed)
	// The model has to live in this module to import tla.
	name := fmt.Sprintf("fuzz%d", seed)
	dir := filepath.Join("internal", "fuzz", "tmp", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err.Error(), "error"
	}
	defer os.RemoveAll(dir)
	files := map[string]string{
		"model.go": p.goSource(name), "Spec.tla": p.tlaSource(), "Spec.cfg": "SPECIFICATION Spec\nINVARIANT Good\n",
		"All.cfg": "SPECIFICATION Spec\n",
	}
	for f, text := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(text), 0o600); err != nil {
			return err.Error(), "error"
		}
	}
	// A program can break both ways, so each is asked about on its own.
	for _, deadlock := range []bool{false, true} {
		got := runTool(tool, dir, p, deadlock)
		if got.verdict == "too big" {
			return "", got.verdict
		}
		want := runTLC(jar, dir, deadlock)
		if want.verdict == "too big" {
			return "", want.verdict
		}
		verdict += " " + want.verdict
		if want.verdict == got.verdict && (want.verdict != "ok" || slices.Equal(want.reached, got.reached)) {
			continue
		}
		if keep != "" {
			_ = os.CopyFS(filepath.Join(keep, name), os.DirFS(dir))
		}
		return fmt.Sprintf("  TLC:    %s, reached %v\n  tla-go: %s, reached %v", want.verdict, want.reached, got.verdict, got.reached), verdict
	}
	return "", verdict
}

var stateLine = regexp.MustCompile(`(?m)^/\\ ([xy]) = (\d)$`)

func runTLC(jar, dir string, deadlock bool) answer {
	args := []string{"-XX:+UseSerialGC", "-Xmx1g", "-cp", jar, "tlc2.TLC", "-workers", "1", "-noTE", "-dump", "states", "-metadir", "meta"}
	if deadlock {
		args = append(args, "-config", "All.cfg")
	} else {
		args = append(args, "-deadlock")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "java", append(args, "Spec")...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	text := string(out)
	if ctx.Err() != nil {
		return answer{verdict: "too big"}
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return answer{verdict: err.Error()}
	}
	a := answer{}
	switch {
	case strings.Contains(text, "Invariant Good is violated"):
		a.verdict = "Good"
	case strings.Contains(text, "Deadlock reached"):
		a.verdict = "deadlock"
	case strings.Contains(text, "No error has been found"):
		a.verdict = "ok"
	default:
		a.verdict = "TLC failed: " + text
		return a
	}
	dump, err := os.ReadFile(filepath.Join(dir, "states.dump"))
	if err != nil {
		return answer{verdict: err.Error()}
	}
	seen := map[string]bool{}
	x := ""
	for _, m := range stateLine.FindAllStringSubmatch(string(dump), -1) {
		if m[1] == "x" {
			x = m[2]
		} else {
			seen[x+" "+m[2]] = true
		}
	}
	a.reached = sorted(seen)
	return a
}

func runTool(tool, dir string, p *program, deadlock bool) answer {
	reached, err := filepath.Abs(filepath.Join(dir, "reached"))
	if err != nil {
		return answer{verdict: err.Error()}
	}
	_ = os.Remove(reached)
	cmd := exec.Command(tool, "-deadlock="+fmt.Sprint(deadlock), "-workers", "2", "-max-states", "300000", "-time", "20s", "-max-tasks", "9", "-max-faults", fmt.Sprint(p.faults), "./"+dir)
	cmd.Env = append(os.Environ(), "REACHED="+reached)
	if deadlock {
		cmd.Env = append(cmd.Env, "IGNORE_GOOD=1")
	}
	out, _ := cmd.CombinedOutput()
	text := string(out)
	a := answer{}
	switch {
	case strings.Contains(text, "Invariant Good is violated"):
		a.verdict = "Good"
	case strings.Contains(text, "Deadlock reached"):
		a.verdict = "deadlock"
	case strings.Contains(text, "No error has been found"):
		a.verdict = "ok"
	case strings.Contains(text, "the search did not finish"):
		a.verdict = "too big"
	default:
		a.verdict = "tla-go failed: " + text
		return a
	}
	f, err := os.Open(reached)
	if err != nil {
		return answer{verdict: err.Error()}
	}
	defer f.Close()
	seen := map[string]bool{}
	for sc := bufio.NewScanner(f); sc.Scan(); {
		seen[sc.Text()] = true
	}
	a.reached = sorted(seen)
	return a
}

func sorted(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
