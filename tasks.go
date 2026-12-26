package holon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	tasksExtension = "io.modelcontextprotocol/tasks"
	noTask         = "Task not found"
	// taskPollRetries is how many failures in a row the wait for a task outlasts, for one to three minutes.
	taskPollRetries = 10
)

// ErrTaskCancelled says that the task was cancelled.
var ErrTaskCancelled = errors.New("the task was cancelled")

// TaskStatus is one of [TaskWorking], [TaskCompleted], [TaskFailed] and [TaskCancelled].
type TaskStatus string

const (
	TaskWorking   TaskStatus = "working"
	TaskCompleted TaskStatus = "completed"
	TaskFailed    TaskStatus = "failed"
	TaskCancelled TaskStatus = "cancelled"
)

// TaskState is where a task is, as the get function of [WithTask] reports from the app's own store.
type TaskState[Out any] struct {
	Status  TaskStatus
	Message string // how far a working task is, or why a task failed
	Value   Out    // what callers get of a completed task
}

// WithTask says that a function starts work and returns the work's id, a string that nobody can guess. The app does the
// work and keeps its state itself, and callers see it as an MCP [task]. get returns the state, or nil if whoever
// ctx is a call for has no such task, and cancel stops the work. cancel can be nil. What callers get of the function is
// the Value of the completed task.
//
// [task]: https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks
func WithTask[Out any](get func(ctx context.Context, id string) (*TaskState[Out], error), cancel func(ctx WriteContext, id string) error) FnOption {
	return fnOption(func(c *config) {
		c.task = &taskFuncs{outputOf[Out], func(ctx context.Context, id string) (*TaskState[any], error) {
			state, err := get(ctx, id)
			if state == nil || err != nil {
				return nil, err
			}
			return &TaskState[any]{state.Status, state.Message, state.Value}, nil
		}, writes(func(ctx WriteContext, id string) (NoOutput, error) {
			if cancel == nil {
				return NoOutput{}, nil
			}
			return NoOutput{}, cancel(ctx, id)
		})}
	})
}

// taskFuncs is what [WithTask] says of a function.
type taskFuncs struct {
	output func(name string, cfg config) (output, error)
	get    func(context.Context, string) (*TaskState[any], error)
	cancel func(context.Context, string) (NoOutput, error)
}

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

// Start calls the function and returns its task without waiting for the result, as a plain call does. The work goes on
// when ctx ends. If Start fails without an answer, such as when the connection is lost, the work may still have started.
func (f TaskFunc[In, Out]) Start(ctx context.Context, in In) (*Task[Out], error) {
	p, session, err := peerOf(f.caller)
	if err != nil {
		return nil, err
	}
	params, err := paramsOf(func(c ToolCaller) error { _, err := f.call(ctx, c, in); return err })
	if err != nil {
		return nil, err
	}
	if params, err = p.outgoing(ctx, session, params); err != nil {
		return nil, err
	}
	id, result, err := p.start(ctx, session, params)
	if err != nil {
		return nil, err
	}
	if id == "" {
		if _, err := f.call(ctx, givenResult(result), in); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%s.%s ran, but not as a task", p.name, params.Name)
	}
	return f.Get(id), nil
}

// Get returns the task that [Task.ID] gave id. It asks nothing, so an ID that is not a task's shows in the first call.
func (f TaskFunc[In, Out]) Get(id string) *Task[Out] {
	return &Task[Out]{id: id, caller: f.caller, decode: func(ctx context.Context, result *mcp.CallToolResult, err error) (Out, error) {
		if err != nil {
			return *new(Out), err
		}
		return f.call(ctx, givenResult(result), *new(In))
	}}
}

// Task is a task that another app's function started. Its ID can be saved, and [TaskFunc.Get] gives the task again later,
// in another request or process.
type Task[Out any] struct {
	id     string
	caller ToolCaller
	decode func(context.Context, *mcp.CallToolResult, error) (Out, error)
}

// ID returns the task's ID.
func (t *Task[Out]) ID() string { return t.id }

// Result waits for the task to end and returns its value. A failed task is an error as from a plain call of a function
// that refused, a cancelled one is [ErrTaskCancelled], and one that the app does not know is a [jsonrpc.Error]. The end of
// ctx ends the wait and not the work.
func (t *Task[Out]) Result(ctx context.Context) (out Out, err error) {
	p, _, err := peerOf(t.caller)
	if err != nil {
		return out, err
	}
	result, err := p.finished(ctx, t.id)
	return t.decode(ctx, result, err)
}

// Poll asks once whether the task has ended. If done is true, the other results are those of [Task.Result]. If it is
// false, the task is still running, unless err says why that isn't known.
func (t *Task[Out]) Poll(ctx context.Context) (out Out, done bool, err error) {
	p, _, err := peerOf(t.caller)
	if err != nil {
		return out, false, err
	}
	task, err := p.task(ctx, t.id)
	if err != nil || task.Status == TaskWorking {
		return out, false, err
	}
	result, err := task.outcome(p.name)
	out, err = t.decode(ctx, result, err)
	return out, true, err
}

// Cancel asks the app to stop the work, which may end otherwise all the same.
func (t *Task[Out]) Cancel(ctx context.Context) error {
	p, session, err := peerOf(t.caller)
	if err == nil {
		err = p.check(ctx, session, "tasks/cancel")
	}
	if err != nil {
		return err
	}
	_, err = p.request(ctx, "tasks/cancel", t.id, map[string]any{"taskId": t.id})
	return err
}

// taskWire is a task in a request's result, as MCP writes it.
type taskWire struct {
	mcp.ResultBase

	ResultType     string              `json:"resultType"`
	TaskID         string              `json:"taskId"`
	Status         TaskStatus          `json:"status"`
	StatusMessage  string              `json:"statusMessage,omitempty"`
	CreatedAt      time.Time           `json:"createdAt"`
	LastUpdatedAt  time.Time           `json:"lastUpdatedAt"`
	TTLMs          *int64              `json:"ttlMs"`
	PollIntervalMs int64               `json:"pollIntervalMs,omitempty"`
	Result         *mcp.CallToolResult `json:"result,omitempty"`
	Error          *jsonrpc.Error      `json:"error,omitempty"`
}

// outcome returns the result of a task that has ended, or how it ended without one.
func (t *taskWire) outcome(app string) (*mcp.CallToolResult, error) {
	switch {
	case t.Status == TaskCompleted && t.Result != nil:
		return t.Result, nil
	case t.Status == TaskFailed && t.Error != nil:
		return nil, t.Error
	case t.Status == TaskCancelled:
		return nil, ErrTaskCancelled
	}
	return nil, fmt.Errorf("%s: a task has the status %q and nothing to go with it", app, t.Status)
}

// task asks once how a task is.
func (p *peer) task(ctx context.Context, id string) (*taskWire, error) {
	raw, err := p.request(ctx, "tasks/get", id, map[string]any{"taskId": id})
	if err != nil {
		return nil, err
	}
	task := new(taskWire)
	if err := json.Unmarshal(raw, task); err != nil {
		return nil, fmt.Errorf("%s: tasks/get: %w", p.name, err)
	}
	return task, nil
}

// finished waits for a task to end and returns its result.
func (p *peer) finished(ctx context.Context, id string) (*mcp.CallToolResult, error) {
	for failures := 0; ; {
		attempt := withStatus(ctx)
		task, err := p.task(attempt, id)
		var wait time.Duration
		switch {
		case err != nil && (ctx.Err() != nil || final(attempt, err) || failures == taskPollRetries):
			return nil, err
		case err != nil:
			wait = backoff(failures)
			failures++
		case task.Status != TaskWorking:
			return task.outcome(p.name)
		default:
			failures = 0
			wait = cmp.Or(time.Duration(task.PollIntervalMs)*time.Millisecond, time.Second)
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

var errRecorded = errors.New("holon: recorded")

func givenResult(result *mcp.CallToolResult) toolCallerFunc {
	return func(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error) { return result, nil }
}

// paramsOf returns the tool and arguments that invoke sends, without calling the tool.
func paramsOf(invoke func(ToolCaller) error) (*mcp.CallToolParams, error) {
	var sent *mcp.CallToolParams
	err := invoke(toolCallerFunc(func(_ context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		sent = params
		return nil, errRecorded
	}))
	if !errors.Is(err, errRecorded) {
		return nil, errors.Join(errors.New("holon: the client did not call its tool"), err)
	}
	return sent, nil
}

var taskID = regexp.MustCompile(`(?s)^([^:]+):(\d{1,14}):(.*)$`)

// started answers a call of a function that started a task. The task's ID carries what taskAt needs to know of it: the
// function, by whose access rules Holon lets a caller ask about the task, and when it began.
func started(function string, id any) *mcp.CallToolResult {
	began := time.Now().UnixMilli()
	return &mcp.CallToolResult{StructuredContent: taskAt(fmt.Sprintf("%s:%d:%v", function, began, id), began, "task")}
}

func taskAt(id string, began int64, resultType string) *taskWire {
	return &taskWire{ResultType: resultType, TaskID: id, Status: TaskWorking, CreatedAt: time.UnixMilli(began).UTC(), LastUpdatedAt: time.Now().UTC()}
}

// answerCalls refuses a client that does not support tasks before the function runs, and answers a call with the task that
// it started. It also makes two checks that the MCP server makes for no custom method: that there are params, and that
// the Mcp-Name header names what the body does, because Holon decides by the header whose access rule applies.
func (a *App) answerCalls(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if (method == "events/poll" || strings.HasPrefix(method, "tasks/")) && reflect.ValueOf(req.GetParams()).IsNil() {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: method + " needs params"}
		}
		needsTasks, message, about := false, "The client does not support MCP tasks", ""
		switch params := req.GetParams().(type) {
		case *mcp.CallToolParamsRaw:
			needsTasks = a.function(params.Name).task != nil
			message = params.Name + " answers with a task, so it needs a client that supports MCP tasks"
		case *taskParams:
			needsTasks, about = true, params.TaskID
		case *pollEventsParams:
			about = params.Name
		}
		if http := req.GetExtra(); about != "" && http != nil && nameIn(http.Header) != about {
			return nil, &jsonrpc.Error{Code: mcp.CodeHeaderMismatch, Message: "Mcp-Name header does not match the request's body"}
		}
		if needsTasks {
			client := req.(interface {
				ClientCapabilities() *mcp.ClientCapabilities
			}).ClientCapabilities()
			if client == nil || client.Extensions[tasksExtension] == nil {
				return nil, &jsonrpc.Error{
					Code: mcp.CodeMissingRequiredClientCapabilities, Message: message,
					Data: json.RawMessage(`{"requiredCapabilities":{"extensions":{"` + tasksExtension + `":{}}}}`),
				}
			}
		}
		result, err := next(ctx, method, req)
		if answer, ok := result.(*mcp.CallToolResult); ok && err == nil {
			if task, ok := answer.StructuredContent.(*taskWire); ok {
				return task, nil
			}
		}
		return result, err
	}
}

type taskParams struct {
	mcp.ParamsBase

	TaskID string `json:"taskId"`
}

type cancelResult struct {
	mcp.ResultBase

	ResultType string `json:"resultType"`
}

// aboutTask calls ask with a task's state if whoever ctx is a call for has that task, and returns the protocol error that
// the caller gets for its error.
func (a *App) aboutTask(ctx context.Context, id string, ask func(ctx context.Context, function offered, began int64, id string, state *TaskState[any]) error) error {
	parts := taskID.FindStringSubmatch(id)
	if parts == nil || a.function(parts[1]).task == nil {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: noTask}
	}
	function := a.function(parts[1])
	began, _ := strconv.ParseInt(parts[2], 10, 64)
	refusal, err := handler(parts[1]+"'s task", func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		state, err := function.task.get(context.WithValue(ctx, runningKey{}, running{parts[1] + "'s get", effectRead}), parts[3])
		if err != nil || state == nil {
			return nil, cmp.Or[error](err, &ToolError{Message: noTask})
		}
		return nil, ask(ctx, function, began, parts[3], state)
	})(ctx, &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{}})
	if refusal != nil {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: refusal.Content[0].(*mcp.TextContent).Text}
	}
	return err
}

// getTask answers tasks/get with what the function that started the task says of it.
func (a *App) getTask(ctx context.Context, _ *mcp.ServerSession, params *taskParams) (*taskWire, error) {
	var answer *taskWire
	err := a.aboutTask(ctx, params.TaskID, func(ctx context.Context, function offered, began int64, _ string, state *TaskState[any]) (err error) {
		answer = taskAt(params.TaskID, began, "complete")
		answer.Status = state.Status
		switch state.Status {
		case TaskWorking:
			answer.StatusMessage = state.Message
		case TaskCompleted:
			answer.Result, err = function.output.pack(ctx, state.Value)
		case TaskFailed: // MCP keeps its own failed for a protocol error.
			answer.Status = TaskCompleted
			answer.Result, err = failure(ctx, "", &ToolError{Message: state.Message})
		}
		return err
	})
	return answer, err
}

// cancelTask answers tasks/cancel once the function's cancel has returned.
func (a *App) cancelTask(ctx context.Context, _ *mcp.ServerSession, params *taskParams) (*cancelResult, error) {
	return &cancelResult{ResultType: "complete"}, a.aboutTask(ctx, params.TaskID, func(ctx context.Context, function offered, _ int64, id string, _ *TaskState[any]) error {
		defer a.Changed(ctx)
		_, err := function.task.cancel(ctx, id) // may do anything, whatever the function declares
		return err
	})
}
