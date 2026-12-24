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
	"strings"
	"testing"

	"github.com/holon-sh/protocol/runtimecontract"
	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/fn"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const unsignedJWTHeader = "eyJhbGciOiJub25lIn0" // {"alg":"none"}

// Option configures a test Client.
type Option func(*Client)

// As makes calls as subject, or anonymously when it is empty.
func As(subject string) Option {
	return WithPrincipal(holon.Principal{Subject: subject})
}

// WithPrincipal makes calls as principal, or anonymously when it has no Subject.
func WithPrincipal(principal holon.Principal) Option {
	return func(c *Client) { c.principal = principal }
}

// FromCaller configures the X-Holon-Caller session and app headers.
func FromCaller(session, app string) Option {
	return func(c *Client) { c.callerSession, c.callerApp = session, app }
}

// ToolCallError is returned when a tool completes with IsError=true.
type ToolCallError struct {
	Message string
	Data    any
}

func (e *ToolCallError) Error() string { return e.Message }

// Client calls an *holon.App over HTTP with the headers the Holon platform sends.
type Client struct {
	app           http.RoundTripper
	principal     holon.Principal
	callerSession string
	callerApp     string
}

// New serves app until the test ends and returns a client of it.
func New(t testing.TB, app *holon.App, opts ...Option) *Client {
	t.Helper()
	return (&Client{app: httptest.NewTestServer(t, app.Handler(true)).Client().Transport}).With(opts...)
}

// With returns a copy of the client with opts applied.
func (c *Client) With(opts ...Option) *Client {
	derived := *c
	for _, opt := range opts {
		opt(&derived)
	}
	return &derived
}

type transport Client

func (c *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if p := c.principal; p.Subject != "" {
		principal := map[string]any{
			"iss":       cmp.Or(p.Issuer, "https://issuer.test"),
			"sub":       p.Subject,
			"client_id": cmp.Or(p.ClientID, "holon-testing"),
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
	if c.callerSession != "" && c.callerApp != "" {
		r.Header.Set(runtimecontract.CallerHeader, c.callerSession+"/"+c.callerApp)
	}
	return c.app.RoundTrip(r)
}

func (c *Client) connect(ctx context.Context, opts *mcp.ClientOptions) (*mcp.ClientSession, error) {
	mc := mcp.NewClient(&mcp.Implementation{Name: "holon-testing", Version: "0.1.0"}, opts)
	return mc.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             "http://app.test/mcp",
		HTTPClient:           &http.Client{Transport: (*transport)(c)},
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
	case reflect.TypeFor[holon.NoOutput]():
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
	return ""
}
