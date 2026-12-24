package holon_test

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/fn"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func health(context.Context) (string, error) { return "ok", nil }

func TestAppConfig(t *testing.T) {
	valid := func() holon.AppConfig {
		return holon.AppConfig{
			Name: "com.example/orders", Version: "0.1.0", Description: strings.Repeat("é", 100),
			Functions: []holon.Function{fn.Read0("Health.", health)},
		}
	}
	holon.MustNewApp(valid())
	named := func(name string) []holon.Function {
		return []holon.Function{fn.Read0("Health.", health, fn.WithName(name))}
	}
	for _, tc := range []struct {
		want   string
		mutate func(*holon.AppConfig)
	}{
		{"namespace/name", func(c *holon.AppConfig) { c.Name = "orders" }},
		{"200", func(c *holon.AppConfig) { c.Name = "com.example/" + strings.Repeat("a", 190) }},
		{"Version", func(c *holon.AppConfig) { c.Version = "   " }},
		{"Description", func(c *holon.AppConfig) { c.Description = "   " }},
		{"100 runes", func(c *holon.AppConfig) { c.Description += "é" }},
		{"not both", func(c *holon.AppConfig) { c.Page, c.PageDir = fstest.MapFS{}, "web" }},
		{"at least 1s", func(c *holon.AppConfig) { c.ConfirmWithin = 500 * time.Millisecond }},
		{"nil Function", func(c *holon.AppConfig) { c.Functions = []holon.Function{nil} }},
		{"duplicate", func(c *holon.AppConfig) { c.Functions = append(c.Functions, c.Functions...) }},
		{"reserved", func(c *holon.AppConfig) { c.Functions = named("then") }},
		{"invalid function name", func(c *holon.AppConfig) { c.Functions = named("get order") }},
		{`reserved key "ui"`, func(c *holon.AppConfig) {
			c.Page = fstest.MapFS{}
			c.Functions = []holon.Function{fn.Read0("Health.", health, fn.WithPage(), fn.WithMeta(map[string]any{"ui": ""}))}
		}},
		{"WithName", func(c *holon.AppConfig) {
			c.Functions = []holon.Function{fn.Read0("Anon.", func(context.Context) (string, error) { return "", nil })}
		}},
	} {
		t.Run(tc.want, func(t *testing.T) {
			cfg := valid()
			tc.mutate(&cfg)
			defer func() {
				if err, _ := recover().(error); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("MustNewApp error = %v, want %q", err, tc.want)
				}
			}()
			holon.MustNewApp(cfg)
		})
	}
}

func TestConfirmedUnforgeable(t *testing.T) {
	write, destroy := reflect.TypeFor[holon.WriteContext](), reflect.TypeFor[holon.DestructiveContext]()
	if reflect.TypeFor[context.Context]().Implements(write) || write.Implements(destroy) || reflect.TypeFor[*holon.ConfirmedWrite[string]]().Implements(destroy) {
		t.Error("a context passes for one that may do more")
	}
	for name, use := range map[string]func(*holon.Confirmed[string]){
		"data":    func(c *holon.Confirmed[string]) { c.Data() },
		"context": func(c *holon.Confirmed[string]) { holon.Context(c) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("a Confirmed that no confirmation made was usable")
				}
			}()
			use(&holon.Confirmed[string]{})
		})
	}
}

func readPage(t *testing.T, app *holon.App) (string, error) {
	t.Helper()
	session, err := holontest.New(t, app).RawSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if session.InitializeResult().Capabilities.Extensions["io.modelcontextprotocol/ui"] == nil {
		t.Error("an app with a page does not declare the MCP Apps extension")
	}
	page, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "ui://page"})
	if err != nil {
		return "", err
	}
	if page.Contents[0].MIMEType != "text/html;profile=mcp-app" {
		t.Errorf("page type = %q", page.Contents[0].MIMEType)
	}
	return page.Contents[0].Text, nil
}

func TestAppServe(t *testing.T) {
	app := holon.MustNewApp(holon.AppConfig{
		Name: "com.example/orders", Version: "2.0.0", Description: "Customer orders",
		Page: fstest.MapFS{
			"dist/index.html":         {Data: []byte("<h1>Orders</h1>")},
			"dist/reports/index.html": {Data: []byte("<h1>Reports</h1>")},
		},
		FrontendOptions: []holon.FrontendOption{holon.WithFallback(func(u url.URL) holon.Fallback {
			if strings.HasPrefix(u.Path, "/reports/") {
				return holon.ServeFile("/reports/index.html")
			}
			return holon.Fallback{}
		})},
		Functions: []holon.Function{fn.Read0("Health.", health)},
	})
	mcp.AddTool(app.Server(), &mcp.Tool{Name: "raw"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return nil, nil, nil
	})
	origin, _ := serving(t.Context(), t, app.Serve)

	for path, want := range map[string]string{"/": "<h1>Orders</h1>", "/reports/acme/": "<h1>Reports</h1>"} {
		if response, body := fetch(t, http.MethodGet, origin+path, nil); response.StatusCode != http.StatusOK || body != want {
			t.Errorf("GET %s = %d %q", path, response.StatusCode, body)
		}
	}
	callTool(t, origin+"/mcp", nil, "raw")
	request, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, origin+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"health"}}`))
	request.Header = http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json, text/event-stream"}}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if body, _ := io.ReadAll(response.Body); !strings.Contains(string(body), `"text":"ok"`) {
		t.Errorf("call without arguments = %s", body)
	}
	if page, err := readPage(t, app); err != nil || page != "<h1>Orders</h1>" {
		t.Errorf("ui://page = %q, %v", page, err)
	}
	session, err := holontest.New(t, app).RawSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if info := session.InitializeResult().ServerInfo; info.Name != "com.example/orders" || info.Version != "2.0.0" || info.Description != "Customer orders" {
		t.Errorf("serverInfo = %+v", info)
	}
}

func TestPageDirIsReadWhenAsked(t *testing.T) {
	dir := t.TempDir()
	app := holon.MustNewApp(holon.AppConfig{Name: "com.example/orders", Version: "1", Description: "Orders", PageDir: dir})
	if _, err := readPage(t, app); err == nil || !strings.Contains(err.Error(), "The app's page has not been built.") {
		t.Fatalf("before the build = %v", err)
	}
	writeFiles(t, dir, map[string]string{"index.html": "<h1>Built</h1>"})
	if page, err := readPage(t, app); err != nil || page != "<h1>Built</h1>" {
		t.Fatalf("after the build = %q, %v", page, err)
	}
}
