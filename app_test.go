package holon_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/fn"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func connectInMemory(t *testing.T, srv *mcp.Server) *mcp.ClientSession {
	t.Helper()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestAppConfigValidation(t *testing.T) {
	type okIn struct {
		Name string `json:"name"`
	}
	type okOut struct {
		OK bool `json:"ok"`
	}
	noop := func(_ context.Context, _ okIn) (okOut, error) { return okOut{OK: true}, nil }
	okFn := fn.Read("Say ok.", noop, fn.WithName("ok"))

	valid := func() holon.AppConfig {
		return holon.AppConfig{
			Name:        "com.example/orders",
			Version:     "0.1.0",
			Description: "Customer orders service",
			Functions:   []holon.Function{okFn},
		}
	}

	if _, err := holon.NewApp(valid()); err != nil {
		t.Fatalf("valid AppConfig rejected: %v", err)
	}
	unicodeCfg := valid()
	unicodeCfg.Description = strings.Repeat("é", 100)
	if _, err := holon.NewApp(unicodeCfg); err != nil {
		t.Fatalf("100-rune description rejected: %v", err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*holon.AppConfig)
		want   string
	}{
		{"missing slash in name", func(c *holon.AppConfig) { c.Name = "orders" }, "namespace/name"},
		{"name exceeds 200 bytes", func(c *holon.AppConfig) { c.Name = "com.example/" + strings.Repeat("a", 190) }, "200"},
		{"empty version", func(c *holon.AppConfig) { c.Version = "   " }, "Version"},
		{"empty description", func(c *holon.AppConfig) { c.Description = "   " }, "Description"},
		{"description exceeds 100 runes", func(c *holon.AppConfig) { c.Description = strings.Repeat("é", 101) }, "100 runes"},
		{"both Page and PageDir", func(c *holon.AppConfig) { c.Page = fstest.MapFS{}; c.PageDir = "web" }, "not both"},
		{"ConfirmWithin below 1s", func(c *holon.AppConfig) { c.ConfirmWithin = 500 * time.Millisecond }, "at least 1s"},
		{"nil function entry", func(c *holon.AppConfig) { c.Functions = []holon.Function{nil} }, "nil Function"},
		{"duplicate function name", func(c *holon.AppConfig) { c.Functions = []holon.Function{okFn, okFn} }, "duplicate"},
		{"WithPage without Page", func(c *holon.AppConfig) {
			c.Functions = []holon.Function{fn.Read("Paged.", noop, fn.WithName("paged"), fn.WithPage())}
		}, "WithPage"},
		{"anonymous closure without WithName", func(c *holon.AppConfig) { c.Functions = []holon.Function{fn.Read("Anon.", noop)} }, "WithName"},
		{"empty function description", func(c *holon.AppConfig) {
			c.Functions = []holon.Function{fn.Read("   ", noop, fn.WithName("emptyDesc"))}
		}, "non-empty description"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid()
			tc.mutate(&cfg)
			if _, err := holon.NewApp(cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("NewApp error = %v, want substring %q", err, tc.want)
			}
		})
	}

	for _, reserved := range []string{"then", "toJSON", "constructor", "__proto__", "prototype", "valueOf", "toString"} {
		t.Run("reserved_"+reserved, func(t *testing.T) {
			cfg := valid()
			cfg.Functions = []holon.Function{fn.Read("Bad.", noop, fn.WithName(reserved))}
			if _, err := holon.NewApp(cfg); err == nil || !strings.Contains(err.Error(), "reserved") {
				t.Fatalf("reserved name %q: got err=%v", reserved, err)
			}
		})
	}

	t.Run("MustNewApp panics on invalid config", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected MustNewApp to panic on invalid config")
			}
		}()
		holon.MustNewApp(holon.AppConfig{Name: "bad"})
	})
}

func TestConfirmedUnforgeable(t *testing.T) {
	write, destroy := reflect.TypeFor[holon.WriteContext](), reflect.TypeFor[holon.DestructiveContext]()
	if reflect.TypeFor[context.Context]().Implements(write) || write.Implements(destroy) || reflect.TypeFor[*holon.ConfirmedWrite[string]]().Implements(destroy) {
		t.Error("a context passes for one that may do more")
	}
	var zero holon.Confirmed[string]
	for _, tc := range []struct {
		name string
		call func()
	}{
		{"Data", func() { _ = zero.Data() }},
		{"Principal", func() { _ = zero.Principal() }},
		{"Caller", func() { _ = zero.Caller() }},
		{"Deadline", func() { _, _ = zero.Deadline() }},
		{"Done", func() { _ = zero.Done() }},
		{"Err", func() { _ = zero.Err() }},
		{"Value", func() { _ = zero.Value("k") }},
		{"holon.Context", func() { _ = holon.Context(&zero) }},
		{"nil receiver Data", func() { var p *holon.Confirmed[string]; _ = p.Data() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("expected unsealed Confirmed.%s to panic", tc.name)
				}
			}()
			tc.call()
		})
	}
}

func TestAppPage(t *testing.T) {
	t.Run("embedded dist unwrap, markdown twins, fallback, and ui://page", func(t *testing.T) {
		embedLike := fstest.MapFS{
			"dist/index.html":         &fstest.MapFile{Data: []byte("<!doctype html><h1>Orders</h1>")},
			"dist/index.md":           &fstest.MapFile{Data: []byte("# Orders\n")},
			"dist/reports/index.html": &fstest.MapFile{Data: []byte("<main>Reports</main>")},
			"dist/.secret":            &fstest.MapFile{Data: []byte("hidden")},
		}
		app := holon.MustNewApp(holon.AppConfig{
			Name:        "com.example/paged",
			Version:     "0.1.0",
			Description: "App with embedded dist page",
			Page:        embedLike,
			FrontendOptions: []holon.FrontendOption{
				holon.WithFallback(func(u url.URL) holon.Fallback {
					if strings.HasPrefix(u.Path, "/reports/") {
						return holon.ServeFile("/reports/index.html")
					}
					return holon.Fallback{}
				}),
			},
			Functions: []holon.Function{
				fn.Read0("Health.", func(_ context.Context) (string, error) { return "ok", nil },
					fn.WithName("health"), fn.WithPage(), fn.WithPageVisibility("model", "app")),
			},
		})
		srv := httptest.NewServer(app.Handler(false))
		defer srv.Close()

		resp, body := fetch(t, http.MethodGet, srv.URL+"/", nil)
		if resp.StatusCode != http.StatusOK || body != "<!doctype html><h1>Orders</h1>" ||
			resp.Header.Get("Link") != `<./index.md>; rel="alternate"; type="text/markdown"` ||
			resp.Header.Get("Vary") != "Accept" {
			t.Fatalf("GET /: %d %v %q", resp.StatusCode, resp.Header, body)
		}
		if resp, body = fetch(t, http.MethodGet, srv.URL+"/", http.Header{"Accept": {"text/markdown"}}); resp.StatusCode != http.StatusOK || body != "# Orders\n" || resp.Header.Get("Content-Type") != "text/markdown; charset=utf-8" {
			t.Fatalf("GET / (markdown): %d %v %q", resp.StatusCode, resp.Header, body)
		}
		if resp, body = fetch(t, http.MethodGet, srv.URL+"/reports/acme/", nil); resp.StatusCode != http.StatusOK || body != "<main>Reports</main>" {
			t.Fatalf("fallback /reports/acme/: %d %q", resp.StatusCode, body)
		}
		if resp, body = fetch(t, http.MethodGet, srv.URL+"/missing", http.Header{"Accept": {"text/markdown"}}); resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "[./index.md](./index.md)") {
			t.Fatalf("markdown 404: %d %q", resp.StatusCode, body)
		}
		if resp, _ = fetch(t, http.MethodGet, srv.URL+"/.secret", nil); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("hidden file /.secret: %d", resp.StatusCode)
		}

		cs := connectInMemory(t, app.Server())
		if caps := cs.InitializeResult().Capabilities; caps == nil || caps.Extensions["io.modelcontextprotocol/ui"] == nil {
			t.Fatalf("expected io.modelcontextprotocol/ui capability, got %+v", caps)
		}
		pageRes, err := cs.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "ui://page"})
		if err != nil || len(pageRes.Contents) != 1 || pageRes.Contents[0].MIMEType != "text/html;profile=mcp-app" ||
			pageRes.Contents[0].Text != "<!doctype html><h1>Orders</h1>" {
			t.Fatalf("ui://page = (%+v, %v)", pageRes, err)
		}
	})

	t.Run("unbuilt Page returns clean resource error", func(t *testing.T) {
		app := holon.MustNewApp(holon.AppConfig{
			Name: "com.example/unbuilt", Version: "0.1.0", Description: "Unbuilt page", Page: fstest.MapFS{},
		})
		cs := connectInMemory(t, app.Server())
		if _, err := cs.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "ui://page"}); err == nil ||
			!strings.Contains(err.Error(), "The app's page has not been built.") {
			t.Fatalf("expected unbuilt page error, got %v", err)
		}
	})

	t.Run("PageDir serves ui://page dynamically from disk", func(t *testing.T) {
		dir := t.TempDir()
		app := holon.MustNewApp(holon.AppConfig{
			Name: "com.example/pagedir", Version: "0.1.0", Description: "Disk page", PageDir: dir,
		})
		cs := connectInMemory(t, app.Server())
		if _, err := cs.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "ui://page"}); err == nil ||
			!strings.Contains(err.Error(), "The app's page has not been built.") {
			t.Fatalf("before build: got %v", err)
		}
		writeFiles(t, dir, map[string]string{"index.html": "<h1>Built</h1>"})
		if res, err := cs.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "ui://page"}); err != nil ||
			len(res.Contents) != 1 || res.Contents[0].Text != "<h1>Built</h1>" {
			t.Fatalf("after build: res=%+v err=%v", res, err)
		}
	})
}

func TestAppServeAndRawInterop(t *testing.T) {
	type greetIn struct {
		Name string `json:"name" minLength:"1"`
	}
	type greetOut struct {
		Result string `json:"result"`
	}
	app := holon.MustNewApp(holon.AppConfig{
		Name:        "com.example/mixed",
		Version:     "2.0.0",
		Description: "App with fn and raw MCP tools",
		Page:        fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<h1>Mixed</h1>")}},
		Functions: []holon.Function{
			fn.Read("Greet.", func(_ context.Context, in greetIn) (greetOut, error) {
				return greetOut{Result: "Hi " + in.Name}, nil
			}, fn.WithName("greet"), fn.WithPage()),
		},
	})
	type rawIn struct {
		Text string `json:"text"`
	}
	type rawOut struct {
		Echo string `json:"echo"`
	}
	mcp.AddTool(app.Server(), &mcp.Tool{Name: "rawEcho", Description: "Raw echo"},
		func(_ context.Context, _ *mcp.CallToolRequest, in rawIn) (*mcp.CallToolResult, rawOut, error) {
			return nil, rawOut{Echo: in.Text}, nil
		})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	t.Setenv("PORT", strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))
	listener.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- app.Serve(ctx) }()
	for !listening(addr) {
		select {
		case err := <-done:
			t.Fatal(err)
		case <-time.After(10 * time.Millisecond):
		}
	}

	transport := &http.Transport{}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: "http://" + addr + "/mcp", HTTPClient: &http.Client{Transport: transport}, DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	init := cs.InitializeResult()
	if init.ServerInfo.Name != "com.example/mixed" || init.ServerInfo.Version != "2.0.0" ||
		init.ServerInfo.Description != "App with fn and raw MCP tools" {
		t.Fatalf("serverInfo: %+v", init.ServerInfo)
	}
	if init.Capabilities == nil || init.Capabilities.Extensions["io.modelcontextprotocol/ui"] == nil {
		t.Fatalf("missing ui capability: %+v", init.Capabilities)
	}
	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil || len(tools.Tools) != 2 {
		t.Fatalf("ListTools: (%+v, %v)", tools, err)
	}
	rawRes, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "rawEcho", Arguments: map[string]any{"text": "hi"}})
	if err != nil || rawRes.IsError {
		t.Fatalf("rawEcho: (%+v, %v)", rawRes, err)
	}
	_ = cs.Close()
	transport.CloseIdleConnections()
	cancel()
	if err := receive(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("app.Serve exit = %v, want context.Canceled", err)
	}
}

func TestToolErrorErrorsAs(t *testing.T) {
	cause := errors.New("sql: no rows")
	te := holon.NewToolError("Order not found.", holon.WithErrorData(map[string]any{"code": "not_found"}), holon.WithCause(cause))
	wrapped := errors.Join(errors.New("outer"), te)

	got, ok := errors.AsType[*holon.ToolError](wrapped)
	if !ok || got.Message != "Order not found." || !errors.Is(got, cause) {
		t.Fatalf("got ToolError = (%+v, %v)", got, ok)
	}
}
