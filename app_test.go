package holon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/holon-sh/sdk-go/testdata/beside"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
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
		FrontendOptions: []holon.FrontendOption{holon.WithFallback(func(u url.URL) holon.Fallback {
			if strings.HasPrefix(u.Path, "/reports/") {
				return holon.ServeFile("/reports/index.html")
			}
			return holon.Fallback{}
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

func TestAppServesHolonUIDistBundles(t *testing.T) {
	dist := t.TempDir() + "/dist"
	fromDir := orders(dist)
	dirOrigin, _ := serving(t.Context(), t, fromDir.Serve)
	logs, logger, output, flags := new(bytes.Buffer), slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(logger); log.SetOutput(output); log.SetFlags(flags) })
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
		if !strings.Contains(got, stage.want) || strings.Contains(got, dist) || !strings.Contains(logs.String(), stage.cause) {
			t.Errorf("ui://page over %v = %q, want %q; logs: %s", stage.files, got, stage.want, logs)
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

func TestBinding(t *testing.T) {
	want := holon.Binding{
		Env:    map[string]string{"DATABASE_NAME": "digest"},
		Egress: []holon.EgressDestination{{Host: "db.example", Ports: []int32{5432}}},
	}
	app := orders("")
	bind := app.Fn.Write("bind", "Provision a database.", func(context.Context, struct{}) (holon.Binding, error) { return want, nil })
	if got, err := holontest.Call(t.Context(), holontest.New(t, app), bind, struct{}{}); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("bind = %+v, %v, want %+v", got, err, want)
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

func startPageDevSocket(t *testing.T, handler http.Handler) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hp-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "p.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(listener)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	return socket
}

func TestAppPageDevView(t *testing.T) {
	pageApp := func() *holon.App {
		return holon.NewApp(holon.AppConfig{
			Name: "com.example/orders", Version: "1.0.0", Description: "Orders",
			Page: fstest.MapFS{
				"dist/mcp/index.html": {Data: []byte("<h1>Dev Shell</h1>")},
			},
		})
	}

	t.Run("at, send, encoding, bare page, list, batch, and cancellation", func(t *testing.T) {
		var hits atomic.Int32
		pollStarted := make(chan struct{}, 1)
		pollCanceled := make(chan struct{}, 1)

		socket := startPageDevSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.Method != http.MethodGet || r.URL.Path != "/view" || r.Host != "page" {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			if r.URL.Query().Get("at") == "wait" {
				select {
				case pollStarted <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				select {
				case pollCanceled <- struct{}{}:
				default:
				}
				return
			}
			w.Header().Set("Content-Type", protocol.MIMEApplicationJSON)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rawQuery": r.URL.RawQuery,
				"at":       r.URL.Query().Get("at"),
				"send":     r.URL.Query().Get("send"),
				"injected": r.Header.Get("X-Injected"),
			})
		}))
		t.Setenv(runtimecontract.PageDevURLEnv, "http://unix")
		t.Setenv(runtimecontract.PageSocketEnv, socket)

		app := pageApp()
		session := connect(t, holontest.New(t, app))

		// resources/list and resources/templates/list stay unchanged.
		listed, err := session.ListResources(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(listed.Resources) != 1 || listed.Resources[0].URI != "ui://page" {
			t.Fatalf("resources/list = %+v, want only ui://page", listed.Resources)
		}
		templates, err := session.ListResourceTemplates(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(templates.ResourceTemplates) != 0 {
			t.Fatalf("resources/templates/list = %+v, want empty", templates.ResourceTemplates)
		}

		// Bare ui://page still reads mcp/index.html from disk and never hits the Unix socket.
		if page, err := readPage(t, app); err != nil || page != "<h1>Dev Shell</h1>" {
			t.Fatalf("bare ui://page = %q, %v", page, err)
		}
		if hits.Load() != 0 {
			t.Fatalf("bare ui://page hit dev socket %d times", hits.Load())
		}

		// ui://page?at=, ui://page?send=..., and spaces/CRLF query encoding.
		for _, tc := range []struct {
			name         string
			uri          string
			wantRawQuery string
			wantAt       string
			wantSend     string
		}{
			{
				name:         "empty at",
				uri:          "ui://page?at=",
				wantRawQuery: "at=",
				wantAt:       "",
			},
			{
				name:         "send and at",
				uri:          "ui://page?send=ping&at=42",
				wantRawQuery: "at=42&send=ping",
				wantAt:       "42",
				wantSend:     "ping",
			},
			{
				name:         "spaces in query",
				uri:          "ui://page?send=hello world",
				wantRawQuery: "send=hello+world",
				wantSend:     "hello world",
			},
			{
				name:         "CRLF injection neutralized",
				uri:          "ui://page?send=a\r\nX-Injected: yes",
				wantRawQuery: "send=a%0D%0AX-Injected%3A+yes",
				wantSend:     "a\r\nX-Injected: yes",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: tc.uri})
				if err != nil {
					t.Fatalf("ReadResource(%q) error = %v", tc.uri, err)
				}
				if res.CacheScope != "private" || res.TTLMs != 0 {
					t.Errorf("cacheable = (%q, %d), want (private, 0)", res.CacheScope, res.TTLMs)
				}
				if len(res.Contents) != 1 {
					t.Fatalf("contents = %+v, want 1 item", res.Contents)
				}
				c := res.Contents[0]
				if c.URI != tc.uri || c.MIMEType != protocol.MIMEApplicationJSON {
					t.Errorf("content header = (%q, %q), want (%q, %q)", c.URI, c.MIMEType, tc.uri, protocol.MIMEApplicationJSON)
				}
				var got struct {
					RawQuery string `json:"rawQuery"`
					At       string `json:"at"`
					Send     string `json:"send"`
					Injected string `json:"injected"`
				}
				if err := json.Unmarshal([]byte(c.Text), &got); err != nil {
					t.Fatalf("unmarshal %q: %v", c.Text, err)
				}
				if got.RawQuery != tc.wantRawQuery || got.At != tc.wantAt || got.Send != tc.wantSend || got.Injected != "" {
					t.Errorf("dev view received %+v, want rawQuery=%q at=%q send=%q injected=\"\"", got, tc.wantRawQuery, tc.wantAt, tc.wantSend)
				}
			})
		}

		// Malformed percent-escape fails cleanly without touching the Unix socket.
		beforeInvalid := hits.Load()
		_, err = session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "ui://page?send=%ZZ"})
		if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); !ok || rpcErr.Code != jsonrpc.CodeInvalidParams {
			t.Errorf("malformed query error = %T %v, want jsonrpc CodeInvalidParams", err, err)
		}
		if hits.Load() != beforeInvalid {
			t.Errorf("malformed query reached dev socket")
		}

		// Batch JSON-RPC request and 2026-07-28 request with >64 KiB _meta and no Mcp-Method header both work.
		srv := httptest.NewServer(app.Handler(false))
		t.Cleanup(srv.Close)
		batch := `[{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}},` +
			`{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"ui://page?at=7"}}]`
		resp, body := postMCP(t, srv.URL+"/mcp", "", batch)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("batch status = %d, body = %s", resp.StatusCode, body)
		}
		for _, want := range []string{`"uri":"ui://page?at=7"`, `"mimeType":"application/json"`, `"cacheScope":"private"`, `"ttlMs":0`} {
			if !strings.Contains(body, want) {
				t.Errorf("batch response missing %s: %s", want, body)
			}
		}

		bigMeta := strings.Repeat("x", 70*1024)
		v26Payload := `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"ui://page?at=8","_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"pad":"` + bigMeta + `"}}}`
		v26Req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/mcp", strings.NewReader(v26Payload))
		v26Req.Header = http.Header{
			"Content-Type":         {"application/json"},
			"Accept":               {"application/json, text/event-stream"},
			"Mcp-Protocol-Version": {"2026-07-28"},
			"Mcp-Method":           {"resources/read"},
			"Mcp-Name":             {"ui://page?at=8"},
		}
		v26Resp, err := http.DefaultClient.Do(v26Req)
		if err != nil {
			t.Fatal(err)
		}
		rawV26, _ := io.ReadAll(v26Resp.Body)
		v26Resp.Body.Close()
		v26Body := string(rawV26)
		if v26Resp.StatusCode != http.StatusOK {
			t.Fatalf("2026-07-28 status = %d, body = %s", v26Resp.StatusCode, v26Body)
		}
		for _, want := range []string{`"uri":"ui://page?at=8"`, `"mimeType":"application/json"`, `"cacheScope":"private"`, `"ttlMs":0`, `"resultType":"complete"`} {
			if !strings.Contains(v26Body, want) {
				t.Errorf("2026-07-28 response missing %s: %s", want, v26Body)
			}
		}

		// Long-poll cancels cleanly when the caller cancels ctx.
		pollCtx, cancel := context.WithCancel(t.Context())
		pollDone := make(chan error, 1)
		go func() {
			_, err := session.ReadResource(pollCtx, &mcp.ReadResourceParams{URI: "ui://page?at=wait"})
			pollDone <- err
		}()
		receive(t, pollStarted)
		cancel()
		if err := receive(t, pollDone); err == nil {
			t.Errorf("canceled long-poll succeeded unexpectedly")
		}
		receive(t, pollCanceled)
	})

	t.Run("auth middleware and platform boundary enforcement", func(t *testing.T) {
		var hits atomic.Int32
		socket := startPageDevSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", protocol.MIMEApplicationJSON)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Setenv(runtimecontract.PageDevURLEnv, "http://unix")
		t.Setenv(runtimecontract.PageSocketEnv, socket)

		app := pageApp()
		app.Server().AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if method == "resources/read" && holon.Context(ctx).Principal == nil {
					return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "authentication required"}
				}
				return next(ctx, method, req)
			}
		})

		anon := connect(t, holontest.New(t, app))
		if _, err := anon.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "ui://page?at=1"}); err == nil {
			t.Fatal("unauthenticated ui://page?at=1 succeeded")
		}
		if hits.Load() != 0 {
			t.Fatalf("unauthenticated request reached dev socket %d times", hits.Load())
		}

		authed := connect(t, holontest.New(t, app, holontest.As("ada")))
		res, err := authed.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "ui://page?at=1"})
		if err != nil || len(res.Contents) != 1 || res.Contents[0].Text != `{"ok":true}` {
			t.Fatalf("authenticated ui://page?at=1 = %+v, %v", res, err)
		}
		if hits.Load() != 1 {
			t.Fatalf("authenticated request hits = %d, want 1", hits.Load())
		}

		// Malformed platform Txn-Token is rejected at the HTTP boundary before reaching dev socket.
		srv := httptest.NewServer(app.Handler(true))
		t.Cleanup(srv.Close)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/mcp",
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"ui://page?at=1"}}`))
		req.Header = http.Header{
			"Content-Type": {"application/json"},
			"Accept":       {"application/json, text/event-stream"},
			"Txn-Token":    {"not-a-jwt"},
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("malformed Txn-Token status = %d, want 400", resp.StatusCode)
		}
		if hits.Load() != 1 {
			t.Errorf("malformed Txn-Token reached dev socket")
		}
	})

	t.Run("dead socket, non-2xx, and abrupt EOF return sanitized -32603", func(t *testing.T) {
		logs, prevLogger := new(bytes.Buffer), slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
		t.Cleanup(func() { slog.SetDefault(prevLogger) })

		dir, err := os.MkdirTemp("/tmp", "hp-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		deadSocket := filepath.Join(dir, "dead.sock")

		app := pageApp()
		session := connect(t, holontest.New(t, app))

		t.Setenv(runtimecontract.PageDevURLEnv, "http://unix")
		t.Setenv(runtimecontract.PageSocketEnv, deadSocket)
		_, err = session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "ui://page?at=1"})
		if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); !ok ||
			rpcErr.Code != jsonrpc.CodeInternalError ||
			rpcErr.Message != "The development page server is unavailable." ||
			strings.Contains(rpcErr.Message, deadSocket) ||
			strings.Contains(rpcErr.Message, "EOF") {
			t.Errorf("dead socket error = %T %v, want sanitized -32603", err, err)
		}

		// Non-2xx status from dev server.
		errSocket := startPageDevSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "internal /secret/path details", http.StatusServiceUnavailable)
		}))
		t.Setenv(runtimecontract.PageSocketEnv, errSocket)
		_, err = session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "ui://page?at=1"})
		if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); !ok ||
			rpcErr.Code != jsonrpc.CodeInternalError ||
			rpcErr.Message != "The development page server is unavailable." ||
			strings.Contains(rpcErr.Message, "/secret/path") {
			t.Errorf("non-2xx error = %T %v, want sanitized -32603", err, err)
		}

		// Abrupt connection close (EOF) from dev server.
		eofSocket := startPageDevSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		}))
		t.Setenv(runtimecontract.PageSocketEnv, eofSocket)
		_, err = session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "ui://page?at=1"})
		if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); !ok ||
			rpcErr.Code != jsonrpc.CodeInternalError ||
			rpcErr.Message != "The development page server is unavailable." ||
			strings.Contains(rpcErr.Message, "EOF") {
			t.Errorf("EOF error = %T %v, want sanitized -32603", err, err)
		}
	})

	t.Run("inactive when env unset or app has no page", func(t *testing.T) {
		var hits atomic.Int32
		socket := startPageDevSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))

		app := pageApp()
		session := connect(t, holontest.New(t, app))

		// Unset HOLON_PAGE_DEV_URL even with HOLON_PAGE_SOCKET set.
		t.Setenv(runtimecontract.PageDevURLEnv, "")
		t.Setenv(runtimecontract.PageSocketEnv, socket)
		if _, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "ui://page?at=1"}); err == nil {
			t.Error("ui://page?at=1 succeeded with unset HOLON_PAGE_DEV_URL")
		}

		// Unset HOLON_PAGE_SOCKET even with HOLON_PAGE_DEV_URL set.
		t.Setenv(runtimecontract.PageDevURLEnv, "http://unix")
		t.Setenv(runtimecontract.PageSocketEnv, "")
		if _, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "ui://page?at=1"}); err == nil {
			t.Error("ui://page?at=1 succeeded with unset HOLON_PAGE_SOCKET")
		}

		// App without Page or PageDir configured even with both env vars set.
		t.Setenv(runtimecontract.PageDevURLEnv, "http://unix")
		t.Setenv(runtimecontract.PageSocketEnv, socket)
		noPage := connect(t, holontest.New(t, orders("")))
		if _, err := noPage.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "ui://page?at=1"}); err == nil {
			t.Error("ui://page?at=1 succeeded on app without a page")
		}

		if hits.Load() != 0 {
			t.Errorf("inactive cases reached dev socket %d times", hits.Load())
		}
	})
}
