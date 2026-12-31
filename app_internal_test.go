package holon

import (
	"context"
	"encoding/base64"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/holon-sh/sdk-go/files"
)

func TestFindServerJSON(t *testing.T) {
	write := func(path string) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte("{}"), 0o644)); err != nil {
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
		t.Errorf("caller priority = %q, want the app's server.json", got)
	}

	emptyCWD := t.TempDir()
	if got := findServerJSON(cwd, "example.com/trimmed/server.go"); got != filepath.Join(cwd, "server.json") {
		t.Errorf("trimmed caller = %q, want cwd server.json", got)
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
}

func TestRequestBodyLimit(t *testing.T) {
	type upload struct {
		File files.File `json:"file" maxSize:"1024"`
	}
	app := NewApp(AppConfig{Name: "com.example/orders", Version: "0.1.0", Description: "Orders"})
	app.Fn.Read("upload", "Upload.", func(context.Context, upload) (int, error) { return 0, nil })
	for _, tc := range []struct{ maxBody, want int64 }{
		{512, 512 + int64(base64.StdEncoding.EncodedLen(1024))},
		{math.MaxInt64, math.MaxInt64},
		{math.MaxInt64 - 10, math.MaxInt64},
	} {
		if got := requestBodyLimit(app.server, tc.maxBody); got != tc.want {
			t.Errorf("requestBodyLimit(%d) = %d, want %d", tc.maxBody, got, tc.want)
		}
	}
}
