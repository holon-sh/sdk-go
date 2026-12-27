// Package holon is the Go runtime for Holon apps, MCP servers that run on the Holon platform.
//
// Its import path does not end in its name, so import it as
//
//	import holon "github.com/holon-sh/sdk-go"
//
// An app is made with [NewApp], declares functions through [App.Fn], tasks through [App.Task], and event sources
// through [App.Event], and is served with [App.Serve]. [Fn] declares reads, which change nothing, and writes, which
// may destroy something unless chained with [WriteFn.NonDestructive]. A function learns who called it from [Context]
// or [Owner]. Callers see an error a function returns only if it is a [ToolError]; any other is redacted. If an input
// type has a Validate() error method, it runs before the function, and callers see its error.
//
// Every read can be watched: a watcher reads again when a write ends or the app calls [App.Changed].
//
// [Connect] opens a session with an MCP server the app requires, and [ActAs] and [AsApp] choose whom its calls are
// made for. Through the clients that "holon types generate" writes, a session also starts another app's tasks
// ([StartTask], [TaskOf]), watches its reads ([Watch]), and subscribes to its events ([EventNow], [SubscribeEvent]).
//
// Package [github.com/holon-sh/sdk-go/holontest] calls an app's functions and tasks in tests.
package holon
