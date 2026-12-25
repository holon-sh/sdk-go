package holon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFindServerJSON(t *testing.T) {
	write := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	root := t.TempDir()
	cwd := filepath.Join(root, "cwd")
	appDir := filepath.Join(root, "app")
	nestedSrc := filepath.Join(appDir, "cmd", "server", "main.go")
	write(filepath.Join(cwd, "server.json"))
	write(filepath.Join(appDir, "go.mod"))
	write(filepath.Join(appDir, "server.json"))
	write(nestedSrc)

	if got := findServerJSON(cwd, nestedSrc); got != filepath.Join(appDir, "server.json") {
		t.Errorf("caller priority = %q, want %q", got, filepath.Join(appDir, "server.json"))
	}

	emptyCWD := t.TempDir()
	if got := findServerJSON(emptyCWD, nestedSrc); got != filepath.Join(appDir, "server.json") {
		t.Errorf("caller without cwd server.json = %q, want %q", got, filepath.Join(appDir, "server.json"))
	}

	if got := findServerJSON(cwd, "example.com/trimmed/server.go"); got != filepath.Join(cwd, "server.json") {
		t.Errorf("trimmed caller fallback = %q, want %q", got, filepath.Join(cwd, "server.json"))
	}

	if got := findServerJSON(cwd, filepath.Join(root, "missing", "server.go")); got != filepath.Join(cwd, "server.json") {
		t.Errorf("missing caller fallback = %q, want %q", got, filepath.Join(cwd, "server.json"))
	}

	if got := findServerJSON(emptyCWD, "example.com/trimmed/server.go"); got != "" {
		t.Errorf("relative trimmed caller path = %q, want empty", got)
	}

	bounded := t.TempDir()
	write(filepath.Join(bounded, "server.json"))
	subMod := filepath.Join(bounded, "sub")
	subSrc := filepath.Join(subMod, "server.go")
	write(filepath.Join(subMod, "go.mod"))
	write(subSrc)
	if got := findServerJSON(emptyCWD, subSrc); got != "" {
		t.Errorf("crossed go.mod boundary: got %q, want empty", got)
	}
	if got := findServerJSON(cwd, subSrc); got != filepath.Join(cwd, "server.json") {
		t.Errorf("cwd fallback after go.mod boundary = %q, want %q", got, filepath.Join(cwd, "server.json"))
	}

	if caller := callerSourceFile(); !strings.HasSuffix(caller, "app_internal_test.go") {
		t.Errorf("callerSourceFile = %q, want app_internal_test.go", caller)
	}
}
