package holon

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// appsURLEnv is where Holon serves the events of the apps that this app requires, at /<app>/mcp. Everything else goes
	// to the app itself.
	appsURLEnv = "HOLON_APPS_URL"

	codeResourceExhausted = -32025

	firstRetry = time.Second
	lastRetry  = 30 * time.Second
)

var (
	oneID, _ = jsonrpc.MakeID(1.0)
	peers    sync.Map // *peer by weak.Pointer[mcp.ClientSession]
)

func peerOf(caller ToolCaller) (*peer, *mcp.ClientSession, error) {
	if session, ok := caller.(*mcp.ClientSession); ok && session != nil {
		if p, ok := peers.Load(weak.Make(session)); ok {
			return p.(*peer), session, nil
		}
	}
	return nil, nil, refusal{errors.New("holon: tasks, watches and events need the session that holon.Connect opens")}
}

type toolCallerFunc func(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error)

func (f toolCallerFunc) CallTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	return f(ctx, params)
}

// exchange is one request and the messages that answer it. The MCP client can't send these itself: it drops the ID of a
// task, and its subscriptions are the session's and not a caller's.
type exchange struct{ mcp.Connection }

// open sends a request to endpoint, which ends with ctx. name is what the method's Mcp-Name header holds, if it has one.
func (p *peer) open(ctx context.Context, endpoint, method, name string, params map[string]any) (*exchange, error) {
	meta := map[string]any{}
	given, _ := params["_meta"].(mcp.Meta)
	maps.Copy(meta, given)
	maps.Copy(meta, p.openMeta)
	params = maps.Clone(params)
	params["_meta"] = meta
	// "If the InputRequiredResult does not contain a requestState field, the client MUST NOT include one in the retry."
	// https://modelcontextprotocol.io/specification/2026-07-28/basic/patterns/mrtr
	if params["requestState"] == "" {
		delete(params, "requestState")
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, holonKey{}, endpoint != p.endpoint)
	ctx = context.WithValue(ctx, mcpNameKey{}, name)
	conn, err := (&mcp.StreamableClientTransport{
		Endpoint: endpoint, HTTPClient: p.http, MaxRetries: -1, MaxEventSize: -1, DisableStandaloneSSE: true,
	}).Connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := conn.Write(ctx, &jsonrpc.Request{ID: oneID, Method: method, Params: raw}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("%s: %w", p.name, err)
	}
	return &exchange{conn}, nil
}

// next returns the next notification, or else the result that ends the exchange.
func (e *exchange) next(ctx context.Context) (*jsonrpc.Request, json.RawMessage, error) {
	for {
		message, err := e.Read(ctx)
		if err != nil {
			return nil, nil, err
		}
		switch message := message.(type) {
		case *jsonrpc.Request:
			if !message.IsCall() {
				return message, nil, nil
			}
		case *jsonrpc.Response:
			if message.ID == oneID {
				return nil, message.Result, message.Error
			}
		}
	}
}

// request sends a request to the app and returns its result.
func (p *peer) request(ctx context.Context, method, name string, params map[string]any) (json.RawMessage, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sent, err := p.open(ctx, p.endpoint, method, name, params)
	if err != nil {
		return nil, err
	}
	defer sent.Close()
	for {
		notice, result, err := sent.next(ctx)
		if err != nil {
			return nil, fmt.Errorf("%s: %s: %w", p.name, method, err)
		}
		if notice == nil {
			return result, nil
		}
	}
}

// ask sends a request, and again with the answers for as long as the app asks questions that can be answered.
func (p *peer) ask(ctx context.Context, session *mcp.ClientSession, method string, sent map[string]any) (json.RawMessage, error) {
	for {
		raw, err := p.request(ctx, method, "", sent)
		if err != nil {
			return nil, err
		}
		var asked struct {
			ResultType    string
			InputRequests mcp.InputRequestMap
			RequestState  string
		}
		if err := json.Unmarshal(raw, &asked); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", p.name, method, err)
		}
		if asked.ResultType != "input_required" || p.elicit == nil {
			return raw, nil
		}
		answers, err := p.answers(ctx, session, method, asked.InputRequests)
		if err != nil {
			return nil, err
		}
		sent["inputResponses"], sent["requestState"] = answers, asked.RequestState
	}
}

// start sends a call that can be answered with a task. It returns the task, or else the result that the call ended
// with, such as the function's error.
func (p *peer) start(ctx context.Context, session *mcp.ClientSession, params *mcp.CallToolParams) (*DetailedTask, *mcp.CallToolResult, error) {
	args := params.Arguments
	if args == nil {
		args = map[string]any{}
	}
	sent := map[string]any{"name": params.Name, "arguments": args, "_meta": params.Meta}
	if params.InputResponses != nil {
		sent["inputResponses"], sent["requestState"] = params.InputResponses, params.RequestState
	}
	raw, err := p.ask(ctx, session, "tools/call", sent)
	if err != nil {
		return nil, nil, err
	}
	var task DetailedTask
	var result mcp.CallToolResult
	if err := cmp.Or(json.Unmarshal(raw, &task), json.Unmarshal(raw, &result)); err != nil {
		return nil, nil, fmt.Errorf("%s.%s: %w", p.name, params.Name, err)
	}
	if task.TaskID != "" {
		return &task, nil, nil
	}
	return nil, &result, nil
}

func (p *peer) answers(ctx context.Context, session *mcp.ClientSession, method string, asks mcp.InputRequestMap) (mcp.InputResponseMap, error) {
	answers := mcp.InputResponseMap{}
	for id, asked := range asks {
		question, ok := asked.(*mcp.ElicitParams)
		if !ok {
			return nil, fmt.Errorf("%s: %s asks for something other than an answer: %T", p.name, method, asked)
		}
		answer, err := p.elicit(ctx, &mcp.ElicitRequest{Session: session, Params: question})
		if err != nil {
			return nil, err
		}
		answers[id] = answer
	}
	return answers, nil
}

type (
	// holonKey carries whether a request goes to Holon and not to the app itself, whose token it then leaves out.
	holonKey struct{}
	// mcpNameKey carries the [Mcp-Name] header value for methods the MCP client does not name itself.
	//
	// [Mcp-Name]: https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#streamable-http-routing-headers
	mcpNameKey struct{}
	statusKey  struct{}
)

func nameIn(header http.Header) string {
	name := header.Get("Mcp-Name")
	if encoded, ok := strings.CutPrefix(name, "=?base64?"); ok {
		decoded, _ := base64.StdEncoding.DecodeString(strings.TrimSuffix(encoded, "?="))
		return string(decoded)
	}
	return name
}

// recording adds any [Mcp-Name] header and keeps the HTTP status of an answer for [final].
type recording struct{ next http.RoundTripper }

func (t recording) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx := r.Context()
	if name, _ := ctx.Value(mcpNameKey{}).(string); name != "" {
		r = r.Clone(ctx)
		if strings.HasPrefix(name, "=?base64?") || strings.TrimSpace(name) != name ||
			strings.ContainsFunc(name, func(c rune) bool { return c < 0x20 || c > 0x7e }) {
			name = "=?base64?" + base64.StdEncoding.EncodeToString([]byte(name)) + "?="
		}
		r.Header.Set("Mcp-Name", name)
	}
	status, kept := ctx.Value(statusKey{}).(*atomic.Int32)
	if kept {
		status.Store(0)
	}
	response, err := t.next.RoundTrip(r)
	if kept && err == nil {
		status.Store(int32(response.StatusCode))
	}
	return response, err
}

// withStatus returns a context for one attempt at a call, after which [final] can tell how it was answered.
func withStatus(ctx context.Context) context.Context {
	return context.WithValue(ctx, statusKey{}, new(atomic.Int32))
}

// final reports whether a call that ended with err, in a ctx from [withStatus], would end so again if it were repeated.
func final(ctx context.Context, err error) bool {
	if _, refused := errors.AsType[refusal](err); refused || errors.Is(err, mcp.ErrConnectionClosed) {
		return true
	}
	if status, ok := ctx.Value(statusKey{}).(*atomic.Int32); ok {
		switch code := status.Load(); {
		case code == 0 || code >= 500 || code == http.StatusRequestTimeout || code == http.StatusTooManyRequests:
			return false
		case code >= 400:
			return true
		}
	}
	answer, ok := errors.AsType[*jsonrpc.Error](err)
	return ok && answer.Code != jsonrpc.CodeInternalError && answer.Code != codeResourceExhausted
}

// backoff returns how long to wait after a number of earlier failures in a row.
func backoff(failures int) time.Duration {
	longest := min(lastRetry, firstRetry<<min(failures, 10))
	return longest/2 + rand.N(longest/2)
}

func sleep(ctx context.Context, wait time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return nil
	}
}
