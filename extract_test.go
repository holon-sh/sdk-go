package holon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	holon "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type catalogEnvelope struct {
	ServerInfo   mcp.Implementation      `json:"serverInfo"`
	Capabilities *mcp.ServerCapabilities `json:"capabilities"`
	Lists        map[string]struct {
		Pages []json.RawMessage `json:"pages"`
		Error string            `json:"error"`
	} `json:"lists"`
}

func runExtract(t *testing.T, server *mcp.Server, opts ...holon.Option) ([]byte, error) {
	t.Helper()
	t.Setenv("HOLON_EXTRACT", "1")
	// Force an invalid bind address so any accidental TCP listen attempt fails immediately.
	t.Setenv("HOST", "invalid host:::")
	t.Setenv("PORT", "not-a-port")

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	var out bytes.Buffer
	copied := make(chan error, 1)
	go func() {
		_, err := io.Copy(&out, r)
		copied <- err
	}()

	serveErr := holon.Serve(t.Context(), server, opts...)
	_ = w.Close()
	os.Stdout = orig
	if copyErr := <-copied; copyErr != nil {
		t.Fatal(copyErr)
	}
	_ = r.Close()
	return out.Bytes(), serveErr
}

func TestServeExtractCatalog(t *testing.T) {
	var (
		mu             sync.Mutex
		seenExtensions map[string]any
	)
	caps := &mcp.ServerCapabilities{}
	caps.AddExtension("io.modelcontextprotocol/ui", nil)

	server := mcp.NewServer(&mcp.Implementation{
		Name:        "com.example/catalog",
		Version:     "1.2.3",
		Description: "Catalog test server",
		Title:       "Catalog",
		WebsiteURL:  "https://example.com",
	}, &mcp.ServerOptions{
		PageSize:     1, // Forces multi-page pagination for tools/list.
		Capabilities: caps,
	})
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/list" {
				if sr, ok := req.(*mcp.ListToolsRequest); ok && sr.ClientCapabilities() != nil {
					mu.Lock()
					seenExtensions = sr.ClientCapabilities().Extensions
					mu.Unlock()
				}
			}
			return next(ctx, method, req)
		}
	})

	type echoIn struct {
		Text string `json:"text"`
	}
	type echoOut struct {
		Echo string `json:"echo"`
	}
	mcp.AddTool(server, &mcp.Tool{Name: "alpha", Description: "First tool"}, func(_ context.Context, _ *mcp.CallToolRequest, in echoIn) (*mcp.CallToolResult, echoOut, error) {
		return nil, echoOut{Echo: in.Text}, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "beta", Description: "Second tool"}, func(_ context.Context, _ *mcp.CallToolRequest, in echoIn) (*mcp.CallToolResult, echoOut, error) {
		return nil, echoOut{Echo: in.Text}, nil
	})
	server.AddResource(&mcp.Resource{URI: "ui://page", Name: "Page", MIMEType: "text/html;profile=mcp-app"}, func(_ context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{}, nil
	})
	server.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: "items://{id}", Name: "Item"}, func(_ context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{}, nil
	})
	server.AddPrompt(&mcp.Prompt{Name: "summarize", Description: "Summarize text"}, func(_ context.Context, _ *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{}, nil
	})

	raw, err := runExtract(t, server)
	if err != nil {
		t.Fatalf("Serve(HOLON_EXTRACT=1): %v", err)
	}

	var got catalogEnvelope
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("invalid catalog JSON: %v\n%s", err, raw)
	}
	if got.ServerInfo.Name != "com.example/catalog" || got.ServerInfo.Version != "1.2.3" || got.ServerInfo.Description != "Catalog test server" {
		t.Fatalf("unexpected serverInfo: %+v", got.ServerInfo)
	}
	if got.Capabilities == nil || got.Capabilities.Extensions["io.modelcontextprotocol/ui"] == nil {
		t.Fatalf("expected ui server capability extension, got %+v", got.Capabilities)
	}

	// Tools were paginated with PageSize=1 across 2 pages.
	toolsList := got.Lists["tools/list"]
	if toolsList.Error != "" || len(toolsList.Pages) != 2 {
		t.Fatalf("tools/list: error=%q pages=%d", toolsList.Error, len(toolsList.Pages))
	}
	var toolNames []string
	for _, p := range toolsList.Pages {
		var page mcp.ListToolsResult
		if err := json.Unmarshal(p, &page); err != nil {
			t.Fatal(err)
		}
		for _, tool := range page.Tools {
			toolNames = append(toolNames, tool.Name)
		}
	}
	if len(toolNames) != 2 || toolNames[0] != "alpha" || toolNames[1] != "beta" {
		t.Fatalf("paginated tools = %v, want [alpha beta]", toolNames)
	}

	for _, method := range []string{"resources/list", "resources/templates/list", "prompts/list"} {
		entry, ok := got.Lists[method]
		if !ok || entry.Error != "" || len(entry.Pages) != 1 {
			t.Fatalf("%s: ok=%v error=%q pages=%d", method, ok, entry.Error, len(entry.Pages))
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if seenExtensions == nil || seenExtensions["io.modelcontextprotocol/ui"] == nil {
		t.Fatalf("default extract client did not advertise io.modelcontextprotocol/ui: %+v", seenExtensions)
	}
}

func TestServeExtractExtensionsAndListErrors(t *testing.T) {
	t.Run("custom extensions env", func(t *testing.T) {
		var seen map[string]any
		server := mcp.NewServer(&mcp.Implementation{Name: "com.example/ext", Version: "0.1.0"}, nil)
		server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if method == "tools/list" {
					if sr, ok := req.(*mcp.ListToolsRequest); ok && sr.ClientCapabilities() != nil {
						seen = sr.ClientCapabilities().Extensions
					}
				}
				return next(ctx, method, req)
			}
		})
		t.Setenv("HOLON_EXTRACT_EXTENSIONS", `{"io.modelcontextprotocol/files":{},"io.modelcontextprotocol/ui":{"mimeTypes":["text/html"]}}`)
		if _, err := runExtract(t, server); err != nil {
			t.Fatalf("Serve: %v", err)
		}
		if seen["io.modelcontextprotocol/files"] == nil || seen["io.modelcontextprotocol/ui"] == nil {
			t.Fatalf("expected custom client extensions, got %+v", seen)
		}
	})

	t.Run("invalid extensions env fails", func(t *testing.T) {
		server := mcp.NewServer(&mcp.Implementation{Name: "com.example/ext", Version: "0.1.0"}, nil)
		t.Setenv("HOLON_EXTRACT_EXTENSIONS", `not-json`)
		if _, err := runExtract(t, server); err == nil {
			t.Fatal("expected error for malformed HOLON_EXTRACT_EXTENSIONS")
		}
	})

	t.Run("per-method list error captured in lists envelope", func(t *testing.T) {
		server := mcp.NewServer(&mcp.Implementation{Name: "com.example/err", Version: "0.1.0"}, nil)
		server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if method == "prompts/list" {
					return nil, errors.New("prompts unavailable")
				}
				return next(ctx, method, req)
			}
		})
		raw, err := runExtract(t, server)
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
		var got catalogEnvelope
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !strings.Contains(got.Lists["prompts/list"].Error, "prompts unavailable") || len(got.Lists["prompts/list"].Pages) != 0 {
			t.Fatalf("expected prompts/list error entry, got %+v", got.Lists["prompts/list"])
		}
		if got.Lists["tools/list"].Error != "" || len(got.Lists["tools/list"].Pages) != 1 {
			t.Fatalf("expected tools/list to succeed, got %+v", got.Lists["tools/list"])
		}
	})

	t.Run("events/list extracted when server declares events extension", func(t *testing.T) {
		type listEventsParams struct {
			mcp.ParamsBase
			Cursor string `json:"cursor,omitempty"`
		}
		type listEventsResult struct {
			mcp.ResultBase
			Events     []map[string]any `json:"events"`
			NextCursor string           `json:"nextCursor,omitempty"`
		}
		caps := &mcp.ServerCapabilities{}
		caps.AddExtension("io.modelcontextprotocol/events", nil)
		server := mcp.NewServer(&mcp.Implementation{Name: "com.example/ev", Version: "0.1.0"}, &mcp.ServerOptions{
			Capabilities: caps,
		})
		if err := mcp.AddReceivingCustomMethod(server, "events/list", func(_ context.Context, _ *mcp.ServerSession, _ *listEventsParams) (*listEventsResult, error) {
			return &listEventsResult{
				Events: []map[string]any{{"name": "order.created"}},
			}, nil
		}); err != nil {
			t.Fatal(err)
		}
		raw, err := runExtract(t, server)
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
		var got catalogEnvelope
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		ev := got.Lists["events/list"]
		if ev.Error != "" || len(ev.Pages) != 1 || !strings.Contains(string(ev.Pages[0]), `"order.created"`) {
			t.Fatalf("unexpected events/list: %+v", ev)
		}
	})
}
