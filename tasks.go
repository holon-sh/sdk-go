package holon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

// TaskStatus is one of [TaskWorking], [TaskInputRequired], [TaskCompleted], [TaskFailed] and [TaskCancelled].
type TaskStatus string

const (
	TaskWorking   TaskStatus = "working"
	TaskCompleted TaskStatus = "completed"
	TaskFailed    TaskStatus = "failed"
	TaskCancelled TaskStatus = "cancelled"
	// TaskInputRequired is the status of a task that waits for a person.
	TaskInputRequired TaskStatus = "input_required"
)

// TaskProgress is how a task of another app is, from [Task.Status].
type TaskProgress[Out any] struct {
	Status  TaskStatus
	Message string // how far a working task is, what a waiting one waits for, or why a task failed
	Value   Out    // of a completed task
	// InputRequests is what a task with [TaskInputRequired] asks, as MCP writes it.
	InputRequests mcp.InputRequestMap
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
	_, result, task, err := startTool(ctx, t.Caller, params)
	return result, task, err
}

func startTool(ctx context.Context, caller ToolCaller, params *mcp.CallToolParams) (*peer, *mcp.CallToolResult, *DetailedTask, error) {
	p, session, err := peerOf(caller)
	if err != nil {
		return nil, nil, nil, err
	}
	var task *DetailedTask
	result, err := session.CallTool(context.WithValue(ctx, startedKey{}, &task), params)
	if err != nil || task != nil {
		return p, nil, task, err
	}
	return p, result, nil, nil
}

// Get asks once how a task is.
func (t MCPTasks) Get(ctx context.Context, taskID string) (*DetailedTask, error) {
	p, _, err := peerOf(t.Caller)
	if err != nil {
		return nil, err
	}
	return p.task(ctx, taskID, "")
}

// Update answers what a task that waits for input asked.
func (t MCPTasks) Update(ctx context.Context, taskID string, responses mcp.InputResponseMap) error {
	return sendToTask(ctx, t.Caller, "tasks/update", taskID, "", map[string]any{"taskId": taskID, "inputResponses": responses})
}

// Cancel asks the server to stop a task, which may end otherwise all the same.
func (t MCPTasks) Cancel(ctx context.Context, taskID string) error {
	return sendToTask(ctx, t.Caller, "tasks/cancel", taskID, "", map[string]any{"taskId": taskID})
}

func sendToTask(ctx context.Context, caller ToolCaller, method, id, tool string, params map[string]any) error {
	p, _, err := peerOf(caller)
	if err != nil {
		return err
	}
	_, err = p.taskRequest(ctx, method, id, tool, params)
	return err
}

func (p *peer) taskRequest(ctx context.Context, method, id, tool string, params map[string]any) (json.RawMessage, error) {
	raw, err := p.request(ctx, method, id, params)
	if ce := decodeTaskRefusal(p.name, cmp.Or(taskToolName(id), tool), err); ce != nil {
		return nil, ce
	}
	return raw, err
}

// Remote is a function or an event source of another app. The clients that holon types generate use it.
type Remote[Out any] struct {
	Caller ToolCaller
	Name   string
	// Decode reads a function's result.
	Decode func(*mcp.CallToolResult) (Out, error)
}

func (r Remote[Out]) decode(app, tool string, result *mcp.CallToolResult) (out Out, err error) {
	if result.IsError || result.NeedsInput() {
		return out, NewCallError(app, tool, result)
	}
	return r.Decode(result)
}

// Start starts the function's task and returns without waiting for its end. The work goes on when ctx ends.
func (r Remote[Out]) Start(ctx context.Context, in any) (*Task[Out], error) {
	p, result, task, err := startTool(ctx, r.Caller, &mcp.CallToolParams{Name: r.Name, Arguments: in})
	if err != nil {
		return nil, err
	}
	if task == nil {
		value, err := r.decode(p.name, r.Name, result)
		if err != nil {
			return nil, err
		}
		return &Task[Out]{ended: &TaskProgress[Out]{Status: TaskCompleted, Value: value}}, nil
	}
	return r.Task(task.TaskID), nil
}

// Task returns the function's task with an ID, without making a call.
func (r Remote[Out]) Task(id string) *Task[Out] { return &Task[Out]{id: id, remote: r} }

// Task is a task that another app's function started. Its ID can be saved, and [Remote.Task] returns a handle for it
// later, in another request or process.
type Task[Out any] struct {
	id     string
	remote Remote[Out]
	ended  *TaskProgress[Out]
}

// ID returns the task's ID.
func (t *Task[Out]) ID() string { return t.id }

func (t *Task[Out]) toolName() string { return cmp.Or(t.remote.Name, taskToolName(t.id)) }

// Status asks once how the task is.
func (t *Task[Out]) Status(ctx context.Context) (*TaskProgress[Out], error) {
	if t.ended != nil {
		return t.ended, nil
	}
	p, _, err := peerOf(t.remote.Caller)
	if err != nil {
		return nil, err
	}
	tool := t.toolName()
	task, err := p.task(ctx, t.id, tool)
	if err != nil {
		return nil, err
	}
	switch {
	case task.Status == TaskWorking || task.Status == TaskCancelled || task.Status == TaskInputRequired:
		return &TaskProgress[Out]{Status: task.Status, Message: task.StatusMessage, InputRequests: task.InputRequests}, nil
	case task.Error != nil:
		return &TaskProgress[Out]{Status: TaskFailed, Message: task.Error.Message}, nil
	}
	res, err := task.outcome(p.name, tool)
	if err != nil {
		return nil, err
	}
	if res.IsError {
		return &TaskProgress[Out]{Status: TaskFailed, Message: NewCallError(p.name, tool, res).Message}, nil
	}
	val, err := t.remote.decode(p.name, tool, res)
	if err != nil {
		return nil, err
	}
	return &TaskProgress[Out]{Status: TaskCompleted, Value: val}, nil
}

// Result waits for the task to end and returns its value. The handler of [WithElicitation] answers what the task asks. A
// refused task returns a [*CallError], a cancelled one returns a [*CallError] wrapping [ErrTaskCancelled], and a failed
// or unknown task returns a [*jsonrpc.Error]. The end of ctx ends the wait and not the work.
func (t *Task[Out]) Result(ctx context.Context) (out Out, err error) {
	if t.ended != nil {
		return t.ended.Value, nil
	}
	p, session, err := peerOf(t.remote.Caller)
	if err != nil {
		return out, err
	}
	tool := t.toolName()
	result, err := p.finished(ctx, session, tool, t.id)
	if err != nil {
		return out, err
	}
	return t.remote.decode(p.name, tool, result)
}

// Cancel asks the app to stop the work, which may end otherwise all the same.
func (t *Task[Out]) Cancel(ctx context.Context) error {
	if t.ended != nil {
		return nil
	}
	return sendToTask(ctx, t.remote.Caller, "tasks/cancel", t.id, t.toolName(), map[string]any{"taskId": t.id})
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
func (t *DetailedTask) outcome(app, tool string) (*mcp.CallToolResult, error) {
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
		return nil, &CallError{
			App:       app,
			Tool:      tool,
			Message:   callPrefix(app, tool) + "the task was cancelled",
			Cancelled: true,
		}
	}
	return nil, fmt.Errorf("%s: a task has the status %q and nothing to go with it", app, t.Status)
}

// task asks once how a task is.
func (p *peer) task(ctx context.Context, id, tool string) (*DetailedTask, error) {
	raw, err := p.taskRequest(ctx, "tasks/get", id, tool, map[string]any{"taskId": id})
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
func (p *peer) finished(ctx context.Context, session *mcp.ClientSession, tool, id string) (*mcp.CallToolResult, error) {
	answered := mcp.InputResponseMap{}
	for failures := 0; ; {
		attempt := withStatus(ctx)
		task, err := p.task(attempt, id, tool)
		var wait time.Duration
		if err == nil {
			failures, wait = 0, cmp.Or(time.Duration(task.PollIntervalMs)*time.Millisecond, time.Second)
		}
		switch {
		case err != nil && (ctx.Err() != nil || final(attempt, err) || failures == taskPollRetries):
			return nil, err
		case err != nil:
			wait = backoff(failures)
			failures++
		case task.Status == TaskInputRequired && p.elicit != nil:
			maps.DeleteFunc(task.InputRequests, func(key string, _ mcp.InputRequest) bool { return answered[key] != nil })
			answers, err := p.answers(ctx, session, tool, task.InputRequests)
			if err != nil {
				return nil, err
			}
			for _, answer := range answers {
				if said, ok := answer.(*mcp.ElicitResult); ok && said.Action == "cancel" {
					return task.outcome(p.name, tool)
				}
			}
			if len(answers) > 0 {
				if _, err := p.taskRequest(ctx, "tasks/update", id, tool, map[string]any{"taskId": id, "inputResponses": answers}); err != nil {
					return nil, err
				}
				maps.Copy(answered, answers)
				continue
			}
		case task.Status != TaskWorking:
			return task.outcome(p.name, tool)
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

func taskToolName(id string) string {
	if named, _, ok := strings.Cut(id, ":"); ok {
		return named
	}
	return ""
}

func taskOf(taskID, resultType string) *taskWire {
	made, _ := strconv.ParseInt(strings.Split(taskID, ":")[1], 10, 64)
	return &taskWire{ResultType: resultType, DetailedTask: DetailedTask{TaskID: taskID, Status: TaskWorking, CreatedAt: time.UnixMilli(made).UTC(), LastUpdatedAt: time.Now().UTC()}}
}

type taskParams struct {
	mcp.ParamsBase

	TaskID         string               `json:"taskId"`
	InputResponses mcp.InputResponseMap `json:"inputResponses,omitempty"`

	client *mcp.ClientCapabilities
}

type cancelResult struct {
	mcp.ResultBase

	ResultType string `json:"resultType"`
}

// lookupTask finds the job behind taskID for the caller of ctx, classifying any error from its lookup once.
func (a *App) lookupTask(ctx context.Context, taskID string) (*jobs, *heldJob, error) {
	name, id, _ := strings.Cut(taskID, ":")
	declared, _ := a.declared.Load(name)
	start, ok := declared.(*offered)
	if !ok || start.jobs == nil || start.jobs.get == start {
		return nil, nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: noTask}
	}
	held, failed := executeBoundary(ctx, name+"'s task", func() (*heldJob, error) {
		h, err := start.jobs.look(ctx, id)
		if errors.Is(err, start.jobs.errNone) {
			return nil, nil
		}
		return h, err
	})
	if failed != nil {
		return nil, nil, failed.rpcError(jsonrpc.CodeInvalidParams)
	}
	if held == nil {
		return nil, nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: noTask}
	}
	return start.jobs, held, nil
}

// getTask answers tasks/get with what the job says of itself.
func (a *App) getTask(ctx context.Context, _ *mcp.ServerSession, params *taskParams) (*taskWire, error) {
	j, held, err := a.lookupTask(ctx, params.TaskID)
	if err != nil {
		return nil, err
	}
	answer := taskOf(params.TaskID, "complete")
	answer.Status = held.state.Status
	switch held.state.Status {
	case TaskWorking:
		answer.StatusMessage = held.state.Message
	case TaskInputRequired:
		if asks := j.asks(held.state); shows(params.client, asks.Mode) {
			answer.StatusMessage, answer.InputRequests = asks.Message, mcp.InputRequestMap{held.state.key(): asks}
		} else {
			answer.Status, answer.StatusMessage = TaskWorking, j.waits(held.state)
		}
	case TaskCompleted:
		gives := cmp.Or(j.result, j.get)
		res, failed := executeBoundary(ctx, gives.name, func() (*mcp.CallToolResult, error) {
			made := held.job
			if j.result != nil {
				var err error
				if made, err = j.result.do(ctx, held); err != nil {
					return nil, err
				}
			}
			return gives.output.pack(ctx, made)
		})
		if failed != nil {
			if failed.kind == outcomeRefusal {
				answer.Result, _ = failed.toolResult()
				return answer, nil
			}
			return nil, failed.rpcError(jsonrpc.CodeInvalidParams)
		}
		answer.Result = res
	case TaskFailed: // MCP keeps its own failed for a protocol error.
		answer.Status = TaskCompleted
		answer.Result = &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: held.state.Message}}}
	}
	return answer, nil
}

func runTask(ctx context.Context, tool string, fn func() error) error {
	if _, failed := executeBoundary(ctx, tool, func() (any, error) { return nil, fn() }); failed != nil {
		return failed.rpcError(jsonrpc.CodeInvalidParams)
	}
	return nil
}

// cancelTask answers tasks/cancel once the function that stops the work has returned.
func (a *App) cancelTask(ctx context.Context, _ *mcp.ServerSession, params *taskParams) (*cancelResult, error) {
	j, held, err := a.lookupTask(ctx, params.TaskID)
	if err != nil {
		return nil, err
	}
	if j.cancel != nil && !held.ended() {
		if err := runTask(ctx, j.cancel.name, func() error { _, err := j.cancel.do(ctx, held); return err }); err != nil {
			return nil, err
		}
	}
	return &cancelResult{ResultType: "complete"}, nil
}

func (a *App) updateTask(ctx context.Context, _ *mcp.ServerSession, params *taskParams) (*cancelResult, error) {
	j, held, err := a.lookupTask(ctx, params.TaskID)
	if err != nil {
		return nil, err
	}
	said, _ := params.InputResponses[held.state.key()].(*mcp.ElicitResult)
	switch {
	case held.state.Status != TaskInputRequired || said == nil || said.Action == "cancel":
	case held.state.URL == "":
		fn := j.updateFor(held.state)
		if err := runTask(ctx, fn.name, func() error {
			if err := j.answer(held, said); err != nil {
				return err
			}
			_, err := fn.do(ctx, held)
			return err
		}); err != nil {
			return nil, err
		}
	case said.Action == "decline":
		if err := runTask(ctx, j.cancel.name, func() error { _, err := j.cancel.do(ctx, held); return err }); err != nil {
			return nil, err
		}
	}
	return &cancelResult{ResultType: "complete"}, nil
}
