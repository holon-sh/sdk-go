package holon_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	holon "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type caller interface {
	CallTool(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error)
}

var (
	object     = json.RawMessage(`{"type":"object"}`)
	dependency = &holon.Dependency{Name: "peer", Tools: []*mcp.Tool{
		{Name: "contract", InputSchema: json.RawMessage(`{"type":"object","required":["id"]}`),
			OutputSchema: json.RawMessage(`{"type":["object","null"],"properties":{"id":{"type":"string"}}}`)},
		{Name: "read", InputSchema: object},
		{Name: "ship", InputSchema: object, OutputSchema: object},
		{Name: "work", InputSchema: object},
	}}

	_ caller = dependency
)

func TestDependency(t *testing.T) {
	var calls atomic.Int32
	replies := map[string]string{
		"incompatible": `{"structuredContent":{"id":1}}`,
		"missing":      `{"content":[]}`,
		"error":        `{"isError":true,"content":[{"type":"text","text":"specific failure"}]}`,
	}
	startPeer(t).AddTool(&mcp.Tool{Name: "contract", InputSchema: object}, func(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		calls.Add(1)
		var input struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(request.Params.Arguments, &input); err != nil {
			return nil, err
		}
		if input.ID == "rpc-error" {
			return nil, &jsonrpc.Error{Code: -32001, Message: "peer rejected", Data: json.RawMessage(`{"reason":"kept"}`)}
		}
		var result mcp.CallToolResult
		err := json.Unmarshal([]byte(replies[input.ID]), &result)
		return &result, err
	})
	contract := func(arguments map[string]any) (*mcp.CallToolResult, error) {
		return dependency.CallTool(t.Context(), &mcp.CallToolParams{Name: "contract", Arguments: arguments})
	}
	prepared, _ := json.Marshal(dependency.Prepare(func(client struct{ Caller caller }, ctx context.Context, id string) (*mcp.CallToolResult, error) {
		return client.Caller.CallTool(ctx, &mcp.CallToolParams{Name: "contract", Arguments: map[string]any{"id": id}})
	}, "later"))
	if !sameJSON(string(prepared), `{"app":"peer","name":"contract","arguments":{"id":"later"}}`) {
		t.Errorf("prepared call: %s", prepared)
	}
	if _, err := contract(map[string]any{}); err == nil {
		t.Error("invalid arguments accepted")
	}
	if calls.Load() != 0 {
		t.Error("a prepared call or invalid arguments contacted the peer")
	}
	for _, id := range []string{"incompatible", "missing"} {
		if _, err := contract(map[string]any{"id": id}); err == nil {
			t.Errorf("%s result accepted", id)
		}
	}
	if result, err := contract(map[string]any{"id": "error"}); err != nil || !result.IsError || !reflect.DeepEqual(result.Content, []mcp.Content{&mcp.TextContent{Text: "specific failure"}}) {
		t.Errorf("error result: %+v, %v", result, err)
	}
	_, err := contract(map[string]any{"id": "rpc-error"})
	if rpcError, ok := errors.AsType[*jsonrpc.Error](err); !ok || rpcError.Code != -32001 || string(rpcError.Data) != `{"reason":"kept"}` {
		t.Errorf("JSON-RPC error: %v", err)
	}
	if calls.Load() != 4 {
		t.Errorf("four calls reached the peer %d times", calls.Load())
	}
}

func TestElicitation(t *testing.T) {
	questions := map[string]mcp.InputRequestMap{
		"form":    {"size": &mcp.ElicitParams{Message: "Which size?"}},
		"url":     {"size": &mcp.ElicitParams{Message: "Pick a size.", URL: "https://sizes.example/pick", ElicitationID: "pick"}},
		"several": {"size": &mcp.ElicitParams{Message: "Second?"}, "color": &mcp.ElicitParams{Message: "First?"}},
		"endless": {"size": &mcp.ElicitParams{Message: "Again?"}},
		"busy":    {},
	}
	mcp.AddTool(startPeer(t), &mcp.Tool{Name: "ship"}, func(_ context.Context, request *mcp.CallToolRequest, input struct {
		Ask string `json:"ask"`
	}) (*mcp.CallToolResult, any, error) {
		capabilities := request.ClientCapabilities()
		if capabilities == nil || capabilities.Elicitation == nil || capabilities.Elicitation.Form == nil || capabilities.Elicitation.URL == nil {
			return nil, nil, &jsonrpc.Error{Code: mcp.CodeMissingRequiredClientCapabilities, Message: "elicitation is required"}
		}
		if request.Params.RequestState == "" || input.Ask == "endless" {
			return &mcp.CallToolResult{InputRequests: questions[input.Ask], RequestState: "asked"}, nil, nil
		}
		answers := mcp.InputResponseMap{}
		maps.Copy(answers, request.Params.InputResponses)
		return nil, answers, nil
	})
	var asked []string
	answering := func(answer *mcp.ElicitResult, err error) *holon.Dependency {
		return &holon.Dependency{Name: "peer", Tools: dependency.Tools, Elicit: func(_ context.Context, question *mcp.ElicitParams) (*mcp.ElicitResult, error) {
			asked = append(asked, strings.TrimSpace(question.Message+" "+question.URL))
			return answer, err
		}}
	}
	ship := func(d *holon.Dependency, ask string) (*mcp.CallToolResult, error) {
		return d.CallTool(t.Context(), &mcp.CallToolParams{Name: "ship", Arguments: map[string]any{"ask": ask}})
	}
	accepted := &mcp.ElicitResult{Action: "accept", Content: map[string]any{"size": "M"}}
	for _, test := range []struct {
		ask    string
		answer *mcp.ElicitResult
		want   string
		asked  []string
	}{
		{"form", accepted, `{"size":{"action":"accept","content":{"size":"M"}}}`, []string{"Which size?"}},
		{"form", &mcp.ElicitResult{Action: "decline"}, `{"size":{"action":"decline"}}`, []string{"Which size?"}},
		{"url", &mcp.ElicitResult{Action: "accept"}, `{"size":{"action":"accept"}}`, []string{"Pick a size. https://sizes.example/pick"}},
		{"several", &mcp.ElicitResult{Action: "cancel"}, `{"size":{"action":"cancel"},"color":{"action":"cancel"}}`, []string{"First?", "Second?"}},
		{"busy", accepted, `{}`, nil},
	} {
		asked = nil
		_, got := describe(ship(answering(test.answer, nil), test.ask))
		slices.Sort(asked)
		if !sameJSON(got, test.want) || !slices.Equal(asked, test.asked) {
			t.Errorf("answering %s with %s: %s, asked %q", test.ask, test.answer.Action, got, asked)
		}
	}

	deferred, err := ship(dependency, "form")
	if err != nil || !deferred.NeedsInput() {
		t.Fatalf("deferring: %+v, %v", deferred, err)
	}
	params := &mcp.CallToolParams{
		Name: "ship", Arguments: map[string]any{"ask": "form"}, InputResponses: mcp.InputResponseMap{"size": accepted}, RequestState: deferred.RequestState,
	}
	if _, got := describe(dependency.CallTool(t.Context(), params)); !sameJSON(got, `{"size":{"action":"accept","content":{"size":"M"}}}`) {
		t.Errorf("answering later: %s", got)
	}

	asked = nil
	if result, err := ship(answering(accepted, nil), "endless"); err != nil || !result.NeedsInput() || len(asked) < 2 {
		t.Errorf("answer limit: %d answers, %+v, %v", len(asked), result, err)
	}

	unavailable := errors.New("no one to ask")
	if _, err := ship(answering(nil, unavailable), "form"); !errors.Is(err, unavailable) {
		t.Errorf("handler error: %v", err)
	}

	params = &mcp.CallToolParams{Name: "ship", Arguments: map[string]any{"ask": "form"}}
	if _, err := answering(accepted, nil).CallTool(t.Context(), params); err != nil || params.RequestState != "" || params.InputResponses != nil {
		t.Errorf("caller's parameters changed: %+v, %v", params, err)
	}
}
