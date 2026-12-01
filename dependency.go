package holon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

type Dependency struct {
	Name   string
	Tools  []*mcp.Tool
	Elicit func(context.Context, *mcp.ElicitParams) (*mcp.ElicitResult, error)
}

func validate(schema, value any) error {
	document, err := jsonValue(schema)
	if err != nil {
		return err
	}
	instance, err := jsonValue(value)
	if err != nil {
		return err
	}
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(jsonschema.SchemeURLLoader{})
	const resource = "urn:holon:contract"
	_ = compiler.AddResource(resource, document)
	compiled, err := compiler.Compile(resource)
	if err != nil {
		return err
	}
	return compiled.Validate(instance)
}

func jsonValue(value any) (any, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return jsonschema.UnmarshalJSON(bytes.NewReader(encoded))
}

func (d *Dependency) CallTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	tool, result, err := d.send(ctx, *params)
	if err != nil {
		return nil, err
	}
	if err := d.output(tool, result); err != nil {
		return nil, err
	}
	return result, nil
}

func (d *Dependency) send(ctx context.Context, params mcp.CallToolParams, opts ...ConnectOption) (*mcp.Tool, *mcp.CallToolResult, error) {
	tool, err := d.tool(params)
	if err != nil {
		return nil, nil, err
	}
	client, err := Connect(ctx, d.Name, opts...)
	if err != nil {
		return nil, nil, err
	}
	defer client.Close()
	for round := 0; ; round++ {
		result, err := client.CallTool(ctx, &params)
		// A server may keep asking, so answering stops after ten rounds and the last question reaches the caller.
		if err != nil || !result.NeedsInput() || d.Elicit == nil || round == 10 {
			return tool, result, err
		}
		params.RequestState = result.RequestState
		params.InputResponses = mcp.InputResponseMap{}
		for _, key := range slices.Sorted(maps.Keys(result.InputRequests)) {
			if question, ok := result.InputRequests[key].(*mcp.ElicitParams); ok {
				if params.InputResponses[key], err = d.Elicit(ctx, question); err != nil {
					return nil, nil, err
				}
			}
		}
	}
}

func (d *Dependency) tool(params mcp.CallToolParams) (*mcp.Tool, error) {
	index := slices.IndexFunc(d.Tools, func(tool *mcp.Tool) bool { return tool.Name == params.Name })
	if index < 0 {
		return nil, fmt.Errorf("unknown tool %s.%s", d.Name, params.Name)
	}
	tool := d.Tools[index]
	if err := validate(tool.InputSchema, params.Arguments); err != nil {
		return nil, fmt.Errorf("arguments for %s.%s: %w", d.Name, tool.Name, err)
	}
	return tool, nil
}

func (d *Dependency) output(tool *mcp.Tool, result *mcp.CallToolResult) error {
	if result.IsError || result.NeedsInput() || tool.OutputSchema == nil {
		return nil
	}
	if result.StructuredContent == nil {
		return fmt.Errorf("no structured output from %s.%s", d.Name, tool.Name)
	}
	if err := validate(tool.OutputSchema, result.StructuredContent); err != nil {
		return fmt.Errorf("structured output from %s.%s: %w", d.Name, tool.Name, err)
	}
	return nil
}
