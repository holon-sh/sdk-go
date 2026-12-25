package holon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const protocolVersion = "2026-07-28"

// direct carries calls to peers. It has the settings net/http gives [http.DefaultTransport], which another package may
// have replaced, but no proxy: environment proxy settings would send a peer's cluster-local address elsewhere.
var direct = &http.Transport{
	DialContext: (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          100,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
}

// ErrNotBound is the error [Connect] wraps when the environment names no endpoint for a dependency.
var ErrNotBound = errors.New("not bound")

// ConnectOption configures [Connect].
type ConnectOption func(*connecting)

type connecting struct {
	http   http.RoundTripper
	elicit func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error)
}

// WithTransport wraps the HTTP transport a session's requests go through. The wrapper sees each request before the
// caller's identity and the dependency's token are added to it.
func WithTransport(wrap func(http.RoundTripper) http.RoundTripper) ConnectOption {
	return func(c *connecting) { c.http = wrap(c.http) }
}

// WithElicitation answers with handler the questions a dependency's tools ask during a call, such as a confirmation.
// Without it the session does not offer elicitation, and a call to a tool that asks returns the question, in a result
// whose NeedsInput method reports true.
func WithElicitation(handler func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error)) ConnectOption {
	return func(c *connecting) { c.elicit = handler }
}

// Connect opens an MCP session with a dependency, the MCP server that the app's server.json requires as name. The
// endpoint comes from the environment variable <NAME>_MCP_URL, where NAME is name in upper case with "-" replaced by
// "_", and its bearer token, if any, from <NAME>_MCP_TOKEN. If the endpoint is unset the error wraps [ErrNotBound].
//
// The session can be shared across requests. Each call is made for the [Principal] of the request its ctx belongs to,
// or as this app alone if there is none, unless ctx comes from [ActAs] or [AsApp]. A call for a request's Principal
// fails once that request has ended, so work that outlives the request needs one of those. A call from a function
// declared through [Fn] to a tool that does more than the function declares returns an error, with the exceptions Fn
// lists. Resource subscriptions are not supported. The caller closes the session.
func Connect(ctx context.Context, name string, opts ...ConnectOption) (*mcp.ClientSession, error) {
	variable := protocol.DependencyEnvName(name)
	endpoint := os.Getenv(variable)
	if endpoint == "" {
		return nil, fmt.Errorf("dependency %q is %w: set %s", name, ErrNotBound, variable)
	}
	token := os.Getenv(strings.TrimSuffix(variable, "URL") + "TOKEN")
	options := connecting{http: peerTransport{token: token}}
	for _, opt := range opts {
		opt(&options)
	}
	httpClient := &http.Client{Transport: toolListObserver{next: options.http}, CheckRedirect: noRedirect}
	caps := &mcp.ClientCapabilities{}
	if options.elicit != nil {
		caps.Elicitation = &mcp.ElicitationCapabilities{
			Form: &mcp.FormElicitationCapabilities{},
			URL:  &mcp.URLElicitationCapabilities{},
		}
	}
	clientOpts := &mcp.ClientOptions{
		Capabilities:       caps,
		ElicitationHandler: options.elicit,
		MultiRoundTrip:     &mcp.MultiRoundTripOptions{Disabled: options.elicit == nil},
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "holon-go", Version: "0.1.0"}, clientOpts)
	client.AddSendingMiddleware((&peer{name: name, effects: map[string]effect{}}).middleware)
	return client.Connect(context.WithValue(ctx, connectingKey{}, true), &mcp.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: httpClient,
		MaxRetries: -1,
	}, nil)
}

type connectingKey struct{}

type peer struct {
	name    string
	mu      sync.Mutex
	effects map[string]effect // by tool name, guarded by mu
}

func (p *peer) effect(tool string) (does effect, listed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	does, listed = p.effects[tool]
	return does, listed
}

func (p *peer) remember(tools []*mcp.Tool, observed map[string]effect) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, tool := range tools {
		if tool == nil {
			continue
		}
		if does, ok := observed[tool.Name]; ok {
			p.effects[tool.Name] = does
		} else {
			p.effects[tool.Name] = effectOf(tool.Annotations)
		}
	}
}

// effectOf returns the effect a tool declares in its [ToolAnnotations], or effectRead when it has none.
//
// [ToolAnnotations]: https://modelcontextprotocol.io/specification/2026-07-28/schema#toolannotations
func effectOf(hints *mcp.ToolAnnotations) effect {
	switch {
	case hints == nil || hints.ReadOnlyHint:
		return effectRead
	case hints.DestructiveHint != nil && !*hints.DestructiveHint:
		return effectWrite
	default:
		return effectDestructive
	}
}

type rawToolAnnotations struct {
	ReadOnlyHint    *bool `json:"readOnlyHint"`
	DestructiveHint *bool `json:"destructiveHint"`
}

func effectOfRaw(hints *rawToolAnnotations) effect {
	switch {
	case hints == nil || hints.ReadOnlyHint == nil && hints.DestructiveHint == nil:
		return effectRead
	case hints.ReadOnlyHint != nil && *hints.ReadOnlyHint:
		return effectRead
	case hints.DestructiveHint != nil && !*hints.DestructiveHint:
		return effectWrite
	default:
		return effectDestructive
	}
}

type listingKey struct{}

type toolEffects struct {
	mu      sync.Mutex
	effects map[string]effect
}

func (e *toolEffects) recordJSON(raw []byte) {
	var msg struct {
		Result struct {
			Tools []*struct {
				Name        string              `json:"name"`
				Annotations *rawToolAnnotations `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil || len(msg.Result.Tools) == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, tool := range msg.Result.Tools {
		if tool != nil {
			e.effects[tool.Name] = effectOfRaw(tool.Annotations)
		}
	}
}

func (e *toolEffects) snapshot() map[string]effect {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return maps.Clone(e.effects)
}

type toolListObserver struct {
	next http.RoundTripper
}

func (o toolListObserver) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := o.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	listed, ok := r.Context().Value(listingKey{}).(*toolEffects)
	if !ok || resp.StatusCode != http.StatusOK {
		return resp, nil
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch mediaType {
	case "application/json":
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		listed.recordJSON(body)
		resp.Body = io.NopCloser(bytes.NewReader(body))
	case "text/event-stream":
		resp.Body = &sseEffectsReader{ReadCloser: resp.Body, dst: listed}
	}
	return resp, nil
}

type sseEffectsReader struct {
	io.ReadCloser
	dst   *toolEffects
	line  []byte
	data  []byte
	sawCR bool
}

func (r *sseEffectsReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.feed(p[:n])
	}
	if err != nil {
		r.flushLine()
		r.dispatch()
	}
	return n, err
}

func (r *sseEffectsReader) feed(chunk []byte) {
	for _, b := range chunk {
		if r.sawCR {
			r.sawCR = false
			if b == '\n' {
				continue
			}
		}
		switch b {
		case '\r':
			r.sawCR = true
			r.finishLine()
		case '\n':
			r.finishLine()
		default:
			r.line = append(r.line, b)
		}
	}
}

func (r *sseEffectsReader) flushLine() {
	if len(r.line) > 0 {
		r.finishLine()
	}
}

func (r *sseEffectsReader) finishLine() {
	line := r.line
	r.line = r.line[:0]
	if len(line) == 0 {
		r.dispatch()
		return
	}
	if after, ok := bytes.CutPrefix(line, []byte("data:")); ok {
		after = bytes.TrimPrefix(after, []byte(" "))
		if len(r.data) > 0 {
			r.data = append(r.data, '\n')
		}
		r.data = append(r.data, after...)
	}
}

func (r *sseEffectsReader) dispatch() {
	if len(r.data) == 0 {
		return
	}
	r.dst.recordJSON(r.data)
	r.data = r.data[:0]
}

func (p *peer) check(ctx context.Context, session *mcp.ClientSession, tool string) error {
	caller := runningIn(ctx)
	if does, listed := p.effect(tool); caller.effect == effectDestructive || listed && does <= caller.effect {
		return nil
	}
	for listed, err := range session.Tools(ctx, nil) {
		if failed, ok := errors.AsType[*jsonrpc.Error](err); ok && (failed.Code == 1001 || failed.Code == 1002) {
			break
		}
		if err != nil {
			return fmt.Errorf("%s's tools: %w", p.name, err)
		}
		if listed.Name == tool {
			break
		}
	}
	does, listed := p.effect(tool)
	if !listed || does <= caller.effect {
		return nil
	}
	declared, reason := "read", "may be destructive"
	if caller.effect == effectWrite {
		declared = "non-destructive"
	}
	if does == effectWrite {
		reason = "is not read-only"
	}
	return fmt.Errorf("%s is declared %s and called %s.%s, which %s", caller.name, declared, p.name, tool, reason)
}

func (p *peer) middleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
		switch method {
		// https://modelcontextprotocol.io/specification/2026-07-28/basic/versioning#protocol-version-negotiation
		case "server/discover":
			if ctx.Value(connectingKey{}) != nil {
				return &mcp.DiscoverResult{SupportedVersions: []string{protocolVersion}}, nil
			}
		case "tools/call":
			session, fromClient := request.GetSession().(*mcp.ClientSession)
			params, named := request.GetParams().(*mcp.CallToolParams)
			if !fromClient || !named {
				return nil, fmt.Errorf("holon: cannot check a tools/call from %T with %T", request.GetSession(), request.GetParams())
			}
			if err := p.check(ctx, session, params.Name); err != nil {
				return nil, err
			}
		case "subscriptions/listen":
			return nil, errors.New("holon: resource subscriptions are not supported on shared sessions")
		}
		var listed *toolEffects
		if method == "tools/list" {
			listed = &toolEffects{effects: map[string]effect{}}
			ctx = context.WithValue(ctx, listingKey{}, listed)
		}
		result, err := next(ctx, method, request)
		if err != nil {
			return nil, err
		}
		switch r := result.(type) {
		case *mcp.ListToolsResult:
			r.TTLMs = 0
			p.remember(r.Tools, listed.snapshot())
		case *mcp.ListPromptsResult:
			r.TTLMs = 0
		case *mcp.ListResourcesResult:
			r.TTLMs = 0
		case *mcp.ListResourceTemplatesResult:
			r.TTLMs = 0
		case *mcp.ReadResourceResult:
			r.TTLMs = 0
		}
		return result, nil
	}
}

func noRedirect(*http.Request, []*http.Request) error {
	return errors.New("MCP endpoint redirects are not allowed")
}

type acting struct {
	subject string
	actor   string
	asApp   bool
}

type actingKey struct{}

// ActAsOption configures [ActAs].
type ActAsOption func(*acting)

// ActAs returns a context in which calls to other apps are made for subject, a person's principal subject, the subject
// of [RFC 8693 §2.1].
//
// [RFC 8693 §2.1]: https://www.rfc-editor.org/rfc/rfc8693.html#section-2.1
func ActAs(ctx context.Context, subject string, opts ...ActAsOption) context.Context {
	a := &acting{subject: strings.TrimSpace(subject)}
	for _, opt := range opts {
		opt(a)
	}
	return context.WithValue(ctx, actingKey{}, a)
}

// WithActor names app, when it is not this app, as the one acting for the subject, the actor of [RFC 8693 §2.1].
// An empty app omits the actor header.
//
// [RFC 8693 §2.1]: https://www.rfc-editor.org/rfc/rfc8693.html#section-2.1
func WithActor(app string) ActAsOption {
	return func(a *acting) { a.actor = strings.TrimSpace(app) }
}

// AsApp returns a context in which calls to other apps are made as this app alone, carrying no person.
func AsApp(ctx context.Context) context.Context {
	return context.WithValue(ctx, actingKey{}, &acting{asApp: true})
}

type peerTransport struct {
	token string
}

func (t peerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx := r.Context()
	as, _ := ctx.Value(actingKey{}).(*acting)
	scope, _ := ctx.Value(scopeKey{}).(*requestScope)
	r = r.Clone(ctx)
	switch {
	case as != nil && as.asApp:
	case as != nil:
		if as.subject == "" {
			return refuse(r, "ActAs needs the subject of a person")
		}
		r.Header.Set(runtimecontract.SubjectHeader, as.subject)
		if as.actor != "" {
			r.Header.Set(runtimecontract.ActorHeader, as.actor)
		}
	case scope != nil && scope.token != "":
		if scope.ended.Load() {
			if scope.identity.Principal != nil {
				return refuse(r, "the request this call began in has ended; pass holon.ActAs or holon.AsApp")
			}
			break
		}
		if !scope.expiresAt.IsZero() && !time.Now().Before(scope.expiresAt) {
			return refuse(r, "the active request's caller context has expired; pass holon.ActAs or holon.AsApp")
		}
		r.Header.Set(runtimecontract.ContextHeader, scope.token)
	}
	if t.token != "" {
		r.Header.Set(protocol.HeaderAuthorization, protocol.BearerPrefix+t.token)
	}
	return direct.RoundTrip(r)
}

// refuse closes r's body, as [http.RoundTripper] requires, and returns reason as the call's error.
func refuse(r *http.Request, reason string) (*http.Response, error) {
	if r.Body != nil {
		r.Body.Close()
	}
	return nil, errors.New(reason)
}
