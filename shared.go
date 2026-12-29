package holon

import (
	"context"
	"os"
	"strings"
	"sync"

	"github.com/holon-sh/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type address struct{ name, endpoint, token, holon string }

var (
	sharedLock     sync.Mutex
	sharedSessions = map[address]*mcp.ClientSession{}
)

// Shared is the session with the named dependency that all of the process's calls share.
type Shared string

func (s Shared) session() (*mcp.ClientSession, error) {
	variable := protocol.DependencyEnvName(string(s))
	at := address{string(s), os.Getenv(variable), os.Getenv(strings.TrimSuffix(variable, "URL") + "TOKEN"), os.Getenv(appsURLEnv)}
	sharedLock.Lock()
	defer sharedLock.Unlock()
	if p, session, err := peerOf(sharedSessions[at]); err == nil && !p.closed.Load() {
		return session, nil
	}
	session, err := Connect(context.Background(), string(s))
	if err == nil {
		sharedSessions[at] = session
	}
	return session, err
}

func (s Shared) CallTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	session, err := s.session()
	if err != nil {
		return nil, err
	}
	return session.CallTool(ctx, params)
}
