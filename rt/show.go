package rt

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// show prints a value the way a trace needs it: short, one line, unset fields
// left out, no addresses.
func show(v reflect.Value, depth int) string {
	if !v.IsValid() {
		return "nil"
	}
	if depth > 8 {
		return "…"
	}
	t := v.Type()
	if ignoredType(t) {
		return t.String()
	}
	if v.CanInterface() && t.Kind() != reflect.Interface && !(t.Kind() == reflect.Pointer && v.IsNil()) {
		switch x := v.Interface().(type) {
		case time.Time:
			return x.Format("15:04:05.999")
		case fmt.Stringer:
			return x.String()
		case error:
			return strconv.Quote(x.Error())
		}
	}
	if t == durationType {
		return time.Duration(v.Int()).String()
	}
	switch v.Kind() {
	case reflect.String:
		return strconv.Quote(v.String())
	case reflect.Bool:
		return strconv.FormatBool(v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(v.Uint(), 10)
	case reflect.Float32, reflect.Float64:
		return strconv.FormatFloat(v.Float(), 'g', -1, 64)
	case reflect.Pointer:
		if v.IsNil() {
			return "nil"
		}
		return "&" + show(v.Elem(), depth+1)
	case reflect.Interface:
		if v.IsNil() {
			return "nil"
		}
		return show(v.Elem(), depth+1)
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
			return strconv.Quote(string(v.Bytes()))
		}
		parts := make([]string, v.Len())
		for i := range parts {
			parts[i] = show(v.Index(i), depth+1)
		}
		return "[" + strings.Join(parts, " ") + "]"
	case reflect.Map:
		var parts []string
		for it := v.MapRange(); it.Next(); {
			parts = append(parts, show(it.Key(), depth+1)+": "+show(it.Value(), depth+1))
		}
		slices.Sort(parts)
		return "{" + strings.Join(parts, ", ") + "}"
	case reflect.Struct:
		if col, ok := nullable(v); ok {
			return show(col, depth)
		}
		var parts []string
		for i := range v.NumField() {
			f := v.Field(i)
			if col, ok := nullable(f); ok && !col.IsValid() {
				continue
			}
			if !f.IsZero() && !(f.Kind() == reflect.Slice && f.Len() == 0) {
				parts = append(parts, t.Field(i).Name+": "+show(f, depth+1))
			}
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case reflect.Func:
		if v.IsNil() {
			return "nil"
		}
		return "func"
	}
	return t.String()
}

// picture is a state as text: every leaf by path, and every element of a
// slice or map on one line, for when it appears or goes as a whole.
type picture struct {
	leaves map[string]string
	order  []string
	elems  map[string]string
	// names maps objects printed elsewhere to where.
	names map[uintptr]string
}

func (p *picture) leaf(path, text string) {
	p.leaves[path] = text
	p.order = append(p.order, path)
}

func (p *picture) elem(path string, v reflect.Value) {
	p.elems[path] = show(v, 0)
	p.add(path, v, 1)
}

// nullable returns the value of a column type such as pgtype.Text or
// sql.NullString, which is NULL unless its Valid field is set.
func nullable(v reflect.Value) (reflect.Value, bool) {
	if v.Kind() != reflect.Struct {
		return v, false
	}
	f := v.FieldByName("Valid")
	if !f.IsValid() || f.Kind() != reflect.Bool || v.NumField() < 2 {
		return v, false
	}
	if !f.Bool() {
		return reflect.Value{}, true
	}
	return v.Field(0), true
}

func (p *picture) add(path string, v reflect.Value, depth int) {
	if !v.IsValid() || depth > 12 {
		return
	}
	t := v.Type()
	if ignoredType(t) || strings.HasSuffix(t.PkgPath(), "tla-go/shim/sync") || t == contextType {
		return
	}
	if col, ok := nullable(v); ok {
		p.leaf(path, map[bool]string{true: show(col, 0), false: "NULL"}[col.IsValid()])
		return
	}
	if v.CanInterface() && v.Kind() != reflect.Pointer && v.Kind() != reflect.Interface {
		switch v.Interface().(type) {
		case fmt.Stringer, error, time.Time:
			p.leaf(path, show(v, 0))
			return
		}
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			p.leaf(path, "nil")
			return
		}
		if name, ok := p.names[v.Pointer()]; ok && depth > 0 {
			p.leaf(path, name)
			return
		}
		p.names[v.Pointer()] = path
		p.add(path, v.Elem(), depth+1)
	case reflect.Interface:
		if v.IsNil() {
			p.leaf(path, "nil")
			return
		}
		p.add(path, v.Elem(), depth+1)
	case reflect.Struct:
		for i := range v.NumField() {
			p.add(path+"."+t.Field(i).Name, v.Field(i), depth+1)
		}
	case reflect.Map:
		keys := v.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(show(a, 0), show(b, 0)) })
		for _, k := range keys {
			p.elem(path+"["+show(k, 0)+"]", v.MapIndex(k))
		}
	case reflect.Slice, reflect.Array:
		if v.Len() == 0 || simple(t.Elem()) {
			p.leaf(path, show(v, 0))
			return
		}
		for i := range v.Len() {
			p.elem(fmt.Sprintf("%s[%d]", path, i), v.Index(i))
		}
	case reflect.Func, reflect.Chan:
	default:
		p.leaf(path, show(v, 0))
	}
}

func isZeroText(s string) bool {
	switch s {
	case `""`, "0", "NULL", "nil", "false", "[]", "{}":
		return true
	}
	return false
}

// container returns the outermost element path is in that known lacks.
func container(path string, elems, known map[string]string) (string, bool) {
	for i, c := range path {
		if c != ']' {
			continue
		}
		at := path[:i+1]
		if _, is := elems[at]; !is {
			continue
		}
		if _, had := known[at]; !had {
			return at, true
		}
	}
	return "", false
}

// changes lists what differs from one picture to the next.
func changes(before, now *picture) []string {
	var out []string
	told := map[string]bool{}
	for _, path := range now.order {
		text := now.leaves[path]
		if at, isNew := container(path, now.elems, before.elems); isNew {
			if !told[at] {
				told[at] = true
				out = append(out, at+" = "+now.elems[at])
			}
			continue
		}
		old, had := before.leaves[path]
		switch {
		case had && old == text, !had && isZeroText(text):
		case had && !isZeroText(old):
			out = append(out, path+" = "+text+"  (was "+old+")")
		default:
			out = append(out, path+" = "+text)
		}
	}
	for _, path := range before.order {
		if at, gone := container(path, before.elems, now.elems); gone && !told[at] {
			told[at] = true
			out = append(out, at+" is gone  (was "+before.elems[at]+")")
		}
	}
	return out
}

func simple(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Struct, reflect.Pointer, reflect.Map, reflect.Slice, reflect.Array, reflect.Interface:
		return false
	}
	return true
}
