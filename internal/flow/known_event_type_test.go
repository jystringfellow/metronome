package flow

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
)

func TestKnownEventType(t *testing.T) {
	packages, err := parser.ParseDir(token.NewFileSet(), ".", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg := packages["flow"]
	if pkg == nil {
		t.Fatal("flow package not found")
	}
	constants := map[string]string{}
	var apply *ast.FuncDecl
	for name, file := range pkg.Files {
		for _, declaration := range file.Decls {
			if function, ok := declaration.(*ast.FuncDecl); ok && name == "events.go" && function.Name.Name == "apply" && function.Recv != nil {
				apply = function
			}
			group, ok := declaration.(*ast.GenDecl)
			if !ok || group.Tok != token.CONST {
				continue
			}
			for _, specification := range group.Specs {
				value := specification.(*ast.ValueSpec)
				for i, name := range value.Names {
					if i >= len(value.Values) {
						continue
					}
					literal, ok := value.Values[i].(*ast.BasicLit)
					if !ok || literal.Kind != token.STRING {
						continue
					}
					decoded, err := strconv.Unquote(literal.Value)
					if err != nil {
						t.Fatal(err)
					}
					constants[name.Name] = decoded
				}
			}
		}
	}
	if apply == nil || len(apply.Body.List) == 0 {
		t.Fatal("State.apply not found")
	}
	statement, ok := apply.Body.List[0].(*ast.SwitchStmt)
	if !ok {
		t.Fatal("State.apply must start with the event type switch")
	}
	cases := 0
	for _, clause := range statement.Body.List {
		for _, expression := range clause.(*ast.CaseClause).List {
			identifier, ok := expression.(*ast.Ident)
			if !ok {
				t.Fatalf("unexpected event case %T", expression)
			}
			value, ok := constants[identifier.Name]
			if !ok {
				t.Fatalf("event case %s has no string literal constant", identifier.Name)
			}
			cases++
			t.Run(identifier.Name, func(t *testing.T) {
				if !KnownEventType(value) {
					t.Fatalf("standby rejects replay-supported event %q", value)
				}
			})
		}
	}
	if cases == 0 {
		t.Fatal("State.apply has no event cases")
	}
	for _, value := range []string{"future_event", ""} {
		t.Run("unknown/"+value, func(t *testing.T) {
			if KnownEventType(value) {
				t.Fatalf("standby accepts unknown event %q", value)
			}
			err := NewState().apply(Event{Type: value})
			if !errors.Is(err, errUnknownEventType) || err.Error() != fmt.Sprintf("unknown event type %q", value) {
				t.Fatalf("unknown event error: %v", err)
			}
		})
	}
}
