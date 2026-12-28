package holon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"runtime/debug"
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
	taskPollRetries     = 10
	taskHoldPollStep    = 250 * time.Millisecond
	taskHoldPollMax     = time.Second
	goesOn              = "It goes on; do not start it again."
	stillRunningMessage = "Still running. " + goesOn
	waitingMessage      = "Waiting for an answer that this client cannot give"
)

// ErrTaskCancelled says that the task was cancelled.
var ErrTaskCancelled = errors.New("the task was cancelled")

// TaskStatus is one of [TaskWorking], [TaskInputRequired], [TaskCompleted], [TaskFailed] and [TaskCancelled].
type TaskStatus string

const (
	TaskWorking   TaskStatus = "working"
	TaskCompleted TaskStatus = "completed"
	TaskFailed    TaskStatus = "failed"
	TaskCancelled TaskStatus = "cancelled"
	// TaskInputRequired is the status of a task that waits for the answers to its [TaskState.InputRequests].
	TaskInputRequired TaskStatus = "input_required"
)

// TaskState is where a task is, as the status callback of [Tasks.Read] or [Tasks.Write] reports from the app's own
// store, and as [Task.Status] returns to callers.
type TaskState[Out any] struct {
	Status  TaskStatus
	Message string // how far a working task is, what a waiting one waits for, or why a task failed
	// Value is what callers get of a completed task. A status callback may also set it for a task that is not at its
	// end: a client without MCP's tasks then gets it at once in place of waiting, so it should hold what that client
	// needs to ask again, such as the job with its ID.
	Value Out
	// InputRequests is what a task with [TaskInputRequired] asks, as MCP writes it.
	InputRequests mcp.InputRequestMap
}

type taskFuncs struct {
	output func(name string) (output, error)
	get    func(context.Context, string) (*TaskState[any], error)
	cancel func(context.Context, string) error
	update func(context.Context, string, mcp.InputResponseMap) error
}

// ToolCaller calls a server's tools. The one that the clients of holon types generate need for tasks, watches and events is
// the session that [Connect] opens.
type ToolCaller interface {
	CallTool(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error)
}

// MCPTasks has MCP's own [task calls], for a server without a generated client. Caller is a session that [Connect]
// opened. An app's generated client has a method StartX and a method XTask for each of its tasks in their place.
//
// [task calls]: https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks
type MCPTasks struct{ Caller ToolCaller }

// startedKey carries where a tools/call leaves the task it was answered with, in place of waiting for the task.
type startedKey struct{}

// Start is the session's CallTool for a server that may answer with a task in place of the result. It returns the one or
// the other, and does not wait for a task, whose work goes on when ctx ends.
func (t MCPTasks) Start(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, *DetailedTask, error) {
	_, session, err := peerOf(t.Caller)
	if err != nil {
		return nil, nil, err
	}
	var task *DetailedTask
	result, err := session.CallTool(context.WithValue(ctx, startedKey{}, &task), params)
	if err != nil || task != nil {
		return nil, task, err
	}
	return result, nil, nil
}

// Get asks once how a task is.
func (t MCPTasks) Get(ctx context.Context, taskID string) (*DetailedTask, error) {
	p, _, err := peerOf(t.Caller)
	if err != nil {
		return nil, err
	}
	return p.task(ctx, taskID)
}

// Update answers what a task that waits for input asked.
func (t MCPTasks) Update(ctx context.Context, taskID string, responses mcp.InputResponseMap) error {
	return sendToTask(ctx, t.Caller, "tasks/update", taskID, "", map[string]any{"taskId": taskID, "inputResponses": responses})
}

// Cancel asks the server to stop a task, which may end otherwise all the same.
func (t MCPTasks) Cancel(ctx context.Context, taskID string) error {
	return sendToTask(ctx, t.Caller, "tasks/cancel", taskID, "", map[string]any{"taskId": taskID})
}

// sendToTask sends tasks/update or tasks/cancel if the running function may call the tool that started the task: the one
// its ID names, as an app's does, or else tool.
func sendToTask(ctx context.Context, caller ToolCaller, method, id, tool string, params map[string]any) error {
	p, session, err := peerOf(caller)
	if err != nil {
		return err
	}
	if named, _, ok := strings.Cut(id, ":"); ok && named != "" {
		tool = named
	}
	if tool != "" {
		if err := p.check(ctx, session, tool); err != nil {
			return err
		}
	}
	_, err = p.request(ctx, method, id, params)
	return err
}

// StartTask calls a peer's task tool and returns its handle without waiting for completion. The work goes on when ctx
// ends. It is for the clients that holon types generate.
func StartTask[In, Out any](
	ctx context.Context,
	caller ToolCaller,
	tool string,
	in In,
	decode func(*mcp.CallToolResult) (Out, error),
) (*Task[Out], error) {
	p, _, err := peerOf(caller)
	if err != nil {
		return nil, err
	}
	result, task, err := MCPTasks{Caller: caller}.Start(ctx, &mcp.CallToolParams{Name: tool, Arguments: in})
	if err != nil {
		return nil, err
	}
	if task == nil {
		if _, err := decode(result); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%s.%s ran, but not as a task", p.name, tool)
	}
	return TaskOf(caller, tool, task.TaskID, decode), nil
}

// TaskOf returns the task handle for an existing task ID without making a network call. It is for the clients that
// holon types generate.
func TaskOf[Out any](caller ToolCaller, tool, id string, decode func(*mcp.CallToolResult) (Out, error)) *Task[Out] {
	return &Task[Out]{id: id, tool: tool, caller: caller, decode: decode}
}

// Task is a task that another app's function started. Its ID can be saved, and [TaskOf] returns a handle for it later,
// in another request or process.
type Task[Out any] struct {
	id     string
	tool   string
	caller ToolCaller
	decode func(*mcp.CallToolResult) (Out, error)
}

// ID returns the task's ID.
func (t *Task[Out]) ID() string { return t.id }

// Status asks once how the task is.
func (t *Task[Out]) Status(ctx context.Context) (*TaskState[Out], error) {
	p, _, err := peerOf(t.caller)
	if err != nil {
		return nil, err
	}
	task, err := p.task(ctx, t.id)
	if err != nil {
		return nil, err
	}
	switch {
	case task.Status == TaskWorking || task.Status == TaskCancelled || task.Status == TaskInputRequired:
		return &TaskState[Out]{Status: task.Status, Message: task.StatusMessage, InputRequests: task.InputRequests}, nil
	case task.Error != nil:
		return &TaskState[Out]{Status: TaskFailed, Message: task.Error.Message}, nil
	}
	res, err := task.outcome(p.name)
	if err != nil {
		return nil, err
	}
	if res.IsError {
		return &TaskState[Out]{Status: TaskFailed, Message: textContent(res)}, nil
	}
	val, err := t.decode(res)
	if err != nil {
		return nil, err
	}
	return &TaskState[Out]{Status: TaskCompleted, Value: val}, nil
}

// Result waits for the task to end and returns its value. A failed task is an error as from a plain call of a function
// that refused, a cancelled one is [ErrTaskCancelled], and one that the app does not know is a [jsonrpc.Error]. The end of
// ctx ends the wait and not the work.
func (t *Task[Out]) Result(ctx context.Context) (out Out, err error) {
	p, _, err := peerOf(t.caller)
	if err != nil {
		return out, err
	}
	result, err := p.finished(ctx, t.id)
	if err != nil {
		return out, err
	}
	return t.decode(result)
}

// Cancel asks the app to stop the work, which may end otherwise all the same.
func (t *Task[Out]) Cancel(ctx context.Context) error {
	return sendToTask(ctx, t.caller, "tasks/cancel", t.id, t.tool, map[string]any{"taskId": t.id})
}

// DetailedTask is a task as [MCP] writes it, from [MCPTasks.Start] and [MCPTasks.Get].
//
// [MCP]: https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks
type DetailedTask struct {
	TaskID         string              `json:"taskId"`
	Status         TaskStatus          `json:"status"`
	StatusMessage  string              `json:"statusMessage,omitempty"`
	CreatedAt      time.Time           `json:"createdAt"`
	LastUpdatedAt  time.Time           `json:"lastUpdatedAt"`
	TTLMs          *int64              `json:"ttlMs"`
	PollIntervalMs int64               `json:"pollIntervalMs,omitempty"` // how long the server asks to wait before the next Get
	InputRequests  mcp.InputRequestMap `json:"inputRequests,omitempty"`  // what a task that waits for input asks
	Result         *mcp.CallToolResult `json:"result,omitempty"`         // of a completed task
	Error          *jsonrpc.Error      `json:"error,omitempty"`          // of a failed task
}

// taskWire is a task in a request's result, as MCP writes it.
type taskWire struct {
	mcp.ResultBase
	DetailedTask

	ResultType string `json:"resultType"`
}

// outcome returns the result of a task that has ended or waits for input, or how it ended without one.
func (t *DetailedTask) outcome(app string) (*mcp.CallToolResult, error) {
	switch {
	case t.Status == TaskCompleted && t.Result != nil:
		return t.Result, nil
	case t.Status == TaskFailed && t.Error != nil:
		return nil, t.Error
	case len(t.InputRequests) > 0:
		asks := new(mcp.CallToolResult) // only its JSON can say so
		data, err := json.Marshal(map[string]any{"resultType": "input_required", "inputRequests": t.InputRequests})
		if err == nil {
			err = json.Unmarshal(data, asks)
		}
		return asks, err
	case t.Status == TaskCancelled:
		return nil, ErrTaskCancelled
	}
	return nil, fmt.Errorf("%s: a task has the status %q and nothing to go with it", app, t.Status)
}

// task asks once how a task is.
func (p *peer) task(ctx context.Context, id string) (*DetailedTask, error) {
	raw, err := p.request(ctx, "tasks/get", id, map[string]any{"taskId": id})
	if err != nil {
		return nil, err
	}
	task := new(DetailedTask)
	if err := json.Unmarshal(raw, task); err != nil {
		return nil, refusal{fmt.Errorf("%s: tasks/get: %w", p.name, err)}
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

func textContent(result *mcp.CallToolResult) string {
	for _, c := range result.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			return tc.Text
		}
	}
	return ""
}

func stillRunning() *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: stillRunningMessage}},
	}
}

// holdTask answers the call of a client that does not support MCP tasks, which started a task. The client gets the value
// of a task that is not at its end at once, if its status has one, and otherwise the task's result when it ends, with
// progress notifications if it asked for them. The wait ends when the server begins shutting down.
func (a *App) holdTask(ctx context.Context, req *mcp.CallToolRequest, function *offered, rawID string) (*mcp.CallToolResult, error) {
	shuttingDown, _ := ctx.Value(shuttingDownKey{}).(<-chan struct{})
	progressToken := req.Params.GetProgressToken()

	runBounded := func(fn func(context.Context)) (released bool, err error) {
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn(runCtx)
		}()
		select {
		case <-done:
			return false, nil
		case <-shuttingDown:
			return true, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}

	for step := 1; ; step++ {
		var (
			state     *TaskState[any]
			statusErr error
		)
		released, waitErr := runBounded(func(statusCtx context.Context) {
			defer func() {
				if r := recover(); r != nil {
					statusErr = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
				}
			}()
			state, statusErr = function.task.get(context.WithValue(statusCtx, runningKey{}, running{function.name + "'s status", effectRead}), rawID)
		})
		if waitErr != nil {
			return nil, waitErr
		}
		if released || statusErr == nil && state == nil {
			return stillRunning(), nil
		}
		if statusErr != nil {
			return nil, statusErr
		}
		switch state.Status {
		case TaskCompleted:
			return function.output.pack(ctx, state.Value)
		case TaskFailed:
			return failure(ctx, function.name, &ToolError{Message: state.Message})
		case TaskCancelled:
			return failure(ctx, function.name, &ToolError{Message: function.name + " was cancelled."})
		case TaskWorking, TaskInputRequired:
			if value := reflect.ValueOf(state.Value); value.IsValid() && !value.IsZero() {
				return function.output.pack(ctx, state.Value)
			}
			if state.Status == TaskInputRequired {
				waits := waitingMessage + "."
				if state.Message != "" {
					waits = waitingMessage + ": " + state.Message
				}
				return failure(ctx, function.name, &ToolError{Message: waits + "\n" + goesOn})
			}
			if progressToken != nil && req.Session != nil {
				released, waitErr = runBounded(func(notifyCtx context.Context) {
					_ = req.Session.NotifyProgress(notifyCtx, &mcp.ProgressNotificationParams{
						ProgressToken: progressToken,
						Progress:      float64(step),
						Message:       state.Message,
					})
				})
				if waitErr != nil {
					return nil, waitErr
				}
				if released {
					return stillRunning(), nil
				}
			}
		default:
			return nil, fmt.Errorf("holon: %s task returned invalid status %q", function.name, state.Status)
		}
		select {
		case <-shuttingDown:
			return stillRunning(), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(min(taskHoldPollMax, taskHoldPollStep*time.Duration(step))):
		}
	}
}

var taskID = regexp.MustCompile(`(?s)^([^:]+):(\d{1,14}):(.*)$`)

// started answers a call of a function that started a task. The task's ID carries what taskAt needs to know of it: the
// function, by whose access rules Holon lets a caller ask about the task, and when it began.
func started(function, id string) *mcp.CallToolResult {
	began := time.Now().UnixMilli()
	return &mcp.CallToolResult{StructuredContent: taskAt(fmt.Sprintf("%s:%d:%s", function, began, id), began, "task")}
}

func taskAt(id string, began int64, resultType string) *taskWire {
	return &taskWire{ResultType: resultType, DetailedTask: DetailedTask{TaskID: id, Status: TaskWorking, CreatedAt: time.UnixMilli(began).UTC(), LastUpdatedAt: time.Now().UTC()}}
}

type taskParams struct {
	mcp.ParamsBase

	TaskID         string               `json:"taskId"`
	InputResponses mcp.InputResponseMap `json:"inputResponses,omitempty"` // of tasks/update
}

type cancelResult struct {
	mcp.ResultBase

	ResultType string `json:"resultType"`
}

// aboutTask calls ask with a task's state if whoever ctx is a call for has that task, and returns the protocol error that
// the caller gets for its error.
func (a *App) aboutTask(ctx context.Context, id string, ask func(ctx context.Context, function *offered, began int64, id string, state *TaskState[any]) error) error {
	parts := taskID.FindStringSubmatch(id)
	if parts == nil {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: noTask}
	}
	declared, _ := a.declared.Load(parts[1])
	function, ok := declared.(*offered)
	began, _ := strconv.ParseInt(parts[2], 10, 64)
	if !ok || function.task == nil {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: noTask}
	}
	refusal, err := handler(parts[1]+"'s task", func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		state, err := function.task.get(context.WithValue(ctx, runningKey{}, running{parts[1] + "'s status", effectRead}), parts[3])
		if err != nil || state == nil {
			return nil, cmp.Or[error](err, &ToolError{Message: noTask})
		}
		return nil, ask(ctx, function, began, parts[3], state)
	})(ctx, &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{}})
	if refusal != nil {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: textContent(refusal)}
	}
	return err
}

// getTask answers tasks/get with what the function that started the task says of it.
func (a *App) getTask(ctx context.Context, _ *mcp.ServerSession, params *taskParams) (*taskWire, error) {
	var answer *taskWire
	err := a.aboutTask(ctx, params.TaskID, func(ctx context.Context, function *offered, began int64, _ string, state *TaskState[any]) (err error) {
		answer = taskAt(params.TaskID, began, "complete")
		answer.Status = state.Status
		switch state.Status {
		case TaskWorking:
			answer.StatusMessage = state.Message
		case TaskInputRequired:
			answer.StatusMessage, answer.InputRequests = state.Message, state.InputRequests
		case TaskCompleted:
			answer.Result, err = function.output.pack(ctx, state.Value)
		case TaskFailed: // MCP keeps its own failed for a protocol error.
			answer.Status = TaskCompleted
			answer.Result, err = failure(ctx, "", &ToolError{Message: state.Message})
		case TaskCancelled:
		default:
			return fmt.Errorf("holon: %s task returned invalid status %q", function.name, state.Status)
		}
		return err
	})
	return answer, err
}

// cancelTask answers tasks/cancel once the task's cancel callback has returned.
func (a *App) cancelTask(ctx context.Context, _ *mcp.ServerSession, params *taskParams) (*cancelResult, error) {
	return &cancelResult{ResultType: "complete"}, a.aboutTask(ctx, params.TaskID, func(ctx context.Context, function *offered, _ int64, id string, state *TaskState[any]) error {
		a.mu.Lock()
		does, cancel := function.effect, function.task.cancel
		a.mu.Unlock()
		if cancel != nil && (state.Status == TaskWorking || state.Status == TaskInputRequired) {
			defer a.Changed(ctx)
			return cancel(context.WithValue(ctx, runningKey{}, running{function.name, does}), id)
		}
		return nil
	})
}

// updateTask answers tasks/update once the task's update callback has taken the answers.
func (a *App) updateTask(ctx context.Context, _ *mcp.ServerSession, params *taskParams) (*cancelResult, error) {
	return &cancelResult{ResultType: "complete"}, a.aboutTask(ctx, params.TaskID, func(ctx context.Context, function *offered, _ int64, id string, state *TaskState[any]) error {
		a.mu.Lock()
		does, update := function.effect, function.task.update
		a.mu.Unlock()
		answers := mcp.InputResponseMap{}
		for key, answer := range params.InputResponses {
			if _, asked := state.InputRequests[key]; asked {
				answers[key] = answer
			}
		}
		if state.Status != TaskInputRequired || len(answers) == 0 {
			return nil
		}
		if update == nil {
			return &ToolError{Message: function.name + " takes no answers."}
		}
		defer a.Changed(ctx)
		return update(context.WithValue(ctx, runningKey{}, running{function.name, does}), id, answers)
	})
}
