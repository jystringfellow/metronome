package api_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestBrowserTestsRunInCI(t *testing.T) {
	workflow := boardFile(t, "../../.github/workflows/ci.yml")
	command := regexp.MustCompile(`(?m)^\s*go test [^\n]*-run '([^']+)' \./internal/api(?:\s|$)`).FindSubmatch(workflow)
	if command == nil {
		t.Fatal("no browser test filter in CI")
	}
	filter, err := regexp.Compile(string(command[1]))
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("*_browser_test.go")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, filename := range files {
		file, err := parser.ParseFile(token.NewFileSet(), filename, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			test, ok := decl.(*ast.FuncDecl)
			if !ok || test.Body == nil || !strings.HasPrefix(test.Name.Name, "Test") {
				continue
			}
			usesBrowser, usesMonkey := false, false
			ast.Inspect(test.Body, func(node ast.Node) bool {
				if call, ok := node.(*ast.CallExpr); ok {
					if helper, ok := call.Fun.(*ast.Ident); ok {
						switch helper.Name {
						case "boardBrowserPath", "openBoardBrowser":
							usesBrowser = true
						case "monkeyBrowserPath", "openMonkeyBrowser":
							usesMonkey = true
						}
					}
				}
				return true
			})
			if strings.HasPrefix(test.Name.Name, "TestMonkey") || usesMonkey {
				if !strings.HasPrefix(test.Name.Name, "TestMonkey") || !usesMonkey || usesBrowser || filter.MatchString(test.Name.Name) {
					t.Errorf("%s: %s must be named TestMonkey*, directly use the monkey browser gate only, and stay out of the CI browser filter %s", filename, test.Name.Name, filter)
				}
				continue
			}
			if usesBrowser {
				count++
				if !filter.MatchString(test.Name.Name) {
					t.Errorf("%s: %s does not match the CI browser test filter %s", filename, test.Name.Name, filter)
				}
			}
		}
	}
	if count == 0 {
		t.Fatal("no browser tests found")
	}
}
