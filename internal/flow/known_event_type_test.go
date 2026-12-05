package flow

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"testing"
)

func TestKnownEventType(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "events.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	functions := map[string]map[string]bool{}
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || (function.Name.Name != "apply" && function.Name.Name != "KnownEventType") {
			continue
		}
		cases := map[string]bool{}
		statement, ok := function.Body.List[0].(*ast.SwitchStmt)
		if !ok {
			t.Fatalf("%s must start with the event type switch", function.Name.Name)
		}
		for _, clause := range statement.Body.List {
			for _, expression := range clause.(*ast.CaseClause).List {
				identifier, ok := expression.(*ast.Ident)
				if !ok {
					t.Fatalf("unexpected event case %T", expression)
				}
				cases[identifier.Name] = true
			}
		}
		functions[function.Name.Name] = cases
	}
	if len(functions["apply"]) == 0 || !maps.Equal(functions["apply"], functions["KnownEventType"]) {
		t.Fatal("KnownEventType must match the outer State.apply switch")
	}
	if !KnownEventType(EvWorkstreamCreated) || !KnownEventType(EvTickRequestBound) || KnownEventType("future_event") || KnownEventType("") {
		t.Fatal("incorrect known event classification")
	}
}
