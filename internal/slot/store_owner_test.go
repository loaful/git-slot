package slot

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestStoreOwnershipHasOneChokePoint: a sub (and so its store's runner)
// is built in exactly one place, subOf, which runs checkStore before
// returning it. A `sub{...}` literal, `new(sub)`, or `var x sub` anywhere
// else would let a caller write through a symlinked store unchecked; this
// test fails then.
func TestStoreOwnershipHasOneChokePoint(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var sites []string
	checked := false
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		// owner names the function a node lies in, "" at package level.
		owner := func(pos token.Pos) string {
			for _, decl := range f.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Pos() <= pos && pos < fn.End() {
					return fn.Name.Name
				}
			}
			return ""
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CompositeLit:
				if id, ok := n.Type.(*ast.Ident); ok && id.Name == "sub" {
					sites = append(sites, owner(n.Pos())+" ("+fset.Position(n.Pos()).String()+")")
				}
			case *ast.ValueSpec:
				if id, ok := n.Type.(*ast.Ident); ok && id.Name == "sub" {
					sites = append(sites, owner(n.Pos())+" var ("+fset.Position(n.Pos()).String()+")")
				}
			case *ast.CallExpr:
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "checkStore" && owner(n.Pos()) == "subOf" {
					checked = true
				}
				if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "new" && len(n.Args) == 1 {
					if arg, ok := n.Args[0].(*ast.Ident); ok && arg.Name == "sub" {
						sites = append(sites, owner(n.Pos())+" new ("+fset.Position(n.Pos()).String()+")")
					}
				}
			}
			return true
		})
	}
	if len(sites) != 1 || !strings.HasPrefix(sites[0], "subOf ") {
		t.Fatalf("a sub must be built only in subOf, found: %v", sites)
	}
	if !checked {
		t.Fatal("subOf must run checkStore before it returns a sub")
	}
}
