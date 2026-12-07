package holon_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	holon "github.com/holon-sh/sdk-go"
)

const markdownType = "text/markdown; charset=utf-8; variant=GFM"

type pageResponse struct {
	status                  int
	contentType, vary, link string
	body                    string
}

func servePages(t *testing.T, files map[string]string) func(path, accept string) pageResponse {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	origin, _ := serve(t.Context(), t, mcp.NewServer(&mcp.Implementation{Name: "app", Version: "1"}, nil), holon.WithFrontend(root))
	return func(path, accept string) pageResponse {
		t.Helper()
		request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, origin+path, nil)
		if accept != "" {
			request.Header.Set("Accept", accept)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		header := response.Header.Get
		return pageResponse{response.StatusCode, header("Content-Type"), header("Vary"), header("Link"), string(body)}
	}
}

func TestPageMarkdownConversion(t *testing.T) {
	data, err := os.ReadFile("testdata/markdown.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Rule, HTML, Markdown string }
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for at, c := range cases {
		files[strconv.Itoa(at)+".html"] = c.HTML
	}
	get := servePages(t, files)
	for at, c := range cases {
		if got := get("/"+strconv.Itoa(at)+".html.md", "").body; got != c.Markdown {
			t.Errorf("%s:\n got %q\nwant %q", c.Rule, got, c.Markdown)
		}
	}
}

func TestPageMarkdownNegotiation(t *testing.T) {
	get := servePages(t, map[string]string{"index.html": "<h1>Home</h1>", "index.md/index.html": "<h1>Other</h1>"})
	html := "text/html; charset=utf-8"
	for _, c := range []struct{ accept, contentType string }{
		{"text/markdown", markdownType},
		{"*/*", html},
		{"text/html, text/markdown", markdownType},
		{"text/html, text/markdown;q=0.5", html},
		{"text/markdown;q=0", html},
	} {
		if response := get("/", c.accept); response.contentType != c.contentType || response.vary != "Accept" {
			t.Errorf("%s: %+v", c.accept, response)
		}
	}
}

func TestPageMarkdownTwins(t *testing.T) {
	get := servePages(t, map[string]string{
		"index.html":       "<h1>Home</h1>",
		"docs/index.html":  "<h1>Docs</h1>",
		"about.html":       "<h1>About</h1>",
		"guide/index.html": "<h1>Guide</h1>",
		"guide/index.md":   "# Written\n",
		"data.css":         "text",
	})
	for _, c := range []struct{ page, reference, twin, markdown string }{
		{"/", "<./index.md>", "/index.md", "# Home\n"},
		{"/docs", "<./docs/index.md>", "/docs/index.md", "# Docs\n"},
		{"/about.html", "<./about.html.md>", "/about.html.md", "# About\n"},
	} {
		if link := get(c.page, "text/html").link; link != c.reference+`; rel="alternate"; type="text/markdown"` {
			t.Errorf("%s: link %q", c.page, link)
		}
		if response := get(c.twin, ""); response.status != http.StatusOK || response.contentType != markdownType || response.body != c.markdown {
			t.Errorf("%s: %+v", c.twin, response)
		}
	}
	for _, path := range []string{"/guide/", "/guide/index.md"} {
		if response := get(path, "text/markdown"); response.contentType != "text/markdown; charset=utf-8" || response.body != "# Written\n" {
			t.Errorf("%s: %+v", path, response)
		}
	}
	for _, path := range []string{"/docs.md", "/data.css.md"} {
		if status := get(path, "").status; status != http.StatusNotFound {
			t.Errorf("%s: %d", path, status)
		}
	}
	if contentType := get("/data.css", "text/markdown").contentType; contentType != "text/css; charset=utf-8" {
		t.Errorf("non-HTML file: %s", contentType)
	}
}

func TestPageMarkdownNotFound(t *testing.T) {
	withHome := servePages(t, map[string]string{"index.html": "<h1>Home</h1>"})
	withoutHome := servePages(t, map[string]string{"about.html": "<h1>About</h1>"})
	for _, c := range []struct {
		get                             func(path, accept string) pageResponse
		path, accept, contentType, home string
	}{
		{withHome, "/a/b/missing", "text/markdown", markdownType, "(../../index.md)"},
		{withHome, "/missing", "text/markdown", markdownType, "(./index.md)"},
		{withoutHome, "/missing", "text/markdown", markdownType, ""},
		{withHome, "/missing", "text/html", "", ""},
	} {
		response := c.get(c.path, c.accept)
		linked := strings.Contains(response.body, "index.md")
		if c.home != "" {
			linked = strings.Contains(response.body, c.home)
		}
		if response.status != http.StatusNotFound || response.contentType != c.contentType || response.vary != "Accept" || linked != (c.home != "") {
			t.Errorf("%s %s: %+v", c.path, c.accept, response)
		}
	}
}
