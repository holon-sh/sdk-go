// Package holontest calls the functions of a [holon.App] in tests, over HTTP and with the headers the Holon platform
// sends, so a test sees a function's schema, validation, confirmation and errors as a caller does.
//
// [New] serves the app in memory, as the platform would, until the test ends. [Call] and [CallConfirmed] call one of
// its functions.
package holontest

import (
	"cmp"
	"context"
	"encoding"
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
	"github.com/holon-sh/sdk-go/ext/files"
	"github.com/holon-sh/sdk-go/internal/file"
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

// FromCaller makes calls as app in session, or as no app when both are empty. The session comes first, as it does in
// the X-Holon-Caller header that carries the two: FromCaller("production", "orders"). A pair the platform could not
// send, such as an app without a session, fails the call.
func FromCaller(session, app string) Option {
	return func(c *Client) { c.callerSession, c.callerApp = session, app }
}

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
			if r.Body != nil {
				r.Body.Close()
			}
			return nil, err
		}
		body := base64.RawURLEncoding.EncodeToString(payload)
		r.Header.Set(runtimecontract.ContextHeader, unsignedJWTHeader+"."+body+".test")
	}
	if c.callerSession != "" || c.callerApp != "" {
		r.Header.Set(runtimecontract.CallerHeader, runtimecontract.FormatCallerHeader(c.callerSession, c.callerApp))
	}
	return c.app.RoundTrip(r)
}

func (c *Client) connect(ctx context.Context, opts *mcp.ClientOptions) (*mcp.ClientSession, error) {
	opts.Capabilities = &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{Form: &mcp.FormElicitationCapabilities{}}}
	opts.Capabilities.AddExtension(file.Extension, map[string]any{})
	mc := mcp.NewClient(&mcp.Implementation{Name: "holon-testing", Version: "0.1.0"}, opts)
	return mc.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             "http://app.test/mcp",
		HTTPClient:           &http.Client{Transport: (*transport)(c)},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
		MaxEventSize:         -1,
	}, nil)
}

// RawSession connects an MCP ClientSession with automatic multi-round-trip disabled for low-level wire assertions.
func (c *Client) RawSession(ctx context.Context) (*mcp.ClientSession, error) {
	return c.connect(ctx, &mcp.ClientOptions{
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
	})
}

// Call invokes a typed Holon function and decodes its typed output. A tool error is returned as a *holon.ToolError. If
// the function asks its caller first, Call returns an error and the function does not run; use [CallConfirmed].
func Call[In, Out any](ctx context.Context, c *Client, tool holon.Func[In, Out], in In) (Out, error) {
	return callInternal[In, Out](ctx, c, tool.Name(), in, nil, nil)
}

// CallConfirmed invokes a confirmed Holon function, asserting that it prompts with expectedQuestion before accepting.
// It answers a question that wants text typed with typed.
func CallConfirmed[In, Out any](ctx context.Context, c *Client, tool holon.Func[In, Out], in In, expectedQuestion string, typed ...string) (Out, error) {
	return callInternal[In, Out](ctx, c, tool.Name(), in, &expectedQuestion, typed)
}

func callInternal[In, Out any](ctx context.Context, c *Client, name string, in In, expectedQuestion *string, typed []string) (Out, error) {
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
				content := map[string]any{}
				if len(typed) > 0 {
					content["confirmation"] = typed[0]
				}
				return &mcp.ElicitResult{Action: "accept", Content: content}, nil
			}
			return &mcp.ElicitResult{Action: "decline"}, nil
		},
	})
	if err != nil {
		return zero, err
	}
	defer cs.Close()

	arguments, err := file.Inline(ctx, in, func() (*mcp.ServerCapabilities, error) {
		return cs.InitializeResult().Capabilities, nil
	})
	if err != nil {
		return zero, err
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		return zero, err
	}
	if res.IsError {
		if expectedQuestion != nil && seenPrompt != "" && seenPrompt != *expectedQuestion {
			return zero, fmt.Errorf("%s asked %q, expected %q", name, seenPrompt, *expectedQuestion)
		}
		return zero, &holon.ToolError{Message: extractText(res), Data: res.StructuredContent}
	}
	if expectedQuestion != nil && seenPrompt == "" {
		return zero, fmt.Errorf("%s ran without asking expected confirmation %q", name, *expectedQuestion)
	}
	return decodeOutput[Out](res)
}

func decodeOutput[Out any](res *mcp.CallToolResult) (Out, error) {
	var out Out
	rt := reflect.TypeFor[Out]()
	switch rt {
	case reflect.TypeFor[holon.NoOutput]():
		return out, nil
	case reflect.TypeFor[string]():
		return any(extractText(res)).(Out), nil
	case reflect.TypeFor[files.File]():
		returned := files.Downloads(res)
		if len(returned) != 1 {
			return out, fmt.Errorf("the result holds %d files, not one", len(returned))
		}
		return any(returned[0]).(Out), nil
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		return out, err
	}
	if isObjectOutput(rt) {
		err = json.Unmarshal(raw, &out)
		return out, err
	}
	var wrapped struct {
		Result Out `json:"result"`
	}
	err = json.Unmarshal(raw, &wrapped)
	return wrapped.Result, err
}

func isObjectOutput(rt reflect.Type) bool {
	return (rt.Kind() == reflect.Struct || rt.Kind() == reflect.Map) &&
		!reflect.PointerTo(rt).Implements(reflect.TypeFor[encoding.TextMarshaler]())
}

func extractText(res *mcp.CallToolResult) string {
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			return tc.Text
		}
	}
	return ""
}
