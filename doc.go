// Package holon is the Go runtime for Holon apps, MCP servers that run on the Holon platform.
//
// Its import path does not end in its name, so import it as
//
//	import holon "github.com/holon-sh/sdk-go"
//
// An app is made with [NewApp], declares the functions it offers through [App.Fn], and is served with [App.Serve].
// [Fn] says how to declare a function as a read, which changes nothing, or as a write, which may destroy something
// unless it has [WithNonDestructive]. A function learns who called it from [Context]. Callers see an error a function
// returns only if it is a [ToolError]; any other is redacted.
//
// [Connect] opens a session with an MCP server the app requires, and [ActAs] and [AsApp] choose whom its calls are
// made for. Package [github.com/holon-sh/sdk-go/holontest] calls an app's functions in tests.
package holon
