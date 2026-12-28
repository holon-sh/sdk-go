// Package holon is the Go runtime for Holon apps, MCP servers that run on the Holon platform.
//
// Its import path does not end in its name, so import it as
//
//	import holon "github.com/holon-sh/sdk-go"
//
// An app is made with [NewApp], declares functions through [App.Fn], tasks through [App.Task], and event sources
// through [App.Event], and is served with [App.Serve]. The guide to building one is at https://holonlabs.ai/docs/.
//
// # Functions
//
// [Fn] declares reads, which change nothing, and writes, which may destroy something unless chained with
// [WriteFn.NonDestructive]. A function takes a context and a struct, or struct{} if it needs no input, and returns a
// value and an error. [Void] adapts one that returns only an error.
//
// Callers see the input as a JSON schema, made from the struct's fields. A field has the name in its json tag, is
// optional if that says omitempty or omitzero, and is described by its jsonschema tag. The tags min, max, minLength,
// maxLength, pattern, format, minItems, maxItems and enum limit its values:
//
//	type OrderInput struct {
//		Item  string `json:"item" minLength:"1" jsonschema:"what to order"`
//		Count int    `json:"count,omitempty" min:"1" max:"100"`
//		Size  string `json:"size" enum:"small,large"`
//	}
//
// If the type has a Validate() error method, it runs after those checks and before the function, and callers see its
// error. Of the errors that the function itself returns, they see only a [ToolError]. Any other is written to the app's
// logs, and callers get an ID to find it by.
//
// Package [github.com/holon-sh/sdk-go/files] has the types of a function that takes or returns files.
//
// # Who called
//
// A function learns who called it from [Context], or from [Owner] for a name under which to keep what belongs to
// them.
//
// # Tasks
//
// A task is work that goes on after the call that started it, such as an export or an agent's run. [App.Task] goes around
// two functions of the app: the one that starts the work and returns a job at once, and the read that returns a job by its
// ID. The job has a [TaskID] and a [TaskState], which says how the work is:
//
//	get := app.Fn.Read("get_run", "Look at a run.", getRun)
//	run := app.Fn.Write("run_workflow", "Run a workflow once a person approves it.", runWorkflow)
//	app.Task(run, get).
//		Update("answer_run", "Answer a run that waits.", answerRun).
//		Cancel("cancel_run", "Cancel a run.", cancelRun)
//
// The work is the app's own. Neither Holon nor this package keeps a record of it, starts it again after a deploy, or ends
// it, so keep the job in a database.
//
// A client that knows MCP's tasks gets a task, and MCP's calls for it run the same functions: tasks/get runs get_run,
// tasks/update runs answer_run, and tasks/cancel runs cancel_run. Any other client gets the job, and calls the functions
// itself. Either way a job is only for whoever started it.
//
// A job that needs a person has the state that [NewTaskQuestion] returns. Where the client can show a form, the person
// answers it there. Otherwise the agent asks them, and passes the answer on.
//
// # Watching
//
// Every read can be watched, with nothing declared: a watcher reads again when a write ends or the app calls
// [App.Changed].
//
// # Calling other apps
//
// [Connect] opens a session with an MCP server that the app's server.json requires. "holon types generate" writes a
// typed client for it into the package holon/<name> of the app's module, with these methods for a function orders, a
// task export_orders and an event order_placed:
//
//	session, err := holon.Connect(ctx, "shop")
//	if err != nil {
//		return err
//	}
//	defer session.Close()
//	client := shop.Client{Caller: session}
//
//	// Call a function, or run a task to its end.
//	orders, err := client.Orders(ctx, shop.OrdersInput{})
//	export, err := client.ExportOrders(ctx, shop.ExportOrdersInput{})
//
//	// Start a task, and come back to it later by its ID.
//	started, err := client.StartExportOrders(ctx, shop.ExportOrdersInput{})
//	export, err = client.ExportOrdersTask(started.ID()).Result(ctx)
//
//	// Get a read's answer now and each time it changes.
//	for orders, err := range client.WatchOrders(ctx, shop.OrdersInput{}) {
//	}
//
//	// Get the events after a cursor. Save event.Cursor to go on from there.
//	since, err := client.OrderPlacedNow(ctx, shop.OrderPlacedInput{Store: "berlin"})
//	for event, err := range client.SubscribeOrderPlaced(ctx, shop.OrderPlacedInput{Store: "berlin"}, since) {
//	}
//
// They return a [Task] and an [Event], and are built on [StartTask], [TaskOf], [Watch], [EventNow] and [SubscribeEvent].
// For a server without a generated client, [MCPTasks] has MCP's own task calls.
//
// A call is made for whoever made the request that ctx belongs to, until that request ends and for at most five
// minutes. [ActAs] and [AsApp] choose someone else, or no one.
//
// # Testing
//
// Package [github.com/holon-sh/sdk-go/holontest] calls an app's functions and tasks in tests.
package holon
