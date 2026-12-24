package holon_test

import (
	"bytes"
	"errors"
	"io/fs"
	"log"
	"log/slog"
	"strings"
	"testing"
	"testing/fstest"

	holon "github.com/holon-sh/sdk-go"
)

type unreadablePage struct{ fstest.MapFS }

func (files unreadablePage) ReadFile(name string) ([]byte, error) {
	if _, err := files.Stat(name); err != nil {
		return nil, err
	}
	return nil, &fs.PathError{Op: "read", Path: name, Err: errors.New("input/output error")}
}

func TestAppPageCannotBeRead(t *testing.T) {
	logs, previous, output, flags := new(bytes.Buffer), slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	defer func() {
		slog.SetDefault(previous)
		// slog.SetDefault also redirects the log package.
		log.SetOutput(output)
		log.SetFlags(flags)
	}()
	for _, name := range []string{"mcp/index.html", "index.html"} {
		app := holon.MustNewApp(holon.AppConfig{
			Name: "com.example/orders", Version: "1", Description: "Orders",
			Page: unreadablePage{fstest.MapFS{name: {Data: []byte("<h1>Orders</h1>")}}},
		})
		cause := "read " + name + ": input/output error"
		if _, err := readPage(t, app); err == nil || !strings.Contains(err.Error(), "The app's page could not be read.") || strings.Contains(err.Error(), cause) {
			t.Errorf("%s: caller saw %v", name, err)
		}
		if !strings.Contains(logs.String(), cause) {
			t.Errorf("%s: logs = %q", name, logs)
		}
	}
}

func TestAppPageBesideFileNamedMCP(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"mcp": "", "index.html": "<h1>Orders</h1>"})
	app := holon.MustNewApp(holon.AppConfig{Name: "com.example/orders", Version: "1", Description: "Orders", PageDir: dir})
	if page, err := readPage(t, app); err != nil || page != "<h1>Orders</h1>" {
		t.Errorf("ui://page = %q, %v", page, err)
	}
}
