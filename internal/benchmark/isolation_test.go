package benchmark

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestPackageStaysIsolated keeps the benchmark away from the live app and the
// network: no imports of other internal packages, and net/http only in the
// gate, which never dials without a permit.
func TestPackageStaysIsolated(t *testing.T) {
	files, setupErr := filepath.Glob("*.go")
	if setupErr != nil {
		t.Fatal(setupErr)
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
			path, setupErr := strconv.Unquote(imp.Path.Value)
			if setupErr != nil {
				t.Fatal(setupErr)
			}
			if strings.Contains(path, "media-tools-api/") {
				t.Errorf("%s imports app package %s", f, path)
			}
			if (path == "net" || strings.HasPrefix(path, "net/")) && !(f == "gate.go" && path == "net/http") {
				t.Errorf("%s imports %s; only the gate may reference net/http", f, path)
			}
			if path == "os/exec" || path == "plugin" {
				t.Errorf("%s imports %s", f, path)
			}
		}
	}
}
