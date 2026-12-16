package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The table headers of the code are the ones STYLE.md lists under
// "Table headers", and every listed one is in use: one word per concept.
func TestTableHeaders(t *testing.T) {
	style, err := os.ReadFile("../../STYLE.md")
	if err != nil {
		t.Fatal(err)
	}
	_, sec, ok := strings.Cut(string(style), "\n### Table headers\n")
	if !ok {
		t.Fatal("STYLE.md has no Table headers section")
	}
	if i := strings.Index(sec, "\n## "); i >= 0 {
		sec = sec[:i]
	}
	var listed []string
	for _, m := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(sec, -1) {
		if h := m[1]; h == strings.ToUpper(h) && !slices.Contains(listed, h) {
			listed = append(listed, h)
		}
	}

	used := map[string]string{} // header: file
	files, _ := filepath.Glob("*.go")
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			var cols []ast.Expr
			switch {
			case isCol(lit.Type):
				cols = []ast.Expr{lit}
			case isColSlice(lit.Type):
				cols = lit.Elts
			}
			for _, c := range cols {
				if name, ok := colName(c); ok {
					used[name] = f
				} else {
					t.Errorf("%s: header not a string literal: %s", f, fset.Position(c.Pos()))
				}
			}
			return true
		})
	}
	if len(used) == 0 {
		t.Fatal("no table headers found")
	}
	for h, f := range used {
		if !slices.Contains(listed, h) {
			t.Errorf("%s: header %q is not listed in STYLE.md (Table headers)", f, h)
		}
	}
	for _, h := range listed {
		if _, ok := used[h]; !ok {
			t.Errorf("STYLE.md lists header %q, the code does not use it", h)
		}
	}
}

func isCol(e ast.Expr) bool {
	s, ok := e.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	x, ok := s.X.(*ast.Ident)
	return ok && x.Name == "ui" && s.Sel.Name == "Col"
}

func isColSlice(e ast.Expr) bool {
	a, ok := e.(*ast.ArrayType)
	return ok && isCol(a.Elt)
}

// colName is the Name of a ui.Col literal; a fmt.Sprintf format counts
// with its %d as N.
func colName(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.CompositeLit)
	if !ok {
		return "", false
	}
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if k, _ := kv.Key.(*ast.Ident); k == nil || k.Name != "Name" {
			continue
		}
		v := kv.Value
		if call, ok := v.(*ast.CallExpr); ok && len(call.Args) > 0 {
			v = call.Args[0]
		}
		b, ok := v.(*ast.BasicLit)
		if !ok || b.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(b.Value)
		return strings.ReplaceAll(s, "%d", "N"), err == nil
	}
	return "", false
}
