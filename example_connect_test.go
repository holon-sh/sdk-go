package holon_test

import (
	"context"
	"errors"
	"log"

	holon "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The context of a call says who the call is made for. In a project, "holon types generate" writes a typed client to
// use in place of CallTool.
func ExampleConnect() {
	ctx := context.Background()

	session, err := holon.Connect(ctx, "huggingface")
	if err != nil {
		log.Fatal(err)
	}

	type input struct {
		Repos []string `json:"repo_ids" jsonschema:"such as google-bert/bert-base-uncased"`
	}
	details := func(ctx context.Context, in input) (string, error) {
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "hub_repo_details", Arguments: in})
		if err != nil {
			return "", err
		}
		for _, content := range result.Content {
			if text, ok := content.(*mcp.TextContent); ok && !result.IsError {
				return text.Text, nil
			}
		}
		return "", errors.New("hub_repo_details failed")
	}

	app := holon.NewApp(holon.AppConfig{
		Name:        "com.example/models",
		Version:     "0.1.0",
		Description: "Describe models",
	})
	// A request's context carries its caller, so this function asks for whoever calls it.
	app.Fn.Read("describe_models", "Describe models.", details)
	// An empty subject leaves the caller out, here because the answer is the same for everyone.
	app.Fn.Read("describe_bert", "Describe BERT.", func(ctx context.Context, _ struct{}) (string, error) {
		return details(holon.WithSubject(ctx, ""), input{Repos: []string{"google-bert/bert-base-uncased"}})
	})

	if err := app.Serve(ctx); err != nil {
		log.Fatal(err)
	}
}
