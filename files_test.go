package holon_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/ext/files"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const extension = "io.modelcontextprotocol/files"

type filing struct {
	Folder string       `json:"folder"`
	Report files.File   `json:"report" accept:"application/pdf,.pdf" maxSize:"1048576"`
	Photos []files.File `json:"photos,omitempty" accept:"image/*" maxSize:"4" maxItems:"2"`
}

type scan struct {
	Pages []struct {
		Front files.File `json:"front" maxSize:"1000000"`
		Back  files.File `json:"back" maxSize:"500000"`
	} `json:"pages" maxItems:"3"`
}

type filed struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Body string `json:"body"`
}

type export struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Size int64  `json:"size"`
}

func content(size int) string {
	return strings.Repeat("orders,", size/7+1)[:size]
}

func contents(ctx context.Context, f files.File) (string, error) {
	body, err := f.Open(ctx)
	if err != nil {
		return "", err
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	return string(data), err
}

func fileReport(ctx context.Context, in filing) (filed, error) {
	body, err := contents(ctx, in.Report)
	return filed{in.Report.Name, in.Report.MIMEType, body}, err
}

func exportOrders(_ context.Context, in export) (files.File, error) {
	return files.Reader(in.Name, in.Type, in.Size, strings.NewReader(content(int(in.Size)))), nil
}

func connect(t *testing.T, client *holontest.Client) *mcp.ClientSession {
	t.Helper()
	session, err := client.RawSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func connectApp(t *testing.T, app *holon.App, opts ...holon.ConnectOption) *mcp.ClientSession {
	t.Helper()
	origin, _ := serve(t.Context(), t, app.Server())
	t.Setenv("REPORTS_MCP_URL", origin+"/mcp")
	return open(t, "reports", opts...)
}

var undeclared = mcp.Meta{mcp.MetaKeyClientCapabilities: map[string]any{}}

func sent(id, name, mimeType string, size int, data any) map[string]any {
	return map[string]any{"id": id, "name": name, "mimeType": mimeType, "size": size, "data": data}
}

func text(result *mcp.CallToolResult) string {
	return result.Content[0].(*mcp.TextContent).Text
}

func TestListedFileFunctions(t *testing.T) {
	app := orders("")
	app.Fn.Read("File a report.", fileReport)
	app.Fn.Read("Export orders.", exportOrders)
	app.Fn.Read("Scan pages.", func(context.Context, scan) (string, error) { return "", nil }, holon.WithName("scan"))
	app.Fn.Write("Add a note.", func(holon.WriteContext, struct {
		Text   string       `json:"text"`
		Order  string       `json:"order,omitempty"`
		Label  files.File   `json:"label,omitzero" maxSize:"4"`
		Photos []files.File `json:"photos,omitempty" maxSize:"4" maxItems:"2"`
	}) (filed, error) {
		return filed{}, nil
	}, holon.WithName("note"), holon.WithTitle("Note"))
	session := connect(t, holontest.New(t, app))
	if got, _ := json.Marshal(session.InitializeResult().Capabilities.Extensions[extension]); string(got) != `{"maxInlineBytes":4500000}` {
		t.Errorf("settings = %s", got)
	}
	listed, err := session.ListTools(t.Context(), nil)
	if err != nil || len(listed.Tools) != 4 {
		t.Fatalf("tools = %+v, %v", listed, err)
	}
	const shape = `"properties":{"data":{"type":"string"},"digest":{"type":"object","properties":{"algorithm":{"const":"sha-256"},"value":{"type":"string"}},"required":["algorithm","value"]},` +
		`"id":{"type":"string","minLength":1,"maxLength":128},"mimeType":{"type":"string"},"name":{"type":"string"},"size":{"type":"integer","minimum":0}},"required":["id","mimeType","size"]`
	var want any
	if err := json.Unmarshal([]byte(`{"type":"object","additionalProperties":false,"required":["folder","report"],"properties":{"folder":{"type":"string"},`+
		`"report":{"type":"object","x-mcp-file":{"accept":["application/pdf",".pdf"],"maxSize":1048576},`+shape+`},`+
		`"photos":{"type":["null","array"],"maxItems":2,"items":{"type":"object","x-mcp-file":{"accept":["image/*"],"maxSize":4},`+shape+`}}}}`), &want); err != nil {
		t.Fatal(err)
	}
	if got, _ := json.Marshal(listed.Tools[1].InputSchema); !reflect.DeepEqual(listed.Tools[1].InputSchema, want) {
		t.Errorf("input schema = %s", got)
	}
	if exports := listed.Tools[0]; exports.OutputSchema != nil || exports.Meta["sh.holon/fn"].(map[string]any)["output"] != "file" {
		t.Errorf("a function that returns a file = %+v", exports)
	}
	note := *listed.Tools[2]
	note.InputSchema = map[string]any{
		"type": "object", "additionalProperties": false, "required": []any{"text"},
		"properties": map[string]any{"text": map[string]any{"type": "string"}, "order": map[string]any{"type": "string"}},
	}
	revised := map[string]any{"extensions": map[string]any{extension: map[string]any{"revision": "2"}}}
	for _, tc := range []struct {
		meta mcp.Meta
		want []*mcp.Tool
	}{
		{undeclared, []*mcp.Tool{listed.Tools[0], &note}},
		{mcp.Meta{mcp.MetaKeyClientCapabilities: revised}, []*mcp.Tool{listed.Tools[0], &note}},
		{nil, listed.Tools},
	} {
		again, err := session.ListTools(t.Context(), &mcp.ListToolsParams{Meta: tc.meta})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(again.Tools, tc.want) {
			got, _ := json.Marshal(again.Tools)
			t.Errorf("tools for %v = %s", tc.meta, got)
		}
	}
}

func TestWithoutFilesNestedAndZeroLimit(t *testing.T) {
	type optDetails struct {
		Title string      `json:"title"`
		Photo *files.File `json:"photo,omitempty" maxSize:"4"`
	}
	type reqAttach struct {
		File files.File `json:"file" maxSize:"4"`
	}
	app := orders("")
	app.Fn.Read("Nested.", func(context.Context, struct {
		Details    optDetails   `json:"details"`
		Extra      *optDetails  `json:"extra,omitempty"`
		Attachment *reqAttach   `json:"attachment,omitempty"`
		Items      []optDetails `json:"items" maxItems:"2"`
		Empty      []files.File `json:"empty,omitempty" maxSize:"4" maxItems:"0"`
	}) (string, error) {
		return "ok", nil
	}, holon.WithName("nested"))
	app.Fn.Read("Zero required.", func(context.Context, struct {
		Empty []files.File `json:"empty" maxSize:"4" maxItems:"0"`
	}) (string, error) {
		return "ok", nil
	}, holon.WithName("zeroReq"))
	listed, err := connect(t, holontest.New(t, app)).ListTools(t.Context(), &mcp.ListToolsParams{Meta: undeclared})
	if err != nil || len(listed.Tools) != 1 || listed.Tools[0].Name != "nested" {
		t.Fatalf("tools = %+v, %v", listed, err)
	}
	const want = `{"additionalProperties":false,"properties":{"details":{"additionalProperties":false,"properties":{"title":{"type":"string"}},"required":["title"],"type":"object"},"extra":{"additionalProperties":false,"properties":{"title":{"type":"string"}},"required":["title"],"type":["null","object"]},"items":{"items":{"additionalProperties":false,"properties":{"title":{"type":"string"}},"required":["title"],"type":"object"},"maxItems":2,"type":["null","array"]}},"required":["details","items"],"type":"object"}`
	if got, _ := json.Marshal(listed.Tools[0].InputSchema); string(got) != want {
		t.Errorf("stripped schema = %s", got)
	}

	zeroApp := orders("")
	zeroApp.Fn.Read("Zero only.", func(context.Context, struct {
		Empty []files.File `json:"empty,omitempty" maxSize:"4" maxItems:"0"`
	}) (string, error) {
		return "ok", nil
	}, holon.WithName("zeroOnly"))
	if got, _ := json.Marshal(connect(t, holontest.New(t, zeroApp)).InitializeResult().Capabilities.Extensions[extension]); string(got) != `{"maxInlineBytes":0}` {
		t.Errorf("zero-limit discovery = %s", got)
	}
}

func TestFileArguments(t *testing.T) {
	var asked atomic.Int32
	app := orders("")
	app.Fn.WriteConfirmed("File a report.", func(ctx holon.WriteContext, in filing) (filed, error) { return fileReport(ctx, in) },
		func(ctx context.Context, in filing) (holon.Question, error) {
			asked.Add(1)
			if _, err := in.Report.Open(ctx); err == nil {
				t.Error("confirm read the file")
			}
			return holon.Question{}, nil
		}, holon.WithName("file"))
	session := connect(t, holontest.New(t, app))
	pdf, photo := []byte("%PDF"), sent("p", "a.png", "image/png", 4, []byte("\x89PNG"))
	for _, tc := range []struct {
		name   string
		report map[string]any
		photos []any
		refuse string
	}{
		{"media type", sent("r", "q3", "application/pdf; version=2", 4, pdf), []any{photo}, ""},
		{"the most it takes", sent("r", "q3.pdf", "application/pdf", 1<<20, []byte(content(1<<20))), []any{photo, sent("q", "b.png", "image/png", 4, pdf)}, ""},
		{"extension", sent("r", "Q3.PDF", "application/octet-stream", 4, pdf), nil, ""},
		{"empty", map[string]any{"id": "r", "name": "q3.pdf", "mimeType": "application/pdf", "size": 0}, nil, ""},
		{"neither type nor extension", sent("r", "q3.txt", "text/plain", 4, pdf), nil, "/report"},
		{"wrong type in a list", sent("r", "q3.pdf", "application/pdf", 4, pdf), []any{photo, sent("t", "a.txt", "text/plain", 4, pdf)}, "/photos/1"},
		{"over maxSize", map[string]any{"id": "r", "name": "q3.pdf", "mimeType": "application/pdf", "size": 1<<20 + 1}, nil, "1048576"},
		{"too many", sent("r", "q3.pdf", "application/pdf", 4, pdf), []any{photo, photo, photo}, "/photos"},
		{"no data", map[string]any{"id": "r", "name": "q3.pdf", "mimeType": "application/pdf", "size": 4}, nil, "inline"},
		{"same id", sent("p", "q3.pdf", "application/pdf", 4, pdf), []any{photo}, `"p"`},
		{"null data", sent("r", "q3.pdf", "application/pdf", 4, nil), nil, "/report/data"},
		{"data that is not base64", sent("r", "q3.pdf", "application/pdf", 4, "JVBE\nRg=="), nil, "/report/data"},
		{"data of another size", sent("r", "q3.pdf", "application/pdf", 5, pdf), nil, "size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked.Store(0)
			arguments := map[string]any{"folder": "q3", "report": tc.report}
			if tc.photos != nil {
				arguments["photos"] = tc.photos
			}
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Meta: undeclared, Name: "file", Arguments: arguments})
			if err != nil {
				t.Fatal(err)
			}
			if result.IsError != (tc.refuse != "") || !strings.Contains(text(result), tc.refuse) {
				t.Errorf("result = %+v %s", result, text(result))
			}
			if tc.refuse != "" && asked.Load() != 0 {
				t.Error("asked before it refused")
			}
		})
	}
}

func TestReceivedFileNames(t *testing.T) {
	app := orders("")
	app.Fn.Read("Name a file.", func(_ context.Context, in struct {
		File files.File `json:"file" maxSize:"1"`
	}) (string, error) {
		return in.File.Name, nil
	}, holon.WithName("name"))
	session := connect(t, holontest.New(t, app))
	for uri, want := range map[string]string{"https://x.org/dl/q3%20a.csv?sig=a/b#c": "q3 a.csv", "note://hello.md": "hello.md", "file:///%": ""} {
		returned := files.Downloads(&mcp.CallToolResult{Content: []mcp.Content{&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: uri, Text: "hi"}}}})
		if body, err := contents(t.Context(), returned[0]); err != nil || body != "hi" || returned[0].Name != want || returned[0].MIMEType != "text/plain" {
			t.Errorf("download %q = %+v %q, %v", uri, returned[0], body, err)
		}
	}
	for name, want := range map[string]string{
		"../../q3.csv": "q3.csv", `..\..\q3.csv`: "q3.csv", "C:D:q3.csv": "q3.csv", "9:30 ..é.csv": "9:30 ..é.csv",
		"a/C:..": "", "a/.": "", "a/": "",
	} {
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "name", Arguments: map[string]any{"file": sent("f", name, "text/csv", 0, "")}})
		if err != nil || text(result) != want {
			t.Errorf("argument %q = %+v, %v", name, result, err)
		}
		returned := files.Downloads(&mcp.CallToolResult{Content: []mcp.Content{&mcp.EmbeddedResource{
			Resource: &mcp.ResourceContents{URI: "file:///" + url.PathEscape(name), Blob: []byte{}},
		}}})
		if len(returned) != 1 || returned[0].Name != want {
			t.Errorf("download %q = %+v", name, returned)
		}
	}
}

func TestReturnedFile(t *testing.T) {
	var closed atomic.Bool
	app := orders("")
	exports := app.Fn.Read("Export orders.", func(_ context.Context, in export) (files.File, error) {
		return files.Reader(in.Name, in.Type, in.Size, &closing{
			ReadCloser: io.NopCloser(strings.NewReader(content(max(4, int(in.Size))))), close: func() { closed.Store(true) },
		}), nil
	}, holon.WithName("export"))
	client := holontest.New(t, app)
	returned, err := holontest.Call(t.Context(), client, exports, export{"q3 orders.csv", "text/csv", 12 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := contents(t.Context(), returned); err != nil || got != content(12<<20) || returned.Name != "q3 orders.csv" || returned.MIMEType != "text/csv" || returned.Size != 12<<20 {
		t.Errorf("returned %+v, %v", returned, err)
	}

	session := connect(t, client)
	for in, want := range map[export]string{
		{"q3 orders.csv", "text/csv", 4}: `{"content":[{"type":"text","text":"q3 orders.csv (text/csv, 4 bytes)"},` +
			`{"type":"resource","resource":{"uri":"file:///q3%20orders.csv","mimeType":"text/csv","blob":"b3JkZQ=="}}],"resultType":"complete"}`,
		{Size: 4}: `{"content":[{"type":"text","text":"file (application/octet-stream, 4 bytes)"},` +
			`{"type":"resource","resource":{"uri":"file:///file","mimeType":"application/octet-stream","blob":"b3JkZQ=="}}],"resultType":"complete"}`,
	} {
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Meta: undeclared, Name: "export", Arguments: in})
		if err != nil {
			t.Fatal(err)
		}
		result.Meta = nil
		if got, _ := json.Marshal(result); string(got) != want {
			t.Errorf("result = %s", got)
		}
	}

	closed.Store(false)
	if _, err := holontest.Call(t.Context(), client, exports, export{Size: 3}); err == nil || !closed.Load() {
		t.Errorf("4 bytes returned as 3 = %v, closed %t", err, closed.Load())
	}
}

func TestFilesBetweenApps(t *testing.T) {
	app := orders("")
	app.Fn.Read("Export orders.", exportOrders)
	sum := sha256.Sum256([]byte(content(1 << 20)))
	digest := `"digest":{"algorithm":"sha-256","value":"` + base64.RawURLEncoding.EncodeToString(sum[:]) + `"}`
	app.Server().AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			if call, ok := request.GetParams().(*mcp.CallToolParamsRaw); ok && call.Name == "file" && !strings.Contains(string(call.Arguments), digest) {
				t.Error("sent a file without its digest")
			}
			return next(ctx, method, request)
		}
	})
	reports := connectApp(t, app, holon.WithElicitation(func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "accept"}, nil
	}))
	exported, err := reports.CallTool(t.Context(), &mcp.CallToolParams{Name: "exportOrders", Arguments: export{Size: 12 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	if returned := files.Downloads(exported); len(returned) != 1 || returned[0].Size != 12<<20 {
		t.Errorf("exported %d files", len(returned))
	}

	app.Fn.WriteConfirmed("File a report.", func(ctx holon.WriteContext, in filing) (filed, error) { return fileReport(ctx, in) },
		func(context.Context, filing) (holon.Question, error) { return holon.Ask("File it?"), nil }, holon.WithName("file"))
	if listed, err := reports.ListTools(t.Context(), nil); err != nil || len(listed.Tools) != 2 {
		t.Errorf("tools = %+v, %v", listed, err)
	}

	dir := t.TempDir()
	if _, err := files.Path(dir); err == nil {
		t.Error("took a directory as a file")
	}
	writeFiles(t, dir, map[string]string{"q3.pdf": content(1 << 20)})
	report, err := files.Path(filepath.Join(dir, "q3.pdf"))
	if err != nil {
		t.Fatal(err)
	}
	file := func(folder int, photos ...string) (*mcp.CallToolResult, error) {
		in := filing{Folder: strings.Repeat("q", folder), Report: report}
		for _, photo := range photos {
			in.Photos = append(in.Photos, files.Reader("a.png", "image/png", int64(len(photo)), strings.NewReader(photo)))
		}
		return reports.CallTool(t.Context(), &mcp.CallToolParams{Name: "file", Arguments: in})
	}
	done, err := file(4<<20-4096, "jpeg", "webp")
	if err != nil || !reflect.DeepEqual(done.StructuredContent, map[string]any{"name": "q3.pdf", "type": "application/pdf", "body": content(1 << 20)}) {
		t.Errorf("filed = %+v, %v", done, err)
	}
	if _, err := file(4<<20, "jpeg", "webp"); err == nil || !strings.Contains(err.Error(), "Request Entity Too Large") {
		t.Errorf("4 MiB beside the files = %v", err)
	}
	if _, err := file(0, "jpeg", "webp", "g"); err == nil || !strings.Contains(err.Error(), "1048584") {
		t.Errorf("over the inline limit = %v", err)
	}

	other := orders("")
	other.Fn.Read("Health.", health)
	if _, err := connectApp(t, other).CallTool(t.Context(), &mcp.CallToolParams{Name: "health", Arguments: map[string]any{"file": files.File{}}}); err == nil || !strings.Contains(err.Error(), "does not take files") {
		t.Errorf("a file for an app that takes none = %v", err)
	}
}
