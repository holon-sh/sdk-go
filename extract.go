package holon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	extractEnv           = "HOLON_EXTRACT"
	extractExtensionsEnv = "HOLON_EXTRACT_EXTENSIONS"
	uiExtension          = "io.modelcontextprotocol/ui"
	eventsExtension      = "io.modelcontextprotocol/events"
)

type extractedCatalog struct {
	ServerInfo   *mcp.Implementation      `json:"serverInfo"`
	Capabilities *mcp.ServerCapabilities  `json:"capabilities"`
	Lists        map[string]extractedList `json:"lists"`
}

type extractedList struct {
	Pages []json.RawMessage `json:"pages,omitempty"`
	Error string            `json:"error,omitempty"`
}

type extractListEventsParams struct {
	mcp.ParamsBase
	Cursor string `json:"cursor,omitempty"`
}

type extractListEventsResult struct {
	mcp.ResultBase
	Events     []json.RawMessage `json:"events"`
	NextCursor string            `json:"nextCursor,omitempty"`
}

func parseExtractExtensions(raw string) (map[string]any, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]any{uiExtension: map[string]any{}}, nil
	}
	var ext map[string]any
	if err := json.Unmarshal([]byte(raw), &ext); err != nil || ext == nil {
		return nil, fmt.Errorf("holon: %s must be a JSON object", extractExtensionsEnv)
	}
	for k, v := range ext {
		if v == nil {
			ext[k] = map[string]any{}
		}
	}
	return ext, nil
}

func extractCatalog(ctx context.Context, server *mcp.Server, w io.Writer, rawExtensions string) error {
	if server == nil {
		return errors.New("holon: server is nil")
	}
	extensions, err := parseExtractExtensions(rawExtensions)
	if err != nil {
		return err
	}

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		return err
	}
	defer ss.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "holon-extract", Version: "0.1.0"}, &mcp.ClientOptions{
		Capabilities: &mcp.ClientCapabilities{Extensions: extensions},
	})
	if err := mcp.AddSendingCustomMethod[*extractListEventsParams, *extractListEventsResult](client, "events/list"); err != nil {
		return err
	}
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		return err
	}
	defer cs.Close()

	initRes := cs.InitializeResult()
	catalog := extractedCatalog{
		Lists: make(map[string]extractedList, 4),
	}
	if initRes != nil {
		catalog.ServerInfo = initRes.ServerInfo
		catalog.Capabilities = initRes.Capabilities
	}

	methods := []struct {
		name string
		call func(cursor string) (page any, nextCursor string, err error)
	}{
		{
			name: "tools/list",
			call: func(cursor string) (any, string, error) {
				res, err := cs.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
				if err != nil {
					return nil, "", err
				}
				return res, res.NextCursor, nil
			},
		},
		{
			name: "resources/list",
			call: func(cursor string) (any, string, error) {
				res, err := cs.ListResources(ctx, &mcp.ListResourcesParams{Cursor: cursor})
				if err != nil {
					return nil, "", err
				}
				return res, res.NextCursor, nil
			},
		},
		{
			name: "resources/templates/list",
			call: func(cursor string) (any, string, error) {
				res, err := cs.ListResourceTemplates(ctx, &mcp.ListResourceTemplatesParams{Cursor: cursor})
				if err != nil {
					return nil, "", err
				}
				return res, res.NextCursor, nil
			},
		},
		{
			name: "prompts/list",
			call: func(cursor string) (any, string, error) {
				res, err := cs.ListPrompts(ctx, &mcp.ListPromptsParams{Cursor: cursor})
				if err != nil {
					return nil, "", err
				}
				return res, res.NextCursor, nil
			},
		},
	}

	if catalog.Capabilities != nil && catalog.Capabilities.Extensions[eventsExtension] != nil {
		methods = append(methods, struct {
			name string
			call func(cursor string) (page any, nextCursor string, err error)
		}{
			name: "events/list",
			call: func(cursor string) (any, string, error) {
				res, err := mcp.CallCustomMethod[*extractListEventsParams, *extractListEventsResult](
					ctx, cs, "events/list", &extractListEventsParams{Cursor: cursor},
				)
				if err != nil {
					return nil, "", err
				}
				return res, res.NextCursor, nil
			},
		})
	}

	for _, m := range methods {
		list, err := extractPages(ctx, m.call)
		if err != nil {
			return err
		}
		catalog.Lists[m.name] = list
	}

	return json.NewEncoder(w).Encode(catalog)
}

func extractPages(ctx context.Context, call func(cursor string) (any, string, error)) (extractedList, error) {
	var pages []json.RawMessage
	seen := map[string]bool{}
	for cursor := ""; ; {
		res, nextCursor, err := call(cursor)
		if err != nil {
			if ctx.Err() != nil {
				return extractedList{}, ctx.Err()
			}
			return extractedList{Error: err.Error()}, nil
		}
		data, err := json.Marshal(res)
		if err != nil {
			return extractedList{}, err
		}
		pages = append(pages, data)
		if nextCursor == "" {
			return extractedList{Pages: pages}, nil
		}
		if seen[nextCursor] {
			return extractedList{Error: fmt.Sprintf("repeated pagination cursor %q", nextCursor)}, nil
		}
		seen[nextCursor] = true
		cursor = nextCursor
	}
}
