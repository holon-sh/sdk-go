package holon

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#extension-identifier
const tasksExtension = "io.modelcontextprotocol/tasks"

// https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#polymorphic-results
const resultTypeTask = "task"

// https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#streamable-http-routing-headers
const nameHeader = "Mcp-Name"

// https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#task-polling
const (
	methodGetTask    = "tasks/get"
	methodUpdateTask = "tasks/update"
	methodCancelTask = "tasks/cancel"
)

type TaskID string

// https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#task-status
type TaskStatus string

const (
	TaskWorking       TaskStatus = "working"
	TaskInputRequired TaskStatus = "input_required"
	TaskCompleted     TaskStatus = "completed"
	TaskFailed        TaskStatus = "failed"
	TaskCancelled     TaskStatus = "cancelled"
)

// https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#tasks-1
type Task struct {
	ID             TaskID     `json:"taskId"`
	Status         TaskStatus `json:"status"`
	StatusMessage  string     `json:"statusMessage,omitempty"`
	CreatedAt      string     `json:"createdAt"`
	LastUpdatedAt  string     `json:"lastUpdatedAt"`
	TTLMs          *int64     `json:"ttlMs"`
	PollIntervalMs *int64     `json:"pollIntervalMs,omitempty"`
}

// https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#polymorphic-results
type Started interface{ started() }

type Answered struct{ Result *mcp.CallToolResult }

// https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#task-creation
type Created struct{ Task }

func (Answered) started() {}
func (Created) started()  {}

// https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#task-status
type DetailedTask interface{ detailed() }

type WorkingTask struct{ Task }

type InputRequiredTask struct {
	Task
	InputRequests mcp.InputRequestMap `json:"inputRequests"`
}

type CompletedTask struct {
	Task
	Result *mcp.CallToolResult `json:"result"`
}

type FailedTask struct {
	Task
	Error *jsonrpc.Error `json:"error"`
}

type CancelledTask struct{ Task }

func (WorkingTask) detailed()       {}
func (InputRequiredTask) detailed() {}
func (CompletedTask) detailed()     {}
func (FailedTask) detailed()        {}
func (CancelledTask) detailed()     {}

// https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#capability-negotiation
func (d *Dependency) StartTask(ctx context.Context, params *mcp.CallToolParams) (Started, error) {
	var created *Task
	tool, result, err := d.send(ctx, *params, tasks, func(c *connecting) {
		c.transport = func(t mcp.Transport) mcp.Transport { return observingTransport{t, &created} }
	})
	if err != nil {
		return nil, err
	}
	if created != nil {
		return Created{*created}, nil
	}
	if err := d.output(tool, result); err != nil {
		return nil, err
	}
	return Answered{result}, nil
}

// https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#task-polling
func (d *Dependency) GetTask(ctx context.Context, id TaskID) (DetailedTask, error) {
	answer, err := requestTask(ctx, d.Name, methodGetTask, &taskParams{TaskID: id})
	if err != nil {
		return nil, err
	}
	return answer.detailed()
}

// https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#task-update-requests
func (d *Dependency) UpdateTask(ctx context.Context, id TaskID, responses mcp.InputResponseMap) error {
	_, err := requestTask(ctx, d.Name, methodUpdateTask, &taskParams{TaskID: id, InputResponses: responses})
	return err
}

// https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks#task-cancellation
func (d *Dependency) CancelTask(ctx context.Context, id TaskID) error {
	_, err := requestTask(ctx, d.Name, methodCancelTask, &taskParams{TaskID: id})
	return err
}

func tasks(c *connecting) { c.extensions = map[string]any{tasksExtension: struct{}{}} }

type taskParams struct {
	mcp.ParamsBase
	TaskID         TaskID               `json:"taskId"`
	InputResponses mcp.InputResponseMap `json:"inputResponses,omitempty"`
}

type taskAnswer struct {
	mcp.ResultBase
	Task
	InputRequests mcp.InputRequestMap `json:"inputRequests"`
	Result        *mcp.CallToolResult `json:"result"`
	Error         *jsonrpc.Error      `json:"error"`
}

func addTaskMethods(client *mcp.Client) {
	for _, method := range []string{methodGetTask, methodUpdateTask, methodCancelTask} {
		_ = mcp.AddSendingCustomMethod[*taskParams, *taskAnswer](client, method)
	}
}

func requestTask(ctx context.Context, app, method string, params *taskParams) (*taskAnswer, error) {
	client, err := Connect(ctx, app, tasks, func(c *connecting) { c.peer.mcpName = string(params.TaskID) })
	if err != nil {
		return nil, err
	}
	defer client.Close()
	return mcp.CallCustomMethod[*taskParams, *taskAnswer](ctx, client, method, params)
}

func (a *taskAnswer) detailed() (DetailedTask, error) {
	switch a.Status {
	case TaskWorking:
		return WorkingTask{a.Task}, nil
	case TaskInputRequired:
		return InputRequiredTask{a.Task, a.InputRequests}, nil
	case TaskCompleted:
		return CompletedTask{a.Task, a.Result}, nil
	case TaskFailed:
		return FailedTask{a.Task, a.Error}, nil
	case TaskCancelled:
		return CancelledTask{a.Task}, nil
	}
	return nil, fmt.Errorf("task %s has unknown status %q", a.ID, a.Status)
}

type observingTransport struct {
	mcp.Transport
	created **Task
}

func (t observingTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return observingConn{conn, t.created}, nil
}

type observingConn struct {
	mcp.Connection
	created **Task
}

func (c observingConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if resp, ok := msg.(*jsonrpc.Response); ok && resp.Error == nil {
		var result struct {
			ResultType string `json:"resultType"`
			Task
		}
		if json.Unmarshal(resp.Result, &result) == nil && result.ResultType == resultTypeTask {
			*c.created = &result.Task
		}
	}
	return msg, err
}
