package holon_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holon-sh/protocol"
	holon "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

type originFixture struct {
	server       *httptest.Server
	credentials  holon.ClientCredentials
	installation protocol.InstallationReference
	tokenCalls   atomic.Int32
	lastHeaders  atomic.Value // http.Header
}

type originFixtureOptions struct {
	mcpPath        string
	changeInfo     func(*protocol.InstallationReference)
	infoStatus     int
	changeResource func(*oauthex.ProtectedResourceMetadata)
	changeOIDC     func(*oauthex.AuthServerMeta)
	omitOIDC       bool
	serveRFC8414   bool
	tokenStatus    int
	tokenStarted   chan struct{}
	tokenRelease   <-chan struct{}
	expectPostAuth bool
	expectScope    string
	mcpRedirect    bool
	requireAuth    bool
}

func startOriginFixture(t *testing.T, opts originFixtureOptions) *originFixture {
	t.Helper()
	opts.mcpPath = cmp.Or(opts.mcpPath, "/mcp/cloud")
	f := &originFixture{}
	mux := http.NewServeMux()
	f.server = httptest.NewTLSServer(mux)
	t.Cleanup(f.server.Close)

	f.installation = protocol.InstallationReference{Origin: f.server.URL, UID: "immutable-installation"}
	if opts.changeInfo != nil {
		opts.changeInfo(&f.installation)
	}
	f.credentials = holon.ClientCredentials{
		Issuer:       f.server.URL + "/tenant",
		ClientID:     "worker",
		ClientSecret: "fixture-secret",
	}
	resource := &oauthex.ProtectedResourceMetadata{
		Resource:             f.installation.Origin + opts.mcpPath,
		AuthorizationServers: []string{f.credentials.Issuer},
	}
	if opts.changeResource != nil {
		opts.changeResource(resource)
	}
	discovery := &oauthex.AuthServerMeta{
		Issuer:        f.credentials.Issuer,
		TokenEndpoint: f.server.URL + "/oauth2/token",
	}
	if opts.changeOIDC != nil {
		opts.changeOIDC(discovery)
	}

	writeJSON := func(w http.ResponseWriter, r *http.Request, doc any) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("discovery %s received Authorization header", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(doc)
	}

	mux.HandleFunc(protocol.APIPathInfo, func(w http.ResponseWriter, r *http.Request) {
		switch opts.infoStatus {
		case http.StatusTemporaryRedirect:
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		case 0:
			writeJSON(w, r, map[string]any{"installation": f.installation})
		default:
			w.WriteHeader(opts.infoStatus)
		}
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource"+opts.mcpPath, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, r, resource)
	})
	if !opts.omitOIDC {
		mux.HandleFunc("/tenant/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, r, discovery)
		})
	}
	if opts.serveRFC8414 {
		mux.HandleFunc("/.well-known/oauth-authorization-server/tenant", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, r, discovery)
		})
	}
	mux.HandleFunc("/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		f.tokenCalls.Add(1)
		if opts.tokenStarted != nil {
			close(opts.tokenStarted)
		}
		if opts.tokenRelease != nil {
			select {
			case <-opts.tokenRelease:
			case <-r.Context().Done():
				return
			}
		}
		if opts.tokenStatus != 0 {
			w.WriteHeader(opts.tokenStatus)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("token form: %v", err)
		}
		if opts.expectPostAuth {
			if _, _, ok := r.BasicAuth(); ok || r.PostForm.Get("client_id") != f.credentials.ClientID || r.PostForm.Get("client_secret") != f.credentials.ClientSecret {
				t.Errorf("expected client_secret_post auth, got basic=%v id=%q", ok, r.PostForm.Get("client_id"))
			}
		} else if id, secret, ok := r.BasicAuth(); !ok || id != f.credentials.ClientID || secret != f.credentials.ClientSecret {
			t.Errorf("token basic auth: ok=%v id=%q secret=%q", ok, id, secret)
		}
		if got := r.PostForm.Get("resource"); got != f.installation.Origin+opts.mcpPath {
			t.Errorf("token resource = %q, want %q", got, f.installation.Origin+opts.mcpPath)
		}
		if got := r.PostForm.Get("scope"); got != opts.expectScope || (opts.expectScope == "" && r.PostForm.Has("scope")) {
			t.Errorf("token scope = %q, want %q", got, opts.expectScope)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"machine-access","token_type":"Bearer","expires_in":3600}`)
	})

	mcpServer := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	mcp.AddTool(mcpServer, &mcp.Tool{Name: "inspect"}, func(_ context.Context, r *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, protocol.InstallationReference, error) {
		f.lastHeaders.Store(r.Extra.Header.Clone())
		return nil, f.installation, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer }, &mcp.StreamableHTTPOptions{Stateless: true})
	mux.HandleFunc(opts.mcpPath, func(w http.ResponseWriter, r *http.Request) {
		if opts.mcpRedirect {
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
			return
		}
		if r.Header.Get(protocol.HeaderInstallationUID) != f.installation.UID {
			t.Errorf("installation UID = %q, want %q", r.Header.Get(protocol.HeaderInstallationUID), f.installation.UID)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if opts.requireAuth && r.Header.Get(protocol.HeaderAuthorization) != "Bearer machine-access" {
			t.Errorf("authorization = %q, want Bearer machine-access", r.Header.Get(protocol.HeaderAuthorization))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	})
	return f
}

func (f *originFixture) connect(ctx context.Context, app string, opts ...holon.ConnectOption) (*mcp.ClientSession, error) {
	base := []holon.ConnectOption{holon.WithOrigin(f.server.URL), holon.WithHTTPClient(f.server.Client())}
	return holon.Connect(ctx, app, append(base, opts...)...)
}

func callInspect(ctx context.Context, session *mcp.ClientSession) (*mcp.CallToolResult, error) {
	return session.CallTool(ctx, &mcp.CallToolParams{Name: "inspect", Arguments: map[string]any{}})
}

func TestConnectOriginWithClientCredentials(t *testing.T) {
	for name, tc := range map[string]struct {
		appName string
		opts    originFixtureOptions
		scopes  []string
		refuse  bool
	}{
		"authenticated app":           {appName: "cloud", opts: originFixtureOptions{requireAuth: true}},
		"authenticated root endpoint": {appName: "", opts: originFixtureOptions{mcpPath: "/mcp", requireAuth: true}},
		"rfc8414 fallback":            {appName: "cloud", opts: originFixtureOptions{omitOIDC: true, serveRFC8414: true, requireAuth: true}},
		"explicit scopes":             {appName: "cloud", opts: originFixtureOptions{expectScope: "cloud:provisioner", requireAuth: true}, scopes: []string{"cloud:provisioner"}},
		"client_secret_post": {
			appName: "cloud",
			opts: originFixtureOptions{
				changeOIDC:     func(d *oauthex.AuthServerMeta) { d.TokenEndpointAuthMethodsSupported = []string{"client_secret_post"} },
				expectPostAuth: true,
				requireAuth:    true,
			},
		},
		"info redirect refused":        {appName: "cloud", opts: originFixtureOptions{infoStatus: http.StatusTemporaryRedirect}, refuse: true},
		"info server error":            {appName: "cloud", opts: originFixtureOptions{infoStatus: http.StatusServiceUnavailable}, refuse: true},
		"invalid installation ref":     {appName: "cloud", opts: originFixtureOptions{changeInfo: func(r *protocol.InstallationReference) { r.UID = "" }}, refuse: true},
		"installation origin mismatch": {appName: "cloud", opts: originFixtureOptions{changeInfo: func(r *protocol.InstallationReference) { r.Origin = "https://untrusted.example" }}, refuse: true},
		"issuer binding mismatch": {appName: "cloud", opts: originFixtureOptions{changeResource: func(m *oauthex.ProtectedResourceMetadata) {
			m.AuthorizationServers = []string{"https://untrusted.example"}
		}}, refuse: true},
		"loopback http token endpoint": {appName: "cloud", opts: originFixtureOptions{changeOIDC: func(d *oauthex.AuthServerMeta) { d.TokenEndpoint = "http://127.0.0.1:8080/oauth2/token" }}, refuse: true},
		"missing token endpoint":       {appName: "cloud", opts: originFixtureOptions{changeOIDC: func(d *oauthex.AuthServerMeta) { d.TokenEndpoint = "" }}, refuse: true},
		"missing discovery":            {appName: "cloud", opts: originFixtureOptions{omitOIDC: true}, refuse: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := startOriginFixture(t, tc.opts)
			creds := f.credentials
			creds.Scopes = tc.scopes
			session, err := holon.Connect(t.Context(), tc.appName,
				holon.WithOrigin(f.server.URL+"/"),
				holon.WithClientCredentials(creds),
				holon.WithHTTPClient(f.server.Client()),
			)
			if (err != nil) != tc.refuse {
				t.Fatalf("Connect err=%v, want refuse=%v", err, tc.refuse)
			}
			if tc.refuse {
				if f.tokenCalls.Load() != 0 {
					t.Errorf("token endpoint called %d times after refused discovery", f.tokenCalls.Load())
				}
				return
			}
			for range 2 {
				res, err := callInspect(t.Context(), session)
				if err != nil || res.IsError {
					t.Fatalf("inspect failed: res=%+v err=%v", res, err)
				}
				if got, err := decode[protocol.InstallationReference](res.StructuredContent); err != nil || got != f.installation {
					t.Fatalf("inspect = %+v, %v; want %+v", got, err, f.installation)
				}
			}
			if f.tokenCalls.Load() != 1 {
				t.Errorf("token endpoint called %d times for 2 calls, want 1 (cached)", f.tokenCalls.Load())
			}
		})
	}
}

func TestConnectOriginWithoutCredentialsAndHeaderIsolation(t *testing.T) {
	t.Run("unauthenticated", func(t *testing.T) {
		f := startOriginFixture(t, originFixtureOptions{})
		session, err := f.connect(t.Context(), "cloud")
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if res, err := callInspect(t.Context(), session); err != nil || res.IsError {
			t.Fatalf("inspect: %+v, %v", res, err)
		}
		if got := f.lastHeaders.Load().(http.Header).Get(protocol.HeaderAuthorization); got != "" {
			t.Errorf("unexpected Authorization header %q", got)
		}
		if f.tokenCalls.Load() != 0 {
			t.Errorf("unexpected token call count %d", f.tokenCalls.Load())
		}
	})

	t.Run("canceled connect context and header isolation", func(t *testing.T) {
		f := startOriginFixture(t, originFixtureOptions{requireAuth: true})
		t.Setenv("HOLON_APPS_URL", "http://wrong.invalid")

		connectCtx, cancel := context.WithCancel(t.Context())
		var wrapped atomic.Int32
		session, err := holon.Connect(connectCtx, "cloud",
			holon.WithTransport(func(next http.RoundTripper) http.RoundTripper {
				return roundTrip(func(r *http.Request) (*http.Response, error) {
					wrapped.Add(1)
					return next.RoundTrip(r)
				})
			}),
			holon.WithOrigin(f.server.URL),
			holon.WithClientCredentials(f.credentials),
			holon.WithHTTPClient(f.server.Client()),
		)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		cancel()

		res, err := callInspect(holon.WithSubject(t.Context(), "alice", holon.WithActor("other")), session)
		if err != nil || res.IsError {
			t.Fatalf("inspect after connectCtx canceled: %+v, %v", res, err)
		}
		if wrapped.Load() == 0 {
			t.Error("WithTransport wrapper was not invoked when passed before WithOrigin")
		}
		hdrs := f.lastHeaders.Load().(http.Header)
		for _, forbidden := range []string{"Txn-Token", "X-Holon-Subject", "X-Holon-Actor"} {
			if got := hdrs.Get(forbidden); got != "" {
				t.Errorf("leaked intra-cluster header %s=%q to external origin", forbidden, got)
			}
		}
	})
}

func TestConnectOriginValidationAndRuntimeErrors(t *testing.T) {
	creds := holon.ClientCredentials{Issuer: "https://auth.example", ClientID: "id", ClientSecret: "secret"}
	for name, args := range map[string]struct {
		app  string
		opts []holon.ConnectOption
	}{
		"credentials without origin": {"cloud", []holon.ConnectOption{holon.WithClientCredentials(creds)}},
		"invalid origin":             {"cloud", []holon.ConnectOption{holon.WithOrigin("http://holon.tools")}},
		"invalid app name":           {"../bad", []holon.ConnectOption{holon.WithOrigin("https://holon.tools")}},
	} {
		if _, err := holon.Connect(t.Context(), args.app, args.opts...); err == nil {
			t.Errorf("expected error for %s", name)
		}
	}

	f := startOriginFixture(t, originFixtureOptions{})
	for field, bad := range map[string]holon.ClientCredentials{
		"issuer": {ClientID: "id", ClientSecret: "sec"},
		"id":     {Issuer: f.credentials.Issuer, ClientSecret: "sec"},
		"secret": {Issuer: f.credentials.Issuer, ClientID: "id"},
	} {
		if _, err := f.connect(t.Context(), "cloud", holon.WithClientCredentials(bad)); err == nil || !strings.Contains(err.Error(), "ClientCredentials") {
			t.Errorf("missing %s: got %v", field, err)
		}
	}

	for name, opts := range map[string]originFixtureOptions{
		"token endpoint 401":   {tokenStatus: http.StatusUnauthorized},
		"mcp redirect refused": {mcpRedirect: true, requireAuth: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := startOriginFixture(t, opts)
			session, err := f.connect(t.Context(), "cloud", holon.WithClientCredentials(f.credentials))
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			if _, err := callInspect(t.Context(), session); err == nil {
				t.Fatalf("expected error for %s", name)
			}
		})
	}
}

func TestConnectOriginTokenWaitHonorsCallerCancel(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	f := startOriginFixture(t, originFixtureOptions{requireAuth: true, tokenStarted: started, tokenRelease: release})
	session, err := f.connect(t.Context(), "cloud", holon.WithClientCredentials(f.credentials))
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}

	var wg sync.WaitGroup
	var siblingErr error
	wg.Go(func() { _, siblingErr = callInspect(t.Context(), session) })
	<-started

	shortCtx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := callInspect(shortCtx, session); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short deadline call err = %v, want context.DeadlineExceeded", err)
	}

	close(release)
	wg.Wait()
	if siblingErr != nil {
		t.Fatalf("sibling call sharing token flight failed: %v", siblingErr)
	}
	if f.tokenCalls.Load() != 1 {
		t.Fatalf("token endpoint called %d times, want 1 coalesced flight", f.tokenCalls.Load())
	}
}
