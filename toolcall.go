package holon

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type ToolCall struct {
	App       string `json:"app"`
	Name      string `json:"name"`
	Arguments any    `json:"arguments"`
}

type caller interface {
	CallTool(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error)
}

type preparing struct{ params *mcp.CallToolParams }

func (p *preparing) CallTool(_ context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	p.params = params
	return nil, errors.ErrUnsupported
}

func (d *Dependency) Prepare[Client ~struct{ Caller C }, C caller, Input, Output any](tool func(Client, context.Context, Input) (Output, error), input Input) ToolCall {
	var prepared preparing
	_, _ = tool(Client{Caller: any(&prepared).(C)}, context.Background(), input)
	return ToolCall{App: d.Name, Name: prepared.params.Name, Arguments: prepared.params.Arguments}
}
