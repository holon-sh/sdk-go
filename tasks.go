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
	result, task, err := MCPTasks{Caller: caller}.Start(ctx, &mcp.CallToolParams{Name: tool, Arguments: in})
	if err != nil {
		return nil, err
	}
	if task == nil {
		value, err := decode(result)
		if err != nil {
			return nil, err
		}
		return &Task[Out]{ended: &TaskProgress[Out]{Status: TaskCompleted, Value: value}}, nil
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
	ended  *TaskProgress[Out]
}

// ID returns the task's ID.
func (t *Task[Out]) ID() string { return t.id }

// Status asks once how the task is.
func (t *Task[Out]) Status(ctx context.Context) (*TaskProgress[Out], error) {
	if t.ended != nil {
		return t.ended, nil
	}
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
		return &TaskProgress[Out]{Status: task.Status, Message: task.StatusMessage, InputRequests: task.InputRequests}, nil
	case task.Error != nil:
		return &TaskProgress[Out]{Status: TaskFailed, Message: task.Error.Message}, nil
	}
	res, err := task.outcome(p.name)
	if err != nil {
		return nil, err
	}
	if res.IsError {
		return &TaskProgress[Out]{Status: TaskFailed, Message: textContent(res)}, nil
	}
	val, err := t.decode(res)
	if err != nil {
		return nil, err
	}
	return &TaskProgress[Out]{Status: TaskCompleted, Value: val}, nil
}

// Result waits for the task to end and returns its value. The handler of [WithElicitation] answers what the task asks. A
// failed task is an error as from a plain call of a function that refused, a cancelled one is [ErrTaskCancelled], and one
// that the app does not know is a [jsonrpc.Error]. The end of ctx ends the wait and not the work.
func (t *Task[Out]) Result(ctx context.Context) (out Out, err error) {
	if t.ended != nil {
		return t.ended.Value, nil
	}
	p, session, err := peerOf(t.caller)
	if err != nil {
		return out, err
	}
	result, err := p.finished(ctx, session, t.tool, t.id)
	if err != nil {
		return out, err
	}
	return t.decode(result)
}

// Cancel asks the app to stop the work, which may end otherwise all the same.
func (t *Task[Out]) Cancel(ctx context.Context) error {
	if t.ended != nil {
		return nil
	}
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
func (p *peer) finished(ctx context.Context, session *mcp.ClientSession, tool, id string) (*mcp.CallToolResult, error) {
	answered := mcp.InputResponseMap{}
	for failures := 0; ; {
		attempt := withStatus(ctx)
		task, err := p.task(attempt, id)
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
					return task.outcome(p.name)
				}
			}
			if len(answers) > 0 {
				if err := sendToTask(ctx, session, "tasks/update", id, tool, map[string]any{"taskId": id, "inputResponses": answers}); err != nil {
					return nil, err
				}
				maps.Copy(answered, answers)
				continue
			}
		case task.Status != TaskWorking:
			return task.outcome(p.name)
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

func taskOf(taskID, resultType string) *taskWire {
	_, id, _ := strings.Cut(taskID, ":")
	made, _ := strconv.ParseInt(id[:12], 16, 64)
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

type askedTask struct {
	*jobs

	id    string
	job   any
	state TaskState
}

func (t *askedTask) call(ctx context.Context, function *offered, said *mcp.ElicitResult) (*mcp.CallToolResult, error) {
	arguments := map[string]any{t.jobs.id: t.id}
	if said != nil {
		arguments["question_id"], arguments["question"] = t.state.QuestionID, t.state.Question
		function.answer.from(said, arguments)
	}
	raw, err := json.Marshal(arguments)
	if err != nil {
		return nil, err
	}
	return function.call(ctx, &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: function.name, Arguments: raw}})
}

// aboutTask calls ask with a task if whoever ctx is a call for has that task, and returns the protocol error that the
// caller gets for its error.
func (a *App) aboutTask(ctx context.Context, taskID string, ask func(ctx context.Context, task *askedTask) error) error {
	name, id, _ := strings.Cut(taskID, ":")
	declared, _ := a.declared.Load(name)
	start, ok := declared.(*offered)
	if !ok || start.jobs == nil || start.jobs.get == start {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: noTask}
	}
	refusal, err := handler(name+"'s task", func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		job, state, err := start.jobs.look(ctx, id)
		if errors.Is(err, start.jobs.errNone) {
			return nil, &ToolError{Message: noTask}
		}
		if err == nil {
			err = ask(context.WithValue(ctx, foundKey{}, job), &askedTask{start.jobs, id, job, state})
		}
		return nil, err
	})(ctx, &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{}})
	if refusal != nil {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: textContent(refusal)}
	}
	return err
}

// getTask answers tasks/get with what the job says of itself.
func (a *App) getTask(ctx context.Context, _ *mcp.ServerSession, params *taskParams) (*taskWire, error) {
	var answer *taskWire
	err := a.aboutTask(ctx, params.TaskID, func(ctx context.Context, task *askedTask) (err error) {
		answer = taskOf(params.TaskID, "complete")
		answer.Status = task.state.Status
		switch task.state.Status {
		case TaskWorking:
			answer.StatusMessage = task.state.Message
		case TaskInputRequired:
			if asks := task.asks(task.state); shows(params.client, asks.Mode) {
				answer.StatusMessage, answer.InputRequests = asks.Message, mcp.InputRequestMap{task.state.key(): asks}
			} else {
				answer.Status, answer.StatusMessage = TaskWorking, task.waits(task.state)
			}
		case TaskCompleted:
			if task.result == nil {
				answer.Result, err = task.get.output.pack(ctx, task.job)
			} else if answer.Result, err = task.call(ctx, task.result, nil); err != nil {
				answer.Result, err = failure(ctx, task.result.name, err)
			}
		case TaskFailed: // MCP keeps its own failed for a protocol error.
			answer.Status = TaskCompleted
			answer.Result, err = failure(ctx, "", &ToolError{Message: task.state.Message})
		}
		return err
	})
	return answer, err
}

// cancelTask answers tasks/cancel once the function that stops the work has returned.
func (a *App) cancelTask(ctx context.Context, _ *mcp.ServerSession, params *taskParams) (*cancelResult, error) {
	return &cancelResult{ResultType: "complete"}, a.aboutTask(ctx, params.TaskID, func(ctx context.Context, task *askedTask) (err error) {
		if task.cancel != nil && (task.state.Status == TaskWorking || task.state.Status == TaskInputRequired) {
			_, err = task.call(ctx, task.cancel, nil)
		}
		return err
	})
}

func (a *App) updateTask(ctx context.Context, _ *mcp.ServerSession, params *taskParams) (*cancelResult, error) {
	return &cancelResult{ResultType: "complete"}, a.aboutTask(ctx, params.TaskID, func(ctx context.Context, task *askedTask) (err error) {
		said, _ := params.InputResponses[task.state.key()].(*mcp.ElicitResult)
		switch {
		case task.state.Status != TaskInputRequired || said == nil || said.Action == "cancel":
		case task.state.URL == "":
			_, err = task.call(ctx, task.updates[task.updateFor(task.state)], said)
		case said.Action == "decline":
			_, err = task.call(ctx, task.cancel, nil)
		}
		return err
	})
}
