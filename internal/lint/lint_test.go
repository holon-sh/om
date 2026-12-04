// Package lint holds repository rules that would otherwise live as prose in agent instructions.
package lint

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// TestRepositoryRules fails on code that breaks a rule of the repository, naming the file, the line and the rule.
func TestRepositoryRules(t *testing.T) {
	fset := token.NewFileSet()
	err := filepath.WalkDir("../..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && (entry.Name() == "testdata" || strings.HasPrefix(entry.Name(), ".")) && path != "../.." {
			return filepath.SkipDir
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, violation := range violations(file, strings.HasSuffix(path, "_test.go")) {
			t.Errorf("%s: %s", fset.Position(violation.Pos()), rules[violation.rule])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

const (
	sleepInTest = iota
	errorText
)

var rules = map[int]string{
	sleepInTest: "a test must not wait on the wall clock; inject a clock or synchronize on the event",
	errorText:   "production code must match an error with errors.Is or errors.As, not by its message",
}

type violation struct {
	ast.Node
	rule int
}

func violations(file *ast.File, test bool) []violation {
	var found []violation
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.CallExpr:
			switch pkg, name := qualified(node.Fun); {
			case test && pkg == "time" && (name == "Sleep" || name == "After" || name == "Tick"):
				found = append(found, violation{node, sleepInTest})
			case !test && pkg == "strings" && anyErrorText(node.Args...):
				found = append(found, violation{node, errorText})
			}
		case *ast.BinaryExpr:
			if !test && (node.Op == token.EQL || node.Op == token.NEQ) && anyErrorText(node.X, node.Y) {
				found = append(found, violation{node, errorText})
			}
		}
		return true
	})
	return found
}

func qualified(expr ast.Expr) (string, string) {
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return "", ""
	}
	pkg, ok := selector.X.(*ast.Ident)
	if !ok {
		return "", ""
	}
	return pkg.Name, selector.Sel.Name
}

func anyErrorText(exprs ...ast.Expr) bool {
	for _, expr := range exprs {
		call, ok := expr.(*ast.CallExpr)
		if !ok || len(call.Args) != 0 {
			continue
		}
		if selector, ok := call.Fun.(*ast.SelectorExpr); ok && selector.Sel.Name == "Error" {
			return true
		}
	}
	return false
}

// TestRulesCatchViolations keeps each rule able to fail.
func TestRulesCatchViolations(t *testing.T) {
	const source = `package p
func f(err error) bool {
	time.Sleep(1)
	return strings.Contains(err.Error(), "x") || err.Error() == "y"
}`
	file, err := parser.ParseFile(token.NewFileSet(), "p.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	count := func(test bool) map[int]int {
		counts := map[int]int{}
		for _, v := range violations(file, test) {
			counts[v.rule]++
		}
		return counts
	}
	if got := count(false); got[errorText] != 2 || got[sleepInTest] != 0 {
		t.Errorf("production file: %v, want 2 error-text and no sleep violations", got)
	}
	if got := count(true); got[sleepInTest] != 1 || got[errorText] != 0 {
		t.Errorf("test file: %v, want 1 sleep and no error-text violations", got)
	}
}
