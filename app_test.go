package holon_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func health(context.Context, holon.NoInput) (string, error) { return "ok", nil }

func TestAppConfig(t *testing.T) {
	valid := func() holon.AppConfig {
		return holon.AppConfig{
			Name: "com.example/orders", Version: "0.1.0", Description: strings.Repeat("é", 100),
		}
	}
	holon.MustNewApp(valid())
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
	write := reflect.TypeFor[holon.WriteContext]()
	for _, disallowed := range []reflect.Type{
		reflect.TypeFor[context.Context](),
		reflect.TypeFor[holon.Confirmed[string]](),
		reflect.TypeFor[struct {
			context.Context
			holon.Confirmed[struct{}]
		}](),
	} {
		if disallowed.Implements(write) {
			t.Errorf("%v unexpectedly implements WriteContext", disallowed)
		}
	}
	if !reflect.TypeFor[*holon.Confirmed[string]]().Implements(write) {
		t.Error("*Confirmed must implement WriteContext")
	}

	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s did not panic", name)
			}
		}()
		fn()
	}
	assertPanics("zero Confirmed.Data", func() { new(holon.Confirmed[string]).Data() })
	assertPanics("nil Confirmed.Data", func() { (*holon.Confirmed[string])(nil).Data() })
	assertPanics("zero Confirmed Context", func() { holon.Context(new(holon.Confirmed[string])) })

	type (
		embedWrite struct{ holon.WriteContext }
		traceOut   struct {
			Trace string `json:"trace"`
		}
	)

	var (
		mutated bool
		stashed holon.WriteContext
	)
	readHelper := func(ctx context.Context) string {
		return "read:" + holon.Context(ctx).Principal.Subject
	}
	writeHelper := func(ctx holon.WriteContext) string {
		who := holon.Context(ctx).Principal.Subject
		mutated = true
		return "write:" + who + "->" + readHelper(ctx)
	}

	app := holon.MustNewApp(holon.AppConfig{Name: "com.example/effects", Version: "0.1.0", Description: "Effect checks"})
	writeTool := app.Fn.Write("Write.", func(ctx holon.WriteContext, _ holon.NoInput) (traceOut, error) {
		return traceOut{Trace: writeHelper(ctx)}, nil
	}, holon.WithName("writeTool"))
	nonDestructiveTool := app.Fn.Write("Non-destructive write.", func(ctx holon.WriteContext, _ holon.NoInput) (traceOut, error) {
		return traceOut{Trace: writeHelper(ctx)}, nil
	}, holon.WithName("nonDestructiveTool"), holon.WithNonDestructive())
	confirmedTool := app.Fn.WriteConfirmed("Write confirmed.",
		func(c *holon.Confirmed[string], _ holon.NoInput) (traceOut, error) {
			stashed = c
			return traceOut{Trace: c.Data() + ":" + writeHelper(c)}, nil
		},
		func(context.Context, holon.NoInput) (holon.Prompt[string], error) {
			return holon.Ask("Confirm write?", "ok"), nil
		}, holon.WithName("confirmedTool"))
	confirmedNonDestructiveTool := app.Fn.WriteConfirmed("Write confirmed non-destructive.",
		func(c *holon.Confirmed[string], _ holon.NoInput) (traceOut, error) {
			return traceOut{Trace: c.Data() + ":" + writeHelper(c)}, nil
		},
		func(context.Context, holon.NoInput) (holon.Prompt[string], error) {
			return holon.Ask("Confirm non-destructive?", "nd"), nil
		}, holon.WithName("confirmedNonDestructiveTool"), holon.WithNonDestructive())

	forges := []struct {
		name string
		tool holon.Func[holon.NoInput, traceOut]
	}{
		{"ptrConfirmed", app.Fn.Read("Forge.", func(_ context.Context, _ holon.NoInput) (traceOut, error) {
			return traceOut{Trace: writeHelper(&holon.Confirmed[struct{}]{})}, nil
		}, holon.WithName("forgePtrC"))},
		{"embedPtrConfirmed", app.Fn.Read("Forge.", func(ctx context.Context, _ holon.NoInput) (traceOut, error) {
			forged := &struct {
				context.Context
				holon.Confirmed[struct{}]
			}{Context: ctx}
			return traceOut{Trace: writeHelper(forged)}, nil
		}, holon.WithName("forgeEmbedPtrC"))},
		{"embedNilWriteIface", app.Fn.Read("Forge.", func(ctx context.Context, _ holon.NoInput) (traceOut, error) {
			forged := struct {
				context.Context
				embedWrite
			}{Context: ctx}
			return traceOut{Trace: writeHelper(forged)}, nil
		}, holon.WithName("forgeNilWriteIface"))},
		{"stashedWrite", app.Fn.Read("Forge.", func(_ context.Context, _ holon.NoInput) (traceOut, error) {
			return traceOut{Trace: writeHelper(stashed)}, nil
		}, holon.WithName("forgeStashed"))},
		{"stashedEmbeddedInRead", app.Fn.Read("Forge.", func(ctx context.Context, _ holon.NoInput) (traceOut, error) {
			forged := struct {
				context.Context
				embedWrite
			}{Context: ctx, embedWrite: embedWrite{stashed}}
			return traceOut{Trace: writeHelper(forged)}, nil
		}, holon.WithName("forgeStashedEmbed"))},
		{"confirmCallbackForge", app.Fn.WriteConfirmed("Forge in confirm.",
			func(c *holon.Confirmed[string], _ holon.NoInput) (traceOut, error) {
				return traceOut{Trace: c.Data()}, nil
			},
			func(ctx context.Context, _ holon.NoInput) (holon.Prompt[string], error) {
				forged := struct {
					context.Context
					embedWrite
				}{Context: ctx}
				return holon.Ask("Confirm?", writeHelper(forged)), nil
			}, holon.WithName("forgeConfirmCallback"))},
	}

	ada := holontest.New(t, app, holontest.As("ada"))
	if got, err := holontest.Call(t.Context(), ada, writeTool, holon.NoInput{}); err != nil || got.Trace != "write:ada->read:ada" {
		t.Fatalf("writeTool = %+v, %v", got, err)
	}
	if got, err := holontest.Call(t.Context(), ada, nonDestructiveTool, holon.NoInput{}); err != nil || got.Trace != "write:ada->read:ada" {
		t.Fatalf("nonDestructiveTool = %+v, %v", got, err)
	}
	if got, err := holontest.CallConfirmed(t.Context(), ada, confirmedTool, holon.NoInput{}, "Confirm write?"); err != nil || got.Trace != "ok:write:ada->read:ada" {
		t.Fatalf("confirmedTool = %+v, %v", got, err)
	}
	if got, err := holontest.CallConfirmed(t.Context(), ada, confirmedNonDestructiveTool, holon.NoInput{}, "Confirm non-destructive?"); err != nil || got.Trace != "nd:write:ada->read:ada" {
		t.Fatalf("confirmedNonDestructiveTool = %+v, %v", got, err)
	}

	for _, tc := range forges {
		t.Run(tc.name, func(t *testing.T) {
			mutated = false
			if got, err := holontest.Call(t.Context(), ada, tc.tool, holon.NoInput{}); err == nil || mutated {
				t.Errorf("%s succeeded (got=%+v, err=%v, mutated=%v)", tc.name, got, err, mutated)
			}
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
	})
	origin, _ := serving(t.Context(), t, app.Serve)

	for path, want := range map[string]string{"/": "<h1>Orders</h1>", "/reports/acme/": "<h1>Reports</h1>"} {
		if response, body := fetch(t, http.MethodGet, origin+path, nil); response.StatusCode != http.StatusOK || body != want {
			t.Errorf("GET %s = %d %q", path, response.StatusCode, body)
		}
	}
	bare := holon.MustNewApp(holon.AppConfig{Name: "com.example/health", Version: "1", Description: "Health"})
	bare.Fn.Read("Health.", health)
	bareOrigin, _ := serving(t.Context(), t, bare.Serve)
	request, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, bareOrigin+"/mcp", strings.NewReader(`[{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}},`+
		`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{}},{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"health"}}]`))
	request.Header = http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json, text/event-stream"}}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if body, _ := io.ReadAll(response.Body); !strings.Contains(string(body), `"text":"ok"`) {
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
	fromDir := holon.MustNewApp(holon.AppConfig{Name: "com.example/orders", Version: "1", Description: "Orders", PageDir: dist})
	dirOrigin, _ := serving(t.Context(), t, fromDir.Serve)
	if _, err := readPage(t, fromDir); err == nil || !strings.Contains(err.Error(), "The app's page has not been built.") {
		t.Fatalf("before the build = %v", err)
	}
	writeFiles(t, dist, map[string]string{"mcp/index.html": "<h1>MCP</h1>", "web/index.html": "<h1>Web</h1>", "web/index.md": "# Web\n"})
	embedded := holon.MustNewApp(holon.AppConfig{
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

func TestBindingProvider(t *testing.T) {
	if _, err := holon.RequireCaller(t.Context()); err == nil || err.Error() != "Binding tools require a Holon caller context." {
		t.Fatalf("RequireCaller without caller = %v", err)
	}
	var unbound []string
	app := holon.MustNewApp(holon.AppConfig{Name: "com.example/postgres", Version: "0.1.0", Description: "Postgres bindings"})
	bind := app.Fn.Write("Provision a database.", func(ctx holon.WriteContext, _ holon.NoInput) (holon.Binding, error) {
		caller, err := holon.RequireCaller(ctx)
		if err != nil {
			return holon.Binding{}, err
		}
		ident, err := caller.Identifier()
		if err != nil {
			return holon.Binding{}, err
		}
		return holon.Binding{
			Env:    map[string]string{"DATABASE_NAME": ident},
			Egress: []holon.EgressDestination{{Host: "db.example", Ports: []int32{5432}}},
		}, nil
	}, holon.WithName("bind"), holon.WithNonDestructive())
	unbind := app.Fn.Write("Drop a database.", func(ctx holon.WriteContext, _ holon.NoInput) (holon.NoOutput, error) {
		caller, err := holon.RequireCaller(ctx)
		if err != nil {
			return holon.NoOutput{}, err
		}
		ident, err := caller.Identifier()
		if err != nil {
			return holon.NoOutput{}, err
		}
		unbound = append(unbound, ident)
		return holon.NoOutput{}, nil
	}, holon.WithName("unbind"), holon.WithIdempotent())

	base := holontest.New(t, app)
	if _, err := holontest.Call(t.Context(), base, bind, holon.NoInput{}); err == nil {
		t.Fatal("bind without caller succeeded")
	} else if toolErr, ok := errors.AsType[*holon.ToolError](err); !ok || toolErr.Message != "Binding tools require a Holon caller context." {
		t.Fatalf("bind without caller = %v", err)
	}

	prod := base.With(holontest.FromCaller("production", "digest"))
	got, err := holontest.Call(t.Context(), prod, bind, holon.NoInput{})
	if err != nil {
		t.Fatalf("prod bind: %v", err)
	}
	want := holon.Binding{
		Env:    map[string]string{"DATABASE_NAME": "app_digest"},
		Egress: []holon.EgressDestination{{Host: "db.example", Ports: []int32{5432}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("prod bind = %+v, want %+v", got, want)
	}
	if _, err := holontest.Call(t.Context(), prod, unbind, holon.NoInput{}); err != nil {
		t.Fatalf("prod unbind: %v", err)
	}
	if !reflect.DeepEqual(unbound, []string{"app_digest"}) {
		t.Fatalf("unbound = %v", unbound)
	}

	dev := base.With(holontest.FromCaller("alice", "my-app"))
	devBinding, err := holontest.Call(t.Context(), dev, bind, holon.NoInput{})
	if err != nil {
		t.Fatalf("dev bind: %v", err)
	}
	if name := devBinding.Env["DATABASE_NAME"]; !strings.HasPrefix(name, "dev_my_app_alice_") {
		t.Fatalf("dev DATABASE_NAME = %q", name)
	}

	envOnly := app.Fn.Write("Bind without egress.", func(ctx holon.WriteContext, _ holon.NoInput) (holon.Binding, error) {
		caller, err := holon.RequireCaller(ctx)
		if err != nil {
			return holon.Binding{}, err
		}
		ident, err := caller.Identifier()
		if err != nil {
			return holon.Binding{}, err
		}
		return holon.Binding{Env: map[string]string{"KEY": ident}}, nil
	}, holon.WithName("bindEnvOnly"))
	if got, err := holontest.Call(t.Context(), prod, envOnly, holon.NoInput{}); err != nil || !reflect.DeepEqual(got, holon.Binding{Env: map[string]string{"KEY": "app_digest"}}) {
		t.Fatalf("env-only bind = %+v, %v", got, err)
	}

	session, err := base.RawSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	listed, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range listed.Tools {
		switch tool.Name {
		case "bind":
			raw, _ := json.Marshal(tool.OutputSchema)
			if !strings.Contains(string(raw), `"env"`) || !strings.Contains(string(raw), `"egress"`) {
				t.Errorf("bind outputSchema = %s", raw)
			}
			if tool.Annotations == nil || tool.Annotations.ReadOnlyHint || tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
				t.Errorf("bind annotations = %+v", tool.Annotations)
			}
		case "unbind":
			if tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint || !tool.Annotations.IdempotentHint {
				t.Errorf("unbind annotations = %+v", tool.Annotations)
			}
		}
	}

	for _, invalid := range []holontest.Option{
		holontest.FromCaller("dev", "digest"),
		holontest.FromCaller("alice", "api"),
		holontest.FromCaller("", "digest"),
	} {
		if _, err := holontest.Call(t.Context(), base.With(invalid), bind, holon.NoInput{}); err == nil {
			t.Errorf("invalid caller unexpectedly succeeded")
		}
	}
}

func serverInfoOf(t *testing.T, app *holon.App) *mcp.Implementation {
	t.Helper()
	session, err := holontest.New(t, app).RawSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	return session.InitializeResult().ServerInfo
}

func TestServerJSONDefaults(t *testing.T) {
	t.Run("reads server.json from working directory", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"server.json": `{"name":"com.example/orders","version":"1.2.3","description":"Customer orders","title":"Orders","websiteUrl":"https://orders.example"}`,
		})
		t.Chdir(dir)
		info := serverInfoOf(t, holon.MustNewApp(holon.AppConfig{}))
		want := mcp.Implementation{
			Name:        "com.example/orders",
			Version:     "1.2.3",
			Description: "Customer orders",
			Title:       "Orders",
			WebsiteURL:  "https://orders.example",
		}
		if !reflect.DeepEqual(*info, want) {
			t.Fatalf("serverInfo = %+v, want %+v", *info, want)
		}
	})

	t.Run("explicit AppConfig fields override server.json", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"server.json": `{"name":"com.example/orders","version":"1.2.3","description":"Customer orders","title":"Orders","websiteUrl":"https://orders.example"}`,
		})
		t.Chdir(dir)
		info := serverInfoOf(t, holon.MustNewApp(holon.AppConfig{
			Name:  "com.example/custom",
			Title: "Custom",
		}))
		want := mcp.Implementation{
			Name:        "com.example/custom",
			Version:     "1.2.3",
			Description: "Customer orders",
			Title:       "Custom",
			WebsiteURL:  "https://orders.example",
		}
		if !reflect.DeepEqual(*info, want) {
			t.Fatalf("serverInfo = %+v, want %+v", *info, want)
		}
	})

	t.Run("ignores blank and non-string optional fields", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"server.json": `{"name":"com.example/orders","version":"1.0.0","description":"Orders","title":"   ","websiteUrl":123}`,
		})
		t.Chdir(dir)
		info := serverInfoOf(t, holon.MustNewApp(holon.AppConfig{}))
		if info.Title != "" || info.WebsiteURL != "" {
			t.Fatalf("unexpected optional fields: %+v", info)
		}
	})

	t.Run("missing required fields without server.json fails", func(t *testing.T) {
		t.Chdir(t.TempDir())
		if _, err := holon.NewApp(holon.AppConfig{}); err == nil || !strings.Contains(err.Error(), "namespace/name") {
			t.Fatalf("NewApp without server.json = %v", err)
		}
	})

	t.Run("invalid server.json fails", func(t *testing.T) {
		for name, body := range map[string]string{
			"malformed JSON": "{",
			"array":          "[]",
			"null":           "null",
		} {
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				writeFiles(t, dir, map[string]string{"server.json": body})
				t.Chdir(dir)
				if _, err := holon.NewApp(holon.AppConfig{}); err == nil {
					t.Fatalf("expected error for %s", name)
				}
			})
		}
	})
}
