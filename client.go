package holon

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
	"github.com/holon-sh/sdk-go/internal/file"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/propagation"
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

// ErrNotBound is the error a call wraps when neither the environment nor Holon names an endpoint for a dependency. That is
// so when the holon command starts an app only to read its functions, so an app must not exit on it.
var ErrNotBound error = refusal{errors.New("not bound")}

// ConnectOption configures [Connect].
type ConnectOption func(*connecting)

type connecting struct {
	http    http.RoundTripper
	elicit  func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error)
	effects *sync.Map
}

// WithTransport wraps the HTTP transport a session's requests go through. The wrapper sees each request before the
// caller's identity and the dependency's token are added to it.
func WithTransport(wrap func(http.RoundTripper) http.RoundTripper) ConnectOption {
	return func(c *connecting) { c.http, c.effects = wrap(c.http), new(sync.Map) }
}

// WithElicitation answers with handler the questions a dependency's tools ask during a call, such as a confirmation.
// Without it a call to a tool that asks returns the question, in a result whose NeedsInput method reports true.
func WithElicitation(handler func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error)) ConnectOption {
	return func(c *connecting) { c.elicit = handler }
}

type single struct {
	mcp.Request
	session *mcp.ClientSession
}

func (s single) GetSession() mcp.Session { return s.session }

// Connect opens an MCP session with a dependency, the MCP server that [AppConfig.Requires] has under name. The
// endpoint comes from the environment variable <NAME>_MCP_URL, where NAME is name in upper case with "-" replaced by
// "_", and its bearer token, if any, from <NAME>_MCP_TOKEN. If the endpoint is unset, name can be any other app of the
// session, and each call asks Holon where it is. If Holon knows no such app, or starts this app only to read its functions,
// each call returns an error that wraps [ErrNotBound].
// Holon serves the events of an app, so those are asked for at /<name>/mcp of HOLON_APPS_URL, or at the endpoint if that
// is unset.
//
// The session needs no closing. Each call is made for the [Principal] of the request its ctx belongs to, or as this app
// alone if there is none, unless ctx comes from [WithSubject]. A call for a request's Principal fails once that request
// has ended, so work that outlives the request needs WithSubject. A call from a function declared on the app to a tool
// that does more than the function declares returns an error. Resource subscriptions are not supported.
func Connect(ctx context.Context, name string, opts ...ConnectOption) (*mcp.ClientSession, error) {
	variable := protocol.DependencyEnvName(name)
	endpoint, transport := os.Getenv(variable), peerTransport{}
	if endpoint == "" {
		endpoint, transport.ask = "http://unbound.invalid/"+url.PathEscape(name), &name
	} else {
		transport.token = os.Getenv(strings.TrimSuffix(variable, "URL") + "TOKEN")
	}
	options := connecting{http: transport, effects: &effects}
	for _, opt := range opts {
		opt(&options)
	}
	httpClient := &http.Client{
		Transport: recording{options.http},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("MCP endpoint redirects are not allowed")
		},
	}
	clientOpts := &mcp.ClientOptions{
		// Declared without a handler too, because a tool may refuse to ask a client that does not declare it.
		Capabilities: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{
			Form: &mcp.FormElicitationCapabilities{},
			URL:  &mcp.URLElicitationCapabilities{},
		}},
		ElicitationHandler: options.elicit,
		MultiRoundTrip:     &mcp.MultiRoundTripOptions{Disabled: options.elicit == nil},
	}
	clientOpts.Capabilities.AddExtension(file.Extension, map[string]any{})
	implementation := &mcp.Implementation{Name: "holon-go", Version: "0.1.0"}
	client := mcp.NewClient(implementation, clientOpts)
	openCaps := *clientOpts.Capabilities
	openCaps.Extensions = maps.Clone(openCaps.Extensions)
	openCaps.AddExtension(tasksExtension, map[string]any{})
	openCaps.AddExtension(eventsExtension, map[string]any{})
	p := &peer{
		name: name, endpoint: endpoint, holon: endpoint, http: httpClient, elicit: options.elicit, effects: options.effects,
		client: client,
		openMeta: map[string]any{
			mcp.MetaKeyProtocolVersion:    protocolVersion,
			mcp.MetaKeyClientInfo:         implementation,
			mcp.MetaKeyClientCapabilities: &openCaps,
		},
	}
	if apps := os.Getenv(appsURLEnv); apps != "" {
		p.holon = strings.TrimSuffix(apps, "/") + "/" + name + protocol.MCPPath
	}
	client.AddSendingMiddleware(p.middleware)
	session, err := p.connect(ctx)
	if err != nil {
		return nil, err
	}
	session.Close()
	key := weak.Make(session)
	peers.Store(key, p)
	runtime.AddCleanup(session, func(k weak.Pointer[mcp.ClientSession]) { peers.Delete(k) }, key)
	return session, nil
}

type connectingKey struct{}

type peer struct {
	name     string
	endpoint string // the app itself
	holon    string // Holon's endpoint for the app, or endpoint itself if the environment names none
	http     *http.Client
	elicit   func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error)
	client   *mcp.Client
	openMeta map[string]any
	effects  *sync.Map // effect by endpoint and tool name
}

var effects sync.Map

func (p *peer) connect(ctx context.Context) (*mcp.ClientSession, error) {
	transport := &mcp.StreamableClientTransport{Endpoint: p.endpoint, HTTPClient: p.http, MaxRetries: -1, MaxEventSize: -1}
	return p.client.Connect(context.WithValue(ctx, connectingKey{}, true), transport, nil)
}

func (p *peer) effect(tool string) (does effect, listed bool) {
	known, listed := p.effects.Load([2]string{p.endpoint, tool})
	does, _ = known.(effect)
	return does, listed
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

func (p *peer) check(ctx context.Context, session *mcp.ClientSession, tool string) error {
	caller := runningIn(ctx)
	if caller.effect == effectDestructive {
		return nil
	}
	if does, listed := p.effect(tool); listed && does <= caller.effect {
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
	return refusal{fmt.Errorf("%s is declared %s and called %s.%s, which %s", caller.name, declared, p.name, tool, reason)}
}

// outgoing returns params as they are sent, once it has checked that the running function may call the tool.
func (p *peer) outgoing(ctx context.Context, session *mcp.ClientSession, params *mcp.CallToolParams) (*mcp.CallToolParams, error) {
	if err := p.check(ctx, session, params.Name); err != nil {
		return nil, err
	}
	var server *mcp.DiscoverResult
	arguments, err := file.Inline(ctx, params.Arguments, func() (_ *mcp.ServerCapabilities, err error) {
		if server, err = session.Discover(ctx, nil); err != nil {
			return nil, err
		}
		return server.Capabilities, nil
	})
	if err != nil {
		if server != nil {
			err = refusal{err}
		}
		return nil, err
	}
	sent := *params
	sent.Arguments = arguments
	return &sent, nil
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
			session := request.GetSession().(*mcp.ClientSession)
			params, ok := request.GetParams().(*mcp.CallToolParams)
			if !ok { // from [mcp.CallCustomMethod]
				return nil, fmt.Errorf("holon: cannot check a tools/call with %T", request.GetParams())
			}
			sent, err := p.outgoing(ctx, session, params)
			if err != nil {
				return nil, err
			}
			// Only this call leaves its task: one that an elicitation handler makes with ctx waits as usual.
			started, _ := ctx.Value(startedKey{}).(**DetailedTask)
			ctx := context.WithValue(ctx, startedKey{}, nil)
			task, result, err := p.start(ctx, session, sent)
			switch {
			case task == nil:
				return result, err
			case started != nil:
				*started = task
				return new(mcp.CallToolResult), nil
			}
			return p.finished(ctx, session, params.Name, task.TaskID)
		case "subscriptions/listen":
			return nil, errors.New("holon: resource subscriptions are not supported on shared sessions")
		}
		session, err := p.connect(ctx)
		if err != nil {
			return nil, err
		}
		defer session.Close()
		result, err := next(ctx, method, single{request, session})
		if err != nil {
			return nil, err
		}
		switch r := result.(type) {
		case *mcp.ListToolsResult:
			r.TTLMs = 0
			for _, tool := range r.Tools {
				if tool != nil {
					p.effects.Store([2]string{p.endpoint, tool.Name}, effectOf(tool.Annotations))
				}
			}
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

type acting struct {
	subject string
	actor   string
}

type actingKey struct{}

// SubjectOption configures [WithSubject].
type SubjectOption func(*acting)

// WithSubject returns a context in which calls to other apps are made for a person who need not be there, once they
// have allowed it. subject is the [Principal.Subject] that the app read from an earlier request of theirs, and the
// subject of [RFC 8693 §2.1]. Never take it from an input.
//
// If subject is "", the calls are made as this app alone, carrying no person. Use that for an answer that is the same
// for everyone, and to watch or subscribe in the background.
//
// [RFC 8693 §2.1]: https://www.rfc-editor.org/rfc/rfc8693.html#section-2.1
func WithSubject(ctx context.Context, subject Subject, opts ...SubjectOption) context.Context {
	a := &acting{subject: string(subject)}
	for _, opt := range opts {
		opt(a)
	}
	return context.WithValue(ctx, actingKey{}, a)
}

// WithActor names app, when it is not this app, as the one acting for the subject, the actor of [RFC 8693 §2.1]. That
// app lets this one act for it with [Requirement.MayAct].
// An empty app omits the actor header. A call with an actor and an empty subject fails.
//
// [RFC 8693 §2.1]: https://www.rfc-editor.org/rfc/rfc8693.html#section-2.1
func WithActor(app string) SubjectOption {
	return func(a *acting) { a.actor = strings.TrimSpace(app) }
}

type peerTransport struct {
	token string
	ask   *string
}

func locate(ctx context.Context, name string) (*url.URL, error) {
	unbound := fmt.Errorf("dependency %q is %w: set %s", name, ErrNotBound, protocol.DependencyEnvName(name))
	apps := os.Getenv(appsURLEnv)
	if apps == "" {
		return nil, unbound
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(apps, "/")+"/"+url.PathEscape(name)+protocol.MCPPath, nil)
	if err != nil {
		return nil, err
	}
	response, err := direct.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	response.Body.Close()
	switch {
	case response.StatusCode == http.StatusTemporaryRedirect:
		return response.Location()
	case response.StatusCode < http.StatusInternalServerError:
		return nil, unbound
	}
	return nil, fmt.Errorf("asking where app %q is: %s", name, response.Status)
}

func (t peerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx := r.Context()
	as, _ := ctx.Value(actingKey{}).(*acting)
	scope, _ := ctx.Value(scopeKey{}).(*requestScope)
	r = r.Clone(ctx)
	// A WithTransport wrapper may have set a trace (https://www.w3.org/TR/trace-context/) of its own.
	if r.Header.Get("Traceparent") == "" {
		propagation.TraceContext{}.Inject(ctx, propagation.HeaderCarrier(r.Header))
	}
	if t.ask != nil && ctx.Value(holonKey{}) != true {
		at, err := locate(ctx, *t.ask)
		if err != nil {
			return refuse(r, err)
		}
		r.URL, r.Host = at, at.Host
	}
	switch {
	case as != nil && as.subject == "":
		if as.actor != "" {
			return refuse(r, refusal{errors.New("an actor needs a subject; pass one to holon.WithSubject")})
		}
	case as != nil:
		subject := strings.TrimSpace(as.subject)
		if subject == "" {
			return refuse(r, refusal{errors.New("the subject passed to holon.WithSubject is blank")})
		}
		r.Header.Set(runtimecontract.SubjectHeader, subject)
		if as.actor != "" {
			r.Header.Set(runtimecontract.ActorHeader, as.actor)
		}
	case scope != nil && scope.token != "":
		if scope.ended.Load() {
			if scope.identity.principal != nil {
				return refuse(r, refusal{errors.New("the request this call began in has ended; pass holon.WithSubject")})
			}
			break
		}
		if !scope.expiresAt.IsZero() && !time.Now().Before(scope.expiresAt) {
			return refuse(r, &ToolError{
				Message: "The caller's identity has expired, so this can no longer call other apps for them. Work that takes longer calls them with holon.WithSubject.",
				Cause:   refusal{errors.New("the caller's context has expired")},
			})
		}
		r.Header.Set(txnTokenHeader, scope.token)
	}
	if t.token != "" && ctx.Value(holonKey{}) != true {
		r.Header.Set(protocol.HeaderAuthorization, protocol.BearerPrefix+t.token)
	}
	return direct.RoundTrip(r)
}

// refusal marks an error that repeating the call will not fix.
type refusal struct{ error }

func (r refusal) Unwrap() error { return r.error }

// refuse closes r's body, as [http.RoundTripper] requires, and returns reason as the call's error.
func refuse(r *http.Request, reason error) (*http.Response, error) {
	if r.Body != nil {
		r.Body.Close()
	}
	return nil, reason
}
