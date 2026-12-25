package files_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/ext/files"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const extension = "io.modelcontextprotocol/files"

type filing struct {
	Folder string       `json:"folder"`
	Report files.File   `json:"report" accept:"application/pdf,.pdf" maxSize:"52428800"`
	Photos []files.File `json:"photos,omitempty" accept:"image/*" maxSize:"1048576"`
}

type filed struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Sum  string `json:"sum"`
}

type export struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Size int64  `json:"size"`
}

func newApp() *holon.App {
	return holon.MustNewApp(holon.AppConfig{Name: "com.example/reports", Version: "0.1.0", Description: "Reports"})
}

func content(size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i >> (i % 3 * 8))
	}
	return data
}

func sum(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func read(ctx context.Context, f files.File) (string, error) {
	body, err := f.Open(ctx)
	if err != nil {
		return "", err
	}
	defer body.Close()
	hash := sha256.New()
	_, err = io.Copy(hash, body)
	return hex.EncodeToString(hash.Sum(nil)), err
}

func fileReport(ctx context.Context, in filing) (filed, error) {
	sum, err := read(ctx, in.Report)
	return filed{in.Report.Name, in.Report.MIMEType, sum}, err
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
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	t.Setenv("PORT", address[strings.LastIndex(address, ":")+1:])
	t.Setenv("REPORTS_MCP_URL", "http://"+address+"/mcp")
	served := make(chan error, 1)
	go func() { served <- holon.Serve(t.Context(), app.Server()) }()
	t.Cleanup(func() { <-served })
	for {
		if conn, err := net.Dial("tcp", address); err == nil {
			conn.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	session, err := holon.Connect(t.Context(), "reports", opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

var undeclared = mcp.Meta{mcp.MetaKeyClientCapabilities: map[string]any{}}

func sent(id, name, mimeType string, size int, data any) map[string]any {
	return map[string]any{"id": id, "name": name, "mimeType": mimeType, "size": size, "data": data}
}

func text(result *mcp.CallToolResult) string {
	return result.Content[0].(*mcp.TextContent).Text
}

func TestListing(t *testing.T) {
	app := newApp()
	app.Fn.Read("File a report.", fileReport)
	app.Fn.Read("Export orders.", func(context.Context, export) (files.File, error) { panic("") }, holon.WithName("exportOrders"))
	session := connect(t, holontest.New(t, app))
	if got, _ := json.Marshal(session.InitializeResult().Capabilities.Extensions[extension]); string(got) != `{"maxInlineBytes":8388608}` {
		t.Errorf("settings = %s", got)
	}
	listed, err := session.ListTools(t.Context(), nil)
	if err != nil || len(listed.Tools) != 2 {
		t.Fatalf("tools = %+v, %v", listed, err)
	}
	const shape = `"properties":{"data":{"type":"string"},"digest":{"type":"object","properties":{"algorithm":{"const":"sha-256"},"value":{"type":"string"}},"required":["algorithm","value"]},` +
		`"id":{"type":"string","minLength":1,"maxLength":128},"mimeType":{"type":"string"},"name":{"type":"string"},"size":{"type":"integer","minimum":0}},"required":["id","mimeType","size"]`
	var want any
	if err := json.Unmarshal([]byte(`{"type":"object","additionalProperties":false,"required":["folder","report"],"properties":{"folder":{"type":"string"},`+
		`"report":{"type":"object","x-mcp-file":{"accept":["application/pdf",".pdf"],"maxSize":52428800},`+shape+`},`+
		`"photos":{"type":["null","array"],"items":{"type":"object","x-mcp-file":{"accept":["image/*"],"maxSize":1048576},`+shape+`}}}}`), &want); err != nil {
		t.Fatal(err)
	}
	if got, _ := json.Marshal(listed.Tools[1].InputSchema); !reflect.DeepEqual(listed.Tools[1].InputSchema, want) {
		t.Errorf("input schema = %s", got)
	}
	if exports := listed.Tools[0]; exports.OutputSchema != nil || exports.Meta["sh.holon/fn"].(map[string]any)["output"] != "file" {
		t.Errorf("a function that returns a file = %+v", exports)
	}
	revised := map[string]any{"extensions": map[string]any{extension: map[string]any{"revision": "2"}}}
	for _, meta := range []mcp.Meta{undeclared, {mcp.MetaKeyClientCapabilities: revised}} {
		listed, err = session.ListTools(t.Context(), &mcp.ListToolsParams{Meta: meta})
		if err != nil || len(listed.Tools) != 1 || listed.Tools[0].Name != "exportOrders" {
			t.Errorf("tools for %v = %+v, %v", meta, listed, err)
		}
	}
}

func TestFileArguments(t *testing.T) {
	var asked atomic.Int32
	app := newApp()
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
	big := content(8 << 20)
	for _, tc := range []struct {
		name   string
		report map[string]any
		photos []any
		refuse string
	}{
		{"media type", sent("r", "q3", "application/pdf; version=2", 4, pdf), []any{photo}, ""},
		{"extension", sent("r", "Q3.PDF", "application/octet-stream", 4, pdf), nil, ""},
		{"empty", map[string]any{"id": "r", "name": "q3.pdf", "mimeType": "application/pdf", "size": 0}, nil, ""},
		{"neither type nor extension", sent("r", "q3.txt", "text/plain", 4, pdf), nil, "/report"},
		{"wrong type in a list", sent("r", "q3.pdf", "application/pdf", 4, pdf), []any{photo, sent("t", "a.txt", "text/plain", 4, pdf)}, "/photos/1"},
		{"over maxSize", map[string]any{"id": "r", "name": "q3.pdf", "mimeType": "application/pdf", "size": 52428801}, nil, "52428800"},
		{"no data", map[string]any{"id": "r", "name": "q3.pdf", "mimeType": "application/pdf", "size": 4}, nil, "inline"},
		{"same id", sent("p", "q3.pdf", "application/pdf", 4, pdf), []any{photo}, `"p"`},
		{"null data", sent("r", "q3.pdf", "application/pdf", 4, nil), nil, "/report/data"},
		{"data that is not base64", sent("r", "q3.pdf", "application/pdf", 4, "JVBE\nRg=="), nil, "/report/data"},
		{"data of another size", sent("r", "q3.pdf", "application/pdf", 5, pdf), nil, "size"},
		{"over 8 MiB inline", sent("r", "q3.pdf", "application/pdf", 8<<20, big), []any{photo}, "8388608"},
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

type closing struct {
	io.Reader
	closed *atomic.Bool
}

func (c closing) Close() error {
	c.closed.Store(true)
	return nil
}

func TestReturnedFile(t *testing.T) {
	var closed atomic.Bool
	app := newApp()
	exports := app.Fn.Read("Export orders.", func(_ context.Context, in export) (files.File, error) {
		return files.Reader(in.Name, in.Type, in.Size, closing{bytes.NewReader(content(max(4, int(in.Size)))), &closed}), nil
	}, holon.WithName("export"))
	client := holontest.New(t, app)
	orders, err := holontest.Call(t.Context(), client, exports, export{"q3 orders.csv", "text/csv", 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := read(t.Context(), orders); err != nil || got != sum(content(8<<20)) || orders.Name != "q3 orders.csv" || orders.MIMEType != "text/csv" || orders.Size != 8<<20 {
		t.Errorf("returned %+v, %v", orders, err)
	}

	session := connect(t, client)
	for in, want := range map[export]string{
		{"q3 orders.csv", "text/csv", 4}: `{"content":[{"type":"text","text":"q3 orders.csv (text/csv, 4 bytes)"},` +
			`{"type":"resource","resource":{"uri":"file:///q3%20orders.csv","mimeType":"text/csv","blob":"AAAAAw=="}}],"resultType":"complete"}`,
		{Size: 4}: `{"content":[{"type":"text","text":"file (application/octet-stream, 4 bytes)"},` +
			`{"type":"resource","resource":{"uri":"file:///file","mimeType":"application/octet-stream","blob":"AAAAAw=="}}],"resultType":"complete"}`,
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

	for size, refusal := range map[int64]string{8<<20 + 1: "8388609", 3: "export"} {
		closed.Store(false)
		if _, err := holontest.Call(t.Context(), client, exports, export{Size: size}); err == nil || !strings.Contains(err.Error(), refusal) || !closed.Load() {
			t.Errorf("%d bytes = %v, closed %t", size, err, closed.Load())
		}
	}
}

func TestConnectedApp(t *testing.T) {
	var calls atomic.Int32
	app := newApp()
	app.Fn.WriteConfirmed("File a report.", func(ctx holon.WriteContext, in filing) (filed, error) { return fileReport(ctx, in) },
		func(context.Context, filing) (holon.Question, error) { return holon.Ask("File it?"), nil }, holon.WithName("file"))
	app.Server().AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/call" {
				calls.Add(1)
			}
			return next(ctx, method, req)
		}
	})
	reports := connectApp(t, app, holon.WithElicitation(func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "accept"}, nil
	}))

	if listed, err := reports.ListTools(t.Context(), nil); err != nil || len(listed.Tools) != 1 {
		t.Errorf("tools = %+v, %v", listed, err)
	}

	dir := t.TempDir()
	if _, err := files.Path(dir); err == nil {
		t.Error("took a directory as a file")
	}
	const limit = 8 << 20
	path := filepath.Join(dir, "q3.pdf")
	if err := os.WriteFile(path, content(limit-3), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := files.Path(path)
	if err != nil {
		t.Fatal(err)
	}
	file := func(photo string) (*mcp.CallToolResult, error) {
		return reports.CallTool(t.Context(), &mcp.CallToolParams{Name: "file", Arguments: filing{
			Folder: strings.Repeat("q", 4<<20-4096), Report: report,
			Photos: []files.File{files.Reader("a.png", "image/png", int64(len(photo)), strings.NewReader(photo))},
		}})
	}
	done, err := file("png")
	if err != nil || !reflect.DeepEqual(done.StructuredContent, map[string]any{"name": "q3.pdf", "type": "application/pdf", "sum": sum(content(limit - 3))}) {
		t.Errorf("filed = %+v, %v", done, err)
	}
	calls.Store(0)
	if _, err := file("jpeg"); err == nil || !strings.Contains(err.Error(), "8388608") || calls.Load() != 0 {
		t.Errorf("over the inline limit = %v after %d calls", err, calls.Load())
	}

	other := newApp()
	other.Fn.Read("Note.", func(context.Context, holon.NoInput) (string, error) { return "", nil }, holon.WithName("note"))
	if _, err := connectApp(t, other).CallTool(t.Context(), &mcp.CallToolParams{Name: "note", Arguments: map[string]any{"file": files.File{}}}); err == nil || !strings.Contains(err.Error(), "does not take files") {
		t.Errorf("a file for an app that takes none = %v", err)
	}
}

func TestDeclarations(t *testing.T) {
	for want, declare := range map[string]func(holon.Fn){
		"whole result": func(fn holon.Fn) {
			fn.Read("Export.", func(context.Context, export) (struct{ Orders []files.File }, error) { panic("") }, holon.WithName("f"))
		},
		"concrete struct": func(fn holon.Fn) {
			fn.Read("File.", func(context.Context, files.File) (string, error) { panic("") }, holon.WithName("f"))
		},
		"only to files": func(fn holon.Fn) {
			fn.Read("File.", func(context.Context, struct {
				Name string `maxSize:"5"`
			}) (string, error) {
				panic("")
			}, holon.WithName("f"))
		},
		"invalid `accept`": func(fn holon.Fn) {
			fn.Read("File.", func(context.Context, struct {
				Report files.File `accept:"image/*,*/*"`
			}) (string, error) {
				panic("")
			}, holon.WithName("f"))
		},
		"invalid `maxSize`": func(fn holon.Fn) {
			fn.Read("File.", func(context.Context, struct {
				Report files.File `maxSize:"5MB"`
			}) (string, error) {
				panic("")
			}, holon.WithName("f"))
		},
	} {
		t.Run(want, func(t *testing.T) {
			defer func() {
				if got := fmt.Sprint(recover()); !strings.Contains(got, want) {
					t.Errorf("panic = %s", got)
				}
			}()
			declare(newApp().Fn)
		})
	}
}
