package holon_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	holon "github.com/holon-sh/sdk-go"
)

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for result")
		var zero T
		return zero
	}
}

// token builds a context as Holon's waypoint passes it on, with a signature nothing checks.
func token(claims string) string {
	return base64.RawURLEncoding.EncodeToString([]byte("{}")) + "." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".signature"
}

// serve runs Serve on a free port and returns its origin once it accepts connections.
func serve(ctx context.Context, t *testing.T, server *mcp.Server, opts ...holon.Option) (string, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	t.Setenv("PORT", strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))
	done := make(chan error, 1)
	go func() { done <- holon.Serve(ctx, server, opts...) }()
	for !listening(address) {
		select {
		case err := <-done:
			t.Fatal(err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	return "http://" + address, done
}

func listening(address string) bool {
	conn, err := net.Dial("tcp", strings.TrimPrefix(address, "http://"))
	if err == nil {
		conn.Close()
	}
	return err == nil
}

type closing struct {
	io.ReadCloser

	close func()
}

func (b *closing) Close() error {
	defer b.close()
	return b.ReadCloser.Close()
}

// callTool calls an app's tool with forged headers, and returns once its request has ended: a server ends a response only
// after the request's context is done.
func callTool(t *testing.T, endpoint string, header http.Header, name string) *mcp.CallToolResult {
	t.Helper()
	var open sync.WaitGroup
	transport := roundTrip(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		for k, values := range header {
			r.Header[k] = values
		}
		response, err := http.DefaultTransport.RoundTrip(r)
		if err == nil {
			open.Add(1)
			response.Body = &closing{ReadCloser: response.Body, close: sync.OnceFunc(open.Done)}
		}
		return response, err
	})
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: endpoint, HTTPClient: &http.Client{Transport: transport}, DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
	client.Close()
	open.Wait()
	if err != nil || result.IsError {
		data, _ := json.Marshal(result)
		t.Fatalf("%s: %v %s", name, err, data)
	}
	return result
}

func fetch(t *testing.T, method, url string, header http.Header) (*http.Response, string) {
	t.Helper()
	request, _ := http.NewRequestWithContext(t.Context(), method, url, nil)
	if header != nil {
		request.Header = header
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response, string(body)
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
}

type credentials struct {
	Context       string `json:"context"`
	Subject       string `json:"subject"`
	Actor         string `json:"actor"`
	Authorization string `json:"authorization"`
}

func read(ctx context.Context) (credentials, error) {
	var got credentials
	result, err := dependency.CallTool(ctx, &mcp.CallToolParams{Name: "read", Arguments: map[string]any{}})
	if err != nil {
		return got, err
	}
	data, _ := json.Marshal(result.StructuredContent)
	return got, json.Unmarshal(data, &got)
}

// startPeer binds the dependency peer, whose read tool returns the credentials it was called with.
func startPeer(t *testing.T) *mcp.Server {
	peer := mcp.NewServer(&mcp.Implementation{Name: "peer", Version: "1"}, nil)
	mcp.AddTool(peer, &mcp.Tool{Name: "read"}, func(_ context.Context, r *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, credentials, error) {
		return nil, credentials{r.Extra.Header.Get("X-Holon-Context"), r.Extra.Header.Get("X-Holon-Subject"),
			r.Extra.Header.Get("X-Holon-Actor"), r.Extra.Header.Get("Authorization")}, nil
	})
	peer.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			if method == "server/discover" {
				return nil, &jsonrpc.Error{Code: 1001, Message: "Connect your account to continue."}
			}
			return next(ctx, method, request)
		}
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return peer }, &mcp.StreamableHTTPOptions{Stateless: true})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Mcp-Protocol-Version") != "2026-07-28" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	t.Setenv("PEER_MCP_URL", server.URL+"/mcp")
	return peer
}

type inspection struct {
	Context string      `json:"context"`
	Leaked  []string    `json:"leaked"`
	Peer    credentials `json:"peer"`
	Acting  credentials `json:"acting"`
}

func TestRequestContext(t *testing.T) {
	startPeer(t)
	t.Setenv("PEER_MCP_TOKEN", "peer-secret")
	retained := make(chan context.Context, 1)
	app := mcp.NewServer(&mcp.Implementation{Name: "app", Version: "1"}, nil)
	mcp.AddTool(app, &mcp.Tool{Name: "inspect"}, func(ctx context.Context, r *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, inspection, error) {
		var leaked []string
		for name := range r.Extra.Header {
			if strings.EqualFold(name, "Authorization") || strings.HasPrefix(strings.ToLower(name), "x-holon-") {
				leaked = append(leaked, name)
			}
		}
		identity, _ := json.Marshal(holon.Context(ctx))
		peer, err := read(ctx)
		acting, actingErr := read(holon.ActAs(ctx, "bob", holon.WithActor("onboarding")))
		select {
		case retained <- context.WithoutCancel(ctx):
		default:
		}
		return nil, inspection{Context: string(identity), Leaked: leaked, Peer: peer, Acting: acting}, errors.Join(err, actingErr)
	})
	const reporter = "session/reporter"
	person := `{"exp":4102444800,"aud":["https://holon.example"],"principal":{"iss":"issuer","sub":"user","client_id":"client",` +
		`"scope":"read write","claims":{"email":"ada@example.com","custom":{"values":[1,null]}},"act":{"sub":"agent"}}}`
	user := `{"issuer":"issuer","subject":"user","clientId":"client","scopes":["read","write"],` +
		`"claims":{"custom":{"values":[1,null]},"email":"ada@example.com"},"actor":{"sub":"agent"}}`
	reporting := `{"app":"reporter","session":"session"}`
	anonymous := `{"principal":null,"caller":null}`
	subject := strings.Repeat("u", 9000)
	large := token(strings.Replace(person, `"sub":"user"`, `"sub":"`+subject+`"`, 1))
	large += strings.Repeat("s", 16<<10-len(large))
	t.Setenv("HOLON_PLATFORM", "1")
	platformOrigin, _ := serve(t.Context(), t, app)
	t.Setenv("HOLON_PLATFORM", "")
	localOrigin, _ := serve(t.Context(), t, app)
	for _, tc := range []struct {
		name, origin, path, context, caller, identity string
	}{
		{"signed-in person", platformOrigin, "/mcp", token(person), "", `{"principal":` + user + `,"caller":null}`},
		{"app for a signed-in person", platformOrigin, "/mcp/app", token(person), reporter, `{"principal":` + user + `,"caller":` + reporting + `}`},
		{"signed-out person", platformOrigin, "/mcp", token(`{"exp":4102444800,"aud":"https://holon.example"}`), "", anonymous},
		{"app outside a request", platformOrigin, "/mcp", "", reporter, `{"principal":null,"caller":` + reporting + `}`},
		{"16 KiB context", platformOrigin, "/mcp", large, "", `{"principal":` + strings.Replace(user, `"subject":"user"`, `"subject":"`+subject+`"`, 1) + `,"caller":null}`},
		{"outside Holon", localOrigin, "/mcp", token(person), reporter, anonymous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{"Authorization": {"Bearer forged"}, "X-Holon-Scope": {"forged"}}
			if tc.context != "" {
				header.Set("X-Holon-Context", tc.context)
			}
			if tc.caller != "" {
				header.Set("X-Holon-Caller", tc.caller)
			}
			var got inspection
			data, _ := json.Marshal(callTool(t, tc.origin+tc.path, header, "inspect").StructuredContent)
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if !sameJSON(got.Context, tc.identity) || len(got.Leaked) != 0 {
				t.Fatalf("request: %.300s, leaked %v", got.Context, got.Leaked)
			}
			forwarded := ""
			if tc.origin == platformOrigin {
				forwarded = tc.context
			}
			if got.Peer != (credentials{Context: forwarded, Authorization: "Bearer peer-secret"}) {
				t.Fatalf("peer call during the request: context %t, authorization %q", got.Peer.Context != "", got.Peer.Authorization)
			}
			if got.Acting != (credentials{Subject: "bob", Actor: "onboarding", Authorization: "Bearer peer-secret"}) {
				t.Fatalf("peer call acting for bob during the request: %+v", got.Acting)
			}
			late, err := read(receive(t, retained))
			if err != nil || late != (credentials{Authorization: "Bearer peer-secret"}) {
				t.Fatalf("peer call after the request: context %t, authorization %q, %v", late.Context != "", late.Authorization, err)
			}
		})
	}
	t.Run("malformed", func(t *testing.T) {
		for name, header := range map[string]http.Header{
			"two contexts":                {"X-Holon-Context": {token(person), token(person)}},
			"two callers":                 {"X-Holon-Caller": {reporter, reporter}},
			"caller without its session":  {"X-Holon-Caller": {"reporter"}},
			"padded payload":              {"X-Holon-Context": {"e30.e30=.signature"}},
			"payload that is not JSON":    {"X-Holon-Context": {token("person")}},
			"payload that is null":        {"X-Holon-Context": {token("null")}},
			"principal that is a string":  {"X-Holon-Context": {token(`{"principal":"user"}`)}},
			"actor that is not an object": {"X-Holon-Context": {token(strings.Replace(person, `{"sub":"agent"}`, `[{"sub":"agent"}]`, 1))}},
		} {
			request, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, platformOrigin+"/mcp", strings.NewReader(`{}`))
			request.Header = header
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if response.StatusCode != http.StatusBadRequest {
				t.Errorf("%s: got %d", name, response.StatusCode)
			}
		}
	})
}

func TestPeerCalls(t *testing.T) {
	startPeer(t)
	for secret, want := range map[string]string{"": "", "secret": "Bearer secret"} {
		t.Setenv("PEER_MCP_TOKEN", secret)
		if got, err := read(t.Context()); err != nil || got != (credentials{Authorization: want}) {
			t.Errorf("call outside a request with token %q: %+v, %v", secret, got, err)
		}
	}
	if _, err := holon.Connect(t.Context(), "missing"); !errors.Is(err, holon.ErrNotBound) {
		t.Errorf("unbound dependency: %v", err)
	}
	if got, err := read(holon.ActAs(t.Context(), "bob")); err != nil || got.Subject != "bob" || got.Actor != "" {
		t.Errorf("acting for bob outside a request: %+v, %v", got, err)
	}
	discovering, _ := holon.Connect(t.Context(), "peer")
	_, err := discovering.Discover(t.Context(), nil)
	if refused, ok := errors.AsType[*jsonrpc.Error](err); !ok || refused.Code != 1001 {
		t.Errorf("discovery the caller asks for: %v", err)
	}
	if _, err := holon.Connect(holon.ActAs(t.Context(), ""), "peer"); err == nil {
		t.Errorf("acting for no one: %v", err)
	}
	var followed atomic.Bool
	moved := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed.Store(r.URL.Path != "/mcp")
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer moved.Close()
	t.Setenv("MOVED_MCP_URL", moved.URL+"/mcp")
	var seen atomic.Int32
	watch := holon.WithTransport(func(next http.RoundTripper) http.RoundTripper {
		return roundTrip(func(r *http.Request) (*http.Response, error) {
			response, err := next.RoundTrip(r)
			if err == nil {
				seen.Store(int32(response.StatusCode))
			}
			return response, err
		})
	})
	moving, _ := holon.Connect(t.Context(), "moved", watch)
	if _, err := moving.ListTools(t.Context(), nil); err == nil || followed.Load() || seen.Load() != http.StatusTemporaryRedirect {
		t.Errorf("redirect followed or unseen: %v, saw %d", err, seen.Load())
	}
}

func TestFrontend(t *testing.T) {
	t.Chdir(t.TempDir())
	origin, _ := serve(t.Context(), t, mcp.NewServer(&mcp.Implementation{Name: "app", Version: "1"}, nil), holon.WithFrontend("web"))
	if response, _ := fetch(t, http.MethodGet, origin+"/", nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("unbuilt frontend: %d", response.StatusCode)
	}
	writeFiles(t, ".", map[string]string{
		"web/index.html": "<h1>Page</h1>", "web/style.css": "h1 {}", "web/LICENSE": "Licence",
		"web/docs/index.html": "<h1>Docs</h1>", "web/empty/.keep": "", "web/.private": "Hidden", "secret": "Outside",
	})
	if err := errors.Join(os.Symlink("../secret", "web/escape"), os.Symlink("style.css", "web/alias.css")); err != nil {
		t.Fatal(err)
	}
	html, css := "text/html; charset=utf-8", "text/css; charset=utf-8"
	for path, want := range map[string]struct{ contentType, body string }{
		"/":                       {html, "<h1>Page</h1>"},
		"/style.css":              {css, "h1 {}"},
		"/alias.css":              {css, "h1 {}"},
		"/LICENSE":                {"application/octet-stream", "Licence"},
		"/docs/":                  {html, "<h1>Docs</h1>"},
		"/docs":                   {html, "<h1>Docs</h1>"},
		"/.private":               {},
		"/%2eprivate":             {},
		"/docs/%2E%2E/index.html": {},
		"/%2findex.html":          {},
		"/escape":                 {},
		"/empty/":                 {},
		"/missing":                {},
		"/mcp/app/page":           {},
	} {
		response, body := fetch(t, http.MethodGet, origin+path, nil)
		status := http.StatusOK
		if want.body == "" {
			status = http.StatusNotFound
		}
		if response.StatusCode != status || status == http.StatusOK && (body != want.body ||
			response.Header.Get("Content-Type") != want.contentType || response.Header.Get("X-Content-Type-Options") != "nosniff") {
			t.Errorf("%s: %d %v %q", path, response.StatusCode, response.Header, body)
		}
	}
	if response, _ := fetch(t, http.MethodHead, origin+"/", nil); response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != html {
		t.Errorf("HEAD: %d %v", response.StatusCode, response.Header)
	}
	if response, _ := fetch(t, http.MethodPost, origin+"/", nil); response.StatusCode != http.StatusNotFound {
		t.Errorf("POST: %d", response.StatusCode)
	}
}

func TestFrontendFallback(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, ".", map[string]string{
		"web/reports/index.html":          "<main><h1>Live</h1></main>",
		"web/reports/printful/index.html": "<main><h1>Printful</h1></main>",
		"web/handwritten/index.html":      "<main><h1>Generated</h1></main>",
		"web/handwritten/index.md":        "# Handwritten\n",
		"web/.private":                    "Hidden",
		"secret":                          "Outside",
	})
	var seen []string
	var seenMu sync.Mutex
	fallback := holon.WithFallback(func(u url.URL) holon.Fallback {
		seenMu.Lock()
		seen = append(seen, u.Path)
		seenMu.Unlock()
		switch u.Path {
		case "/reports/printful/":
			return holon.ServeFile("/reports/index.html")
		case "/reports/acme.com/":
			return holon.ServeFile("/reports/index.html")
		case "/reports/handwritten/":
			return holon.ServeFile("/handwritten/")
		case "/reports/acme.com":
			return holon.PermanentRedirect("/reports/acme.com/")
		case "/old":
			return holon.Redirect("/reports/?domain=" + u.Query().Get("domain"))
		case "/escape":
			return holon.ServeFile("../secret")
		case "/hidden-target":
			return holon.ServeFile("/.private")
		case "/missing-target":
			return holon.ServeFile("/reports/missing.html")
		case "/.private", "/reports/.env", "/reports/acme.com/.md":
			return holon.ServeFile("/reports/index.html")
		}
		return holon.Fallback{}
	})
	origin, _ := serve(t.Context(), t, mcp.NewServer(&mcp.Implementation{Name: "app", Version: "1"}, nil), holon.WithFrontend("web", fallback))
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(method, path string, accept string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, origin+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, string(body)
	}

	if resp, body := get(http.MethodGet, "/reports/printful/", ""); resp.StatusCode != http.StatusOK || body != "<main><h1>Printful</h1></main>" {
		t.Errorf("existing file should beat fallback: %d %q", resp.StatusCode, body)
	}
	if resp, body := get(http.MethodGet, "/reports/acme.com/", ""); resp.StatusCode != http.StatusOK ||
		body != "<main><h1>Live</h1></main>" ||
		resp.Header.Get("Content-Type") != "text/html; charset=utf-8" ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		resp.Header.Get("Link") != `<./index.md>; rel="alternate"; type="text/markdown"` {
		t.Errorf("fallback file: %d %v %q", resp.StatusCode, resp.Header, body)
	}
	if resp, body := get(http.MethodGet, "/reports/acme.com/", "text/markdown"); resp.StatusCode != http.StatusOK ||
		resp.Header.Get("Content-Type") != markdownType || body != "# Live\n" {
		t.Errorf("fallback markdown negotiation: %d %v %q", resp.StatusCode, resp.Header, body)
	}
	if resp, body := get(http.MethodGet, "/reports/acme.com/index.md", ""); resp.StatusCode != http.StatusOK ||
		resp.Header.Get("Content-Type") != markdownType || body != "# Live\n" {
		t.Errorf("fallback markdown twin: %d %v %q", resp.StatusCode, resp.Header, body)
	}
	for _, tc := range []struct{ path, accept string }{
		{"/reports/handwritten/", "text/markdown"},
		{"/reports/handwritten/index.md", ""},
	} {
		if resp, body := get(http.MethodGet, tc.path, tc.accept); resp.StatusCode != http.StatusOK ||
			resp.Header.Get("Content-Type") != markdownType || body != "# Handwritten\n" {
			t.Errorf("handwritten twin %s (%s): %d %v %q", tc.path, tc.accept, resp.StatusCode, resp.Header, body)
		}
	}
	for _, tc := range []struct {
		method, path, location string
		status                 int
	}{
		{http.MethodGet, "/reports/acme.com", "/reports/acme.com/", http.StatusMovedPermanently},
		{http.MethodHead, "/reports/acme.com", "/reports/acme.com/", http.StatusMovedPermanently},
		{http.MethodGet, "/old?domain=acme.com", "/reports/?domain=acme.com", http.StatusFound},
	} {
		if resp, _ := get(tc.method, tc.path, ""); resp.StatusCode != tc.status || resp.Header.Get("Location") != tc.location {
			t.Errorf("%s %s: %d %q", tc.method, tc.path, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/reports/acme.com/trace.json"},
		{http.MethodGet, "/reports/acme.com.md"},
		{http.MethodGet, "/reports/acme.com/.md"},
		{http.MethodGet, "/.md"},
		{http.MethodGet, "/.private"},
		{http.MethodGet, "/%2eprivate"},
		{http.MethodGet, "/reports/.env"},
		{http.MethodGet, "/escape"},
		{http.MethodGet, "/hidden-target"},
		{http.MethodGet, "/missing-target"},
		{http.MethodPost, "/reports/acme.com/"},
	} {
		if resp, _ := get(tc.method, tc.path, ""); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s: expected 404, got %d", tc.method, tc.path, resp.StatusCode)
		}
	}
	seenMu.Lock()
	defer seenMu.Unlock()
	for _, p := range seen {
		if strings.Contains("/"+p, "/.") {
			t.Errorf("fallback resolver was called for hidden path %q", p)
		}
	}
}

func TestShutdown(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	app := mcp.NewServer(&mcp.Implementation{Name: "app", Version: "1"}, nil)
	mcp.AddTool(app, &mcp.Tool{Name: "wait"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, struct{}, error) {
		started <- struct{}{}
		<-release
		return nil, struct{}{}, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	origin, done := serve(ctx, t, app)
	transport := &http.Transport{}
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: origin + "/mcp", HTTPClient: &http.Client{Transport: transport}, DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	called := make(chan error, 1)
	go func() {
		_, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "wait"})
		called <- err
	}()
	receive(t, started)
	process, _ := os.FindProcess(os.Getpid())
	if err := process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); listening(origin); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("still listening after SIGTERM")
		}
	}
	close(release)
	if err := receive(t, called); err != nil {
		t.Errorf("call in flight: %v", err)
	}
	transport.CloseIdleConnections()
	if err := receive(t, done); err != nil {
		t.Errorf("SIGTERM: %v", err)
	}
	origin, done = serve(ctx, t, app)
	cancel()
	if err := receive(t, done); !errors.Is(err, context.Canceled) {
		t.Errorf("ending ctx: %v", err)
	}
	if listening(origin) {
		t.Error("listener survived shutdown")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
