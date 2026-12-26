package holon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	tasksExtension = "io.modelcontextprotocol/tasks"
	// startKey is in a call that has to be answered with a task. Holon takes it out of the call it makes to the app.
	startKey = "sh.holon/task"
	// runKey holds the ID of the task that Holon makes a call for, which tasks/cancel names.
	runKey = "sh.holon/run"

	notATask = "not_a_task"

	taskPollInterval = time.Second
	// taskPollRetries is how many failures in a row the wait for a task outlasts, for 15 to 30 seconds.
	taskPollRetries = 5
)

// Why a task has no answer, or was not started. A function's own error is returned as from a plain call. All but
// ErrNotATask come in a [ToolError], so a function that returns one tells its own caller what happened.
var (
	// ErrTaskEnded says that the task has no answer and never will have one, so its ID can be forgotten: a caller
	// cancelled it, a crash or a deploy cut it, it ran for too long, its result is larger than Holon keeps, or Holon has
	// no such task for this caller. How much the function did is unknown, and Holon does not run it again.
	ErrTaskEnded = errors.New("the task has ended without an answer")
	// ErrTaskCancelled is the [ErrTaskEnded] of a task that a caller cancelled.
	ErrTaskCancelled = fmt.Errorf("%w: it was cancelled", ErrTaskEnded)
	// ErrTaskLimit says that too many tasks are running, so the function did not start.
	ErrTaskLimit = errors.New("too many tasks are running")
	// ErrNotATask says that the function is not declared [WithTask], or no longer is, so it did not start.
	ErrNotATask = errors.New("the function cannot be started as a task")
)

// ToolCaller calls a server's tools. The one that the clients of holon types generate need for tasks, watches and events is
// the session that [Connect] opens.
type ToolCaller interface {
	CallTool(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error)
}

// TaskFunc is another app's function that is declared [WithTask]. The Tasks client that holon types generate writes has
// one for each.
type TaskFunc[In, Out any] struct {
	caller ToolCaller
	call   func(context.Context, ToolCaller, In) (Out, error)
}

// NewTaskFunc returns the task function that call calls plainly. It is for the clients that holon types generate.
func NewTaskFunc[In, Out any](caller ToolCaller, call func(context.Context, ToolCaller, In) (Out, error)) TaskFunc[In, Out] {
	return TaskFunc[In, Out]{caller, call}
}

// Start starts the function and returns its task without waiting for the result. The work goes on when ctx ends. A
// function that asks its caller first asks as it does in a plain call, and starts with the answer.
//
// The task belongs to whoever ctx makes calls for, as for a plain call, and only they can use its ID. If Start fails
// without an answer, such as when the connection is lost, the function may still have started.
func (f TaskFunc[In, Out]) Start(ctx context.Context, in In) (*Task[Out], error) {
	p, session, err := peerOf(ctx, f.caller)
	if err != nil {
		return nil, err
	}
	params, err := paramsOf(ctx, f.call, in)
	if err != nil {
		return nil, err
	}
	id, result, err := p.start(ctx, session, params)
	if err != nil {
		return nil, err
	}
	if id == "" {
		if _, err := f.call(ctx, answered{result}, in); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%s.%s answered at once: %w", p.name, params.Name, ErrNotATask)
	}
	return f.Get(id), nil
}

// Get returns the task that [Task.ID] gave id. It asks nothing, so an ID that is not a task's shows in the first call.
func (f TaskFunc[In, Out]) Get(id string) *Task[Out] {
	return &Task[Out]{id: id, caller: f.caller, decode: func(ctx context.Context, result *mcp.CallToolResult) (Out, error) {
		return f.call(ctx, answered{result}, *new(In))
	}}
}

// Task is a started function of another app. Its ID can be saved, and [TaskFunc.Get] gives the task again later, in
// another request or process. Holon keeps the task and its result in memory for a time after it ends, and runs the
// function once at most: work that has to survive a crash belongs in a queue of the app that does it.
type Task[Out any] struct {
	id     string
	caller ToolCaller
	decode func(context.Context, *mcp.CallToolResult) (Out, error)
}

// ID returns the task's ID.
func (t *Task[Out]) ID() string { return t.id }

// Result waits for the function to end and returns its answer, or an [ErrTaskEnded] once there will be none. The end of
// ctx ends the wait and not the work.
func (t *Task[Out]) Result(ctx context.Context) (Out, error) {
	for failures := 0; ; {
		attempt := withStatus(ctx)
		out, state, err := t.poll(attempt)
		if state.ended() || err != nil && (ctx.Err() != nil || final(attempt, err) || failures == taskPollRetries) {
			return out, err
		}
		wait := taskPollInterval
		if state.PollIntervalMs > 0 {
			wait = time.Duration(state.PollIntervalMs) * time.Millisecond
		}
		if err != nil {
			wait = backoff(failures)
			failures++
		} else {
			failures = 0
		}
		if err := sleep(ctx, wait); err != nil {
			return out, err
		}
	}
}

// Poll asks once whether the function has ended. If done is true, the other results are those of [Task.Result]. If it is
// false, the function is still running, unless err says why that isn't known.
func (t *Task[Out]) Poll(ctx context.Context) (out Out, done bool, err error) {
	out, state, err := t.poll(ctx)
	return out, state.ended() || errors.Is(err, ErrTaskEnded), err
}

// Cancel asks the function to stop, by ending its ctx. The task has ended only once the function has returned: with
// [ErrTaskCancelled], or with its result if it finished anyway.
func (t *Task[Out]) Cancel(ctx context.Context) error {
	_, _, err := t.ask(ctx, "tasks/cancel")
	return err
}

// ask sends a tasks/* method for the task to its app. The [tasks extension] has one error for an ID that is no task's.
//
// [tasks extension]: https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks
func (t *Task[Out]) ask(ctx context.Context, method string) (*peer, json.RawMessage, error) {
	p, _, err := peerOf(ctx, t.caller)
	if err != nil {
		return nil, nil, err
	}
	if t.id == "" { // It is sent in a header too, which must not be empty.
		return nil, nil, p.told(ErrTaskEnded, "no task has an empty ID")
	}
	raw, err := p.request(ctx, method, t.id, map[string]any{"taskId": t.id})
	if answer, ok := errors.AsType[*jsonrpc.Error](err); ok && answer.Code == jsonrpc.CodeInvalidParams {
		return nil, nil, p.told(ErrTaskEnded, answer.Message)
	}
	return p, raw, err
}

func (t *Task[Out]) poll(ctx context.Context) (out Out, state taskState, err error) {
	p, raw, err := t.ask(ctx, "tasks/get")
	if err != nil {
		return out, state, err
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return out, taskState{}, fmt.Errorf("%s: tasks/get: %w", p.name, err)
	}
	switch state.Status {
	case "completed":
		if state.Result == nil {
			return out, state, fmt.Errorf("%s: a completed task has no result", p.name)
		}
		out, err = t.decode(ctx, state.Result)
	case "cancelled":
		err = p.told(ErrTaskCancelled, "the task was cancelled")
	case "failed":
		if state.Error == nil {
			return out, state, fmt.Errorf("%s: a failed task has no error", p.name)
		}
		err = state.Error
		if reason, _ := said(state.Error); state.Error.Code == jsonrpc.CodeInternalError && reason != "" {
			err = p.told(ErrTaskEnded, state.Error.Message)
		}
	}
	return out, state, err
}

// taskState is a [task] as tasks/get describes it.
//
// [task]: https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks
type taskState struct {
	Status         string              `json:"status"`
	PollIntervalMs int64               `json:"pollIntervalMs"`
	Result         *mcp.CallToolResult `json:"result"`
	Error          *jsonrpc.Error      `json:"error"`
}

func (s taskState) ended() bool {
	return s.Status == "completed" || s.Status == "failed" || s.Status == "cancelled"
}

// said returns what Holon adds to an error of its own: the reason a task ended or didn't start, or the limit it is over.
func said(answer *jsonrpc.Error) (reason, limit string) {
	var data struct {
		Reason string `json:"reason"`
		Limit  string `json:"limit"`
	}
	_ = json.Unmarshal(answer.Data, &data)
	return data.Reason, data.Limit
}

// told is what became of a task, in Holon's words, as an error that callers of this app may read.
func (p *peer) told(what error, message string) error {
	return &ToolError{Message: p.name + ": " + message, Cause: what}
}

// unstarted gives the name that the package has for why a task was not started, if Holon says so.
func (p *peer) unstarted(err error) error {
	answer, ok := errors.AsType[*jsonrpc.Error](err)
	if !ok {
		return err
	}
	switch reason, limit := said(answer); {
	case answer.Code == codeResourceExhausted && limit == "tasks":
		return p.told(ErrTaskLimit, answer.Message)
	case answer.Code == jsonrpc.CodeInvalidParams && reason == notATask:
		return fmt.Errorf("%w: %w", ErrNotATask, err)
	}
	return err
}

// answered is a [ToolCaller] that gives a result that is already there, for a generated client to decode.
type answered struct{ result *mcp.CallToolResult }

func (a answered) CallTool(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	return a.result, nil
}

var errRecorded = errors.New("holon: recorded")

type recorder struct{ params *mcp.CallToolParams }

func (r *recorder) CallTool(_ context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	r.params = params
	return nil, errRecorded
}

// paramsOf returns the tool and arguments that call sends for in, without calling the tool.
func paramsOf[In, Out any](ctx context.Context, call func(context.Context, ToolCaller, In) (Out, error), in In) (*mcp.CallToolParams, error) {
	var sent recorder
	if _, err := call(ctx, &sent, in); !errors.Is(err, errRecorded) {
		return nil, errors.Join(errors.New("holon: the client did not call its tool"), err)
	}
	return sent.params, nil
}

// holonCalls handles what Holon says in the _meta of a call: that it is a task's, which tasks/cancel can then end, or
// that it asks an event source where now is. A call that has to become a task is refused, because an app keeps none.
func (a *App) holonCalls(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		call, ok := req.GetParams().(*mcp.CallToolParamsRaw)
		if !ok || call == nil {
			return next(ctx, method, req)
		}
		if must, _ := call.Meta[startKey].(bool); must {
			return nil, &jsonrpc.Error{
				Code: jsonrpc.CodeInvalidParams, Message: call.Name + " cannot be started as a task here: only Holon keeps tasks",
				Data: json.RawMessage(`{"reason":"` + notATask + `"}`),
			}
		}
		if function, _ := a.functions.Load(call.Name); asksNow(call) && (function == nil || !function.(offered).now) {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: call.Name + " is not an event source"}
		}
		if id, _ := call.Meta[runKey].(string); id != "" {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			defer cancel()
			if scope, _ := ctx.Value(scopeKey{}).(*requestScope); scope != nil {
				go scope.keepCaller(ctx)
			}
			if _, taken := a.runs.LoadOrStore(id, cancel); !taken {
				defer a.runs.Delete(id)
			}
		}
		return next(ctx, method, req)
	}
}

// keepCaller keeps the identity of whoever a task runs for until ctx ends with the task. Holon signs one for a few minutes,
// and exchanges it for the next as long as the task runs ([RFC 8693 §2.1]).
//
// [RFC 8693 §2.1]: https://www.rfc-editor.org/rfc/rfc8693.html#section-2.1
func (s *requestScope) keepCaller(ctx context.Context) {
	apps := strings.TrimSuffix(os.Getenv(appsURLEnv), "/")
	for caller := s.caller.Load(); apps != "" && caller != nil && time.Now().Before(caller.expiresAt); caller = s.caller.Load() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(max(time.Second, time.Until(caller.expiresAt)/2)): // Halfway, which leaves time to ask again.
		}
		if next, err := caller.exchange(apps + "/auth/token"); err == nil {
			s.caller.Store(next)
		}
	}
}

func (c *callerToken) exchange(endpoint string) (*callerToken, error) {
	client := http.Client{Transport: direct, Timeout: 10 * time.Second}
	response, err := client.PostForm(endpoint, url.Values{
		"grant_type":         {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"subject_token":      {c.value},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:jwt"},
	})
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, errors.New(response.Status)
	}
	var issued struct {
		Token     string        `json:"access_token"`
		ExpiresIn time.Duration `json:"expires_in"`
	}
	err = json.NewDecoder(response.Body).Decode(&issued)
	return &callerToken{issued.Token, time.Now().Add(issued.ExpiresIn * time.Second)}, err
}

type cancelParams struct {
	mcp.ParamsBase

	TaskID string `json:"taskId"`
}

type cancelResult struct {
	mcp.ResultBase

	ResultType string `json:"resultType"`
}

// cancelRun answers [tasks/cancel], which Holon sends with the ID that the task's call holds. The function's ctx ends, and
// its call is still answered when it returns.
//
// [tasks/cancel]: https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks
func (a *App) cancelRun(_ context.Context, _ *mcp.ServerSession, params *cancelParams) (*cancelResult, error) {
	cancel, running := a.runs.Load(params.TaskID)
	if !running {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Task not found"}
	}
	cancel.(context.CancelFunc)()
	return &cancelResult{ResultType: "complete"}, nil
}
