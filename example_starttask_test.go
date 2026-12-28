package holon_test

import (
	"cmp"
	"context"
	"log"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// An app that calls tools it knows only by name, as an engine for workflows does, keeps the ID of a task, so that it
// can ask about the task later, also from another process.
func ExampleStartTask() {
	ctx := holon.AsApp(context.Background())
	session, err := holon.Connect(ctx, "agent")
	if err != nil {
		log.Fatal(err)
	}
	defer session.Close()
	asIs := func(result *mcp.CallToolResult) (*mcp.CallToolResult, error) { return result, nil }

	started, err := holon.StartTask(ctx, session, "run", map[string]any{"prompt": "Summarize today's orders."}, asIs)
	if err != nil {
		log.Fatal(err)
	}
	if started.ID() == "" { // The app answered with the result and no task, as CallTool returns it.
		result, _ := started.Result(ctx)
		log.Print(result.IsError, result.StructuredContent)
		return
	}
	id := started.ID() // Save it.

	// Later: ask as often as the app wants to be asked, for as long as it says that it is at work.
	task := holon.TaskOf(session, "run", id, asIs)
	for {
		state, err := task.Status(ctx)
		if err != nil {
			log.Fatal(err)
		}
		if state.Status != holon.TaskWorking {
			log.Print(state.Status, state.Message, state.Value)
			return
		}
		time.Sleep(cmp.Or(state.PollInterval, time.Second))
	}
}
