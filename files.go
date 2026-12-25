package holon

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/holon-sh/sdk-go/internal/file"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxFileBytes     = 8 << 20
	maxFileBodyBytes = mcp.DefaultMaxRequestBodyBytes + (maxFileBytes+2)/3*4

	fileKeyword = "x-mcp-file"
)

var fileServers sync.Map

var acceptEntry = regexp.MustCompile(`^(\.[^\s/]+|[^\s/*]+/(\*|[^\s/*]+))$`)

type fileRules struct {
	Accept  []string `json:"accept,omitempty"`
	MaxSize int64    `json:"maxSize,omitempty"`
}

func (r fileRules) accepts(mimeType, name string) bool {
	claimed, _, _ := mime.ParseMediaType(mimeType)
	major, _, _ := strings.Cut(claimed, "/")
	return len(r.Accept) == 0 || slices.ContainsFunc(r.Accept, func(accepted string) bool {
		accepted = strings.ToLower(accepted)
		return accepted == claimed || accepted == major+"/*" ||
			strings.HasPrefix(accepted, ".") && strings.HasSuffix(strings.ToLower(name), accepted)
	})
}

func takesFile(schema *jsonschema.Schema) bool {
	return schema != nil && (schema.Extra[fileKeyword] != nil || takesFile(schema.Items) || takesFile(schema.AdditionalProperties) ||
		slices.ContainsFunc(slices.Collect(maps.Values(schema.Properties)), takesFile))
}

func fileRulesAt(schema *jsonschema.Schema, at jsontext.Pointer) fileRules {
	for token := range at.Tokens() {
		schema = cmp.Or(schema.Properties[token], schema.Items, schema.AdditionalProperties)
	}
	return schema.Extra[fileKeyword].(fileRules)
}

func fileSchema() jsonschema.Schema {
	return jsonschema.Schema{
		Type:  "object",
		Extra: map[string]any{fileKeyword: fileRules{}},
		Properties: map[string]*jsonschema.Schema{
			"id":       {Type: "string", MinLength: new(1), MaxLength: new(128)},
			"name":     {Type: "string"},
			"mimeType": {Type: "string"},
			"size":     {Type: "integer", Minimum: new(0.0)},
			"digest": {
				Type:       "object",
				Properties: map[string]*jsonschema.Schema{"algorithm": {Const: new(any("sha-256"))}, "value": {Type: "string"}},
				Required:   []string{"algorithm", "value"},
			},
			"data": {Type: "string"},
		},
		Required: []string{"id", "mimeType", "size"},
	}
}

func applyFileTags(sf reflect.StructField, prop *jsonschema.Schema, where string) error {
	accept, accepts := sf.Tag.Lookup("accept")
	maxSize, limits := sf.Tag.Lookup("maxSize")
	if !accepts && !limits {
		return nil
	}
	held := cmp.Or(prop.Items, prop)
	if held.Extra[fileKeyword] == nil {
		return fmt.Errorf("holon: %s tags `accept` and `maxSize` apply only to files", where)
	}
	var rules fileRules
	if accepts {
		rules.Accept = strings.Split(accept, ",")
		if slices.ContainsFunc(rules.Accept, func(entry string) bool { return !acceptEntry.MatchString(entry) }) {
			return fmt.Errorf("holon: %s invalid `accept` %q", where, accept)
		}
	}
	if limits {
		var err error
		if rules.MaxSize, err = strconv.ParseInt(maxSize, 10, 64); err != nil || rules.MaxSize < 1 {
			return fmt.Errorf("holon: %s invalid `maxSize` %q", where, maxSize)
		}
	}
	held.Extra = map[string]any{fileKeyword: rules}
	return nil
}

func (a *App) offerFiles(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		result, err := next(ctx, method, req)
		if err != nil {
			return nil, err
		}
		switch r := result.(type) {
		case *mcp.DiscoverResult:
			if _, ok := fileServers.Load(a.server); ok {
				r.Capabilities.AddExtension(file.Extension, map[string]any{"maxInlineBytes": maxFileBytes})
			}
		case *mcp.ListToolsResult:
			if client := req.(*mcp.ListToolsRequest).ClientCapabilities(); client != nil {
				if _, declared := file.Declared(client.Extensions); declared {
					break
				}
			}
			r.Tools = slices.DeleteFunc(r.Tools, func(tool *mcp.Tool) bool {
				takesFiles, _ := a.functions.Load(tool.Name)
				return takesFiles == true
			})
		}
		return result, nil
	}
}

func fileUnmarshalers(schema *jsonschema.Schema, readable *bool) *jsonv2.Unmarshalers {
	seen, total := map[string]bool{}, 0
	return jsonv2.JoinUnmarshalers(jsonv2.UnmarshalFromFunc(func(d *jsontext.Decoder, dst *file.File) error {
		var sent file.Input
		if err := jsonv2.UnmarshalDecode(d, &sent, json.ParseBytesWithLooseRFC4648(false)); err != nil {
			return err
		}
		total += len(sent.Data)
		rules := fileRulesAt(schema, d.StackPointer())
		switch {
		case seen[sent.ID]:
			return fmt.Errorf("another file has the id %q", sent.ID)
		case rules.MaxSize > 0 && sent.Size > rules.MaxSize:
			return fmt.Errorf("%d bytes is over the maximum of %d", sent.Size, rules.MaxSize)
		case !rules.accepts(sent.MIMEType, sent.Name):
			return fmt.Errorf("%s is not one of %s", sent.MIMEType, strings.Join(rules.Accept, ", "))
		case sent.Data == nil && sent.Size > 0:
			return fmt.Errorf("files are taken only inline, up to %d bytes in total", maxFileBytes)
		case int64(len(sent.Data)) != sent.Size:
			return fmt.Errorf("data holds %d bytes, and size says %d", len(sent.Data), sent.Size)
		case total > maxFileBytes:
			return fmt.Errorf("files are over %d bytes in total", maxFileBytes)
		}
		seen[sent.ID] = true
		*dst = file.New(sent.Name, sent.MIMEType, sent.Size, func(context.Context) (io.ReadCloser, error) {
			if !*readable {
				return nil, errors.New("holon: a file can be read only while its function runs")
			}
			return io.NopCloser(bytes.NewReader(sent.Data)), nil
		})
		return nil
	}), inputUnmarshalers)
}

func embedFile(ctx context.Context, tool string, returned file.File, format func(any) string) (*mcp.CallToolResult, error) {
	body, err := returned.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	if returned.Size > maxFileBytes {
		return nil, &ToolError{Message: fmt.Sprintf("%s ran, but the file it returned is %d bytes, over the %d a result can hold.", tool, returned.Size, maxFileBytes)}
	}
	data, err := file.ReadExactly(body, returned.Size)
	if err != nil {
		return nil, err
	}
	name := cmp.Or(returned.Name, "file")
	text := fmt.Sprintf("%s (%s, %d bytes)", name, returned.MIMEType, returned.Size)
	if format != nil {
		text = format(returned)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}, &mcp.EmbeddedResource{
		Resource: &mcp.ResourceContents{URI: "file:///" + url.PathEscape(name), MIMEType: returned.MIMEType, Blob: data},
	}}}, nil
}
