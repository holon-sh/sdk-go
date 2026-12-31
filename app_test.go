package holon_test

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/holon-sh/sdk-go/testdata/beside"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func health(context.Context, struct{}) (string, error) { return "ok", nil }

func TestAppConfig(t *testing.T) {
	valid := func() holon.AppConfig {
		return holon.AppConfig{
			Name: "com.example/orders", Version: "0.1.0", Description: strings.Repeat("é", 100),
		}
	}
	if err := holon.NewApp(valid()).Err(); err != nil {
		t.Fatalf("valid config failed: %v", err)
	}
	for _, tc := range []struct {
		want   string
		mutate func(*holon.AppConfig)
	}{
		{"namespace/name", func(c *holon.AppConfig) { c.Name = "orders" }},
		{`Name ""`, func(c *holon.AppConfig) { c.Name = "" }},
		{"200", func(c *holon.AppConfig) { c.Name = "com.example/" + strings.Repeat("a", 190) }},
		{"Version", func(c *holon.AppConfig) { c.Version = "   " }},
		{"Description", func(c *holon.AppConfig) { c.Description = "   " }},
		{"100 runes", func(c *holon.AppConfig) { c.Description += "é" }},
		{"not both", func(c *holon.AppConfig) { c.Page, c.PageDir = fstest.MapFS{}, "web" }},
		{"at least 1s", func(c *holon.AppConfig) { c.ConfirmWithin = 500 * time.Millisecond }},
		{"non-negative", func(c *holon.AppConfig) { c.MaxRequestBodyBytes = -1 }},
	} {
		t.Run(tc.want, func(t *testing.T) {
			cfg := valid()
			tc.mutate(&cfg)
			app := holon.NewApp(cfg)
			// Declarations on a misconfigured App, or on its server, must not panic.
			app.Server().AddPrompt(&mcp.Prompt{Name: "noop"}, nil)
			app.Fn.Write("noop", "Noop.", holon.Void(func(context.Context, struct{}) error { return nil })).NonDestructive()
			if err := app.Err(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Err() = %v, want %q", err, tc.want)
			}
			if err := app.Serve(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Serve() = %v, want %q", err, tc.want)
			}
			var panicked any
			func() {
				defer func() { panicked = recover() }()
				app.Handler(false)
			}()
			if err, _ := panicked.(error); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Handler() panic = %v, want %q", panicked, tc.want)
			}
		})
	}
}

func TestOwner(t *testing.T) {
	app := orders("")
	who := app.Fn.Read("who", "Return caller owner.", func(ctx context.Context, _ struct{}) (string, error) {
		return holon.Owner(ctx)
	})

	client := holontest.New(t, app)
	if _, err := holontest.Call(t.Context(), client, who, struct{}{}); err == nil {
		t.Error("signed-out caller got an owner")
	} else if refused, ok := errors.AsType[*holon.ToolError](err); !ok || refused.Message != "Sign in first." {
		t.Errorf("signed-out error = %T %v", err, err)
	}
	if got, err := holontest.Call(t.Context(), client.With(holontest.As("ada")), who, struct{}{}); err != nil || got != "user:https://issuer.test:ada" {
		t.Errorf("principal owner = %q, %v", got, err)
	}
	if got, err := holontest.Call(t.Context(), client.With(holontest.FromCaller("production", "digest")), who, struct{}{}); err != nil || got != "app_digest" {
		t.Errorf("caller owner = %q, %v", got, err)
	}
	// Principal takes precedence when both principal and caller are present.
	if got, err := holontest.Call(t.Context(), client.With(holontest.As("ada"), holontest.FromCaller("production", "digest")), who, struct{}{}); err != nil || got != "user:https://issuer.test:ada" {
		t.Errorf("both principal and caller = %q, %v", got, err)
	}
}

func TestServeChecksLateDeclarationErrors(t *testing.T) {
	app := orders("")
	app.Fn.Read("health", "Health.", health)
	origin, _ := serving(t.Context(), t, app.Serve)

	// Valid runtime declarations keep working.
	app.Fn.Read("ping", "Ping.", func(context.Context, struct{}) (string, error) { return "pong", nil })
	if res := callTool(t, origin+"/mcp", nil, "ping"); text(res) != "pong" {
		t.Fatalf("runtime read = %+v, want pong", res)
	}

	// Open an in-memory session before the late declaration error.
	near, far := mcp.NewInMemoryTransports()
	if _, err := app.Server().Connect(t.Context(), far, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(), near, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	// A late declaration error (e.g. Confirm(nil)) must reject subsequent requests and never run the write.
	ran := false
	app.Fn.Write("danger", "Danger.", holon.Void(func(context.Context, struct{}) error {
		ran = true
		return nil
	})).Confirm(nil)

	resp, _ := postMCP(t, origin+"/mcp", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"danger","arguments":{}}}`)
	if resp.StatusCode != http.StatusInternalServerError || ran {
		t.Errorf("Serve after Confirm(nil): status=%d ran=%v, want 500 and false", resp.StatusCode, ran)
	}

	// Already-open direct in-memory server sessions must also fail once App.Err() is non-nil.
	if _, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "danger", Arguments: map[string]any{}}); err == nil || ran {
		t.Errorf("in-memory CallTool after Confirm(nil): err=%v ran=%v", err, ran)
	}
}

func readPage(t *testing.T, app *holon.App) (string, error) {
	t.Helper()
	session := connect(t, holontest.New(t, app))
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
	app := holon.NewApp(holon.AppConfig{
		Name: "com.example/orders", Version: "2.0.0", Description: "Customer orders",
		Page: fstest.MapFS{
			"dist/index.html":         {Data: []byte("<h1>Orders</h1>")},
			"dist/reports/index.html": {Data: []byte("<h1>Reports</h1>")},
		},
		FrontendOptions: []holon.FrontendOption{holon.WithFallback(func(u url.URL) (int, string) {
			if strings.HasPrefix(u.Path, "/reports/") {
				return http.StatusOK, "/reports/index.html"
			}
			return http.StatusNotFound, ""
		})},
	})
	app.Fn.Read("health", "Health.", health)
	origin, _ := serving(t.Context(), t, app.Serve)

	for path, want := range map[string]string{"/": "<h1>Orders</h1>", "/reports/acme/": "<h1>Reports</h1>"} {
		if response, body := fetch(t, http.MethodGet, origin+path, nil); response.StatusCode != http.StatusOK || body != want {
			t.Errorf("GET %s = %d %q", path, response.StatusCode, body)
		}
	}
	_, body := postMCP(t, origin+"/mcp", "", `[{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}},`+
		`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{}},{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"health"}}]`)
	if !strings.Contains(body, `"text":"ok"`) {
		t.Errorf("call without arguments after initializing twice = %s", body)
	}
	if page, err := readPage(t, app); err != nil || page != "<h1>Orders</h1>" {
		t.Errorf("ui://page = %q, %v", page, err)
	}

	updated := make(chan string, 1)
	client := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "1"}, &mcp.ClientOptions{
		ResourceUpdatedHandler: func(_ context.Context, r *mcp.ResourceUpdatedNotificationRequest) { updated <- r.Params.URI },
	})
	client.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, r mcp.Request) (mcp.Result, error) {
			if method == "notifications/subscriptions/acknowledged" {
				app.Server().ResourceUpdated(ctx, &mcp.ResourceUpdatedNotificationParams{URI: "ui://page"})
			}
			return next(ctx, method, r)
		}
	})
	for version, want := range map[string]bool{"2025-11-25": false, "2026-07-28": true} {
		session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: origin + "/mcp"}, &mcp.ClientSessionOptions{ProtocolVersion: version})
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		offered := session.InitializeResult().Capabilities.Resources.Subscribe
		subscribe := session.Subscribe(t.Context(), &mcp.SubscribeParams{URI: "ui://page"})
		unsubscribe := session.Unsubscribe(t.Context(), &mcp.UnsubscribeParams{URI: "ui://other"})
		if offered != want || (subscribe == nil) != want || (unsubscribe == nil) != want {
			t.Errorf("%s: subscriptions offered = %v, Subscribe = %v, Unsubscribe = %v", version, offered, subscribe, unsubscribe)
		}
	}
	if uri := receive(t, updated); uri != "ui://page" {
		t.Errorf("updated resource = %q", uri)
	}
}

type logRecord struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

type logRecorder struct {
	mu      sync.Mutex
	records []logRecord
}

func (r *logRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (r *logRecorder) Handle(_ context.Context, rec slog.Record) error {
	attrs := map[string]string{}
	rec.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	r.mu.Lock()
	r.records = append(r.records, logRecord{level: rec.Level, msg: rec.Message, attrs: attrs})
	r.mu.Unlock()
	return nil
}

func (r *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *logRecorder) WithGroup(string) slog.Handler      { return r }

func (r *logRecorder) drain() []logRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	got := r.records
	r.records = nil
	return got
}

func recordLogs(t *testing.T) *logRecorder {
	t.Helper()
	rec, prev, out, flags := &logRecorder{}, slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(rec))
	t.Cleanup(func() { slog.SetDefault(prev); log.SetOutput(out); log.SetFlags(flags) })
	return rec
}

func TestAppServesHolonUIDistBundles(t *testing.T) {
	dist := t.TempDir() + "/dist"
	fromDir := orders(dist)
	dirOrigin, _ := serving(t.Context(), t, fromDir.Serve)
	logs := recordLogs(t)
	for _, stage := range []struct {
		files       map[string]string
		want, cause string
	}{
		{nil, "The app's page has not been built.", ""},
		{map[string]string{"mcp/index.html/keep": ""}, "The app's page could not be read.", dist + "/mcp/index.html"},
		{map[string]string{"index.html/keep": ""}, "The app's page could not be read.", dist + "/index.html"},
		{map[string]string{"mcp": "", "index.html": "<h1>Orders</h1>"}, "<h1>Orders</h1>", ""},
	} {
		writeFiles(t, dist, stage.files)
		got, err := readPage(t, fromDir)
		if err != nil {
			got = err.Error()
		}
		logged := logs.drain()
		logOK := stage.cause == "" && len(logged) == 0 ||
			stage.cause != "" && len(logged) == 1 && logged[0].level == slog.LevelError && strings.Contains(logged[0].attrs["cause"], stage.cause)
		if !strings.Contains(got, stage.want) || strings.Contains(got, dist) || !logOK {
			t.Errorf("ui://page over %v = %q, want %q; logs: %+v", stage.files, got, stage.want, logged)
		}
		if err := os.RemoveAll(dist); err != nil {
			t.Fatal(err)
		}
	}
	writeFiles(t, dist, map[string]string{"mcp/index.html": "<h1>MCP</h1>", "web/index.html": "<h1>Web</h1>", "web/index.md": "# Web\n"})
	embedded := holon.NewApp(holon.AppConfig{
		Name: "com.example/orders", Version: "1", Description: "Orders",
		Page: fstest.MapFS{
			"dist/mcp/index.html": {Data: []byte("<h1>MCP</h1>")},
			"dist/web/index.html": {Data: []byte("<h1>Web</h1>")},
			"dist/web/index.md":   {Data: []byte("# Web\n")},
		},
	})
	embeddedOrigin, _ := serving(t.Context(), t, embedded.Serve)
	for name, served := range map[string]struct {
		app    *holon.App
		origin string
	}{"PageDir": {fromDir, dirOrigin}, "Page": {embedded, embeddedOrigin}} {
		if page, err := readPage(t, served.app); err != nil || page != "<h1>MCP</h1>" {
			t.Errorf("%s ui://page = %q, %v", name, page, err)
		}
		for path, want := range map[string]string{"/": "# Web\n", "/missing": "[./index.md](./index.md)"} {
			if _, body := fetch(t, http.MethodGet, served.origin+path, http.Header{"Accept": {"text/markdown"}}); !strings.Contains(body, want) {
				t.Errorf("%s GET %s = %q, want %q", name, path, body, want)
			}
		}
	}
}

func TestServerJSONDefaults(t *testing.T) {
	const complete = `{"name":"com.example/orders","version":"1.2.3","description":"Customer orders","title":"Orders","websiteUrl":"https://orders.example"}`
	for name, tc := range map[string]struct {
		file   string
		config holon.AppConfig
		want   mcp.Implementation
	}{
		"fills omitted fields": {complete, holon.AppConfig{}, mcp.Implementation{
			Name: "com.example/orders", Version: "1.2.3", Description: "Customer orders", Title: "Orders", WebsiteURL: "https://orders.example",
		}},
		"keeps explicit fields": {complete, holon.AppConfig{Name: "com.example/custom", Title: "Custom"}, mcp.Implementation{
			Name: "com.example/custom", Version: "1.2.3", Description: "Customer orders", Title: "Custom", WebsiteURL: "https://orders.example",
		}},
		"ignores blank and non-string fields": {
			`{"name":"com.example/orders","version":"1.0.0","description":"Orders","title":"   ","websiteUrl":123}`, holon.AppConfig{},
			mcp.Implementation{Name: "com.example/orders", Version: "1.0.0", Description: "Orders"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFiles(t, ".", map[string]string{"server.json": tc.file})
			session := connect(t, holontest.New(t, holon.NewApp(tc.config)))
			if info := session.InitializeResult().ServerInfo; !reflect.DeepEqual(*info, tc.want) {
				t.Errorf("serverInfo = %+v, want %+v", *info, tc.want)
			}
		})
	}
	t.Run("prefers the file beside NewApp's caller", func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeFiles(t, ".", map[string]string{"server.json": complete})
		session := connect(t, holontest.New(t, beside.App()))
		if name := session.InitializeResult().ServerInfo.Name; name != "com.example/beside" {
			t.Errorf("name = %q, want com.example/beside", name)
		}
	})
	for _, invalid := range []string{"{", "null"} {
		t.Run(invalid, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFiles(t, ".", map[string]string{"server.json": invalid})
			if err := holon.NewApp(holon.AppConfig{Name: "com.example/orders", Version: "1", Description: "Orders"}).Err(); err == nil {
				t.Error("NewApp accepted invalid server.json")
			}
		})
	}
}

func TestMaxRequestBodyBytes(t *testing.T) {
	echo := func(limit int64) (*holon.App, *holon.ReadFn[sample, int]) {
		app := holon.NewApp(holon.AppConfig{Name: "com.example/orders", Version: "0.1.0", Description: "Orders", MaxRequestBodyBytes: limit})
		fn := app.Fn.Read("echo", "Echo.", func(_ context.Context, in sample) (int, error) { return len(in.Value), nil })
		return app, fn
	}
	body := func(n int) string {
		raw, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "echo", "arguments": sample{Value: strings.Repeat("a", n)}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	post := func(h http.Handler, n int) int {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(body(n)))
		req.Header = http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json, text/event-stream"}}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	small, _ := echo(512)
	served, _ := serving(t.Context(), t, small.Serve)
	for _, tc := range []struct{ n, want int }{{64, http.StatusOK}, {1024, http.StatusRequestEntityTooLarge}} {
		if resp, _ := postMCP(t, served+"/mcp", "", body(tc.n)); resp.StatusCode != tc.want {
			t.Errorf("Serve %d = %d, want %d", tc.n, resp.StatusCode, tc.want)
		}
		if code := post(small.Handler(false), tc.n); code != tc.want {
			t.Errorf("Handler %d = %d, want %d", tc.n, code, tc.want)
		}
	}
	const largeSize = 4<<20 + 1024
	large, echoLarge := echo(5 << 20)
	if got, err := holontest.Call(t.Context(), holontest.New(t, large), echoLarge, sample{Value: strings.Repeat("a", largeSize)}); err != nil || got != largeSize {
		t.Errorf("above 4 MiB = %d, %v; want %d", got, err, largeSize)
	}
	small.Fn.Read("file", "File.", fileReport)
	for _, tc := range []struct{ n, want int }{{1024, http.StatusOK}, {1_500_000, http.StatusRequestEntityTooLarge}} {
		if code := post(small.Handler(false), tc.n); code != tc.want {
			t.Errorf("with inline file budget %d = %d, want %d", tc.n, code, tc.want)
		}
	}
}
