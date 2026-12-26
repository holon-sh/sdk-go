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
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"weak"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/holon-sh/sdk-go/internal/file"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const fileKeyword = "x-mcp-file"

var fileApps sync.Map

var acceptEntry = regexp.MustCompile(`^(\.[^\s/]+|[^\s/*]+/(\*|[^\s/*]+))$`)

type fileRules struct {
	Accept  []string `json:"accept,omitempty"`
	MaxSize int64    `json:"maxSize"`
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

func inlineBytes(schema *jsonschema.Schema, where string) (float64, error) {
	if schema == nil {
		return 0, nil
	}
	if rules, ok := schema.Extra[fileKeyword].(fileRules); ok {
		if rules.MaxSize == 0 {
			return 0, fmt.Errorf("holon: %s is a file with no largest size; state it in bytes in its field's `maxSize` tag", where)
		}
		return float64(rules.MaxSize), nil
	}
	if each, err := inlineBytes(schema.AdditionalProperties, where); each > 0 || err != nil {
		return 0, fmt.Errorf("holon: %s is a map of files, which has no largest length; use a slice with a `maxItems` tag", where)
	}
	total, err := inlineBytes(schema.Items, where+"[]")
	switch {
	case err != nil:
		return 0, err
	case total > 0 && schema.MaxItems == nil:
		return 0, fmt.Errorf("holon: %s holds files and has no largest length; state it in its field's `maxItems` tag", where)
	case total > 0:
		total *= float64(*schema.MaxItems)
	}
	for _, name := range slices.Sorted(maps.Keys(schema.Properties)) {
		each, err := inlineBytes(schema.Properties[name], where+"."+name)
		if err != nil {
			return 0, err
		}
		total += each
	}
	if total > maxExactJSONInt {
		return 0, fmt.Errorf("holon: %s takes more than %d bytes of files", where, maxExactJSONInt)
	}
	return total, nil
}

func (a *App) maxInlineBytes() (largest int64) {
	a.functions.Range(func(_, function any) bool {
		largest = max(largest, function.(offered).inline)
		return true
	})
	return largest
}

func fileRulesAt(schema *jsonschema.Schema, at jsontext.Pointer) fileRules {
	for token := range at.Tokens() {
		schema = cmp.Or(schema.Properties[token], schema.Items)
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
		return fmt.Errorf("holon: %s tags `accept` and `maxSize` apply only to a file or a slice of files", where)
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
			if largest := a.maxInlineBytes(); largest > 0 {
				r.Capabilities.AddExtension(file.Extension, map[string]any{"maxInlineBytes": largest})
			}
			if len(a.events()) > 0 {
				r.Capabilities.AddExtension(eventsExtension, nil)
			}
		case *mcp.ListToolsResult:
			if client := req.(*mcp.ListToolsRequest).ClientCapabilities(); client != nil {
				if _, declared := file.Declared(client.Extensions); declared {
					break
				}
			}
			r.Tools = withoutFiles(r.Tools)
		}
		return result, nil
	}
}

func withoutFiles(tools []*mcp.Tool) []*mcp.Tool {
	listed := []*mcp.Tool{}
	for _, tool := range tools {
		if input, ok := tool.InputSchema.(*jsonschema.Schema); ok {
			takesFile := func(name string) bool {
				inline, _ := inlineBytes(input.Properties[name], name)
				return inline > 0
			}
			if slices.ContainsFunc(input.Required, takesFile) {
				continue
			}
			variant, rest := *tool, *input
			rest.Properties = maps.Clone(input.Properties)
			maps.DeleteFunc(rest.Properties, func(name string, _ *jsonschema.Schema) bool { return takesFile(name) })
			variant.InputSchema = &rest
			tool = &variant
		}
		listed = append(listed, tool)
	}
	return listed
}

func fileUnmarshalers(schema *jsonschema.Schema, readable *bool) *jsonv2.Unmarshalers {
	seen := map[string]bool{}
	return jsonv2.JoinUnmarshalers(jsonv2.UnmarshalFromFunc(func(d *jsontext.Decoder, dst *file.File) error {
		var sent file.Input
		if err := jsonv2.UnmarshalDecode(d, &sent, json.ParseBytesWithLooseRFC4648(false)); err != nil {
			return err
		}
		rules := fileRulesAt(schema, d.StackPointer())
		switch {
		case seen[sent.ID]:
			return fmt.Errorf("another file has the id %q", sent.ID)
		case sent.Size > rules.MaxSize:
			return fmt.Errorf("%d bytes is over the maximum of %d", sent.Size, rules.MaxSize)
		case !rules.accepts(sent.MIMEType, sent.Name):
			return fmt.Errorf("%s is not one of %s", sent.MIMEType, strings.Join(rules.Accept, ", "))
		case sent.Data == nil && sent.Size > 0:
			return errors.New("the file has no data, and files are taken only inline")
		case int64(len(sent.Data)) != sent.Size:
			return fmt.Errorf("data holds %d bytes, and size says %d", len(sent.Data), sent.Size)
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

func embedFile(ctx context.Context, returned file.File, format func(any) string) (*mcp.CallToolResult, error) {
	data, err := file.Read(ctx, returned)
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

func registerFileApp(app *App) {
	key := weak.Make(app.server)
	if _, loaded := fileApps.LoadOrStore(key, weak.Make(app)); !loaded {
		runtime.AddCleanup(app.server, func(key weak.Pointer[mcp.Server]) { fileApps.Delete(key) }, key)
	}
}

func appMaxInlineBytes(server *mcp.Server) int64 {
	if entry, ok := fileApps.Load(weak.Make(server)); ok {
		if app := entry.(weak.Pointer[App]).Value(); app != nil {
			return app.maxInlineBytes()
		}
	}
	return 0
}
