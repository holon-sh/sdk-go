package holontest

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/holon-sh/protocol/runtimecontract"
	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/fn"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultTestIssuer = "https://issuer.test"
	unsignedJWTHeader = "eyJhbGciOiJub25lIn0" // {"alg":"none"}
)

// Option configures a test Client.
type Option func(*Client)

// As configures the test client with a synthetic principal for subject.
func As(subject string) Option {
	return func(c *Client) {
		if subject == "" {
			c.principal = nil
			return
		}
		c.principal = &holon.Principal{
			Issuer:   defaultTestIssuer,
			Subject:  subject,
			ClientID: "holon-testing",
		}
	}
}

// WithPrincipal configures the test client with a full Principal identity.
func WithPrincipal(p holon.Principal) Option {
	return func(c *Client) {
		if p.Subject == "" && p.Issuer == "" {
			c.principal = nil
			return
		}
		cp := clonePrincipal(&p)
		cp.Issuer = cmp.Or(cp.Issuer, defaultTestIssuer)
		c.principal = cp
	}
}

// FromCaller configures the X-Holon-Caller session and app headers.
func FromCaller(session, app string) Option {
	return func(c *Client) {
		c.callerSession = session
		c.callerApp = app
	}
}

// ToolCallError is returned when a tool completes with IsError=true.
type ToolCallError struct {
	Message string
	Data    any
}

func (e *ToolCallError) Error() string { return e.Message }

// Client invokes an *holon.App over a real local HTTP server using platform headers.
type Client struct {
	endpoint      string
	baseTransport http.RoundTripper
	principal     *holon.Principal
	callerSession string
	callerApp     string
}

// New starts an httptest.Server backed by app.Handler(true) and registers teardown on t.Cleanup.
func New(t testing.TB, app *holon.App, opts ...Option) *Client {
	t.Helper()
	srv := httptest.NewServer(app.Handler(true))
	t.Cleanup(srv.Close)
	return (&Client{
		endpoint:      srv.URL + "/mcp",
		baseTransport: srv.Client().Transport,
	}).with(opts...)
}

// As returns a derived Client for subject while preserving the parent Client's Caller unless overridden by opts.
func (c *Client) As(subject string, opts ...Option) *Client {
	return c.with(append([]Option{As(subject)}, opts...)...)
}

// WithPrincipal returns a derived Client with principal p while preserving Caller unless overridden by opts.
func (c *Client) WithPrincipal(p holon.Principal, opts ...Option) *Client {
	return c.with(append([]Option{WithPrincipal(p)}, opts...)...)
}

// Anonymous returns a derived Client with no Principal while preserving Caller unless overridden by opts.
func (c *Client) Anonymous(opts ...Option) *Client {
	return c.with(append([]Option{As("")}, opts...)...)
}

// WithCaller returns a derived Client with an updated X-Holon-Caller session and app.
func (c *Client) WithCaller(session, app string) *Client {
	return c.with(FromCaller(session, app))
}

func (c *Client) with(opts ...Option) *Client {
	cp := *c
	cp.principal = clonePrincipal(c.principal)
	for _, opt := range opts {
		if opt != nil {
			opt(&cp)
		}
	}
	return &cp
}

func clonePrincipal(p *holon.Principal) *holon.Principal {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Scopes = slices.Clone(p.Scopes)
	if p.Claims != nil {
		cp.Claims = make(map[string]json.RawMessage, len(p.Claims))
		for k, v := range p.Claims {
			cp.Claims[k] = slices.Clone(v)
		}
	}
	cp.Actor = slices.Clone(p.Actor)
	return &cp
}

// Endpoint returns the test server's /mcp URL.
func (c *Client) Endpoint() string { return c.endpoint }

// HTTPClient returns an *http.Client that injects this Client's platform headers on every request.
func (c *Client) HTTPClient() *http.Client {
	return &http.Client{Transport: headerTransport{
		base:   cmp.Or(c.baseTransport, http.DefaultTransport),
		client: c,
	}}
}

type headerTransport struct {
	base   http.RoundTripper
	client *Client
}

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if p := t.client.principal; p != nil && p.Subject != "" {
		principal := map[string]any{
			"iss":       p.Issuer,
			"sub":       p.Subject,
			"client_id": p.ClientID,
			"scope":     strings.Join(p.Scopes, " "),
		}
		if len(p.Claims) > 0 {
			principal["claims"] = p.Claims
		}
		if len(p.Actor) > 0 {
			principal["act"] = p.Actor
		}
		payload, err := json.Marshal(map[string]any{"principal": principal})
		if err != nil {
			return nil, err
		}
		body := base64.RawURLEncoding.EncodeToString(payload)
		r.Header.Set(runtimecontract.ContextHeader, unsignedJWTHeader+"."+body+".test")
	}
	if t.client.callerSession != "" && t.client.callerApp != "" {
		r.Header.Set(runtimecontract.CallerHeader, t.client.callerSession+"/"+t.client.callerApp)
	}
	return t.base.RoundTrip(r)
}

func (c *Client) connect(ctx context.Context, opts *mcp.ClientOptions) (*mcp.ClientSession, error) {
	mc := mcp.NewClient(&mcp.Implementation{Name: "holon-testing", Version: "0.1.0"}, opts)
	return mc.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             c.endpoint,
		HTTPClient:           c.HTTPClient(),
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
}

// RawSession connects an MCP ClientSession with automatic multi-round-trip disabled for low-level wire assertions.
func (c *Client) RawSession(ctx context.Context) (*mcp.ClientSession, error) {
	return c.connect(ctx, &mcp.ClientOptions{
		Capabilities: &mcp.ClientCapabilities{
			Elicitation: &mcp.ElicitationCapabilities{Form: &mcp.FormElicitationCapabilities{}},
		},
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
	})
}

// Call invokes a typed Holon function and decodes its typed output.
func Call[In, Out any](ctx context.Context, c *Client, tool *fn.Func[In, Out], in In) (Out, error) {
	return callInternal[In, Out](ctx, c, tool.Name(), in, nil)
}

// Call0 invokes a zero-argument typed Holon function.
func Call0[Out any](ctx context.Context, c *Client, tool *fn.Func[holon.NoInput, Out]) (Out, error) {
	return Call(ctx, c, tool, holon.NoInput{})
}

// CallConfirmed invokes a confirmed Holon function, asserting that it prompts with expectedQuestion before accepting.
func CallConfirmed[In, Out any](ctx context.Context, c *Client, tool *fn.Func[In, Out], in In, expectedQuestion string) (Out, error) {
	return callInternal[In, Out](ctx, c, tool.Name(), in, &expectedQuestion)
}

// Call0Confirmed invokes a zero-argument confirmed Holon function, asserting expectedQuestion before accepting.
func Call0Confirmed[Out any](ctx context.Context, c *Client, tool *fn.Func[holon.NoInput, Out], expectedQuestion string) (Out, error) {
	return CallConfirmed(ctx, c, tool, holon.NoInput{}, expectedQuestion)
}

// CallRaw sends raw CallToolParams without automatic multi-round-trip retries.
func CallRaw(ctx context.Context, c *Client, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	cs, err := c.RawSession(ctx)
	if err != nil {
		return nil, err
	}
	defer cs.Close()
	return cs.CallTool(ctx, params)
}

func callInternal[In, Out any](ctx context.Context, c *Client, name string, in In, expectedQuestion *string) (Out, error) {
	var (
		zero       Out
		seenPrompt string
	)
	cs, err := c.connect(ctx, &mcp.ClientOptions{
		ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			seenPrompt = req.Params.Message
			if expectedQuestion == nil {
				return nil, fmt.Errorf("confirmation required: %s", seenPrompt)
			}
			if seenPrompt == *expectedQuestion {
				return &mcp.ElicitResult{Action: "accept", Content: map[string]any{}}, nil
			}
			return &mcp.ElicitResult{Action: "decline"}, nil
		},
	})
	if err != nil {
		return zero, err
	}
	defer cs.Close()

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: in})
	if err != nil {
		return zero, err
	}
	if res.IsError {
		if expectedQuestion != nil && seenPrompt != "" && seenPrompt != *expectedQuestion {
			return zero, fmt.Errorf("%s asked %q, expected %q", name, seenPrompt, *expectedQuestion)
		}
		return zero, &ToolCallError{Message: extractText(res), Data: res.StructuredContent}
	}
	if expectedQuestion != nil && seenPrompt == "" {
		return zero, fmt.Errorf("%s ran without asking expected confirmation %q", name, *expectedQuestion)
	}
	return decodeOutput[Out](res)
}

func decodeOutput[Out any](res *mcp.CallToolResult) (Out, error) {
	var zero Out
	switch reflect.TypeFor[Out]() {
	case reflect.TypeFor[holon.NoOutput](), reflect.TypeFor[struct{}]():
		return zero, nil
	case reflect.TypeFor[string]():
		return any(extractText(res)).(Out), nil
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		return zero, err
	}
	var out Out
	return out, json.Unmarshal(raw, &out)
}

func extractText(res *mcp.CallToolResult) string {
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			return tc.Text
		}
	}
	return "tool failed"
}
