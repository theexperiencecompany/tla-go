// Package model reads a model package and writes the code that describes it to
// the runtime: its state, actions, rules and the values each argument takes.
package model

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

// Bounds on the values tried for a parameter that lists none.
const (
	maxLen    = 2
	maxValues = 5000
)

// Model is what the package declares.
type Model struct {
	Pkg     *packages.Package
	Vars    []*Var
	Actions []*Func
	Rules   []*Func
	Init    *Func
	// TryLocks is passed on to the runtime.
	TryLocks bool
}

type Var struct {
	Name string
	Env  bool
	// Plain is passed on to the runtime.
	Plain bool
	Obj   *types.Var
}

type Func struct {
	Name       string
	Decl       *ast.FuncDecl
	Directives map[string][]string
	Values     map[string][]string
}

// Read finds the model's parts.
func Read(pkg *packages.Package) (*Model, error) {
	m := &Model{Pkg: pkg}
	for _, file := range pkg.Syntax {
		for _, d := range file.Decls {
			switch d := d.(type) {
			case *ast.GenDecl:
				if d.Tok == token.VAR {
					m.readVars(d)
				}
			case *ast.FuncDecl:
				if err := m.readFunc(d); err != nil {
					return nil, err
				}
			}
		}
	}
	if len(m.Vars) == 0 {
		return nil, fmt.Errorf("%s has no package variables, so there is no state to check", pkg.PkgPath)
	}
	if len(m.Actions) == 0 {
		return nil, fmt.Errorf("%s has no actions: an action is an exported function that is not a rule", pkg.PkgPath)
	}
	return m, nil
}

func directives(groups ...*ast.CommentGroup) (map[string][]string, map[string][]string) {
	out, values := map[string][]string{}, map[string][]string{}
	for _, g := range groups {
		if g == nil {
			continue
		}
		for _, c := range g.List {
			text, ok := strings.CutPrefix(c.Text, "//tla:")
			if !ok {
				continue
			}
			f := strings.Fields(text)
			if f[0] == "values" && len(f) > 2 {
				values[f[1]] = f[2:]
				continue
			}
			out[f[0]] = f[1:]
		}
	}
	return out, values
}

func (m *Model) readVars(d *ast.GenDecl) {
	for _, s := range d.Specs {
		spec := s.(*ast.ValueSpec)
		dir, _ := directives(d.Doc, spec.Doc, spec.Comment)
		_, env := dir["env"]
		for _, n := range spec.Names {
			if n.Name != "_" {
				m.Vars = append(m.Vars, &Var{Name: n.Name, Env: env, Obj: m.Pkg.TypesInfo.Defs[n].(*types.Var)})
			}
		}
	}
}

var known = map[string]bool{
	"calls": true, "crash": true, "single": true, "external": true, "recoverable": true, "atrest": true, "skip": true,
}

func (m *Model) readFunc(d *ast.FuncDecl) error {
	if d.Recv != nil || !d.Name.IsExported() {
		return nil
	}
	dir, values := directives(d.Doc)
	at := m.Pkg.Fset.Position(d.Pos())
	for name := range dir {
		if !known[name] {
			return fmt.Errorf("%s: unknown directive //tla:%s", at, name)
		}
	}
	if _, skip := dir["skip"]; skip {
		return nil
	}
	if d.Type.TypeParams != nil {
		return fmt.Errorf("%s: %s has type parameters; tla-go can't pick types for it", at, d.Name.Name)
	}
	f := &Func{Name: d.Name.Name, Decl: d, Directives: dir, Values: values}
	sig := m.Pkg.TypesInfo.Defs[d.Name].Type().(*types.Signature)
	isBool := sig.Results().Len() == 1 && types.Identical(sig.Results().At(0).Type(), types.Typ[types.Bool])
	switch {
	case d.Name.Name == "Init" && sig.Params().Len() == 0 && sig.Results().Len() == 0:
		m.Init = f
	case sig.Params().Len() == 0 && isBool:
		m.Rules = append(m.Rules, f)
	default:
		m.Actions = append(m.Actions, f)
	}
	return nil
}

// Generator writes the description. Imports are collected as types need them.
type Generator struct {
	m       *Model
	imports map[string]string
}

// Generate returns the source of a file to add to the model package. resets
// lists the calls that give the variables their initial values, in order.
func (m *Model) Generate(resets []string) (string, error) {
	g := &Generator{m: m, imports: map[string]string{}}
	var b strings.Builder
	b.WriteString("// TLAGoModel describes this package to the checker.\nfunc TLAGoModel() *tlart.Model {\n\treturn &tlart.Model{\n")
	fmt.Fprintf(&b, "\t\tName: %q,\n\t\tTryLocks: %t,\n\t\tVars: []tlart.Var{\n", m.Pkg.PkgPath, m.TryLocks)
	for _, v := range m.Vars {
		fmt.Fprintf(&b, "\t\t\t{Name: %q, Ptr: &%s, Env: %t, Plain: %t", v.Name, v.Name, v.Env, v.Plain)
		if !v.Plain && clones(v.Obj.Type()) {
			t := g.typeName(v.Obj.Type())
			// The copy kept is never handed out: each use gets its own.
			fmt.Fprintf(&b, ", Clone: func() any { return %s.Clone() }, Set: func(c any) { %s = c.(%s).Clone() }", v.Name, v.Name, t)
		}
		b.WriteString("},\n")
	}
	b.WriteString("\t\t},\n\t\tActions: []tlart.Action{\n")
	for _, a := range m.Actions {
		if err := g.action(&b, a); err != nil {
			return "", err
		}
	}
	b.WriteString("\t\t},\n\t\tRules: []tlart.Rule{\n")
	for _, r := range m.Rules {
		_, rec := r.Directives["recoverable"]
		_, rest := r.Directives["atrest"]
		fmt.Fprintf(&b, "\t\t\t{Name: %q, Check: %s, Recoverable: %t, AtRest: %t},\n", r.Name, r.Name, rec, rest)
	}
	b.WriteString("\t\t},\n\t\tReset: func() {\n")
	for _, r := range resets {
		b.WriteString("\t\t\t" + r + "\n")
	}
	b.WriteString("\t\t},\n")
	if m.Init != nil {
		b.WriteString("\t\tInit: Init,\n")
	}
	b.WriteString("\t}\n}\n")

	var head strings.Builder
	fmt.Fprintf(&head, "package %s\n\nimport tlart %q\n", m.Pkg.Name, "github.com/theexperiencecompany/tla-go/rt")
	paths := make([]string, 0, len(g.imports))
	for p := range g.imports {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		fmt.Fprintf(&head, "import %s %q\n", g.imports[p], p)
	}
	return head.String() + "\n" + b.String(), nil
}

// clones reports whether t has a method Clone() t.
func clones(t types.Type) bool {
	obj, _, _ := types.LookupFieldOrMethod(t, true, nil, "Clone")
	f, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	sig := f.Signature()
	return sig.Params().Len() == 0 && sig.Results().Len() == 1 && types.Identical(sig.Results().At(0).Type(), t)
}

func (g *Generator) action(b *strings.Builder, f *Func) error {
	at := g.m.Pkg.Fset.Position(f.Decl.Pos())
	calls := 0
	if v, ok := f.Directives["calls"]; ok {
		n, err := strconv.Atoi(strings.Join(v, " "))
		if err != nil || n < 1 {
			return fmt.Errorf("%s: //tla:calls needs a positive number", at)
		}
		calls = n
	}
	sig := g.m.Pkg.TypesInfo.Defs[f.Decl.Name].Type().(*types.Signature)
	sets := [][]string{{}}
	for i := range sig.Params().Len() {
		p := sig.Params().At(i)
		t := p.Type()
		vals, err := g.explicit(f, p.Name(), t)
		if err == nil && vals == nil {
			vals, err = g.domain(t, 0)
		}
		if err != nil {
			return fmt.Errorf("%s: parameter %s of %s: %w", at, p.Name(), f.Name, err)
		}
		var next [][]string
		for _, s := range sets {
			for _, v := range vals {
				next = append(next, append(append([]string{}, s...), v))
			}
		}
		if sets = next; len(sets) > maxValues {
			return fmt.Errorf("%s: %s has more than %d argument combinations; narrow them with //tla:values", at, f.Name, maxValues)
		}
	}
	for name := range f.Values {
		if !hasParam(sig, name) {
			return fmt.Errorf("%s: //tla:values names %s, which is not a parameter of %s", at, name, f.Name)
		}
	}
	dots := ""
	if sig.Variadic() {
		dots = "..."
	}
	_, crash := f.Directives["crash"]
	_, single := f.Directives["single"]
	_, external := f.Directives["external"]
	fmt.Fprintf(b, "\t\t\t{Name: %q, Calls: %d, Crash: %t, Single: %t, External: %t,\n", f.Name, calls, crash, single, external)
	b.WriteString("\t\t\t\tArgs: []string{")
	for _, s := range sets {
		fmt.Fprintf(b, "%q, ", g.pretty(strings.Join(s, ", ")))
	}
	b.WriteString("},\n\t\t\t\tRun: []func(){\n")
	for _, s := range sets {
		args := strings.Join(s, ", ")
		if len(s) > 0 {
			args += dots
		}
		fmt.Fprintf(b, "\t\t\t\t\tfunc() { %s(%s) },\n", f.Name, args)
	}
	b.WriteString("\t\t\t\t}},\n")
	return nil
}

// pretty shortens a generated expression for traces.
func (g *Generator) pretty(s string) string {
	for _, name := range g.imports {
		s = strings.ReplaceAll(s, name+".", "")
	}
	return s
}

func hasParam(sig *types.Signature, name string) bool {
	for i := range sig.Params().Len() {
		if sig.Params().At(i).Name() == name {
			return true
		}
	}
	return false
}

// explicit returns the values a //tla:values directive lists.
func (g *Generator) explicit(f *Func, name string, t types.Type) ([]string, error) {
	vals, ok := f.Values[name]
	if !ok {
		return nil, nil
	}
	out := make([]string, len(vals))
	for i, v := range vals {
		tv, err := types.Eval(g.m.Pkg.Fset, g.m.Pkg.Types, f.Decl.Name.Pos(), v)
		if err != nil {
			return nil, fmt.Errorf("value %s: %w", v, err)
		}
		if !types.AssignableTo(tv.Type, t) && !types.ConvertibleTo(tv.Type, t) {
			return nil, fmt.Errorf("value %s is not a %s", v, t)
		}
		out[i] = g.qualify(v, f.Decl.Name.Pos())
	}
	return out, nil
}

// qualify renames the package in pkg.Name to what the generated file calls it.
func (g *Generator) qualify(v string, at token.Pos) string {
	name, rest, ok := strings.Cut(v, ".")
	if !ok || !token.IsIdentifier(name) {
		return v
	}
	if _, obj := g.m.Pkg.Types.Scope().Innermost(at).LookupParent(name, at); obj != nil {
		if p, ok := obj.(*types.PkgName); ok {
			return g.importName(p.Imported()) + "." + rest
		}
	}
	return v
}

func (g *Generator) importName(p *types.Package) string {
	name, ok := g.imports[p.Path()]
	if !ok {
		name = fmt.Sprintf("%s%d", p.Name(), len(g.imports))
		g.imports[p.Path()] = name
	}
	return name
}

func (g *Generator) typeName(t types.Type) string {
	return types.TypeString(t, func(p *types.Package) string {
		if p == g.m.Pkg.Types {
			return ""
		}
		return g.importName(p)
	})
}

// domain lists the values tried for a type, as Go expressions.
func (g *Generator) domain(t types.Type, depth int) ([]string, error) {
	if depth > 4 {
		return nil, fmt.Errorf("%s nests too deeply; list values with //tla:values", t)
	}
	t = types.Unalias(t)
	name := g.typeName(t)
	if n, ok := t.(*types.Named); ok {
		if consts := g.constants(n); len(consts) > 0 {
			return consts, nil
		}
	}
	wrap := func(vals ...string) []string {
		if _, basic := t.(*types.Basic); basic {
			return vals
		}
		out := make([]string, len(vals))
		for i, v := range vals {
			out[i] = name + "(" + v + ")"
		}
		return out
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		switch {
		case u.Info()&types.IsBoolean != 0:
			return wrap("false", "true"), nil
		case u.Info()&types.IsUnsigned != 0:
			return wrap("0", "1", "2", "3"), nil
		case u.Info()&types.IsInteger != 0:
			return wrap("-3", "-2", "-1", "0", "1", "2", "3"), nil
		case u.Info()&types.IsFloat != 0:
			return wrap("0", "0.5", "1", "-1"), nil
		case u.Info()&types.IsString != 0:
			return wrap(`""`, `"a"`, `"b"`), nil
		}
	case *types.Pointer:
		vals, err := g.domain(u.Elem(), depth+1)
		if err != nil {
			return nil, err
		}
		out := []string{"nil"}
		for _, v := range vals {
			out = append(out, fmt.Sprintf("func() %s { v := %s(%s); return &v }()", name, g.typeName(u.Elem()), v))
		}
		return out, nil
	case *types.Slice:
		vals, err := g.domain(u.Elem(), depth+1)
		if err != nil {
			return nil, err
		}
		return sequences(name, vals, 0, maxLen), nil
	case *types.Array:
		vals, err := g.domain(u.Elem(), depth+1)
		if err != nil {
			return nil, err
		}
		return sequences(name, vals, int(u.Len()), int(u.Len())), nil
	case *types.Struct:
		sets := []string{""}
		for i := range u.NumFields() {
			f := u.Field(i)
			if !f.Exported() && f.Pkg() != g.m.Pkg.Types {
				return nil, fmt.Errorf("%s has unexported fields; list values with //tla:values", t)
			}
			vals, err := g.domain(f.Type(), depth+1)
			if err != nil {
				return nil, err
			}
			var next []string
			for _, s := range sets {
				for _, v := range vals {
					next = append(next, s+f.Name()+": "+v+", ")
				}
			}
			if sets = next; len(sets) > maxValues {
				return nil, fmt.Errorf("%s has more than %d values; list some with //tla:values", t, maxValues)
			}
		}
		for i := range sets {
			sets[i] = name + "{" + strings.TrimSuffix(sets[i], ", ") + "}"
		}
		return sets, nil
	}
	return nil, fmt.Errorf("tla-go doesn't know which %s values to try; list them with //tla:values", t)
}

func sequences(name string, vals []string, from, to int) []string {
	var out []string
	level := []string{""}
	for n := 0; n <= to; n++ {
		if n >= from {
			for _, s := range level {
				out = append(out, name+"{"+strings.TrimSuffix(s, ", ")+"}")
			}
		}
		var next []string
		for _, s := range level {
			for _, v := range vals {
				next = append(next, s+v+", ")
			}
		}
		level = next
	}
	return out
}

// constants lists the declared constants of a named type: Go's enums.
func (g *Generator) constants(n *types.Named) []string {
	pkg := n.Obj().Pkg()
	if pkg == nil {
		return nil
	}
	type c struct {
		name string
		pos  token.Pos
		val  constant.Value
	}
	var cs []c
	for _, name := range pkg.Scope().Names() {
		k, ok := pkg.Scope().Lookup(name).(*types.Const)
		if !ok || !types.Identical(k.Type(), n) || pkg != g.m.Pkg.Types && !k.Exported() || name == "_" {
			continue
		}
		cs = append(cs, c{name, k.Pos(), k.Val()})
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].pos < cs[j].pos })
	prefix := ""
	if pkg != g.m.Pkg.Types {
		g.typeName(n)
		prefix = g.imports[pkg.Path()] + "."
	}
	var out []string
	seen := map[string]bool{}
	for _, k := range cs {
		if v := k.val.ExactString(); !seen[v] {
			seen[v] = true
			out = append(out, prefix+k.name)
		}
	}
	return out
}
