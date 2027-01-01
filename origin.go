package holon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/holon-sh/protocol"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"go.opentelemetry.io/otel/propagation"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

const discoveryTimeout = 30 * time.Second

func noRedirects(*http.Request, []*http.Request) error {
	return errors.New("holon: redirects are not allowed")
}

// ClientCredentials authenticates an OAuth 2.0 client_credentials caller against a trusted issuer.
type ClientCredentials struct {
	Issuer       string   `json:"issuer"`
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret"`
	Scopes       []string `json:"scopes,omitempty"`
}

// WithOrigin connects to an app served by the Holon installation at origin, such as "https://holon.tools", instead of
// reading <NAME>_MCP_URL from the environment. It discovers the installation at /.well-known/holon and sends
// X-Holon-Installation-UID on every request. When Connect's name is empty, it connects to the installation's /mcp
// endpoint.
func WithOrigin(origin string) ConnectOption {
	return func(c *connecting) { c.origin, c.hasOrigin = origin, true }
}

// WithClientCredentials authenticates a connection opened with [WithOrigin] using OAuth 2.0 client_credentials against
// credentials.Issuer. It verifies the installation's protected resource metadata and authorization server metadata
// against credentials.Issuer and binds every token request to the discovered resource URL.
func WithClientCredentials(credentials ClientCredentials) ConnectOption {
	return func(c *connecting) {
		creds := credentials
		creds.Scopes = slices.Clone(credentials.Scopes)
		c.credentials = &creds
	}
}

// WithHTTPClient uses client's transport for discovery, token requests and MCP calls, and client's timeout for
// discovery and token requests. Redirects are still refused.
func WithHTTPClient(client *http.Client) ConnectOption {
	return func(c *connecting) {
		if client != nil {
			c.httpClient = client
		}
	}
}

func resolveOrigin(ctx context.Context, name string, opts *connecting) (string, http.RoundTripper, error) {
	origin, err := protocol.CanonicalOrigin(strings.TrimRight(opts.origin, "/"))
	if err != nil {
		return "", nil, fmt.Errorf("holon: invalid origin %q: %w", opts.origin, err)
	}
	mcpPath := protocol.MCPPath
	if name != "" {
		if !protocol.ValidAppName(name) {
			return "", nil, fmt.Errorf("holon: invalid app name %q", name)
		}
		mcpPath = protocol.AppPath(name)
	}
	base := originBaseTransport(opts.httpClient)
	timeout := discoveryTimeout
	if opts.httpClient != nil && opts.httpClient.Timeout > 0 {
		timeout = opts.httpClient.Timeout
	}
	discoveryClient := &http.Client{Transport: base, Timeout: timeout, CheckRedirect: noRedirects}
	var info struct {
		Installation protocol.InstallationReference `json:"installation"`
	}
	if err := getDiscoveryJSON(ctx, discoveryClient, origin+protocol.APIPathInfo, &info); err != nil {
		return "", nil, fmt.Errorf("holon: installation discovery failed: %w", err)
	}
	if err := info.Installation.Validate(); err != nil {
		return "", nil, fmt.Errorf("holon: invalid installation reference: %w", err)
	}
	if info.Installation.Origin != origin {
		return "", nil, fmt.Errorf("holon: installation origin %q does not match %q", info.Installation.Origin, origin)
	}
	transport := &originTransport{base: base, installationUID: info.Installation.UID, client: discoveryClient}
	if creds := opts.credentials; creds != nil {
		switch {
		case strings.TrimSpace(creds.Issuer) == "":
			return "", nil, errors.New("holon: ClientCredentials.Issuer is required")
		case strings.TrimSpace(creds.ClientID) == "":
			return "", nil, errors.New("holon: ClientCredentials.ClientID is required")
		case strings.TrimSpace(creds.ClientSecret) == "":
			return "", nil, errors.New("holon: ClientCredentials.ClientSecret is required")
		}
		resource := origin + mcpPath
		metadata, err := oauthex.GetProtectedResourceMetadata(ctx, origin+"/.well-known/oauth-protected-resource"+mcpPath, resource, discoveryClient)
		if err != nil {
			return "", nil, fmt.Errorf("holon: protected resource metadata discovery failed: %w", err)
		}
		if !slices.Contains(metadata.AuthorizationServers, creds.Issuer) {
			return "", nil, fmt.Errorf("holon: protected resource metadata does not trust issuer %q", creds.Issuer)
		}
		provider, err := discoverAuthServer(ctx, discoveryClient, creds.Issuer)
		if err != nil {
			return "", nil, fmt.Errorf("holon: authorization server discovery failed: %w", err)
		}
		if provider == nil || provider.TokenEndpoint == "" {
			return "", nil, fmt.Errorf("holon: authorization server %q returned no token endpoint", creds.Issuer)
		}
		if strings.HasPrefix(strings.ToLower(creds.Issuer), "https://") && !strings.HasPrefix(strings.ToLower(provider.TokenEndpoint), "https://") {
			return "", nil, fmt.Errorf("holon: authorization server %q returned non-https token endpoint %q", creds.Issuer, provider.TokenEndpoint)
		}
		authStyle := oauth2.AuthStyleInHeader
		if methods := provider.TokenEndpointAuthMethodsSupported; len(methods) > 0 && !slices.Contains(methods, "client_secret_basic") && slices.Contains(methods, "client_secret_post") {
			authStyle = oauth2.AuthStyleInParams
		}
		transport.config = &clientcredentials.Config{
			ClientID:       creds.ClientID,
			ClientSecret:   creds.ClientSecret,
			TokenURL:       provider.TokenEndpoint,
			Scopes:         creds.Scopes,
			EndpointParams: url.Values{"resource": {resource}},
			AuthStyle:      authStyle,
		}
	}
	return origin + mcpPath, transport, nil
}

type tokenFlight struct {
	done  chan struct{}
	token *oauth2.Token
	err   error
}

type originTransport struct {
	base            http.RoundTripper
	installationUID string
	config          *clientcredentials.Config
	client          *http.Client

	mu     sync.Mutex
	token  *oauth2.Token
	flight *tokenFlight
}

func (t *originTransport) getToken(ctx context.Context) (*oauth2.Token, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.token.Valid() {
		tok := t.token
		t.mu.Unlock()
		return tok, nil
	}
	flight := t.flight
	if flight == nil {
		flight = &tokenFlight{done: make(chan struct{})}
		t.flight = flight
		go t.fetch(flight)
	}
	t.mu.Unlock()

	select {
	case <-flight.done:
		return flight.token, flight.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *originTransport) fetch(flight *tokenFlight) {
	fetchCtx, cancel := context.WithTimeout(context.Background(), t.client.Timeout)
	defer cancel()
	tok, err := t.config.Token(context.WithValue(fetchCtx, oauth2.HTTPClient, t.client))
	t.mu.Lock()
	if err == nil {
		t.token = tok
	}
	flight.token, flight.err = tok, err
	t.flight = nil
	close(flight.done)
	t.mu.Unlock()
}

func (t *originTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx := r.Context()
	var token *oauth2.Token
	if t.config != nil {
		var err error
		if token, err = t.getToken(ctx); err != nil {
			return refuse(r, err)
		}
	}
	r = r.Clone(ctx)
	if r.Header.Get("Traceparent") == "" {
		propagation.TraceContext{}.Inject(ctx, propagation.HeaderCarrier(r.Header))
	}
	r.Header.Set(protocol.HeaderInstallationUID, t.installationUID)
	if token != nil {
		token.SetAuthHeader(r)
	}
	return t.base.RoundTrip(r)
}

func originBaseTransport(client *http.Client) http.RoundTripper {
	if client != nil && client.Transport != nil {
		return client.Transport
	}
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := tr.Clone()
		if cloned.HTTP2 == nil {
			cloned.HTTP2 = &http.HTTP2Config{SendPingTimeout: 10 * time.Second, PingTimeout: 5 * time.Second}
		}
		return cloned
	}
	return cmp.Or(http.DefaultTransport, http.RoundTripper(direct))
}

func getDiscoveryJSON(ctx context.Context, client *http.Client, endpoint string, output any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", protocol.MIMEApplicationJSON)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("GET %s returned HTTP %d", req.URL.Path, resp.StatusCode)
	}
	return json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 2<<20)).Decode(output)
}

func discoverAuthServer(ctx context.Context, client *http.Client, issuer string) (*oauthex.AuthServerMeta, error) {
	oidcURL := strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"
	meta, err := oauthex.GetAuthServerMeta(ctx, oidcURL, issuer, client)
	if err != nil || meta != nil {
		return meta, err
	}
	parsed, err := url.Parse(issuer)
	if err != nil {
		return nil, err
	}
	// RFC 8414 §3.1 inserts /.well-known/oauth-authorization-server before any issuer path.
	oauthURL := parsed.Scheme + "://" + parsed.Host + "/.well-known/oauth-authorization-server" + strings.TrimRight(parsed.EscapedPath(), "/")
	return oauthex.GetAuthServerMeta(ctx, oauthURL, issuer, client)
}
