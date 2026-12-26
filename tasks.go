package holon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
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

// How a task ends when its function's answer can't be had. A function's own error is returned as from a plain call.
var (
	// ErrTaskCancelled says that a caller cancelled the task and its function has stopped.
	ErrTaskCancelled = errors.New("the task was cancelled")
	// ErrTaskInterrupted says that something cut the run, such as a crash, a deploy or a restart of Holon. The function
	// may have done some or all of its work, and Holon does not run it again.
	ErrTaskInterrupted = errors.New("the task was interrupted")
	// ErrTaskTimedOut says that Holon cut the run at its longest time. It is an [ErrTaskInterrupted].
	ErrTaskTimedOut = fmt.Errorf("the task ran for too long: %w", ErrTaskInterrupted)
	// ErrTaskGone says that Holon has no such task for this caller: its ID is wrong or someone else's, or its result was
	// kept for as long as results are.
	ErrTaskGone = errors.New("there is no such task")
	// ErrTaskLimit says that too many tasks are running, so the function did not start, or that its result is larger than
	// Holon keeps.
	ErrTaskLimit = errors.New("the task is over a limit")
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

// Result waits for the function to end and returns its answer, or how the task ended without one, such as
// [ErrTaskInterrupted]. The end of ctx ends the wait and not the work.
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
	return out, state.ended(), err
}

// Cancel asks the function to stop, by ending its ctx. The task has ended only once the function has returned: with
// [ErrTaskCancelled], or with its result if it finished anyway.
func (t *Task[Out]) Cancel(ctx context.Context) error {
	p, _, err := peerOf(ctx, t.caller)
	if err != nil {
		return err
	}
	_, err = p.request(ctx, "tasks/cancel", t.id, map[string]any{"taskId": t.id})
	return unknownTask(err)
}

func (t *Task[Out]) poll(ctx context.Context) (out Out, state taskState, err error) {
	p, _, err := peerOf(ctx, t.caller)
	if err != nil {
		return out, state, err
	}
	raw, err := p.request(ctx, "tasks/get", t.id, map[string]any{"taskId": t.id})
	if err != nil {
		return out, state, unknownTask(err)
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
		err = ErrTaskCancelled
		if state.StatusMessage != "" {
			err = fmt.Errorf("%w: %s", err, state.StatusMessage)
		}
	case "failed":
		if state.Error == nil {
			return out, state, fmt.Errorf("%s: a failed task has no error", p.name)
		}
		err = taskError(state.Error)
	case "input_required":
		err = fmt.Errorf("%s: the task asks a question, which a started function cannot", p.name)
	}
	return out, state, err
}

// taskState is a [task] as tasks/get describes it.
//
// [task]: https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks
type taskState struct {
	Status         string              `json:"status"`
	StatusMessage  string              `json:"statusMessage"`
	PollIntervalMs int64               `json:"pollIntervalMs"`
	Result         *mcp.CallToolResult `json:"result"`
	Error          *jsonrpc.Error      `json:"error"`
}

func (s taskState) ended() bool { return s.Status != "" && s.Status != "working" }

// taskError gives the name that the package has for how a start or a task ended, if Holon says which it is.
func taskError(err error) error {
	answer, ok := errors.AsType[*jsonrpc.Error](err)
	if !ok {
		return err
	}
	var data struct {
		Reason string `json:"reason"`
		Limit  string `json:"limit"`
	}
	_ = json.Unmarshal(answer.Data, &data)
	switch {
	case answer.Code == codeResourceExhausted && data.Limit != "":
		return fmt.Errorf("%w: %w", ErrTaskLimit, err)
	case answer.Code == jsonrpc.CodeInvalidParams && data.Reason == notATask:
		return fmt.Errorf("%w: %w", ErrNotATask, err)
	case answer.Code == jsonrpc.CodeInternalError && data.Reason == "interrupted":
		return fmt.Errorf("%w: %w", ErrTaskInterrupted, err)
	case answer.Code == jsonrpc.CodeInternalError && data.Reason == "timed_out":
		return fmt.Errorf("%w: %w", ErrTaskTimedOut, err)
	}
	return err
}

// unknownTask names the error that the [tasks extension] gives a tasks/* method for an ID it has no task for.
//
// [tasks extension]: https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks
func unknownTask(err error) error {
	if answer, ok := errors.AsType[*jsonrpc.Error](err); ok && answer.Code == jsonrpc.CodeInvalidParams {
		return fmt.Errorf("%w: %w", ErrTaskGone, err)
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

// holonCalls handles what Holon says in the _meta of a call: that it is a task's, which tasks/cancel can then end. A
// call that has to become a task is refused, because an app keeps none.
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
		if id, _ := call.Meta[runKey].(string); id != "" {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			defer cancel()
			defer a.runs.add(id, cancel)()
		}
		return next(ctx, method, req)
	}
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
	if params == nil || params.TaskID == "" || !a.runs.cancel(params.TaskID) {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Task not found"}
	}
	return &cancelResult{ResultType: "complete"}, nil
}

type taskRuns struct {
	mu   sync.Mutex
	byID map[string][]*context.CancelFunc
}

func (r *taskRuns) add(id string, cancel context.CancelFunc) func() {
	entry := new(cancel)
	r.mu.Lock()
	if r.byID == nil {
		r.byID = map[string][]*context.CancelFunc{}
	}
	r.byID[id] = append(r.byID[id], entry)
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if rest := slices.DeleteFunc(r.byID[id], func(e *context.CancelFunc) bool { return e == entry }); len(rest) == 0 {
			delete(r.byID, id)
		} else {
			r.byID[id] = rest
		}
	}
}

func (r *taskRuns) cancel(id string) bool {
	r.mu.Lock()
	active := slices.Clone(r.byID[id])
	r.mu.Unlock()
	for _, stop := range active {
		(*stop)()
	}
	return len(active) > 0
}
