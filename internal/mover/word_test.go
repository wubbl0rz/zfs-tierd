package mover

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Every Skip* reason declared in the package is in SkipReasons and has
// a word for the terminal, never the raw reason with its "_"; the words
// map back to a reason.
func TestReasonWords(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []Reason
	for _, p := range pkgs {
		for _, f := range p.Files {
			ast.Inspect(f, func(n ast.Node) bool {
				vs, ok := n.(*ast.ValueSpec)
				if !ok || len(vs.Names) != 1 || !strings.HasPrefix(vs.Names[0].Name, "Skip") || len(vs.Values) != 1 {
					return true
				}
				if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "Reason" {
					return true
				}
				if lit, ok := vs.Values[0].(*ast.BasicLit); ok {
					s, _ := strconv.Unquote(lit.Value)
					declared = append(declared, Reason(s))
				}
				return true
			})
		}
	}
	if len(declared) < 20 {
		t.Fatalf("found only %d Skip reasons: %v", len(declared), declared)
	}
	for _, r := range declared {
		if !slices.Contains(SkipReasons, r) {
			t.Errorf("%s is not in SkipReasons", r)
		}
		if w := r.Word(); w == "" || strings.Contains(w, "_") {
			t.Errorf("%s: word %q", r, w)
		}
	}
	for r, w := range map[Reason]string{SkipSharedSnapshot: "in snapshot", SkipSharedClone: "in clone origin", SkipImmutable: "immutable",
		SkipAppendOnly: "append-only", SkipQuota: "quota full", SkipPermission: "no access", SkipAccess: "no access",
		SkipReadOnly: "read-only", SkipMountChanged: "remounted", SkipPinned: "pinned", SkipKept: "kept on SSD"} {
		if r.Word() != w {
			t.Errorf("%s: %q, want %q", r, r.Word(), w)
		}
	}
}
