package holon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// appsURLEnv is where Holon answers for the apps that this app requires. Holon keeps their tasks and serves their
	// events there, at /<app>/mcp, and plain calls go to the app itself.
	appsURLEnv = "HOLON_APPS_URL"

	// peerMethod is never sent. It is how a session that Connect opened gives its peer.
	peerMethod = "sh.holon/peer"

	codeResourceExhausted = -32025

	firstRetry = time.Second
	lastRetry  = 30 * time.Second
)

type peerParams struct{ mcp.ParamsBase }

type peerResult struct {
	mcp.ResultBase

	peer *peer
}

func peerOf(ctx context.Context, caller ToolCaller) (*peer, *mcp.ClientSession, error) {
	if session, ok := caller.(*mcp.ClientSession); ok && session != nil {
		if result, err := mcp.CallCustomMethod[*peerParams, *peerResult](ctx, session, peerMethod, &peerParams{}); err == nil {
			return result.peer, session, nil
		}
	}
	return nil, nil, refusal("holon: tasks, watches and events need the session that holon.Connect opens")
}

// exchange is one request and the messages that answer it. The MCP client can't send these itself: it drops the ID of a
// task, and its subscriptions are the session's and not a caller's.
type exchange struct {
	mcp.Connection

	id jsonrpc.ID
}

// open sends a request to endpoint, which ends with ctx. name is what the method's Mcp-Name header holds, if it has one.
func (p *peer) open(ctx context.Context, endpoint, method, name string, params map[string]any) (*exchange, error) {
	capabilities := p.capabilities
	capabilities.Extensions = maps.Clone(capabilities.Extensions)
	capabilities.AddExtension(tasksExtension, map[string]any{})
	capabilities.AddExtension(eventsExtension, map[string]any{})
	meta := map[string]any{
		mcp.MetaKeyProtocolVersion:    protocolVersion,
		mcp.MetaKeyClientInfo:         p.client,
		mcp.MetaKeyClientCapabilities: &capabilities,
	}
	if given, ok := params["_meta"].(map[string]any); ok {
		maps.Copy(meta, given)
	}
	params = maps.Clone(params)
	params["_meta"] = meta
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	id, err := jsonrpc.MakeID(1.0)
	if err != nil {
		return nil, err
	}
	if endpoint != p.endpoint {
		ctx = context.WithValue(ctx, holonKey{}, true)
	}
	client := *p.http
	client.Transport = named{name, p.http.Transport}
	conn, err := (&mcp.StreamableClientTransport{
		Endpoint: endpoint, HTTPClient: &client, MaxRetries: -1, MaxEventSize: -1, DisableStandaloneSSE: true,
	}).Connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := conn.Write(ctx, &jsonrpc.Request{ID: id, Method: method, Params: raw}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("%s: %w", p.name, err)
	}
	return &exchange{conn, id}, nil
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
			if message.ID == e.id {
				return nil, message.Result, message.Error
			}
		}
	}
}

// request sends a request to Holon's endpoint for the app and returns its result.
func (p *peer) request(ctx context.Context, method, name string, params map[string]any) (json.RawMessage, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sent, err := p.open(ctx, p.holon, method, name, params)
	if err != nil {
		return nil, p.explain(method, err)
	}
	defer sent.Close()
	for {
		notice, result, err := sent.next(ctx)
		if err != nil {
			return nil, p.explain(method, fmt.Errorf("%s: %s: %w", p.name, method, err))
		}
		if notice == nil {
			return result, nil
		}
	}
}

// explain tells callers of this app why a task has no answer or did not start, if err is Holon's. It also says why an app
// that was asked itself, for want of Holon's endpoint, has no such method.
func (p *peer) explain(method string, err error) error {
	answer, ok := errors.AsType[*jsonrpc.Error](err)
	if !ok {
		return err
	}
	var data struct{ Reason, Limit string }
	_ = json.Unmarshal(answer.Data, &data)
	switch {
	case answer.Code == jsonrpc.CodeInternalError && data.Reason != "", answer.Code == jsonrpc.CodeInvalidParams && strings.HasPrefix(method, "tasks/"):
		return &ToolError{Message: p.name + ": " + answer.Message, Cause: ErrTaskEnded}
	case answer.Code == codeResourceExhausted && data.Limit == "tasks":
		return &ToolError{Message: p.name + ": " + answer.Message, Cause: ErrTaskLimit}
	case answer.Code == jsonrpc.CodeMethodNotFound && p.holon == p.endpoint:
		return fmt.Errorf("%w (Holon keeps an app's tasks and serves its events, and %s is not set)", err, appsURLEnv)
	}
	return err
}

// start sends a call that has to be answered with a task. It returns the task's ID, or else the result that the call
// ended with, such as the function's error.
func (p *peer) start(ctx context.Context, session *mcp.ClientSession, params *mcp.CallToolParams) (string, *mcp.CallToolResult, error) {
	params, err := p.outgoing(ctx, session, params)
	if err != nil {
		return "", nil, err
	}
	sent := map[string]any{"name": params.Name, "arguments": params.Arguments, "_meta": map[string]any{startKey: true}}
	for {
		raw, err := p.request(ctx, "tools/call", "", sent)
		if err != nil {
			return "", nil, err
		}
		var task struct {
			ResultType string `json:"resultType"`
			TaskID     string `json:"taskId"`
		}
		var result mcp.CallToolResult
		if err := json.Unmarshal(raw, &task); err != nil {
			return "", nil, fmt.Errorf("%s.%s: %w", p.name, params.Name, err)
		}
		if task.ResultType == "task" && task.TaskID != "" {
			return task.TaskID, nil, nil
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return "", nil, fmt.Errorf("%s.%s: %w", p.name, params.Name, err)
		}
		if !result.NeedsInput() || p.elicit == nil {
			return "", &result, nil
		}
		answers := mcp.InputResponseMap{}
		for id, asked := range result.InputRequests {
			question, ok := asked.(*mcp.ElicitParams)
			if !ok {
				return "", nil, fmt.Errorf("%s.%s asks for something other than an answer: %T", p.name, params.Name, asked)
			}
			if answers[id], err = p.elicit(ctx, &mcp.ElicitRequest{Session: session, Params: question}); err != nil {
				return "", nil, err
			}
		}
		sent["inputResponses"], sent["requestState"] = answers, result.RequestState
	}
}

// named adds the [Mcp-Name] header, which the MCP client sets only for methods of the core protocol.
//
// [Mcp-Name]: https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#streamable-http-routing-headers
type named struct {
	name string
	next http.RoundTripper
}

func (n named) RoundTrip(r *http.Request) (*http.Response, error) {
	if n.name != "" {
		r = r.Clone(r.Context())
		value := n.name
		if strings.HasPrefix(value, "=?base64?") || strings.TrimSpace(value) != value ||
			strings.ContainsFunc(value, func(c rune) bool { return c < 0x20 || c > 0x7e }) {
			value = "=?base64?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
		}
		r.Header.Set("Mcp-Name", value)
	}
	return n.next.RoundTrip(r)
}

// holonKey marks a request that goes to Holon and not to the app itself, whose token it leaves out.
type holonKey struct{}

type statusKey struct{}

// recording keeps the HTTP status of an answer for [final].
type recording struct{ next http.RoundTripper }

func (t recording) RoundTrip(r *http.Request) (*http.Response, error) {
	status, kept := r.Context().Value(statusKey{}).(*atomic.Int32)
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
	_, refused := errors.AsType[refusal](err)
	_, told := errors.AsType[*ToolError](err)
	_, ended := errors.AsType[terminated](err)
	if refused || told || ended || errors.Is(err, mcp.ErrConnectionClosed) {
		return true
	}
	status, _ := ctx.Value(statusKey{}).(*atomic.Int32)
	switch code := status.Load(); {
	case code == 0 || code >= 500 || code == http.StatusRequestTimeout || code == http.StatusTooManyRequests:
		return false
	case code >= 400:
		return true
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
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
