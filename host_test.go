package holon_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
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

func sameJSON(got, want string) bool {
	var a, b any
	return json.Unmarshal([]byte(got), &a) == nil && json.Unmarshal([]byte(want), &b) == nil && reflect.DeepEqual(a, b)
}

func token(claims string) string {
	return base64.RawURLEncoding.EncodeToString([]byte("{}")) + "." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".signature"
}

func serve(ctx context.Context, t *testing.T, server *mcp.Server, opts ...holon.Option) (string, <-chan error) {
	t.Helper()
	return serving(ctx, t, func(ctx context.Context) error { return holon.Serve(ctx, server, opts...) })
}

func serving(ctx context.Context, t *testing.T, run func(context.Context) error) (string, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	t.Setenv("HOST", "")
	t.Setenv("PORT", strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- run(ctx)
	}()
	t.Cleanup(func() {
		// Shutdown waits for a connection that has carried no request, and the shared transport can hold one open.
		http.DefaultClient.CloseIdleConnections()
		receive(t, done)
	})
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

func callTool(t *testing.T, endpoint string, header http.Header, name string) *mcp.CallToolResult {
	t.Helper()
	result := callToolResult(t, endpoint, header, name)
	if result.IsError {
		data, _ := json.Marshal(result)
		t.Fatalf("%s: %s", name, data)
	}
	return result
}

func callToolResult(t *testing.T, endpoint string, header http.Header, name string) *mcp.CallToolResult {
	t.Helper()
	result, err := tryTool(t.Context(), endpoint, header, name)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return result
}

// tryTool is callToolResult for a goroutine other than the test's own, which may not end the test.
func tryTool(ctx context.Context, endpoint string, header http.Header, name string) (*mcp.CallToolResult, error) {
	var open sync.WaitGroup
	transport := roundTrip(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		maps.Copy(r.Header, header)
		response, err := http.DefaultTransport.RoundTrip(r)
		if err == nil {
			open.Add(1)
			response.Body = &closing{ReadCloser: response.Body, close: sync.OnceFunc(open.Done)}
		}
		return response, err
	})
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: endpoint, HTTPClient: &http.Client{Transport: transport}, DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	if err != nil {
		return nil, err
	}
	result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
	client.Close()
	open.Wait()
	return result, err
}

func fetch(t *testing.T, method, url string, header http.Header) (*http.Response, string) {
	t.Helper()
	request, _ := http.NewRequestWithContext(t.Context(), method, url, nil)
	request.Header = header
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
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
	ActorPresent  bool   `json:"actorPresent"`
	Authorization string `json:"authorization"`
}

func readFrom(ctx context.Context, session *mcp.ClientSession) (credentials, error) {
	var got credentials
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "read", Arguments: map[string]any{}})
	if err != nil {
		return got, err
	}
	data, _ := json.Marshal(result.StructuredContent)
	return got, json.Unmarshal(data, &got)
}

func read(ctx context.Context) (credentials, error) {
	session, err := holon.Connect(ctx, "peer")
	if err != nil {
		return credentials{}, err
	}
	defer session.Close()
	return readFrom(ctx, session)
}

func startPeer(t *testing.T) *mcp.Server {
	peer := mcp.NewServer(&mcp.Implementation{Name: "peer", Version: "1"}, nil)
	mcp.AddTool(peer, &mcp.Tool{Name: "read"}, func(_ context.Context, r *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, credentials, error) {
		_, actorPresent := r.Extra.Header["X-Holon-Actor"]
		return nil, credentials{
			Context:       r.Extra.Header.Get("X-Holon-Context"),
			Subject:       r.Extra.Header.Get("X-Holon-Subject"),
			Actor:         r.Extra.Header.Get("X-Holon-Actor"),
			ActorPresent:  actorPresent,
			Authorization: r.Extra.Header.Get("Authorization"),
		}, nil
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
	AppOnly credentials `json:"appOnly"`
}

func TestRequestContext(t *testing.T) {
	startPeer(t)
	t.Setenv("PEER_MCP_TOKEN", "peer-secret")
	shared, err := holon.Connect(t.Context(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()

	var retained chan context.Context
	var overlapBarrier chan struct{}
	var overlapArrived atomic.Int32
	hosted := holon.MustNewApp(holon.AppConfig{Name: "com.example/app", Version: "1", Description: "App"})
	app := hosted.Server()
	mcp.AddTool(app, &mcp.Tool{Name: "inspect"}, func(ctx context.Context, r *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, inspection, error) {
		if r.Extra.Header.Get("X-Overlap") == "1" {
			if overlapArrived.Add(1) == 2 {
				close(overlapBarrier)
			}
			select {
			case <-overlapBarrier:
			case <-ctx.Done():
			}
		}
		var leaked []string
		for name := range r.Extra.Header {
			if strings.EqualFold(name, "Authorization") || strings.HasPrefix(strings.ToLower(name), "x-holon-") {
				leaked = append(leaked, name)
			}
		}
		identity, _ := json.Marshal(holon.Context(ctx))
		peer, err := readFrom(ctx, shared)
		acting, actingErr := readFrom(holon.ActAs(ctx, "bob", holon.WithActor("onboarding")), shared)
		appOnly, appErr := readFrom(holon.AsApp(ctx), shared)
		select {
		case retained <- context.WithoutCancel(ctx):
		default:
		}
		return nil, inspection{Context: string(identity), Leaked: leaked, Peer: peer, Acting: acting, AppOnly: appOnly}, errors.Join(err, actingErr, appErr)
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
	wrapped := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header["authorization"], r.Header["x-holon-scope"] = []string{"Bearer forged"}, []string{"forged"}
		hosted.Handler(false).ServeHTTP(w, r)
	}))
	defer wrapped.Close()
	for _, tc := range []struct {
		name, origin, path, context, caller, identity string
	}{
		{"app for a signed-in person", platformOrigin, "/mcp/app", token(person), reporter, `{"principal":` + user + `,"caller":` + reporting + `}`},
		{"production caller", platformOrigin, "/mcp", "", "production/reporter", `{"principal":null,"caller":{"app":"reporter","session":"production"}}`},
		{"signed-out person", platformOrigin, "/mcp", token(`{"exp":4102444800,"aud":"https://holon.example"}`), "", anonymous},
		{"app outside a request", platformOrigin, "/mcp", "", reporter, `{"principal":null,"caller":` + reporting + `}`},
		{"16 KiB context", platformOrigin, "/mcp", large, "", `{"principal":` + strings.Replace(user, `"subject":"user"`, `"subject":"`+subject+`"`, 1) + `,"caller":null}`},
		{"actor that is null", platformOrigin, "/mcp", token(strings.Replace(person, `{"sub":"agent"}`, "null", 1)), "", `{"principal":` + strings.Replace(user, `,"actor":{"sub":"agent"}`, "", 1) + `,"caller":null}`},
		{"outside Holon", localOrigin, "/mcp", token(person), reporter, anonymous},
		{"behind middleware that sets lowercase keys", wrapped.URL, "/mcp", token(person), reporter, anonymous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retained = make(chan context.Context, 1)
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
				t.Errorf("request: %.300s, leaked %v", got.Context, got.Leaked)
			}
			forwarded := ""
			if tc.origin == platformOrigin {
				forwarded = tc.context
			}
			if got.Peer != (credentials{Context: forwarded, Authorization: "Bearer peer-secret"}) {
				t.Errorf("peer call during the request: context %t, authorization %q", got.Peer.Context != "", got.Peer.Authorization)
			}
			if got.Acting != (credentials{Subject: "bob", Actor: "onboarding", ActorPresent: true, Authorization: "Bearer peer-secret"}) {
				t.Errorf("peer call acting for bob during the request: %+v", got.Acting)
			}
			if got.AppOnly != (credentials{Authorization: "Bearer peer-secret"}) {
				t.Errorf("peer call as app during the request: %+v", got.AppOnly)
			}
			lateCtx := receive(t, retained)
			late, err := readFrom(lateCtx, shared)
			if tc.origin == platformOrigin && strings.Contains(tc.identity, `"principal":{`) {
				if err == nil {
					t.Errorf("peer call after ended authenticated request succeeded: %+v", late)
				}
			} else if err != nil || late != (credentials{Authorization: "Bearer peer-secret"}) {
				t.Errorf("peer call after standalone/anonymous request: %+v, %v", late, err)
			}
			if lateApp, err := readFrom(holon.AsApp(lateCtx), shared); err != nil || lateApp != (credentials{Authorization: "Bearer peer-secret"}) {
				t.Errorf("AsApp after ended request: %+v, %v", lateApp, err)
			}
			if lateAct, err := readFrom(holon.ActAs(lateCtx, "bob"), shared); err != nil || lateAct != (credentials{Subject: "bob", Authorization: "Bearer peer-secret"}) {
				t.Errorf("ActAs after ended request: %+v, %v", lateAct, err)
			}
		})
	}
	t.Run("shared session isolates concurrent callers", func(t *testing.T) {
		overlapBarrier = make(chan struct{})
		overlapArrived.Store(0)
		alice := token(`{"principal":{"iss":"issuer","sub":"alice"}}`)
		mallory := token(`{"principal":{"iss":"issuer","sub":"mallory"}}`)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		for _, tok := range []string{alice, mallory} {
			wg.Go(func() {
				result, err := tryTool(ctx, platformOrigin+"/mcp", http.Header{"X-Holon-Context": {tok}, "X-Overlap": {"1"}}, "inspect")
				if err != nil || result.IsError {
					cancel() // The other call may be waiting for this one to arrive.
					data, _ := json.Marshal(result)
					t.Errorf("inspect: %s, %v", data, err)
					return
				}
				var got inspection
				data, _ := json.Marshal(result.StructuredContent)
				if err := json.Unmarshal(data, &got); err != nil {
					t.Errorf("unmarshal: %v", err)
					return
				}
				if got.Peer.Context != tok {
					t.Errorf("peer context leaked: got %q want %q", got.Peer.Context, tok)
				}
			})
		}
		wg.Wait()
	})
	t.Run("expired context fails locally", func(t *testing.T) {
		for _, exp := range []string{"1", "-1"} {
			res := callToolResult(t, platformOrigin+"/mcp", http.Header{"X-Holon-Context": {token(`{"exp":` + exp + `,"principal":{"iss":"issuer","sub":"alice"}}`)}}, "inspect")
			if !res.IsError {
				t.Errorf("exp=%s: expected peer call to fail locally, got %+v", exp, res.StructuredContent)
			}
		}
	})
	t.Run("malformed", func(t *testing.T) {
		for name, header := range map[string]http.Header{
			"two contexts":                {"X-Holon-Context": {token(person), token(person)}},
			"two callers":                 {"X-Holon-Caller": {reporter, reporter}},
			"caller without its session":  {"X-Holon-Caller": {"reporter"}},
			"caller with uppercase app":   {"X-Holon-Caller": {"session/Reporter"}},
			"caller with reserved app":    {"X-Holon-Caller": {"session/api"}},
			"caller with mcp app":         {"X-Holon-Caller": {"session/mcp"}},
			"caller with auth app":        {"X-Holon-Caller": {"session/auth"}},
			"caller with dev session":     {"X-Holon-Caller": {"dev/reporter"}},
			"caller with admin session":   {"X-Holon-Caller": {"admin/reporter"}},
			"caller with console session": {"X-Holon-Caller": {"console/reporter"}},
			"caller with too-long app":    {"X-Holon-Caller": {"session/" + strings.Repeat("a", 50)}},
			"caller with too-long sess":   {"X-Holon-Caller": {strings.Repeat("s", 64) + "/reporter"}},
			"padded payload":              {"X-Holon-Context": {"e30.e30=.signature"}},
			"payload that is not JSON":    {"X-Holon-Context": {token("person")}},
			"payload that is null":        {"X-Holon-Context": {token("null")}},
			"principal that is a string":  {"X-Holon-Context": {token(`{"principal":"user"}`)}},
			"principal without issuer":    {"X-Holon-Context": {token(`{"principal":{"sub":"user"}}`)}},
			"principal without subject":   {"X-Holon-Context": {token(`{"principal":{"iss":"issuer"}}`)}},
			"actor that is not an object": {"X-Holon-Context": {token(strings.Replace(person, `{"sub":"agent"}`, `[{"sub":"agent"}]`, 1))}},
		} {
			if response, _ := fetch(t, http.MethodPost, platformOrigin+"/mcp", header); response.StatusCode != http.StatusBadRequest {
				t.Errorf("%s: got %d", name, response.StatusCode)
			}
		}
	})
}

func TestCallerIdentifier(t *testing.T) {
	if got, err := (holon.Caller{App: "my-app", Session: "production"}).Identifier(); err != nil || got != "app_my_app" {
		t.Fatalf("production identifier = %q, %v", got, err)
	}
	dev, err := (holon.Caller{App: "my-app", Session: "alice-dev"}).Identifier()
	if err != nil || !strings.HasPrefix(dev, "dev_my_app_alice_dev_") || len(dev) != len("dev_my_app_alice_dev_")+8 {
		t.Fatalf("dev identifier = %q, %v", dev, err)
	}
	longApp := strings.Repeat("a", 49)
	longSess := strings.Repeat("s", 63)
	longID, err := (holon.Caller{App: longApp, Session: longSess}).Identifier()
	if err != nil || len(longID) > 63 || !strings.HasPrefix(longID, "dev_"+strings.Repeat("a", 24)+"_"+strings.Repeat("s", 16)+"_") {
		t.Fatalf("long dev identifier = %q (len %d), %v", longID, len(longID), err)
	}
	for _, bad := range []holon.Caller{
		{App: "api", Session: "production"},
		{App: "mcp", Session: "s1"},
		{App: "auth", Session: "s1"},
		{App: "default", Session: "s1"},
		{App: "llms.txt", Session: "s1"},
		{App: "digest", Session: "dev"},
		{App: "digest", Session: "admin"},
		{App: "digest", Session: "console"},
		{App: "Digest", Session: "production"},
		{App: "", Session: "production"},
		{App: "digest", Session: ""},
	} {
		if got, err := bad.Identifier(); err == nil {
			t.Errorf("%+v: expected error, got %q", bad, got)
		}
	}
}

func TestPeerCalls(t *testing.T) {
	peer := startPeer(t)
	for _, tc := range []struct{ secret, want string }{{"", ""}, {"secret", "Bearer secret"}} {
		t.Setenv("PEER_MCP_TOKEN", tc.secret)
		if got, err := read(t.Context()); err != nil || got != (credentials{Authorization: tc.want}) {
			t.Errorf("call outside a request with token %q: %+v, %v", tc.secret, got, err)
		}
		if got, err := read(holon.AsApp(t.Context())); err != nil || got != (credentials{Authorization: tc.want}) {
			t.Errorf("AsApp outside a request with token %q: %+v, %v", tc.secret, got, err)
		}
	}
	if _, err := holon.Connect(t.Context(), "missing"); !errors.Is(err, holon.ErrNotBound) {
		t.Errorf("unbound dependency: %v", err)
	}
	if got, err := read(holon.ActAs(t.Context(), "bob", holon.WithActor(""))); err != nil || got.Subject != "bob" || got.ActorPresent {
		t.Errorf("empty actor: %+v, %v", got, err)
	}
	session, err := holon.Connect(t.Context(), "peer", holon.WithTransport(func(next http.RoundTripper) http.RoundTripper {
		return roundTrip(func(r *http.Request) (*http.Response, error) {
			var closed atomic.Bool
			r = r.Clone(r.Context())
			r.Body = &closing{ReadCloser: r.Body, close: func() { closed.Store(true) }}
			response, err := next.RoundTrip(r)
			if err != nil && !closed.Load() {
				t.Errorf("refused with its body open: %v", err)
			}
			return response, err
		})
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if got, err := readFrom(holon.ActAs(t.Context(), "   "), session); err == nil {
		t.Errorf("blank subject: %+v", got)
	}
	_, err = session.Discover(t.Context(), nil)
	if refused, ok := errors.AsType[*jsonrpc.Error](err); !ok || refused.Code != 1001 {
		t.Errorf("discovery the caller asks for: %v", err)
	}
	mcp.AddTool(peer, &mcp.Tool{Name: "ask"}, func(_ context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		if req.Params.RequestState == "" {
			return &mcp.CallToolResult{
				InputRequests: mcp.InputRequestMap{"size": &mcp.ElicitParams{Message: "Size?"}},
				RequestState:  "s1",
			}, nil, nil
		}
		return nil, map[string]any{"answered": len(req.Params.InputResponses)}, nil
	})
	eliciting, err := holon.Connect(t.Context(), "peer", holon.WithElicitation(func(_ context.Context, _ *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"size": "M"}}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer eliciting.Close()
	res, err := eliciting.CallTool(t.Context(), &mcp.CallToolParams{Name: "ask", Arguments: map[string]any{}})
	if err != nil || res.NeedsInput() {
		t.Errorf("elicitation handler did not complete: %+v, %v", res, err)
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
	if _, err := holon.Connect(t.Context(), "moved", watch); err == nil || followed.Load() || seen.Load() != http.StatusTemporaryRedirect {
		t.Errorf("redirect followed or unseen: %v, saw %d", err, seen.Load())
	}

	var resourceHits atomic.Int32
	peer.AddResource(&mcp.Resource{URI: "secret://item", Name: "item"}, func(_ context.Context, r *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		hit := resourceHits.Add(1)
		return &mcp.ReadResourceResult{
			TTLMs: 60000, CacheScope: "private",
			Contents: []*mcp.ResourceContents{{URI: r.Params.URI, Text: r.Extra.Header.Get("X-Holon-Subject") + "#" + strconv.Itoa(int(hit))}},
		}, nil
	})
	shared, err := holon.Connect(t.Context(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	r1, err := shared.ReadResource(holon.ActAs(t.Context(), "alice"), &mcp.ReadResourceParams{URI: "secret://item"})
	if err != nil || r1.Contents[0].Text != "alice#1" {
		t.Errorf("first private read: %+v, %v", r1, err)
	}
	r2, err := shared.ReadResource(holon.ActAs(t.Context(), "bob"), &mcp.ReadResourceParams{URI: "secret://item"})
	if err != nil || r2.Contents[0].Text != "bob#2" {
		t.Errorf("second private read leaked cache: %+v, %v", r2, err)
	}

	var listenHits atomic.Int32
	peer.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			if method == "subscriptions/listen" {
				listenHits.Add(1)
			}
			result, err := next(ctx, method, request)
			if listed, ok := result.(*mcp.ListToolsResult); ok {
				listed.Tools = append([]*mcp.Tool{nil}, listed.Tools...)
			}
			return result, err
		}
	})
	if listed, err := shared.ListTools(t.Context(), nil); err != nil || len(listed.Tools) == 0 {
		t.Errorf("peer's tools after a null entry: %+v, %v", listed, err)
	}
	_ = shared.Subscribe(holon.ActAs(t.Context(), "alice"), &mcp.SubscribeParams{URI: "secret://item"})
	time.Sleep(30 * time.Millisecond)
	if listenHits.Load() != 0 {
		t.Errorf("subscriptions/listen reached peer %d times", listenHits.Load())
	}
	var gotElicitCap atomic.Bool
	mcp.AddTool(peer, &mcp.Tool{Name: "checkcap"}, func(_ context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		gotElicitCap.Store(req.ClientCapabilities().Elicitation != nil)
		return nil, map[string]any{"ok": true}, nil
	})
	if _, err := shared.CallTool(t.Context(), &mcp.CallToolParams{Name: "checkcap", Arguments: map[string]any{}}); err != nil {
		t.Fatalf("checkcap: %v", err)
	}
	if gotElicitCap.Load() {
		t.Error("default Connect advertised elicitation without WithElicitation")
	}

	mcp.AddTool(peer, &mcp.Tool{Name: "routed", InputSchema: map[string]any{
		"type": "object", "properties": map[string]any{"tenant": map[string]any{"type": "string", "x-mcp-header": "Tenant"}},
	}}, func(_ context.Context, r *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		return nil, map[string]any{"tenant": r.Extra.Header.Get("Mcp-Param-Tenant")}, nil
	})
	routed, err := shared.CallTool(t.Context(), &mcp.CallToolParams{Name: "routed", Arguments: map[string]any{"tenant": "acme"}})
	if err != nil || !reflect.DeepEqual(routed.StructuredContent, map[string]any{"tenant": "acme"}) {
		t.Errorf("argument sent as a header: %+v, %v", routed, err)
	}
}

func TestConnectNegotiation(t *testing.T) {
	t.Run("unreachable endpoint fails Connect", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := listener.Addr().String()
		listener.Close()
		t.Setenv("DEAD_MCP_URL", "http://"+addr+"/mcp")
		if session, err := holon.Connect(t.Context(), "dead"); err == nil {
			session.Close()
			t.Fatal("Connect succeeded against closed port")
		}
	})

	t.Run("HTTP 404 fails Connect", func(t *testing.T) {
		missing := httptest.NewServer(http.NotFoundHandler())
		defer missing.Close()
		t.Setenv("MISSING_ENDPOINT_MCP_URL", missing.URL+"/mcp")
		if session, err := holon.Connect(t.Context(), "missing-endpoint"); err == nil {
			session.Close()
			t.Fatal("Connect succeeded against HTTP 404")
		}
	})

	t.Run("stateful go-sdk server negotiates legacy protocol", func(t *testing.T) {
		var subHits atomic.Int32
		srv := mcp.NewServer(&mcp.Implementation{Name: "stateful", Version: "1.0.0"}, &mcp.ServerOptions{
			SubscribeHandler: func(context.Context, *mcp.SubscribeRequest) error {
				subHits.Add(1)
				return nil
			},
			UnsubscribeHandler: func(context.Context, *mcp.UnsubscribeRequest) error { return nil },
		})
		mcp.AddTool(srv, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
			Text string `json:"text"`
		}) (*mcp.CallToolResult, map[string]string, error) {
			return nil, map[string]string{"echo": in.Text}, nil
		})
		ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
		defer ts.Close()
		t.Setenv("STATEFUL_MCP_URL", ts.URL+"/mcp")

		session, err := holon.Connect(t.Context(), "stateful")
		if err != nil {
			t.Fatalf("Connect to stateful server failed: %v", err)
		}
		defer session.Close()
		if got := session.InitializeResult().ServerInfo.Name; got != "stateful" {
			t.Errorf("ServerInfo.Name = %q, want stateful", got)
		}
		listed, err := session.ListTools(t.Context(), nil)
		if err != nil || len(listed.Tools) != 1 || listed.Tools[0].Name != "echo" {
			t.Fatalf("ListTools = %+v, %v", listed, err)
		}
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "hi"}})
		if err != nil || !reflect.DeepEqual(res.StructuredContent, map[string]any{"echo": "hi"}) {
			t.Fatalf("CallTool = %+v, %v", res, err)
		}
		if err := session.Subscribe(t.Context(), &mcp.SubscribeParams{URI: "app://item"}); err == nil || subHits.Load() != 0 {
			t.Errorf("Subscribe on legacy session = %v, hits = %d", err, subHits.Load())
		}
	})

	t.Run("stateless 2026-07-28 server negotiates via server/discover", func(t *testing.T) {
		srv := mcp.NewServer(&mcp.Implementation{Name: "stateless", Version: "2.0.0"}, nil)
		mcp.AddTool(srv, &mcp.Tool{Name: "ping"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, map[string]bool, error) {
			return nil, map[string]bool{"ok": true}, nil
		})
		ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true}))
		defer ts.Close()
		t.Setenv("STATELESS_MCP_URL", ts.URL+"/mcp")

		session, err := holon.Connect(t.Context(), "stateless")
		if err != nil {
			t.Fatalf("Connect to stateless server failed: %v", err)
		}
		defer session.Close()
		if got := session.InitializeResult().ServerInfo.Name; got != "stateless" {
			t.Errorf("ServerInfo.Name = %q, want stateless", got)
		}
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "ping", Arguments: map[string]any{}})
		if err != nil || !reflect.DeepEqual(res.StructuredContent, map[string]any{"ok": true}) {
			t.Fatalf("CallTool = %+v, %v", res, err)
		}
	})

	t.Run("Holon delegation error on server/discover still connects as 2026-07-28", func(t *testing.T) {
		srv := mcp.NewServer(&mcp.Implementation{Name: "gated", Version: "1"}, nil)
		srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
				if method == "server/discover" {
					return nil, &jsonrpc.Error{Code: 1002, Message: "Allow delegation to continue."}
				}
				return next(ctx, method, request)
			}
		})
		ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true}))
		defer ts.Close()
		t.Setenv("GATED_MCP_URL", ts.URL+"/mcp")

		session, err := holon.Connect(t.Context(), "gated")
		if err != nil {
			t.Fatalf("Connect to gated peer failed: %v", err)
		}
		defer session.Close()
		_, err = session.Discover(t.Context(), nil)
		if refused, ok := errors.AsType[*jsonrpc.Error](err); !ok || refused.Code != 1002 {
			t.Errorf("explicit Discover = %v, want code 1002", err)
		}
	})
}

func TestFrontend(t *testing.T) {
	t.Chdir(t.TempDir())
	origin, _ := serve(t.Context(), t, mcp.NewServer(&mcp.Implementation{Name: "app", Version: "1"}, nil), holon.WithFrontend("web"))
	if response, _ := fetch(t, http.MethodGet, origin+"/", nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("unbuilt frontend: %d", response.StatusCode)
	}
	writeFiles(t, ".", map[string]string{
		"web/index.html": "<h1>Page</h1>", "web/index.md": "# Page\n", "web/style.css": "h1 {}", "web/LICENSE": "Licence",
		"web/docs/index.html": "<h1>Docs</h1>", "web/empty/.keep": "", "web/.private": "Hidden", "secret": "Outside",
	})
	if err := errors.Join(os.Symlink("../secret", "web/escape"), os.Symlink("style.css", "web/alias.css")); err != nil {
		t.Fatal(err)
	}
	html, css, md := "text/html; charset=utf-8", "text/css; charset=utf-8", "text/markdown; charset=utf-8"
	for path, want := range map[string]struct{ contentType, body string }{
		"/":                       {html, "<h1>Page</h1>"},
		"/index.md":               {md, "# Page\n"},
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
		if path == "/" && (response.Header.Get("Link") != `<./index.md>; rel="alternate"; type="text/markdown"` || response.Header.Get("Vary") != "Accept") {
			t.Errorf("/: link=%q vary=%q", response.Header.Get("Link"), response.Header.Get("Vary"))
		}
	}
	if response, body := fetch(t, http.MethodGet, origin+"/", http.Header{"Accept": {"text/markdown"}}); response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != md || body != "# Page\n" {
		t.Errorf("markdown twin negotiation: %d %v %q", response.StatusCode, response.Header, body)
	}
	for _, accept := range []string{"*/*", "text/markdown;q=0"} {
		if _, body := fetch(t, http.MethodGet, origin+"/", http.Header{"Accept": {accept}}); body != "<h1>Page</h1>" {
			t.Errorf("Accept %s: got %q, want HTML", accept, body)
		}
	}
	if response, body := fetch(t, http.MethodGet, origin+"/missing", http.Header{"Accept": {"text/markdown"}}); response.StatusCode != http.StatusNotFound || !strings.Contains(body, "[./index.md](./index.md)") {
		t.Errorf("markdown 404: %d %q", response.StatusCode, body)
	}
	if response, _ := fetch(t, http.MethodHead, origin+"/", nil); response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != html {
		t.Errorf("HEAD: %d %v", response.StatusCode, response.Header)
	}
	if response, _ := fetch(t, http.MethodPost, origin+"/", nil); response.StatusCode != http.StatusNotFound {
		t.Errorf("POST: %d", response.StatusCode)
	}

	bare, _ := serve(t.Context(), t, mcp.NewServer(&mcp.Implementation{Name: "app", Version: "1"}, nil))
	if response, _ := fetch(t, http.MethodGet, bare+"/", http.Header{"Accept": {"text/markdown"}}); response.StatusCode != http.StatusNotFound {
		t.Errorf("GET / without a frontend = %d", response.StatusCode)
	}
}

func TestFrontendWebSubdir(t *testing.T) {
	t.Chdir(t.TempDir())
	origin, _ := serve(t.Context(), t, mcp.NewServer(&mcp.Implementation{Name: "app", Version: "1"}, nil), holon.WithFrontend("dist"))
	if resp, _ := fetch(t, http.MethodGet, origin+"/", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("before build = %d", resp.StatusCode)
	}
	writeFiles(t, ".", map[string]string{
		"dist/web/index.html": "<h1>Web</h1>",
		"dist/web/index.md":   "# Web\n",
		"dist/web/app.js":     "boot();",
		"dist/mcp/index.html": "<h1>MCP</h1>",
		"dist/sibling.txt":    "outside web",
		"outside/index.html":  "<h1>Outside</h1>",
	})
	if err := os.Symlink("../mcp/index.html", "dist/web/escape"); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"/": "<h1>Web</h1>", "/app.js": "boot();"} {
		if resp, body := fetch(t, http.MethodGet, origin+path, nil); resp.StatusCode != http.StatusOK || body != want {
			t.Errorf("GET %s = %d %q", path, resp.StatusCode, body)
		}
	}
	for _, path := range []string{"/sibling.txt", "/escape"} {
		if resp, _ := fetch(t, http.MethodGet, origin+path, nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, resp.StatusCode)
		}
	}
	if resp, body := fetch(t, http.MethodPost, origin+"/missing", http.Header{"Accept": {"text/markdown"}}); resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "[./index.md](./index.md)") {
		t.Errorf("POST markdown 404 = %d %q", resp.StatusCode, body)
	}
	if err := errors.Join(os.MkdirAll("linked", 0o755), os.Symlink("../outside", "linked/web")); err != nil {
		t.Fatal(err)
	}
	linkedOrigin, _ := serve(t.Context(), t, mcp.NewServer(&mcp.Implementation{Name: "app", Version: "1"}, nil), holon.WithFrontend("linked"))
	if resp, _ := fetch(t, http.MethodGet, linkedOrigin+"/", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("symlinked web dir escaped root: %d", resp.StatusCode)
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
	fallback := holon.WithFallback(func(u url.URL) holon.Fallback {
		if strings.Contains(u.Path, "/.") {
			t.Errorf("fallback resolver was called for hidden path %q", u.Path)
		}
		switch u.Path {
		case "/reports/printful/", "/reports/acme.com/":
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
		}
		return holon.Fallback{}
	})
	origin, _ := serve(t.Context(), t, mcp.NewServer(&mcp.Implementation{Name: "app", Version: "1"}, nil), holon.WithFrontend("web", fallback))

	const md = "text/markdown; charset=utf-8"
	if resp, body := fetch(t, http.MethodGet, origin+"/reports/printful/", nil); resp.StatusCode != http.StatusOK || body != "<main><h1>Printful</h1></main>" {
		t.Errorf("existing file should beat fallback: %d %q", resp.StatusCode, body)
	}
	if resp, body := fetch(t, http.MethodGet, origin+"/reports/acme.com/", nil); resp.StatusCode != http.StatusOK ||
		body != "<main><h1>Live</h1></main>" ||
		resp.Header.Get("Content-Type") != "text/html; charset=utf-8" ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("fallback file: %d %v %q", resp.StatusCode, resp.Header, body)
	}
	for path, header := range map[string]http.Header{
		"/reports/handwritten/":         {"Accept": {"text/markdown"}},
		"/reports/handwritten/index.md": nil,
	} {
		if resp, body := fetch(t, http.MethodGet, origin+path, header); resp.StatusCode != http.StatusOK ||
			resp.Header.Get("Content-Type") != md || body != "# Handwritten\n" {
			t.Errorf("handwritten twin %s (%s): %d %v %q", path, header.Get("Accept"), resp.StatusCode, resp.Header, body)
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
		if resp, _ := fetch(t, tc.method, origin+tc.path, nil); resp.StatusCode != tc.status || resp.Header.Get("Location") != tc.location {
			t.Errorf("%s %s: %d %q", tc.method, tc.path, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/reports/acme.com/trace.json"},
		{http.MethodGet, "/reports/acme.com.md"},
		{http.MethodGet, "/reports/acme.com/.md"},
		{http.MethodGet, "/.private"},
		{http.MethodGet, "/%2eprivate"},
		{http.MethodGet, "/reports/.env"},
		{http.MethodGet, "/escape"},
		{http.MethodGet, "/hidden-target"},
		{http.MethodGet, "/missing-target"},
		{http.MethodPost, "/reports/acme.com/"},
	} {
		if resp, _ := fetch(t, tc.method, origin+tc.path, nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s: expected 404, got %d", tc.method, tc.path, resp.StatusCode)
		}
	}
}

func TestShutdown(t *testing.T) {
	app := mcp.NewServer(&mcp.Implementation{Name: "app", Version: "1"}, &mcp.ServerOptions{
		Capabilities:       &mcp.ServerCapabilities{Resources: &mcp.ResourceCapabilities{ListChanged: true, Subscribe: true}},
		SubscribeHandler:   func(context.Context, *mcp.SubscribeRequest) error { return nil },
		UnsubscribeHandler: func(context.Context, *mcp.UnsubscribeRequest) error { return nil },
	})
	for _, tc := range []struct {
		name    string
		trigger func(*testing.T, context.CancelFunc)
		wantErr error
	}{
		{
			name: "SIGTERM",
			trigger: func(t *testing.T, _ context.CancelFunc) {
				process, _ := os.FindProcess(os.Getpid())
				if err := process.Signal(syscall.SIGTERM); err != nil {
					t.Error(err)
				}
			},
		},
		{
			name:    "context cancel",
			trigger: func(_ *testing.T, cancel context.CancelFunc) { cancel() },
			wantErr: context.Canceled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			origin, done := serve(ctx, t, app)
			request, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, origin+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"notifications":{"resourceSubscriptions":["app://orders"]},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`))
			request.Header = http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json, text/event-stream"}, "Mcp-Protocol-Version": {"2026-07-28"}, "Mcp-Method": {"subscriptions/listen"}}
			listen, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer listen.Body.Close()
			mcp.AddTool(app, &mcp.Tool{Name: "stop"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, struct{}, error) {
				app.ResourceUpdated(ctx, &mcp.ResourceUpdatedNotificationParams{URI: "app://orders"})
				tc.trigger(t, cancel)
				if body, err := io.ReadAll(listen.Body); err != nil || !strings.Contains(string(body), "resources/updated") || !strings.Contains(string(body), `"result"`) {
					return nil, struct{}{}, fmt.Errorf("open listen ended with %v after %s", err, body)
				}
				for ctx.Err() == nil && listening(origin) {
					time.Sleep(10 * time.Millisecond)
				}
				return nil, struct{}{}, ctx.Err()
			})
			callTool(t, origin+"/mcp", nil, "stop")
			// Without this, a connection that has carried no request can keep Shutdown waiting until it times out.
			http.DefaultClient.CloseIdleConnections()
			if err := receive(t, done); !errors.Is(err, tc.wantErr) {
				t.Errorf("%s: got %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
