package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestREADMEMatchesCommand keeps the README's usage and minimum Go version in step with the command and go.mod.
func TestREADMEMatchesCommand(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	mod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimPrefix(usage, "Usage:\n"), "\n") {
		if !strings.Contains(string(readme), "\n"+strings.TrimSpace(line)+"\n") {
			t.Errorf("README.md lacks the usage line %q", strings.TrimSpace(line))
		}
	}
	version := regexp.MustCompile(`(?m)^go (\d+\.\d+)`).FindSubmatch(mod)
	if version == nil {
		t.Fatal("go.mod has no go directive")
	}
	for _, claim := range regexp.MustCompile(`Go[ -](\d+\.\d+)`).FindAllSubmatch(readme, -1) {
		if string(claim[1]) != string(version[1]) {
			t.Errorf("README.md says Go %s, go.mod says go %s", claim[1], version[1])
		}
	}
}
