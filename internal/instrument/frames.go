package instrument

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/packages"
)

// Plan is what the rewriting of a set of packages needs to know about all of
// them.
type Plan struct {
	// observes holds the functions that may learn something while they run: a
	// result of a stand-in, the time, what another goroutine did.
	observes map[string]bool
	// plain holds the state variables whose every read can be noted.
	plain map[types.Object]bool
	// env holds the model's stand-ins.
	env map[types.Object]bool
}

// NewPlan studies the packages about to be rewritten. state lists the model's
// variables that may be plain, env its stand-ins.
func NewPlan(pkgs []*packages.Package, model *packages.Package, state, env []types.Object) *Plan {
	p := &Plan{observes: map[string]bool{}, plain: map[types.Object]bool{}, env: map[types.Object]bool{}}
	calls := map[string][]string{}
	for _, pkg := range pkgs {
		for _, file := range pkg.Syntax {
			for _, d := range file.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				name := pkg.TypesInfo.Defs[fn.Name].(*types.Func).FullName()
				calls[name] = p.study(pkg.TypesInfo, name, fn.Body)
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for name, callees := range calls {
			for _, c := range callees {
				if p.observes[c] && !p.observes[name] {
					p.observes[name], changed = true, true
				}
			}
		}
	}
	for _, v := range env {
		p.env[v] = true
	}
	for _, v := range state {
		if !hasPointers(v.Type(), map[types.Type]bool{}) && onlyValueUses(model, v) {
			p.plain[v] = true
		}
	}
	return p
}

// Plain reports whether v is read only through the runtime's Read.
func (p *Plan) Plain(v types.Object) bool { return p.plain[v] }

// study marks name when its body itself may observe something, and returns
// the functions it calls by name.
func (p *Plan) study(info *types.Info, name string, body *ast.BlockStmt) []string {
	var callees []string
	mark := func() { p.observes[name] = true }
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.GoStmt, *ast.SelectStmt, *ast.SendStmt:
			mark()
		case *ast.UnaryExpr:
			if n.Op == token.ARROW {
				mark()
			}
		case *ast.CallExpr:
			var obj types.Object
			switch f := ast.Unparen(n.Fun).(type) {
			case *ast.Ident:
				obj = info.Uses[f]
			case *ast.SelectorExpr:
				obj = info.Uses[f.Sel]
			case *ast.IndexExpr:
				if id, ok := f.X.(*ast.SelectorExpr); ok {
					obj = info.Uses[id.Sel]
				}
			}
			switch f := obj.(type) {
			case *types.Func:
				path := ""
				if f.Pkg() != nil {
					path = f.Pkg().Path()
				}
				_, shimmed := shims[path]
				recv := f.Signature().Recv()
				if shimmed || Runtime(path) || recv != nil && types.IsInterface(recv.Type()) {
					mark()
				}
				callees = append(callees, f.Origin().FullName())
			case *types.Var, nil:
				// A function value, or a conversion, which has no object either.
				if tv := info.Types[n.Fun]; !tv.IsType() && !tv.IsBuiltin() {
					mark()
				}
			}
		}
		return true
	})
	return callees
}

func hasPointers(t types.Type, seen map[types.Type]bool) bool {
	if seen[t] {
		return true
	}
	seen[t] = true
	defer delete(seen, t)
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Kind() == types.UnsafePointer
	case *types.Array:
		return hasPointers(u.Elem(), seen)
	case *types.Struct:
		for i := range u.NumFields() {
			if hasPointers(u.Field(i).Type(), seen) {
				return true
			}
		}
		// A lock or a wait group is more than its fields.
		if n, ok := t.(*types.Named); ok && n.Obj().Pkg() != nil {
			_, shimmed := shims[n.Obj().Pkg().Path()]
			return shimmed
		}
		return false
	}
	return true
}

// target returns the variable an assignable expression is a part of.
func target(e ast.Expr) *ast.Ident {
	for {
		switch x := ast.Unparen(e).(type) {
		case *ast.Ident:
			return x
		case *ast.SelectorExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		default:
			return nil
		}
	}
}

// written lists the identifiers a node assigns to without reading them into
// anything else.
func written(n ast.Node) []*ast.Ident {
	var out []*ast.Ident
	add := func(e ast.Expr) {
		if e == nil {
			return
		}
		if id := target(e); id != nil {
			out = append(out, id)
		}
	}
	switch n := n.(type) {
	case *ast.AssignStmt:
		for _, e := range n.Lhs {
			add(e)
		}
	case *ast.IncDecStmt:
		add(n.X)
	case *ast.RangeStmt:
		if n.Tok == token.ASSIGN {
			add(n.Key)
			add(n.Value)
		}
	}
	return out
}

// onlyValueUses reports whether no code takes v's address.
func onlyValueUses(pkg *packages.Package, v types.Object) bool {
	ok := true
	uses := func(e ast.Expr) bool {
		id := target(e)
		return id != nil && pkg.TypesInfo.Uses[id] == v
	}
	for _, file := range pkg.Syntax {
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.UnaryExpr:
				if n.Op == token.AND && uses(n.X) {
					ok = false
				}
			case *ast.SliceExpr:
				if _, array := pkg.TypesInfo.TypeOf(n.X).Underlying().(*types.Array); array && uses(n.X) {
					ok = false
				}
			case *ast.SelectorExpr:
				if s := pkg.TypesInfo.Selections[n]; s != nil && s.Kind() == types.MethodVal && uses(n.X) {
					if _, ptr := s.Obj().(*types.Func).Signature().Recv().Type().(*types.Pointer); ptr {
						ok = false
					}
				}
			}
			return ok
		})
	}
	return ok
}

// frame returns the edits that make a function forget what it saw when it
// returns, or none when that would lose something: a function value or an
// interface it returns, or one it was given, can carry what was seen.
func (f *File) frame(d *ast.FuncDecl) []edit {
	fn, ok := f.info.Defs[d.Name].(*types.Func)
	if !ok || d.Body == nil || !f.plan.observes[fn.FullName()] {
		return nil
	}
	sig := fn.Signature()
	for i := range sig.Params().Len() {
		if carries(sig.Params().At(i).Type(), false, map[types.Type]bool{}) {
			return nil
		}
	}
	for i := range sig.Results().Len() {
		if carries(sig.Results().At(i).Type(), true, map[types.Type]bool{}) {
			return nil
		}
	}
	insert := func(at token.Pos, text string) edit { return edit{at, at, func() string { return text }} }
	var out []edit
	args, results := "", ""
	add := func(list *string, name string) {
		if *list != "" {
			*list += ", "
		}
		*list += "&" + name
	}
	for _, fields := range []*ast.FieldList{d.Recv, d.Type.Params} {
		if fields == nil {
			continue
		}
		for _, field := range fields.List {
			for _, n := range field.Names {
				if n.Name != "_" {
					add(&args, n.Name)
				}
			}
		}
	}
	if r := d.Type.Results; r != nil {
		n := 0
		if !r.Opening.IsValid() {
			out = append(out, insert(r.Pos(), "("), insert(r.End(), ")"))
		}
		for _, field := range r.List {
			if len(field.Names) == 0 {
				name := fmt.Sprintf("tlaR%d", n)
				n++
				out = append(out, insert(field.Type.Pos(), name+" "))
				add(&results, name)
			}
			for _, id := range field.Names {
				name := id.Name
				if name == "_" {
					name = fmt.Sprintf("tlaR%d", n)
					n++
					out = append(out, edit{id.Pos(), id.End(), func() string { return name }})
				}
				add(&results, name)
			}
		}
	}
	f.used = true
	return append(out, insert(d.Body.Lbrace+1, " defer tlart.Frame("+args+")("+results+"); "))
}

// carries reports whether a value of type t can hold what a function saw where
// comparing contents would miss it. Results are searched through pointers and
// interfaces too.
func carries(t types.Type, result bool, seen map[types.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	if types.Identical(t, types.Universe.Lookup("error").Type()) {
		return false
	}
	switch u := t.Underlying().(type) {
	case *types.Signature:
		return true
	case *types.Interface:
		return result
	case *types.Chan:
		return result
	case *types.Array:
		return carries(u.Elem(), result, seen)
	case *types.Slice:
		return carries(u.Elem(), result, seen)
	case *types.Map:
		return carries(u.Key(), result, seen) || carries(u.Elem(), result, seen)
	case *types.Pointer:
		return result && carries(u.Elem(), result, seen)
	case *types.Struct:
		for i := range u.NumFields() {
			if carries(u.Field(i).Type(), result, seen) {
				return true
			}
		}
	case *types.TypeParam:
		return true
	}
	return false
}
