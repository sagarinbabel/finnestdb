package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"strings"
	"testing"
)

// Why it matters: a transaction holds the database's one write lock from the
// moment it begins. Code that writes through d.db, or calls another DB method
// that does, while it holds a transaction waits for a lock it owns itself:
// five seconds, then "database is locked". So inside a transaction only the
// transaction may be used. Reads through d.db are refused too, because they
// would not see what the transaction has written so far.
func TestNothingUsesTheDatabaseHandleInsideATransaction(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(f fs.FileInfo) bool {
		return !strings.HasSuffix(f.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}

	checked := 0
	for _, file := range pkgs["store"].Files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			from, to := transactionSpan(fn)
			if !from.IsValid() {
				continue
			}
			checked++
			handles := paramsOfType(fn, "*DB", "*sql.DB")
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && handles[id.Name] && id.Pos() > from && id.Pos() < to {
					t.Errorf("%s: %s uses %q while a transaction is open; use the transaction, or do it before Begin",
						fset.Position(id.Pos()), fn.Name.Name, id.Name)
				}
				return true
			})
		}
	}
	// 28 functions began a transaction, and 17 were handed one, when this was
	// written. Far fewer means the check has stopped recognising them.
	if checked < 30 {
		t.Errorf("only %d functions with a transaction found; has the way they begin changed?", checked)
	}
}

// transactionSpan returns the part of fn during which a transaction is open:
// from the call that begins it to the last Commit, or all of fn when the
// transaction is passed in.
func transactionSpan(fn *ast.FuncDecl) (from, to token.Pos) {
	to = fn.Body.End()
	if len(paramsOfType(fn, "*sql.Tx", "sqlReadWriter", "sqlQueryRower")) > 0 {
		return fn.Body.Pos(), to
	}
	var lastCommit token.Pos
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		name := ""
		switch f := call.Fun.(type) {
		case *ast.Ident:
			name = f.Name
		case *ast.SelectorExpr:
			name = f.Sel.Name
		}
		switch name {
		case "Begin", "BeginTx", "beginRebuildTx":
			if !from.IsValid() {
				from = call.End()
			}
		case "Commit":
			lastCommit = call.Pos()
		}
		return true
	})
	if lastCommit > from {
		to = lastCommit
	}
	return from, to
}

// paramsOfType returns the names of fn's receiver and parameters that have one
// of the given types.
func paramsOfType(fn *ast.FuncDecl, types ...string) map[string]bool {
	names := map[string]bool{}
	fields := fn.Type.Params.List
	if fn.Recv != nil {
		fields = append(fields[:len(fields):len(fields)], fn.Recv.List...)
	}
	for _, field := range fields {
		for _, want := range types {
			if typeName(field.Type) == want {
				for _, name := range field.Names {
					names[name.Name] = true
				}
			}
		}
	}
	return names
}

func typeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return "*" + typeName(e.X)
	case *ast.SelectorExpr:
		return typeName(e.X) + "." + e.Sel.Name
	case *ast.Ident:
		return e.Name
	}
	return ""
}
