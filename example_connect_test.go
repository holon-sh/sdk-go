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

	// Requests can share a session, so connect once, when the app starts.
	session, err := holon.Connect(ctx, "huggingface")
	if err != nil {
		log.Fatal(err)
	}
	defer session.Close()

	type input struct {
		Query string `json:"query"`
	}
	search := func(ctx context.Context, in input) (string, error) {
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "hub_repo_search", Arguments: in})
		if err != nil {
			return "", err
		}
		for _, content := range result.Content {
			if text, ok := content.(*mcp.TextContent); ok && !result.IsError {
				return text.Text, nil
			}
		}
		return "", errors.New("hub_repo_search failed")
	}

	app := holon.MustNewApp(holon.AppConfig{
		Name:        "com.example/models",
		Version:     "0.1.0",
		Description: "Find models",
	})
	// A request's context carries its caller, so this function searches for whoever calls it.
	app.Fn.Read("Search for models.", search, holon.WithName("searchModels"))
	// AsApp leaves the caller out, here because the answer is the same for everyone.
	app.Fn.Read("List Llama models.", func(ctx context.Context, _ holon.NoInput) (string, error) {
		return search(holon.AsApp(ctx), input{Query: "llama"})
	}, holon.WithName("listLlamaModels"))

	if err := app.Serve(ctx); err != nil {
		log.Fatal(err)
	}
}
