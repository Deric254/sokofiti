package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// Store.WithTx (tx.go) is the only place allowed to open a transaction. Anything else gets implicit driver
// defaults and no retry, which is exactly what this rule exists to prevent.
func TestNoTransactionIsOpenedOutsideWithTx(t *testing.T) {
	root, _ := filepath.Abs("../..") // backend/
	fset := token.NewFileSet()
	var bad []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || filepath.Base(path) == "tx.go" {
			return err
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
					switch sel.Sel.Name {
					case "Begin", "BeginTx", "BeginTxx", "Beginx":
						bad = append(bad, fset.Position(c.Pos()).String())
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) > 0 {
		t.Fatalf("use store.WithTx instead of opening a transaction directly:\n  %s", strings.Join(bad, "\n  "))
	}
}
