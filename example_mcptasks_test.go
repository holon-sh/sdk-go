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
func ExampleMCPTasks() {
	ctx := context.Background() // No request, so these calls are the app's own.
	session, err := holon.Connect(ctx, "agent")
	if err != nil {
		log.Fatal(err)
	}
	tasks := holon.MCPTasks{Caller: session}

	result, task, err := tasks.Start(ctx, &mcp.CallToolParams{Name: "run", Arguments: map[string]any{"prompt": "Summarize today's orders."}})
	if err != nil {
		log.Fatal(err)
	}
	if task == nil { // The server answered with the result, as CallTool returns it.
		log.Print(result.IsError, result.StructuredContent)
		return
	}
	id := task.TaskID // Save it.

	// Later: ask as often as the server wants to be asked, for as long as it is at work.
	for {
		task, err := tasks.Get(ctx, id)
		if err != nil {
			log.Fatal(err)
		}
		if task.Status != holon.TaskWorking {
			log.Print(task.Status, task.StatusMessage, task.Result, task.Error)
			return
		}
		time.Sleep(cmp.Or(time.Duration(task.PollIntervalMs)*time.Millisecond, time.Second))
	}
}
