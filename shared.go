package holon

import (
	"context"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var shared sync.Map // func() ToolCaller by address

// Shared returns the session with the named dependency that all of the process's calls share.
func Shared(name string) ToolCaller {
	at := addressOf(name)
	open, _ := shared.LoadOrStore(at, sync.OnceValue(func() ToolCaller {
		session, err := at.connect(context.Background())
		if err != nil {
			return toolCallerFunc(func(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error) { return nil, err })
		}
		return session
	}))
	return open.(func() ToolCaller)()
}
