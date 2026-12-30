package holon_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	"testing/synctest"
	"time"
	"uuid"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/holontest"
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

func open(t *testing.T, name string, opts ...holon.ConnectOption) *mcp.ClientSession {
	t.Helper()
	session, err := holon.Connect(t.Context(), name, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return session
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
	result, err := tryTool(t.Context(), endpoint, header, name)
	if err != nil || result.IsError {
		data, _ := json.Marshal(result)
		t.Fatalf("%s: %s, %v", name, data, err)
	}
	return result
}

// tryTool is callTool for a call that may fail, or for a goroutine other than the test's own, which may not end the test.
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

func decode[T any](v any) (T, error) {
	var out T
	data, _ := json.Marshal(v)
	return out, json.Unmarshal(data, &out)
}

func postMCP(t *testing.T, target, host, body string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader(body))
	if host != "" {
		req.Host = host
	}
	req.Header = http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json, text/event-stream"}}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, string(data)
}

func serveFrontend(t *testing.T, dir string, opts ...holon.FrontendOption) string {
	t.Helper()
	origin, _ := serve(t.Context(), t, mcp.NewServer(&mcp.Implementation{Name: "app", Version: "1"}, nil), holon.WithFrontend(dir, opts...))
	return origin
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
	Trace         string `json:"trace"`
}

func readFrom(ctx context.Context, session *mcp.ClientSession) (credentials, error) {
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "read", Arguments: map[string]any{}})
	if err != nil {
		return credentials{}, err
	}
	return decode[credentials](result.StructuredContent)
}

func startPeer(t *testing.T) *mcp.Server {
	peer := mcp.NewServer(&mcp.Implementation{Name: "peer", Version: "1"}, nil)
	mcp.AddTool(peer, &mcp.Tool{Name: "read"}, func(_ context.Context, r *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, credentials, error) {
		_, actorPresent := r.Extra.Header["X-Holon-Actor"]
		return nil, credentials{
			Context:       r.Extra.Header.Get("Txn-Token"),
			Subject:       r.Extra.Header.Get("X-Holon-Subject"),
			Actor:         r.Extra.Header.Get("X-Holon-Actor"),
			ActorPresent:  actorPresent,
			Authorization: r.Extra.Header.Get("Authorization"),
			Trace:         r.Extra.Header.Get("Traceparent") + r.Extra.Header.Get("Tracestate"),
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
	shared := open(t, "peer")

	var retained chan context.Context
	var overlapBarrier chan struct{}
	var overlapArrived atomic.Int32
	hosted := orders("")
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
			if strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Txn-Token") || strings.HasPrefix(strings.ToLower(name), "x-holon-") {
				leaked = append(leaked, name)
			}
		}
		principal, _ := holon.Context(ctx).Principal()
		identity, _ := json.Marshal(map[string]any{"principal": principal, "caller": holon.Context(ctx).Caller})
		peer, err := readFrom(ctx, shared)
		acting, actingErr := readFrom(holon.WithSubject(ctx, "bob", holon.WithActor("onboarding")), shared)
		appOnly, appErr := readFrom(holon.WithSubject(ctx, ""), shared)
		select {
		case retained <- context.WithoutCancel(ctx):
		default:
		}
		return nil, inspection{Context: string(identity), Leaked: leaked, Peer: peer, Acting: acting, AppOnly: appOnly}, errors.Join(err, actingErr, appErr)
	})
	const reporter = "session/reporter"
	person := `{"iss":"urn:holon:identity","exp":4102444800,"sub_id":{"format":"iss_sub","iss":"issuer","sub":"user"},"client_id":"client",` +
		`"scope":"read write","act":{"sub":"agent"},"tctx":{"session":"uid","claims":{"email":"ada@example.com","custom":{"values":[1,null]}}}}`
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
		r.Header["authorization"], r.Header["x-holon-scope"], r.Header["txn-token"] = []string{"Bearer forged"}, []string{"forged"}, []string{"forged"}
		hosted.Handler(false).ServeHTTP(w, r)
	}))
	defer wrapped.Close()
	for _, tc := range []struct {
		name, origin, path, context, caller, identity string
	}{
		{"app for a signed-in person", platformOrigin, "/mcp/app", token(person), reporter, `{"principal":` + user + `,"caller":` + reporting + `}`},
		{"production caller", platformOrigin, "/mcp", "", "production/reporter", `{"principal":null,"caller":{"app":"reporter","session":"production"}}`},
		{"signed-out person", platformOrigin, "/mcp", token(`{"iss":"urn:holon:identity","exp":4102444800,"sub":"workload","scope":"","tctx":{"session":"uid"}}`), "", anonymous},
		{"16 KiB context", platformOrigin, "/mcp", large, "", `{"principal":` + strings.Replace(user, `"subject":"user"`, `"subject":"`+subject+`"`, 1) + `,"caller":null}`},
		{"actor that is null", platformOrigin, "/mcp", token(strings.Replace(person, `{"sub":"agent"}`, "null", 1)), "", `{"principal":` + strings.Replace(user, `,"actor":{"sub":"agent"}`, "", 1) + `,"caller":null}`},
		{"outside Holon", localOrigin, "/mcp", token(person), reporter, anonymous},
		{"behind middleware that sets lowercase keys", wrapped.URL, "/mcp", token(person), reporter, anonymous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retained = make(chan context.Context, 1)
			header := http.Header{
				"Authorization":   {"Bearer forged"},
				"X-Holon-Scope":   {"forged"},
				"X-Holon-Subject": {"spoofed"},
				"X-Holon-Actor":   {"spoofed-actor"},
			}
			if tc.context != "" {
				header.Set("Txn-Token", tc.context)
			}
			if tc.caller != "" {
				header.Set("X-Holon-Caller", tc.caller)
			}
			got, err := decode[inspection](callTool(t, tc.origin+tc.path, header, "inspect").StructuredContent)
			if err != nil {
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
			if lateApp, err := readFrom(holon.WithSubject(lateCtx, ""), shared); err != nil || lateApp != (credentials{Authorization: "Bearer peer-secret"}) {
				t.Errorf("call as app after ended request: %+v, %v", lateApp, err)
			}
			if lateAct, err := readFrom(holon.WithSubject(lateCtx, "bob"), shared); err != nil || lateAct != (credentials{Subject: "bob", Authorization: "Bearer peer-secret"}) {
				t.Errorf("call for bob after ended request: %+v, %v", lateAct, err)
			}
		})
	}
	t.Run("shared session isolates concurrent callers", func(t *testing.T) {
		overlapBarrier = make(chan struct{})
		overlapArrived.Store(0)
		alice := token(`{"sub_id":{"iss":"issuer","sub":"alice"}}`)
		mallory := token(`{"sub_id":{"iss":"issuer","sub":"mallory"}}`)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		const traceparent, tracestate = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01", "vendor=1"
		var wg sync.WaitGroup
		for _, tok := range []string{alice, mallory} {
			wg.Go(func() {
				result, err := tryTool(ctx, platformOrigin+"/mcp", http.Header{"Txn-Token": {tok}, "Traceparent": {traceparent}, "Tracestate": {tracestate}, "X-Overlap": {"1"}}, "inspect")
				if err != nil || result.IsError {
					cancel() // The other call may be waiting for this one to arrive.
					data, _ := json.Marshal(result)
					t.Errorf("inspect: %s, %v", data, err)
					return
				}
				got, err := decode[inspection](result.StructuredContent)
				if err != nil {
					t.Errorf("unmarshal: %v", err)
					return
				}
				if got.Peer.Context != tok {
					t.Errorf("peer context leaked: got %q want %q", got.Peer.Context, tok)
				}
				if got.AppOnly.Trace != traceparent+tracestate {
					t.Errorf("peer call as app has trace %q", got.AppOnly.Trace)
				}
			})
		}
		wg.Wait()
	})
	t.Run("errors log under trace ID", func(t *testing.T) {
		var toolErr error
		hosted.Fn.Read("fail", "Fail.", func(context.Context, struct{}) (string, error) { return "", toolErr })
		logs := recordLogs(t)

		const trace = "0af7651916cd43dd8448eb211c80319c"
		traced := http.Header{"Traceparent": {"00-" + trace + "-b7ad6b7169203331-01"}}
		toolErr = errors.New("no such table")
		for _, good := range []string{traced.Get("Traceparent"), "01-" + trace + "-b7ad6b7169203331-01-extra"} {
			_, err := tryTool(t.Context(), platformOrigin+"/mcp", http.Header{"Traceparent": {good}}, "fail")
			got := logs.drain()
			rpcErr, ok := errors.AsType[*jsonrpc.Error](err)
			wantMsg := "fail failed. The app's logs have the cause, under " + trace + "."
			wantAttrs := map[string]string{"reference": trace, "cause": "no such table"}
			if !ok || rpcErr.Code != jsonrpc.CodeInternalError || rpcErr.Message != wantMsg ||
				len(got) != 1 || got[0].level != slog.LevelError || got[0].msg != "fail failed" || !maps.Equal(got[0].attrs, wantAttrs) {
				t.Errorf("trace %q: err=%v logs=%+v", good, err, got)
			}
		}
		for _, bad := range []string{"", "00-invalid", "ff-" + trace + "-b7ad6b7169203331-01", "00-" + trace + "-b7ad6b7169203331-01-extra"} {
			_, err := tryTool(t.Context(), platformOrigin+"/mcp", http.Header{"Traceparent": {bad}}, "fail")
			got := logs.drain()
			rpcErr, ok := errors.AsType[*jsonrpc.Error](err)
			if !ok || rpcErr.Code != jsonrpc.CodeInternalError || len(got) != 1 || got[0].level != slog.LevelError || got[0].msg != "fail failed" {
				t.Errorf("bad trace %q: err=%v logs=%+v", bad, err, got)
				continue
			}
			ref := got[0].attrs["reference"]
			wantMsg := "fail failed. The app's logs have the cause, under " + ref + "."
			if _, parseErr := uuid.Parse(ref); parseErr != nil || rpcErr.Message != wantMsg || got[0].attrs["cause"] != "no such table" {
				t.Errorf("bad trace %q: err=%v logs=%+v", bad, err, got)
			}
		}
		for _, tc := range []struct {
			err  error
			hdr  http.Header
			want map[string]string
		}{
			{&holon.ToolError{Message: "Sign in first."}, traced, map[string]string{"message": "Sign in first.", "trace_id": trace}},
			{&holon.ToolError{Message: "Sign in first."}, nil, map[string]string{"message": "Sign in first."}},
			{&holon.ToolError{Message: "Unavailable.", Cause: errors.New("db down")}, traced, map[string]string{"message": "Unavailable.", "trace_id": trace, "cause": "db down"}},
		} {
			toolErr = tc.err
			res, err := tryTool(t.Context(), platformOrigin+"/mcp", tc.hdr, "fail")
			got := logs.drain()
			if err != nil || !res.IsError || len(got) != 1 || got[0].level != slog.LevelWarn || got[0].msg != "fail refused" || !maps.Equal(got[0].attrs, tc.want) {
				t.Errorf("refusal %v: res=%+v err=%v logs=%+v", tc.err, res, err, got)
			}
		}
	})
	t.Run("expired context fails locally", func(t *testing.T) {
		hosted.Fn.Read("call", "Call another app.", func(ctx context.Context, _ struct{}) (credentials, error) {
			return readFrom(ctx, shared)
		})
		for _, exp := range []string{"1", "-1"} {
			res, err := tryTool(t.Context(), platformOrigin+"/mcp", http.Header{"Txn-Token": {token(`{"exp":` + exp + `,"sub_id":{"iss":"issuer","sub":"alice"}}`)}}, "call")
			if err != nil || !res.IsError || !strings.HasPrefix(text(res), "The caller's identity has expired") {
				t.Errorf("exp=%s: expected peer call to fail locally, got %+v, %v", exp, res, err)
			}
		}
	})
	t.Run("malformed", func(t *testing.T) {
		for name, header := range map[string]http.Header{
			"two tokens":                  {"Txn-Token": {token(person), token(person)}},
			"two callers":                 {"X-Holon-Caller": {reporter, reporter}},
			"caller with reserved app":    {"X-Holon-Caller": {"session/api"}},
			"padded payload":              {"Txn-Token": {"e30.e30=.signature"}},
			"payload that is not JSON":    {"Txn-Token": {token("person")}},
			"payload that is null":        {"Txn-Token": {token("null")}},
			"sub_id without issuer":       {"Txn-Token": {token(`{"sub_id":{"sub":"user"}}`)}},
			"sub_id without subject":      {"Txn-Token": {token(`{"sub_id":{"iss":"issuer"}}`)}},
			"actor that is not an object": {"Txn-Token": {token(strings.Replace(person, `{"sub":"agent"}`, `[{"sub":"agent"}]`, 1))}},
		} {
			if response, _ := fetch(t, http.MethodPost, platformOrigin+"/mcp", header); response.StatusCode != http.StatusBadRequest {
				t.Errorf("%s: got %d", name, response.StatusCode)
			}
		}
	})
}

func TestClusterHostOnLoopback(t *testing.T) {
	app := orders("")
	for platform, want := range map[bool]int{true: http.StatusOK, false: http.StatusForbidden} {
		server := httptest.NewServer(app.Handler(platform))
		defer server.Close()
		resp, body := postMCP(t, server.URL+"/mcp", "app-orders.holon-s-1.svc.cluster.local:3000", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		if resp.StatusCode != want {
			t.Errorf("platform=%t: got %d %s, want %d", platform, resp.StatusCode, body, want)
		}
	}
}

func TestPeerCalls(t *testing.T) {
	peer := startPeer(t)
	for _, tc := range []struct{ secret, want string }{{"", ""}, {"secret", "Bearer secret"}} {
		t.Setenv("PEER_MCP_TOKEN", tc.secret)
		s := open(t, "peer")
		for _, ctx := range []context.Context{t.Context(), holon.WithSubject(t.Context(), "")} {
			if got, err := readFrom(ctx, s); err != nil || got != (credentials{Authorization: tc.want}) {
				t.Errorf("call outside a request with token %q: %+v, %v", tc.secret, got, err)
			}
		}
	}
	if _, err := readFrom(t.Context(), open(t, "missing")); !errors.Is(err, holon.ErrNotBound) {
		t.Errorf("unbound dependency: %v", err)
	}
	var down atomic.Bool
	apps := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Holon-Subject") != "" {
			t.Errorf("asked where an app is as somebody: %v", r.Header)
		}
		switch {
		case down.Load():
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.Method+r.URL.Path == "GET/undeclared/mcp":
			http.Redirect(w, r, os.Getenv("PEER_MCP_URL"), http.StatusTemporaryRedirect)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer apps.Close()
	t.Setenv("HOLON_APPS_URL", apps.URL)
	t.Setenv("UNDECLARED_MCP_TOKEN", "secret")
	if _, err := readFrom(t.Context(), open(t, "missing")); !errors.Is(err, holon.ErrNotBound) {
		t.Errorf("an app that Holon does not know: %v", err)
	}
	undeclared, alice := open(t, "undeclared"), holon.WithSubject(t.Context(), "alice")
	down.Store(true)
	if _, err := readFrom(alice, undeclared); err == nil || errors.Is(err, holon.ErrNotBound) {
		t.Errorf("Holon cannot say where an app is: %v", err)
	}
	down.Store(false)
	if got, err := readFrom(alice, undeclared); err != nil || got != (credentials{Subject: "alice"}) {
		t.Errorf("an app that only Holon says the address of: %+v, %v", got, err)
	}
	session := open(t, "peer", holon.WithTransport(func(next http.RoundTripper) http.RoundTripper {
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
	if _, err := mcp.CallCustomMethod[*mcp.CallToolParamsRaw, *mcp.CallToolResult](t.Context(), session, "tools/call", &mcp.CallToolParamsRaw{Name: "read"}); err == nil || !strings.Contains(err.Error(), "cannot check") {
		t.Errorf("a call that cannot be checked: %v", err)
	}
	for name, ctx := range map[string]context.Context{
		"blank subject":           holon.WithSubject(t.Context(), "   "),
		"actor without a subject": holon.WithSubject(t.Context(), "", holon.WithActor("scheduler")),
	} {
		if got, err := readFrom(ctx, session); err == nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
	_, err := session.Discover(t.Context(), nil)
	if refused, ok := errors.AsType[*jsonrpc.Error](err); !ok || refused.Code != 1001 {
		t.Errorf("discovery the caller asks for: %v", err)
	}
	mcp.AddTool(peer, &mcp.Tool{Name: "ask"}, func(_ context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		if asks := req.ClientCapabilities().Elicitation; asks == nil || asks.Form == nil || asks.URL == nil {
			return nil, nil, errors.New("the client cannot be asked")
		}
		if req.Params.RequestState == "" {
			asks := &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"size": &mcp.ElicitParams{Message: "Size?"}}}
			if req.Params.InputResponses != nil {
				asks.RequestState = "s1"
			}
			return asks, nil, nil
		}
		return nil, map[string]any{"answered": len(req.Params.InputResponses)}, nil
	})
	eliciting := open(t, "peer", holon.WithElicitation(func(_ context.Context, _ *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"size": "M"}}, nil
	}), holon.WithTransport(func(next http.RoundTripper) http.RoundTripper {
		return roundTrip(func(r *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(r.Body)
			if err != nil || bytes.Contains(body, []byte(`"requestState":""`)) {
				t.Errorf("sent a state that the app never gave: %s, %v", body, err)
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			return next.RoundTrip(r)
		})
	}))
	if res, err := eliciting.CallTool(t.Context(), &mcp.CallToolParams{Name: "ask", Arguments: map[string]any{}}); err != nil || res.NeedsInput() {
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
	moving := open(t, "moved", holon.WithTransport(func(next http.RoundTripper) http.RoundTripper {
		return roundTrip(func(r *http.Request) (*http.Response, error) {
			response, err := next.RoundTrip(r)
			if err == nil {
				seen.Store(int32(response.StatusCode))
			}
			return response, err
		})
	}))
	if _, err := moving.ListTools(t.Context(), nil); err == nil || followed.Load() || seen.Load() != http.StatusTemporaryRedirect {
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
	for _, tc := range []struct{ sub, want string }{{"alice", "alice#1"}, {"bob", "bob#2"}} {
		if r, err := session.ReadResource(holon.WithSubject(t.Context(), holon.Subject(tc.sub)), &mcp.ReadResourceParams{URI: "secret://item"}); err != nil || r.Contents[0].Text != tc.want {
			t.Errorf("private read %s: %+v, %v", tc.sub, r, err)
		}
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
	if listed, err := session.ListTools(t.Context(), nil); err != nil || len(listed.Tools) == 0 {
		t.Errorf("peer's tools after a null entry: %+v, %v", listed, err)
	}
	_ = session.Subscribe(holon.WithSubject(t.Context(), "alice"), &mcp.SubscribeParams{URI: "secret://item"})
	time.Sleep(30 * time.Millisecond)
	if listenHits.Load() != 0 {
		t.Errorf("subscriptions/listen reached peer %d times", listenHits.Load())
	}
	if asked, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "ask", Arguments: map[string]any{}}); err != nil || !asked.NeedsInput() || asked.InputRequests["size"] == nil {
		t.Errorf("question without an elicitation handler: %+v, %v", asked, err)
	}

	mcp.AddTool(peer, &mcp.Tool{Name: "routed", InputSchema: map[string]any{
		"type": "object", "properties": map[string]any{"tenant": map[string]any{"type": "string", "x-mcp-header": "Tenant"}},
	}}, func(_ context.Context, r *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		return nil, map[string]any{"tenant": r.Extra.Header.Get("Mcp-Param-Tenant")}, nil
	})
	// A start is the first to call the tool, so it learns of the header from the server's refusal, as CallTool does.
	routed, task, err := holon.MCPTasks{Caller: session}.Start(t.Context(), &mcp.CallToolParams{Name: "routed", Arguments: map[string]any{"tenant": "acme"}})
	if err != nil || task != nil || !reflect.DeepEqual(routed.StructuredContent, map[string]any{"tenant": "acme"}) {
		t.Errorf("start with an argument sent as a header: %+v, %+v, %v", routed, task, err)
	}
	if routed, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "routed", Arguments: map[string]any{"tenant": "acme"}}); err != nil || !reflect.DeepEqual(routed.StructuredContent, map[string]any{"tenant": "acme"}) {
		t.Errorf("argument sent as a header: %+v, %v", routed, err)
	}
}

func TestSessionsNeedNoClosing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if _, err := holon.Connect(t.Context(), "shop"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCallsOutlastABadListing(t *testing.T) {
	var bad atomic.Bool
	session, app := caller(t, newShop().App, func(w http.ResponseWriter, _ *http.Request, _ message) bool {
		if bad.Load() {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "id: 1\ndata:\n\n")
		}
		return bad.Load()
	}), orders("")
	list := app.Fn.Read("list", "List the shop's orders.", func(ctx context.Context, _ struct{}) (struct{ Result []row }, error) {
		return call[struct{}, struct{ Result []row }]("list")(ctx, session, struct{}{})
	})
	client := holontest.New(t, app)
	for _, down := range []bool{true, false} {
		bad.Store(down)
		if _, err := holontest.Call(t.Context(), client, list, struct{}{}); (err != nil) != down {
			t.Errorf("bad listing %t: %v", down, err)
		}
	}
}

func TestEffectsFollowTheTransport(t *testing.T) {
	t.Setenv("SHOP_MCP_URL", "http://shop.test/mcp")
	app := orders("")
	var session *mcp.ClientSession
	reads := app.Fn.Read("reads", "Call the shop from a read.", func(ctx context.Context, _ struct{}) (struct{}, error) {
		_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "change"})
		return struct{}{}, err
	})
	client, reading, writing := holontest.New(t, app), orders(""), orders("")
	reading.Fn.Read("change", "Read the shop.", health)
	writing.Fn.Write("change", "Change the shop.", health)
	for _, shop := range []*holon.App{reading, writing} {
		session = inMemory(t, shop.Handler(true))
		if _, err := holontest.Call(t.Context(), client, reads, struct{}{}); (err != nil) != (shop == writing) {
			t.Errorf("call from a read, to a write %t: %v", shop == writing, err)
		}
	}
}

func TestPeerCallEndsWithItsRequest(t *testing.T) {
	started, ended := make(chan struct{}, 1), make(chan struct{}, 1)
	peer := orders("")
	peer.Fn.Read("wait", "Wait until the caller hangs up.", func(ctx context.Context, _ struct{}) (string, error) {
		started <- struct{}{}
		<-ctx.Done()
		ended <- struct{}{}
		return "", ctx.Err()
	})
	served := httptest.NewServer(peer.Handler(true))
	defer served.Close()
	t.Setenv("PEER_MCP_URL", served.URL+"/mcp")
	session := open(t, "peer")
	app := orders("")
	origin := httptest.NewServer(app.Handler(true))
	defer origin.Close()
	for name, acting := range map[string]func(context.Context) context.Context{
		"caller": func(ctx context.Context) context.Context { return ctx },
		"person": func(ctx context.Context) context.Context { return holon.WithSubject(ctx, "alice") },
		"app":    func(ctx context.Context) context.Context { return holon.WithSubject(ctx, "") },
	} {
		app.Fn.Read(name, "Wait for the peer.", func(ctx context.Context, _ struct{}) (string, error) {
			_, err := session.CallTool(acting(ctx), &mcp.CallToolParams{Name: "wait"})
			return "", err
		})
		t.Run(name, func(t *testing.T) {
			ctx, hangUp := context.WithCancel(t.Context())
			defer hangUp()
			go func() { _, _ = tryTool(ctx, origin.URL+"/mcp", nil, name) }()
			receive(t, started)
			hangUp()
			receive(t, ended)
		})
	}
}

func TestFrontend(t *testing.T) {
	t.Chdir(t.TempDir())
	origin := serveFrontend(t, "web")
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
	if response, _ := fetch(t, http.MethodHead, origin+"/", nil); response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != html {
		t.Errorf("HEAD: %d %v", response.StatusCode, response.Header)
	}

	bare, _ := serve(t.Context(), t, mcp.NewServer(&mcp.Implementation{Name: "app", Version: "1"}, nil))
	if response, _ := fetch(t, http.MethodGet, bare+"/", http.Header{"Accept": {"text/markdown"}}); response.StatusCode != http.StatusNotFound {
		t.Errorf("GET / without a frontend = %d", response.StatusCode)
	}
}

func TestFrontendWebSubdir(t *testing.T) {
	t.Chdir(t.TempDir())
	origin := serveFrontend(t, "dist")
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
	if resp, _ := fetch(t, http.MethodGet, serveFrontend(t, "linked")+"/", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("symlinked web dir escaped root: %d", resp.StatusCode)
	}
}

func TestFrontendFallback(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, ".", map[string]string{
		"web/index.html":                  "<main><h1>Home</h1></main>",
		"web/reports/index.html":          "<main><h1>Live</h1></main>",
		"web/reports/printful/index.html": "<main><h1>Printful</h1></main>",
		"web/handwritten/index.html":      "<main><h1>Generated</h1></main>",
		"web/handwritten/index.md":        "# Handwritten\n",
		"web/.private":                    "Hidden",
		"secret":                          "Outside",
	})
	type answer struct {
		status int
		target string
	}
	routes := map[string]answer{
		"/reports/printful/":    {http.StatusOK, "/reports/index.html"},
		"/reports/acme.com/":    {http.StatusOK, "/reports/index.html"},
		"/reports/handwritten/": {http.StatusOK, "/handwritten/"},
		"/guide/":               {http.StatusOK, "/handwritten/index.html"},
		"/nowhere":              {http.StatusFound, ""},
		"/reports/acme.com":     {http.StatusMovedPermanently, "/reports/acme.com/"},
		"/escape":               {http.StatusOK, "../secret"},
		"/hidden-target":        {http.StatusOK, "/.private"},
		"/missing-target":       {http.StatusOK, "/reports/missing.html"},
	}
	origin := serveFrontend(t, "web", holon.WithFallback(func(u url.URL) (int, string) {
		if strings.Contains(u.Path, "/.") {
			t.Errorf("fallback resolver was called for hidden path %q", u.Path)
		}
		if u.Path == "/old" {
			return http.StatusFound, "/reports/?domain=" + u.Query().Get("domain")
		}
		return routes[u.Path].status, routes[u.Path].target
	}))

	const html, md = "text/html; charset=utf-8", "text/markdown; charset=utf-8"
	for _, tc := range []struct {
		path, contentType, body string
		header                  http.Header
	}{
		{"/reports/printful/", html, "<main><h1>Printful</h1></main>", nil},
		{"/reports/acme.com/", html, "<main><h1>Live</h1></main>", nil},
		{"/reports/handwritten/", md, "# Handwritten\n", http.Header{"Accept": {"text/markdown"}}},
		{"/reports/handwritten/index.md", md, "# Handwritten\n", nil},
		{"/guide/index.md", md, "# Handwritten\n", nil},
	} {
		if resp, body := fetch(t, http.MethodGet, origin+tc.path, tc.header); resp.StatusCode != http.StatusOK ||
			resp.Header.Get("Content-Type") != tc.contentType || resp.Header.Get("X-Content-Type-Options") != "nosniff" || body != tc.body {
			t.Errorf("GET %s (%s): %d %v %q", tc.path, tc.header.Get("Accept"), resp.StatusCode, resp.Header, body)
		}
	}
	for _, tc := range []struct {
		path, location string
		status         int
	}{
		{"/reports/acme.com", "/reports/acme.com/", http.StatusMovedPermanently},
		{"/old?domain=acme.com", "/reports/?domain=acme.com", http.StatusFound},
	} {
		if resp, _ := fetch(t, http.MethodGet, origin+tc.path, nil); resp.StatusCode != tc.status || resp.Header.Get("Location") != tc.location {
			t.Errorf("GET %s: %d %q", tc.path, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	for _, path := range []string{
		"/reports/acme.com/trace.json", "/reports/acme.com.md", "/reports/acme.com/.md",
		"/reports/%2eenv", "/escape", "/hidden-target", "/missing-target", "/nowhere",
	} {
		if resp, _ := fetch(t, http.MethodGet, origin+path, nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: expected 404, got %d", path, resp.StatusCode)
		}
	}
	if resp, _ := fetch(t, http.MethodPost, origin+"/reports/acme.com/", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("POST /reports/acme.com/: expected 404, got %d", resp.StatusCode)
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
			if err := receive(t, done); err != nil {
				t.Error(err)
			}
		})
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
