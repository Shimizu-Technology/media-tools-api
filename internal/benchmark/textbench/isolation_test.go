package textbench

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestPackageStaysIsolated ensures the offline text benchmark never imports
// live app packages, network packages, os/exec, or plugin.
func TestPackageStaysIsolated(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range parsed.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(path, "media-tools-api/") {
				t.Errorf("%s imports app package %s", f, path)
			}
			if path == "net" || strings.HasPrefix(path, "net/") {
				t.Errorf("%s imports network package %s; offline text benchmark must not open sockets", f, path)
			}
			if path == "os/exec" || path == "plugin" {
				t.Errorf("%s imports %s", f, path)
			}
		}
	}
}
