// Package holontest calls the functions and tasks of a [holon.App] in tests, over HTTP and with the headers the Holon
// platform sends, so a test sees a function's schema, validation, confirmation and errors as a caller does.
//
// [New] serves the app in memory, as the platform would, until the test ends. [Call] and [CallConfirmed] invoke a
// declared function or await a declared task, [Start] and [StartConfirmed] start a task without waiting, [Task]
// inspects a task by ID, [Client.Tasks] has MCP's own task calls, and [Client.URL] exposes the app on loopback so
// another app or any MCP client can connect to it.
//
// A test passes the declared function itself, so keep what [holon.Fn] returns. For an app with a function price_of and one
// remove, which asks its caller to type the item's name:
//
//	package main
//
//	import (
//		"errors"
//		"testing"
//
//		holon "github.com/holon-sh/sdk-go"
//		"github.com/holon-sh/sdk-go/holontest"
//	)
//
//	func TestRemove(t *testing.T) {
//		app := holon.NewApp(holon.AppConfig{Name: "com.example/shop", Version: "0.1.0", Description: "A shop"})
//		priceOf := app.Fn.Read("price_of", "Look up what an item costs.", findPrice)
//		remove := app.Fn.Write("remove", "Stop selling an item.", holon.Void(removeItem)).Confirm(confirmRemove)
//		ada := holontest.New(t, app, holontest.As("ada"))
//
//		tea := Item{Item: "tea"}
//		if _, err := holontest.CallConfirmed(t.Context(), ada, remove, tea, "Stop selling tea?", "tea"); err != nil {
//			t.Fatal(err)
//		}
//		_, err := holontest.Call(t.Context(), ada, priceOf, tea)
//		if refusal, ok := errors.AsType[*holon.ToolError](err); !ok || refusal.Message != "tea is not on sale." {
//			t.Errorf("price_of a removed item: %v", err)
//		}
//	}
package holontest

import (
	"cmp"
	"context"
	"encoding"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/files"
	"github.com/holon-sh/sdk-go/internal/file"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	unsignedJWTHeader = "eyJhbGciOiJub25lIn0" // {"alg":"none"}
	txnTokenHeader    = "Txn-Token"
)

// Option configures a test Client.
type Option func(*Client)

// As makes calls as subject, or anonymously when it is empty.
func As(subject holon.Subject) Option {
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
	return func(c *Client) { c.caller = holon.Caller{Session: session, App: app} }
}

// Client calls an *holon.App over HTTP with the headers the Holon platform sends.
type Client struct {
	t         testing.TB
	handler   http.Handler
	app       func() http.RoundTripper
	url       func() string
	principal holon.Principal
	caller    holon.Caller
}

// New serves app until the test ends and returns a client of it. It fails the test immediately if app has any
// accumulated configuration or declaration error.
func New(t testing.TB, app *holon.App, opts ...Option) *Client {
	t.Helper()
	if err := app.Err(); err != nil {
		t.Fatal(err)
	}
	h := app.Handler(true)
	return (&Client{
		t:       t,
		handler: h,
		app:     sync.OnceValue(func() http.RoundTripper { return httptest.NewTestServer(t, h).Client().Transport }),
	}).With(opts...)
}

// With returns a copy of the client with opts applied.
func (c *Client) With(opts ...Option) *Client {
	derived := *c
	for _, opt := range opts {
		opt(&derived)
	}
	derived.url = sync.OnceValue(func() string {
		s := httptest.NewTestServer(derived.t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if req, err := derived.inject(r); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			} else {
				derived.handler.ServeHTTP(w, req)
			}
		}))
		s.Start()
		return s.URL + protocol.MCPPath
	})
	return &derived
}

// URL returns the app's MCP endpoint on loopback, for any MCP client or another app. An app that requires this one as
// tasks calls it there once the test sets TASKS_MCP_URL:
//
//	peer := holontest.New(t, fake)
//	t.Setenv("TASKS_MCP_URL", peer.URL())
func (c *Client) URL() string { return c.url() }

func (c *Client) inject(r *http.Request) (*http.Request, error) {
	r = r.Clone(r.Context())
	if c.caller != (holon.Caller{}) {
		r.Header.Set(runtimecontract.CallerHeader, runtimecontract.FormatCallerHeader(c.caller.Session, c.caller.App))
	}
	if len(r.Header.Values(txnTokenHeader)) > 0 {
		return r, nil
	}
	p := c.principal
	if sub := strings.TrimSpace(r.Header.Get(runtimecontract.SubjectHeader)); sub != "" {
		p = holon.Principal{Issuer: p.Issuer, Subject: holon.Subject(sub), ClientID: p.ClientID}
		if actor := strings.TrimSpace(r.Header.Get(runtimecontract.ActorHeader)); actor != "" {
			p.Actor, _ = json.Marshal(struct {
				Sub string `json:"sub"`
			}{actor})
		}
	}
	if p.Subject == "" {
		return r, nil
	}
	type subID struct {
		Format string        `json:"format"`
		Issuer string        `json:"iss"`
		Sub    holon.Subject `json:"sub"`
	}
	type tctx struct {
		Claims map[string]json.RawMessage `json:"claims"`
	}
	claims := struct {
		SubID    subID           `json:"sub_id"`
		ClientID string          `json:"client_id"`
		Scope    string          `json:"scope"`
		Context  *tctx           `json:"tctx,omitempty"`
		Actor    json.RawMessage `json:"act,omitempty"`
	}{
		SubID:    subID{Format: "iss_sub", Issuer: cmp.Or(p.Issuer, "https://issuer.test"), Sub: p.Subject},
		ClientID: cmp.Or(p.ClientID, "holon-testing"),
		Scope:    strings.Join(p.Scopes, " "),
		Actor:    p.Actor,
	}
	if len(p.Claims) > 0 {
		claims.Context = &tctx{Claims: p.Claims}
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return nil, err
	}
	r.Header.Set(txnTokenHeader, unsignedJWTHeader+"."+base64.RawURLEncoding.EncodeToString(payload)+".test")
	return r, nil
}

type transport Client

func (c *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	req, err := (*Client)(c).inject(r)
	if err != nil {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, err
	}
	req.URL = &url.URL{Scheme: "http", Host: "app.test", Path: protocol.MCPPath}
	return c.app().RoundTrip(req)
}

// RawSession connects an MCP ClientSession with automatic multi-round-trip disabled for low-level wire assertions.
func (c *Client) RawSession(ctx context.Context) (*mcp.ClientSession, error) {
	capabilities := &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{Form: &mcp.FormElicitationCapabilities{}}}
	capabilities.AddExtension(file.Extension, map[string]any{})
	mc := mcp.NewClient(&mcp.Implementation{Name: "holon-testing", Version: "0.1.0"}, &mcp.ClientOptions{
		Capabilities:   capabilities,
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
	})
	return mc.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             "http://app.test" + protocol.MCPPath,
		HTTPClient:           &http.Client{Transport: (*transport)(c)},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
		MaxEventSize:         -1,
	}, nil)
}

// Call invokes a typed Holon function or awaits a typed Holon task, decoding its typed output. A tool error is returned
// as a *holon.ToolError. If the function asks its caller first, Call returns an error and the function does not run;
// use [CallConfirmed]. A task whose Result returns another type than its job takes [Start], and [Task] with that type.
func Call[In, Out any](ctx context.Context, c *Client, tool holon.Callable[In, Out], in In) (Out, error) {
	_, out, err := run(ctx, c, tool, in, nil, nil, true)
	return out, err
}

// CallConfirmed invokes a confirmed Holon function or task, asserting that it prompts with expectedQuestion before
// accepting. It answers a question that wants text typed with typed.
func CallConfirmed[In, Out any](ctx context.Context, c *Client, tool holon.Callable[In, Out], in In, expectedQuestion string, typed ...string) (Out, error) {
	_, out, err := run(ctx, c, tool, in, &expectedQuestion, typed, true)
	return out, err
}

// Start starts a typed Holon task and returns its handle without waiting for completion.
func Start[In, Out any](ctx context.Context, c *Client, tool holon.Callable[In, Out], in In) (*holon.Task[Out], error) {
	task, _, err := run(ctx, c, tool, in, nil, nil, false)
	return task, err
}

// StartConfirmed starts a confirmed Holon task, asserting expectedQuestion before accepting, and returns its handle.
func StartConfirmed[In, Out any](ctx context.Context, c *Client, tool holon.Callable[In, Out], in In, expectedQuestion string, typed ...string) (*holon.Task[Out], error) {
	task, _, err := run(ctx, c, tool, in, &expectedQuestion, typed, false)
	return task, err
}

// Task returns the task handle for id as c sees it. Out is the type of its completed value.
func Task[Out any](c *Client, id string) *holon.Task[Out] {
	c.t.Helper()
	return holon.Remote[Out]{Caller: c.peer(nil), Decode: decodeResult[Out]}.Task(id)
}

// Tasks returns MCP's own task calls as c makes them, with which a test answers what a task asks.
func (c *Client) Tasks() holon.MCPTasks {
	c.t.Helper()
	return holon.MCPTasks{Caller: c.peer(nil)}
}

// peer connects as another app does, which supports tasks.
func (c *Client) peer(elicit func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error)) *mcp.ClientSession {
	c.t.Helper()
	session, err := holon.Connect(c.t.Context(), "app", holon.WithElicitation(elicit), holon.WithTransport(func(http.RoundTripper) http.RoundTripper { return (*transport)(c) }))
	if err != nil {
		c.t.Fatal(err)
	}
	return session
}

func run[In, Out any](ctx context.Context, c *Client, tool holon.Callable[In, Out], in In, expectedQuestion *string, typed []string, wait bool) (task *holon.Task[Out], out Out, err error) {
	asked := false
	session := c.peer(func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		asked = true
		switch {
		case expectedQuestion == nil:
			return nil, fmt.Errorf("confirmation required: %s", req.Params.Message)
		case req.Params.Message != *expectedQuestion:
			return nil, fmt.Errorf("%s asked %q, expected %q", tool.Name(), req.Params.Message, *expectedQuestion)
		}
		content := map[string]any{}
		if len(typed) > 0 {
			content["confirmation"] = typed[0]
		}
		return &mcp.ElicitResult{Action: "accept", Content: content}, nil
	})
	task, err = holon.Remote[Out]{Caller: session, Name: tool.Name(), Decode: decodeResult[Out]}.Start(ctx, in)
	if err == nil && wait {
		out, err = task.Result(ctx)
	}
	if err == nil && expectedQuestion != nil && !asked {
		return nil, out, fmt.Errorf("%s ran without asking expected confirmation %q", tool.Name(), *expectedQuestion)
	}
	return task, out, err
}

func decodeResult[Out any](res *mcp.CallToolResult) (out Out, err error) {
	if res.IsError {
		return out, &holon.ToolError{Message: extractText(res), Data: res.StructuredContent}
	}
	for _, asked := range res.InputRequests {
		return out, fmt.Errorf("the task waits for an answer: %+v", asked)
	}
	rt := reflect.TypeFor[Out]()
	switch rt {
	case reflect.TypeFor[struct{}]():
		return out, nil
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
	read := func(into any) error {
		return jsonv2.Unmarshal(raw, into, json.DefaultOptionsV1(), jsonv2.RejectUnknownMembers(true))
	}
	if (rt.Kind() == reflect.Struct || rt.Kind() == reflect.Map) &&
		!reflect.PointerTo(rt).Implements(reflect.TypeFor[encoding.TextMarshaler]()) {
		err = read(&out)
		return out, err
	}
	var wrapped struct {
		Result Out `json:"result"`
	}
	if err = read(&wrapped); err != nil && rt.Kind() == reflect.Pointer {
		err = read(&out)
		return out, err
	}
	return wrapped.Result, err
}

func extractText(res *mcp.CallToolResult) string {
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			return tc.Text
		}
	}
	return ""
}
