// Package build turns a model package into a checker program: it rewrites the
// packages under check, adds the generated description and compiles the lot
// through Go's build overlay, so no file of the project changes.
package build

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/theexperiencecompany/tla-go/internal/instrument"
	"github.com/theexperiencecompany/tla-go/internal/model"
)

type Options struct {
	Model string
	// Instrument lists more package patterns to rewrite.
	Instrument []string
	// Keep is where to leave the rewritten source; empty removes it.
	Keep    string
	Explain bool
}

// Build compiles the checker for a model and returns its path.
func Build(o Options) (bin string, cleanup func(), err error) {
	dir := o.Keep
	remove := func() {}
	if dir == "" {
		if dir, err = os.MkdirTemp("", "tla-go-build-"); err != nil {
			return "", nil, err
		}
		remove = func() { _ = os.RemoveAll(dir) }
	} else if err = os.MkdirAll(dir, 0o755); err != nil {
		return "", nil, err
	}
	defer func() {
		if err != nil {
			remove()
		}
	}()
	if dir, err = filepath.Abs(dir); err != nil {
		return "", nil, err
	}

	pkgs, target, err := load(o)
	if err != nil {
		return "", nil, err
	}
	m, err := model.Read(target)
	if err != nil {
		return "", nil, err
	}
	if o.Explain {
		explain(m)
		return "", remove, nil
	}

	var state, env []types.Object
	for _, v := range m.Vars {
		if v.Env {
			env = append(env, v.Obj)
		} else {
			state = append(state, v.Obj)
		}
	}
	plan := instrument.NewPlan(pkgs, target, state, env)
	for _, v := range m.Vars {
		v.Plain = plan.Plain(v.Obj)
	}
	w := &writer{dir: dir, overlay: map[string]string{}, plan: plan}
	for _, p := range pkgs {
		if p != target {
			if err := w.rewrite(p, nil); err != nil {
				return "", nil, err
			}
		}
	}
	resets, extra := initialisers(target)
	if err := w.rewrite(target, extra); err != nil {
		return "", nil, err
	}
	m.TryLocks = usesTryLock(pkgs)
	source, err := m.Generate(resets)
	if err != nil {
		return "", nil, err
	}
	home := filepath.Dir(target.GoFiles[0])
	if err := w.add(filepath.Join(home, "tla_go_model.go"), []byte(source)); err != nil {
		return "", nil, err
	}
	main := fmt.Sprintf("package main\n\nimport (\n\tmodel %q\n\ttlart %q\n)\n\nfunc main() { tlart.Main(model.TLAGoModel()) }\n",
		target.PkgPath, instrument.RT)
	if err := w.add(filepath.Join(home, "tlagomain", "main.go"), []byte(main)); err != nil {
		return "", nil, err
	}
	spec, err := json.Marshal(map[string]any{"Replace": w.overlay})
	if err != nil {
		return "", nil, err
	}
	overlay := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(overlay, spec, 0o600); err != nil {
		return "", nil, err
	}
	bin = filepath.Join(dir, "check")
	cmd := exec.Command("go", "build", "-overlay", overlay, "-o", bin, target.PkgPath+"/tlagomain")
	cmd.Dir = home
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", nil, fmt.Errorf("compile the checker: %w\n%s", err, out)
	}
	return bin, remove, nil
}

// load type-checks the model and every package of the local modules it uses.
func load(o Options) ([]*packages.Package, *packages.Package, error) {
	list, err := packages.Load(&packages.Config{
		Mode: packages.NeedName | packages.NeedImports | packages.NeedDeps | packages.NeedModule | packages.NeedFiles,
		Dir:  modelDir(o.Model),
	}, ".")
	if err != nil {
		return nil, nil, fmt.Errorf("load %s: %w", o.Model, err)
	}
	if len(list) != 1 || len(list[0].GoFiles) == 0 {
		return nil, nil, fmt.Errorf("%s is not one Go package", o.Model)
	}
	if list[0].Name == "main" {
		return nil, nil, errors.New("a model can't be package main; give it another package name")
	}
	paths := append([]string{}, o.Instrument...)
	packages.Visit(list, nil, func(p *packages.Package) {
		if p.Module != nil && (p.Module.Main || p.Module.Replace != nil && p.Module.Replace.Version == "") && !instrument.Runtime(p.PkgPath) && !outside(p.GoFiles) {
			paths = append(paths, p.PkgPath)
		}
	})
	pkgs, err := packages.Load(&packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedImports |
			packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo | packages.NeedModule,
		Dir: modelDir(o.Model),
	}, paths...)
	if err != nil {
		return nil, nil, fmt.Errorf("type-check: %w", err)
	}
	var target *packages.Package
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			return nil, nil, fmt.Errorf("%s does not compile: %v", p.PkgPath, p.Errors[0])
		}
		if p.PkgPath == list[0].PkgPath {
			target = p
		}
	}
	if target == nil {
		return nil, nil, fmt.Errorf("%s was not loaded", list[0].PkgPath)
	}
	return pkgs, target, nil
}

// outside reports whether a package asks to run as it is, for code that is not
// under check and needs real goroutines, such as a test server.
func outside(files []string) bool {
	for _, f := range files {
		if src, err := os.ReadFile(f); err == nil && strings.Contains(string(src), "\n//tla:outside\n") {
			return true
		}
	}
	return false
}

func usesTryLock(pkgs []*packages.Package) bool {
	for _, p := range pkgs {
		for sel := range p.TypesInfo.Selections {
			if name := sel.Sel.Name; name == "TryLock" || name == "TryRLock" {
				return true
			}
		}
	}
	return false
}

func modelDir(path string) string {
	if strings.HasSuffix(path, ".go") {
		return filepath.Dir(path)
	}
	return path
}

type writer struct {
	plan    *instrument.Plan
	dir     string
	overlay map[string]string
}

func (w *writer) add(path string, content []byte) error {
	out := filepath.Join(w.dir, "src", fmt.Sprintf("%d-%s", len(w.overlay), filepath.Base(path)))
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	w.overlay[path] = out
	return os.WriteFile(out, content, 0o600)
}

func (w *writer) rewrite(p *packages.Package, extra func(*instrument.File, *ast.File) string) error {
	for i, file := range p.Syntax {
		path := p.CompiledGoFiles[i]
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		f := instrument.New(p.Fset, p.TypesInfo, file, src, w.plan)
		add := ""
		if extra != nil {
			add = extra(f, file)
		}
		out := f.Rewrite(add)
		if string(out) != string(src) {
			if err := w.add(path, out); err != nil {
				return err
			}
		}
	}
	return nil
}

// initialisers writes, for each package variable, a function that repeats its
// initialiser, next to the original so the same imports apply. It returns the
// calls in Go's initialisation order.
func initialisers(p *packages.Package) ([]string, func(*instrument.File, *ast.File) string) {
	var calls []string
	set := map[string]bool{}
	names := make([]string, len(p.TypesInfo.InitOrder))
	for i, init := range p.TypesInfo.InitOrder {
		names[i] = fmt.Sprintf("tlaReset%d", i)
		for _, v := range init.Lhs {
			set[v.Name()] = true
		}
	}
	for _, name := range p.Types.Scope().Names() {
		if ast.IsExported(name) || !set[name] {
			if _, ok := p.Types.Scope().Lookup(name).(interface{ IsField() bool }); ok && !set[name] {
				calls = append(calls, "tlart.Zero(&"+name+")")
			}
		}
	}
	for _, n := range names {
		calls = append(calls, n+"()")
	}
	return calls, func(f *instrument.File, file *ast.File) string {
		out := ""
		for i, init := range p.TypesInfo.InitOrder {
			if init.Rhs.Pos() < file.FileStart || init.Rhs.Pos() > file.FileEnd {
				continue
			}
			var lhs []string
			for _, v := range init.Lhs {
				lhs = append(lhs, v.Name())
			}
			out += fmt.Sprintf("\nfunc %s() { %s = %s }\n", names[i], strings.Join(lhs, ", "), f.Expr(init.Rhs))
		}
		return out
	}
}

func explain(m *model.Model) {
	fmt.Println("State:")
	for _, v := range m.Vars {
		note := ""
		if v.Env {
			note = "  (env: the code reaches it only inside tla.Call)"
		}
		fmt.Printf("  %s %s%s\n", v.Name, v.Obj.Type(), note)
	}
	fmt.Println("Actions:")
	for _, a := range m.Actions {
		fmt.Printf("  %s\n", a.Name)
	}
	fmt.Println("Rules:")
	for _, r := range m.Rules {
		fmt.Printf("  %s\n", r.Name)
	}
}
