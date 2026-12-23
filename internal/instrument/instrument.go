// Package instrument rewrites Go source so goroutines, channels, select, map
// iteration and the sync, time and context packages go through the tla-go
// runtime. It edits text and keeps every line where it was, so positions in
// panics and errors still name the original line.
package instrument

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"sort"
	"strconv"
	"strings"
)

const (
	root = "github.com/theexperiencecompany/tla-go/"
	// RT is the runtime's import path; instrumented files import it as tlart.
	RT = root + "rt"
)

var shims = map[string]string{
	"sync":        root + "shim/sync",
	"sync/atomic": root + "shim/atomic",
	"time":        root + "shim/time",
	"context":     root + "shim/context",
}

// Runtime reports whether path is tla-go itself, which is never rewritten.
func Runtime(path string) bool {
	return path == RT || path == root+"tla" || strings.HasPrefix(path, root+"shim/")
}

// File is one source file being rewritten.
type File struct {
	info *types.Info
	ast  *ast.File
	src  []byte
	base int
	used bool
	// temps numbers the variables the rewriting introduces.
	temps int
	plan  *Plan
	// lhs holds the identifiers that are only assigned to.
	lhs map[*ast.Ident]bool
}

func New(fset *token.FileSet, info *types.Info, f *ast.File, src []byte, plan *Plan) *File {
	out := &File{info: info, ast: f, src: src, base: fset.File(f.FileStart).Base(), plan: plan, lhs: map[*ast.Ident]bool{}}
	ast.Inspect(f, func(n ast.Node) bool {
		for _, id := range written(n) {
			out.lhs[id] = true
		}
		return true
	})
	return out
}

func (f *File) offset(p token.Pos) int { return int(p) - f.base }

// Rewrite returns the whole file, with extra appended at the end.
func (f *File) Rewrite(extra string) []byte {
	nameEnd := f.ast.Name.End()
	body := f.text(nameEnd, f.ast.FileEnd)
	head := string(f.src[:f.offset(nameEnd)])
	if f.used {
		head += "; import tlart " + strconv.Quote(RT)
	}
	return []byte(head + body + extra)
}

// Expr returns the rewritten source of one expression.
func (f *File) Expr(e ast.Expr) string { return f.text(e.Pos(), e.End()) }

type edit struct {
	from, to token.Pos
	make     func() string
}

// text returns the source from one position to another with every construct
// inside it rewritten.
func (f *File) text(from, to token.Pos) string {
	var out strings.Builder
	at := from
	for _, e := range f.edits(from, to) {
		out.Write(f.src[f.offset(at):f.offset(e.from)])
		out.WriteString(e.make())
		at = e.to
	}
	out.Write(f.src[f.offset(at):f.offset(to)])
	return out.String()
}

// edits lists the outermost constructs to rewrite inside a range.
func (f *File) edits(from, to token.Pos) []edit {
	var out []edit
	ast.Inspect(f.ast, func(n ast.Node) bool {
		if n == nil || n.End() <= from || n.Pos() >= to {
			return false
		}
		if d, ok := n.(*ast.FuncDecl); ok && d.Pos() >= from && d.End() <= to {
			out = append(out, f.frame(d)...)
		}
		inside := n.Pos() >= from && n.End() <= to
		if !inside {
			return true
		}
		if e, ok := f.edit(n, from, to); ok {
			out = append(out, e)
			return false
		}
		return true
	})
	sort.SliceStable(out, func(i, j int) bool { return out[i].from < out[j].from })
	return out
}

func (f *File) rt(name string) string {
	f.used = true
	return "tlart." + name
}

func (f *File) edit(n ast.Node, from, to token.Pos) (edit, bool) {
	whole := func(make func() string) (edit, bool) { return edit{n.Pos(), n.End(), make}, true }
	switch n := n.(type) {
	case *ast.ImportSpec:
		return f.importEdit(n)
	case *ast.Ident:
		if v := f.info.Uses[n]; v != nil && f.plan.plain[v] && !f.lhs[n] {
			return whole(func() string { return f.rt("Read(&") + n.Name + ")" })
		}
		if v := f.info.Uses[n]; v != nil && f.plan.env[v] && !f.lhs[n] {
			return whole(func() string { return "(*" + f.rt("Env(&") + n.Name + "))" })
		}
	case *ast.GoStmt:
		return whole(func() string { return f.goStmt(n) })
	case *ast.SelectStmt:
		return whole(func() string { return f.selectStmt(n) })
	case *ast.SendStmt:
		return whole(func() string {
			return f.rt("Send(") + f.Expr(n.Chan) + ")(" + f.text(n.Arrow+2, n.End()) + ")"
		})
	case *ast.UnaryExpr:
		if n.Op == token.ARROW {
			name := "Recv("
			if tv, ok := f.info.Types[n]; ok {
				if _, tuple := tv.Type.(*types.Tuple); tuple {
					name = "Recv2("
				}
			}
			return whole(func() string { return f.rt(name) + f.Expr(n.X) + ")" })
		}
	case *ast.CallExpr:
		if id, ok := ast.Unparen(n.Fun).(*ast.Ident); ok {
			if b, ok := f.info.Uses[id].(*types.Builtin); ok && b.Name() == "close" {
				return edit{id.Pos(), id.End(), func() string { return f.rt("Close") }}, true
			}
		}
	case *ast.RangeStmt:
		if n.X.Pos() == from && n.X.End() == to {
			return edit{}, false
		}
		return f.rangeEdit(n)
	}
	return edit{}, false
}

func (f *File) importEdit(n *ast.ImportSpec) (edit, bool) {
	path, err := strconv.Unquote(n.Path.Value)
	if err != nil {
		return edit{}, false
	}
	to, ok := shims[path]
	if !ok {
		return edit{}, false
	}
	return edit{n.Pos(), n.End(), func() string {
		name := path[strings.LastIndex(path, "/")+1:]
		if n.Name != nil {
			name = n.Name.Name
		}
		return name + " " + strconv.Quote(to)
	}}, true
}

func (f *File) temp(name string) string {
	f.temps++
	return fmt.Sprintf("tla%s%d", name, f.temps)
}

// goStmt evaluates the function and its arguments now, as Go does, and runs
// the call in a scheduled goroutine.
func (f *File) goStmt(n *ast.GoStmt) string {
	call := n.Call
	if lit, ok := call.Fun.(*ast.FuncLit); ok && len(call.Args) == 0 {
		return f.rt("Go(") + f.text(lit.Pos(), lit.End()) + ")"
	}
	var names, values, args []string
	early := func(e ast.Expr) string {
		tv := f.info.Types[e]
		if tv.Value != nil || tv.IsNil() || tv.IsBuiltin() || tv.IsType() {
			return f.Expr(e)
		}
		name := f.temp("Arg")
		names, values = append(names, name), append(values, f.Expr(e))
		return name
	}
	fun := early(call.Fun)
	for _, a := range call.Args {
		args = append(args, early(a))
	}
	dots := ""
	if call.Ellipsis.IsValid() {
		dots = "..."
	}
	body := f.rt("Go(") + "func() { " + fun + "(" + strings.Join(args, ", ") + dots + ") })"
	if len(names) == 0 {
		return body
	}
	return "{ " + strings.Join(names, ", ") + " := " + strings.Join(values, ", ") + "; " + body + " }"
}

// rangeEdit wraps the ranged value when it is a map or a channel.
func (f *File) rangeEdit(n *ast.RangeStmt) (edit, bool) {
	t := f.info.TypeOf(n.X)
	if t == nil {
		return edit{}, false
	}
	name := ""
	switch core(t).(type) {
	case *types.Map:
		name = "RangeMap("
	case *types.Chan:
		name = "RangeChan("
	default:
		return edit{}, false
	}
	return edit{n.Pos(), n.End(), func() string {
		return f.text(n.Pos(), n.X.Pos()) + f.rt(name) + f.Expr(n.X) + ")" + f.text(n.X.End(), n.End())
	}}, true
}

func core(t types.Type) types.Type {
	if p, ok := types.Unalias(t).(*types.TypeParam); ok {
		if u, ok := p.Constraint().Underlying().(*types.Interface); ok && u.NumEmbeddeds() == 1 {
			if un, ok := u.EmbeddedType(0).(*types.Union); ok && un.Len() == 1 {
				return un.Term(0).Type().Underlying()
			}
		}
	}
	return t.Underlying()
}

// selectStmt becomes a switch on which case the search completed.
func (f *File) selectStmt(n *ast.SelectStmt) string {
	var names, makes []string
	hasDefault := false
	last := -1
	for i, s := range n.Body.List {
		c := s.(*ast.CommClause)
		if c.Comm == nil {
			hasDefault = true
			continue
		}
		last = i
		name := f.temp("Case")
		names = append(names, name)
		if send, ok := c.Comm.(*ast.SendStmt); ok {
			makes = append(makes, f.rt("CaseSend(")+f.Expr(send.Chan)+")("+f.Expr(send.Value)+")")
			continue
		}
		makes = append(makes, f.rt("CaseRecv(")+f.Expr(received(c.Comm).X)+")")
	}
	head := "switch "
	if len(names) > 0 {
		head += strings.Join(names, ", ") + " := " + strings.Join(makes, ", ") + "; "
	}
	head += f.rt("Select(") + strings.Join(append([]string{strconv.FormatBool(hasDefault)}, names...), ", ") + ")"
	var out strings.Builder
	out.WriteString(head + " ")
	at := n.Body.Lbrace
	next := 0
	for i, s := range n.Body.List {
		c := s.(*ast.CommClause)
		out.WriteString(f.text(at, c.Pos()))
		at = c.Colon + 1
		if c.Comm == nil {
			out.WriteString("default:")
			continue
		}
		label := "case " + strconv.Itoa(next) + ":"
		if !hasDefault && i == last {
			// Without this the compiler can't tell that some case always runs.
			label = "default:"
		}
		out.WriteString(label + f.bind(c.Comm, names[next]))
		next++
	}
	if len(n.Body.List) == 0 {
		out.WriteString("{ default: ")
		at++
	}
	out.WriteString(f.text(at, n.End()))
	return out.String()
}

func received(s ast.Stmt) *ast.UnaryExpr {
	var e ast.Expr
	switch s := s.(type) {
	case *ast.ExprStmt:
		e = s.X
	case *ast.AssignStmt:
		e = s.Rhs[0]
	}
	return ast.Unparen(e).(*ast.UnaryExpr)
}

// bind assigns what a receive case got.
func (f *File) bind(s ast.Stmt, name string) string {
	a, ok := s.(*ast.AssignStmt)
	if !ok {
		return ""
	}
	got := ".Got()"
	if len(a.Lhs) == 2 {
		got = ".Got2()"
	}
	return " " + f.text(a.Pos(), a.TokPos) + a.Tok.String() + " " + name + got + ";"
}
