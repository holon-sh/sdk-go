package holontest_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"maps"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"
	"uuid"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const orderSchema = `{"additionalProperties":false,"properties":{"id":{"type":"string"}},"required":["id"],"type":"object"}`

type order struct {
	ID string `json:"id"`
}

func show(_ context.Context, in order) (order, error)                 { return in, nil }
func ping(context.Context, holon.NoInput) (string, error)             { return "pong", nil }
func save(_ holon.WriteContext, in order) (order, error)              { return in, nil }
func touch(holon.WriteContext, holon.NoInput) (holon.NoOutput, error) { return holon.NoOutput{}, nil }

func newApp() *holon.App {
	return holon.MustNewApp(holon.AppConfig{
		Name: "com.example/orders", Version: "0.1.0", Description: "Customer orders",
		Page: fstest.MapFS{"index.html": {}},
	})
}

func capture(t *testing.T) *bytes.Buffer {
	logs, previous := new(bytes.Buffer), slog.Default()
	writer, flags := log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		// SetDefault also redirects the log package, and restoring the default does not undo that.
		log.SetOutput(writer)
		log.SetFlags(flags)
	})
	return logs
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wire(t *testing.T, r *mcp.CallToolResult) string {
	t.Helper()
	return strings.Replace(marshal(t, map[string]any{"content": r.Content, "structuredContent": r.StructuredContent}), `,"structuredContent":null`, "", 1)
}

func withSession[T any](t *testing.T, client *holontest.Client, fn func(*mcp.ClientSession) (T, error)) T {
	t.Helper()
	s, err := client.RawSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	res, err := fn(s)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func raw(t *testing.T, client *holontest.Client, params *mcp.CallToolParams) *mcp.CallToolResult {
	t.Helper()
	return withSession(t, client, func(s *mcp.ClientSession) (*mcp.CallToolResult, error) { return s.CallTool(t.Context(), params) })
}

func tools(t *testing.T, client *holontest.Client) map[string]*mcp.Tool {
	t.Helper()
	byName := map[string]*mcp.Tool{}
	for _, tool := range withSession(t, client, func(s *mcp.ClientSession) (*mcp.ListToolsResult, error) { return s.ListTools(t.Context(), nil) }).Tools {
		byName[tool.Name] = tool
	}
	return byName
}

func expectCall[In, Out any](t *testing.T, client *holontest.Client, fn holon.Func[In, Out], in In, want Out) {
	t.Helper()
	if got, err := holontest.Call(t.Context(), client, fn, in); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Call(%s) = %#v, %v, want %#v", fn.Name(), got, err, want)
	}
}

func TestListedTools(t *testing.T) {
	ask := func(context.Context, order) (holon.Question, error) { return holon.Ask("Sure?"), nil }
	app := newApp()
	visibility := []string{"app"}
	app.Fn.Read("Show.", show, holon.WithTitle("Show order"), holon.WithPage(visibility...), holon.WithMeta(map[string]any{"example.com/x": "y"}))
	visibility[0] = "model"
	app.Fn.Read("Ping.", ping, holon.WithPage())
	app.Fn.Write("Save.", save, holon.WithIdempotent(), holon.WithNonDestructive())
	app.Fn.Write("Touch.", touch, holon.WithNonDestructive())
	app.Fn.WriteConfirmed("Send.", save, ask, holon.WithName("send"), holon.WithNonDestructive())
	app.Fn.WriteConfirmed("Remove.", save, ask, holon.WithName("remove"))
	app.Fn.Write("Purge.", save, holon.WithName("purge"), holon.WithIdempotent())

	listed := tools(t, holontest.New(t, app))
	type described struct{ title, hints, meta string }
	got := map[string]described{}
	for _, tool := range listed {
		var hints []string
		// https://modelcontextprotocol.io/specification/2026-07-28/schema#toolannotations
		if hint := tool.Annotations; hint.ReadOnlyHint {
			hints = append(hints, "reads")
		} else if hint.DestructiveHint == nil || *hint.DestructiveHint {
			hints = append(hints, "destroys")
		}
		if tool.Annotations.IdempotentHint {
			hints = append(hints, "idempotent")
		}
		if tool.OutputSchema != nil {
			hints = append(hints, "output schema")
		}
		got[tool.Name] = described{tool.Title, strings.Join(hints, ", "), marshal(t, tool.Meta)}
	}
	if schema := marshal(t, listed["touch"].InputSchema); schema != `{"additionalProperties":false,"properties":{},"type":"object"}` {
		t.Errorf("input schema without arguments = %s", schema)
	}
	if schema := marshal(t, listed["show"].OutputSchema); schema != orderSchema {
		t.Errorf("output schema = %s", schema)
	}
	want := map[string]described{
		"show":   {"Show order", "reads, idempotent, output schema", `{"example.com/x":"y","sh.holon/fn":{"confirm":false,"effect":"read","output":"object"},"ui":{"resourceUri":"ui://page","visibility":["app"]}}`},
		"ping":   {"", "reads, idempotent, output schema", `{"sh.holon/fn":{"confirm":false,"effect":"read","output":"value"},"ui":{"resourceUri":"ui://page"}}`},
		"save":   {"", "idempotent, output schema", `{"sh.holon/fn":{"confirm":false,"effect":"write","output":"object"}}`},
		"touch":  {"", "", `{"sh.holon/fn":{"confirm":false,"effect":"write","output":"void"}}`},
		"send":   {"", "output schema", `{"sh.holon/fn":{"confirm":true,"effect":"write","output":"object"}}`},
		"remove": {"", "destroys, output schema", `{"sh.holon/fn":{"confirm":true,"effect":"destructive","output":"object"}}`},
		"purge":  {"", "destroys, idempotent, output schema", `{"sh.holon/fn":{"confirm":false,"effect":"destructive","output":"object"}}`},
	}
	if !maps.Equal(got, want) {
		t.Errorf("listed tools =\n%v, want\n%v", got, want)
	}
}

func TestCallsCarryIdentity(t *testing.T) {
	app := newApp()
	whoami := app.Fn.Read("Who is calling?", func(ctx context.Context, _ holon.NoInput) (string, error) {
		who, err := json.Marshal(holon.Context(ctx))
		return string(who), err
	}, holon.WithName("whoami"))
	principal := holon.Principal{
		Issuer: "https://auth.example", Subject: "ada", ClientID: "cli", Scopes: []string{"read", "write"},
		Claims: map[string]json.RawMessage{"name": json.RawMessage(`"Ada"`)}, Actor: json.RawMessage(`{"sub":"agent"}`),
	}
	caller := &holon.Caller{App: "web", Session: "s1"}
	ada := holontest.New(t, app, holontest.WithPrincipal(principal), holontest.FromCaller("s1", "web"))
	for name, tc := range map[string]struct {
		client *holontest.Client
		want   holon.RequestContext
	}{
		"principal": {ada, holon.RequestContext{Principal: &principal, Caller: caller}},
		"anonymous": {ada.With(holontest.As("")), holon.RequestContext{Caller: caller}},
	} {
		text, err := holontest.Call(t.Context(), tc.client, whoami, holon.NoInput{})
		var got holon.RequestContext
		if err := errors.Join(err, json.Unmarshal([]byte(text), &got)); err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s = %s, %v", name, text, err)
		}
	}
	if text, err := holontest.Call(t.Context(), ada.With(holontest.FromCaller("", "web")), whoami, holon.NoInput{}); err == nil {
		t.Errorf("an app without a session called as %s", text)
	}
}

func TestResults(t *testing.T) {
	type invoice struct {
		Cents int      `json:"cents" min:"1"`
		Email string   `json:"email" format:"email"`
		Code  string   `json:"code" pattern:"^[a-z]{3}$"`
		Items []string `json:"items" minItems:"1"`
	}
	type digest []byte
	next := invoice{Cents: 100, Email: "ada@example.com", Code: "abc", Items: []string{"x"}}
	app := newApp()
	app.Fn.Read("Ping.", ping)
	quiet := app.Fn.Write("Touch.", touch)
	counted := app.Fn.Read("Show.", show, holon.WithContent(func(o order) string { return "order " + o.ID }))
	showInvoice := app.Fn.Read("Invoice.", func(context.Context, holon.NoInput) (invoice, error) { return next, nil }, holon.WithName("invoice"))
	app.Fn.Read("Digest.", func(context.Context, holon.NoInput) (digest, error) { return digest("hi"), nil }, holon.WithName("digest"))
	listInvoices := app.Fn.Read("Invoices.", func(context.Context, holon.NoInput) ([]invoice, error) { return []invoice{{}}, nil }, holon.WithName("invoices"))

	client := holontest.New(t, app)
	expectCall(t, client, counted, order{ID: "7"}, order{ID: "7"})
	expectCall(t, client, quiet, holon.NoInput{}, holon.NoOutput{})
	for _, tc := range []struct {
		name string
		args any
		want string
	}{
		{"show", order{ID: "7"}, `{"content":[{"type":"text","text":"order 7"}],"structuredContent":{"id":"7"}}`},
		{"ping", nil, `{"content":[{"type":"text","text":"pong"}],"structuredContent":{"result":"pong"}}`},
		{"touch", nil, `{"content":[]}`},
		{"invoice", nil, `{"content":[{"type":"text","text":"{\"cents\":100,\"email\":\"ada@example.com\",\"code\":\"abc\",\"items\":[\"x\"]}"}],"structuredContent":{"cents":100,"code":"abc","email":"ada@example.com","items":["x"]}}`},
		{"digest", nil, `{"content":[{"type":"text","text":"\"aGk=\""}],"structuredContent":{"result":"aGk="}}`},
	} {
		if res := raw(t, client, &mcp.CallToolParams{Name: tc.name, Arguments: tc.args}); res.IsError || wire(t, res) != tc.want {
			t.Errorf("%s = isError:%v %s, want %s", tc.name, res.IsError, wire(t, res), tc.want)
		}
	}
	logs := capture(t)
	for name, tc := range map[string]struct {
		call func() error
		val  invoice
	}{
		"pattern":  {func() error { _, err := holontest.Call(t.Context(), client, showInvoice, holon.NoInput{}); return err }, invoice{Cents: 100, Email: "ada@example.com", Code: "SECRET_123", Items: []string{"x"}}},
		"nilItems": {func() error { _, err := holontest.Call(t.Context(), client, showInvoice, holon.NoInput{}); return err }, invoice{Cents: 100, Email: "ada@example.com", Code: "abc"}},
		"list":     {func() error { _, err := holontest.Call(t.Context(), client, listInvoices, holon.NoInput{}); return err }, invoice{}},
	} {
		logs.Reset()
		next = tc.val
		err := tc.call()
		if said := fmt.Sprint(err); err == nil || !strings.Contains(said, "failed. The app's logs have the cause, under ") || strings.Contains(said, "SECRET_123") || !strings.Contains(logs.String(), "output validation error") {
			t.Errorf("invalid output (%s) = %v logs:%q", name, err, logs)
		}
	}
}

func TestNilSlicesInResults(t *testing.T) {
	type bundle struct {
		Items    []string            `json:"items"`
		Omit     []string            `json:"omit,omitempty"`
		OptItems *[]string           `json:"optItems"`
		Nested   [][]string          `json:"nested"`
		ByKey    map[string][]string `json:"byKey"`
		Photo    []byte              `json:"photo"`
		OptPhoto *[]byte             `json:"optPhoto"`
		Raw      json.RawMessage     `json:"raw"`
	}
	type sliceInput struct {
		Items []string `json:"items"`
		Photo []byte   `json:"photo"`
	}
	var out bundle
	app := newApp()
	accept := app.Fn.Read("Accept.", func(context.Context, sliceInput) (bundle, error) { return out, nil }, holon.WithName("accept"))
	client := holontest.New(t, app)

	// Zero-value Go structs marshal nil slices as null, so inputs without minItems still accept them.
	if _, err := holontest.Call(t.Context(), client, accept, sliceInput{}); err != nil {
		t.Fatalf("zero-value input failed: %v", err)
	}
	for _, tc := range []struct {
		val  bundle
		want string
	}{
		{bundle{}, `{"byKey":{},"items":[],"nested":[],"optItems":null,"optPhoto":null,"photo":"","raw":null}`},
		{bundle{Nested: [][]string{nil}, ByKey: map[string][]string{"a": nil}}, `{"byKey":{"a":[]},"items":[],"nested":[[]],"optItems":null,"optPhoto":null,"photo":"","raw":null}`},
	} {
		out = tc.val
		if got := marshal(t, raw(t, client, &mcp.CallToolParams{Name: "accept", Arguments: sliceInput{}}).StructuredContent); got != tc.want {
			t.Errorf("structuredContent = %s, want %s", got, tc.want)
		}
	}
	const wantSchema = `{"additionalProperties":false,"properties":{"byKey":{"additionalProperties":{"items":{"type":"string"},"type":"array"},"type":"object"},"items":{"items":{"type":"string"},"type":"array"},"nested":{"items":{"items":{"type":"string"},"type":"array"},"type":"array"},"omit":{"items":{"type":"string"},"type":"array"},"optItems":{"items":{"type":"string"},"type":["null","array"]},"optPhoto":{"type":["null","string"]},"photo":{"type":"string"},"raw":true},"required":["items","optItems","nested","byKey","photo","optPhoto","raw"],"type":"object"}`
	if schema := marshal(t, tools(t, client)["accept"].OutputSchema); schema != wantSchema {
		t.Errorf("output schema = %s, want %s", schema, wantSchema)
	}
}

func TestNonStructOutputs(t *testing.T) {
	whenAt := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	app := newApp()
	list := app.Fn.Read("List.", func(context.Context, holon.NoInput) ([]order, error) { return []order{{ID: "1"}}, nil },
		holon.WithName("list"), holon.WithContent(func(items []order) string { return fmt.Sprintf("%d orders", len(items)) }))
	app.Fn.Read("Empty.", func(context.Context, holon.NoInput) ([]order, error) { return nil, nil }, holon.WithName("emptyList"))
	byID := app.Fn.Read("By ID.", func(context.Context, holon.NoInput) (map[string]order, error) {
		return map[string]order{"a": {ID: "1"}}, nil
	}, holon.WithName("byID"))
	app.Fn.Read("Empty map.", func(context.Context, holon.NoInput) (map[string]order, error) { return nil, nil }, holon.WithName("emptyMap"))
	count := app.Fn.Read("Count.", func(context.Context, holon.NoInput) (int64, error) { return 9007199254740993, nil }, holon.WithName("count"))
	maybe := app.Fn.Read("Maybe.", func(_ context.Context, in order) (*order, error) {
		if in.ID == "" {
			return nil, nil
		}
		return &in, nil
	}, holon.WithName("maybe"))
	when := app.Fn.Read("When.", func(context.Context, holon.NoInput) (time.Time, error) { return whenAt, nil }, holon.WithName("when"))
	client := holontest.New(t, app)

	listed := tools(t, client)
	wrap := func(s string) string {
		return `{"additionalProperties":false,"properties":{"result":` + s + `},"required":["result"],"type":"object"}`
	}
	for _, tc := range []struct {
		name, kind, schema, want string
		args                     any
	}{
		{"list", "value", wrap(`{"items":` + orderSchema + `,"type":"array"}`), `{"content":[{"type":"text","text":"1 orders"}],"structuredContent":{"result":[{"id":"1"}]}}`, nil},
		{"emptyList", "", "", `{"content":[{"type":"text","text":"[]"}],"structuredContent":{"result":[]}}`, nil},
		{"byID", "object", `{"additionalProperties":` + orderSchema + `,"type":"object"}`, `{"content":[{"type":"text","text":"{\"a\":{\"id\":\"1\"}}"}],"structuredContent":{"a":{"id":"1"}}}`, nil},
		{"emptyMap", "", "", `{"content":[{"type":"text","text":"{}"}],"structuredContent":{}}`, nil},
		{"count", "value", wrap(`{"maximum":9223372036854776000,"minimum":-9223372036854776000,"type":"integer"}`), `{"content":[{"type":"text","text":"9007199254740993"}],"structuredContent":{"result":9007199254740993}}`, nil},
		{"maybe", "value", wrap(`{"additionalProperties":false,"properties":{"id":{"type":"string"}},"required":["id"],"type":["null","object"]}`), `{"content":[{"type":"text","text":"{\"id\":\"7\"}"}],"structuredContent":{"result":{"id":"7"}}}`, order{ID: "7"}},
		{"maybe", "", "", `{"content":[{"type":"text","text":"null"}],"structuredContent":{"result":null}}`, order{}},
		{"when", "value", wrap(`{"format":"date-time","type":"string"}`), `{"content":[{"type":"text","text":"\"2026-12-24T15:00:00Z\""}],"structuredContent":{"result":"2026-12-24T15:00:00Z"}}`, nil},
	} {
		if tc.kind != "" {
			fnMeta, _ := listed[tc.name].Meta["sh.holon/fn"].(map[string]any)
			if schema := marshal(t, listed[tc.name].OutputSchema); fnMeta["output"] != tc.kind || schema != tc.schema {
				t.Errorf("%s output = %v %s, want %s %s", tc.name, fnMeta["output"], schema, tc.kind, tc.schema)
			}
		}
		if got := wire(t, raw(t, client, &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})); got != tc.want {
			t.Errorf("%s = %s, want %s", tc.name, got, tc.want)
		}
	}
	expectCall(t, client, list, holon.NoInput{}, []order{{ID: "1"}})
	expectCall(t, client, byID, holon.NoInput{}, map[string]order{"a": {ID: "1"}})
	expectCall(t, client, count, holon.NoInput{}, int64(9007199254740993))
	expectCall(t, client, maybe, order{ID: "7"}, &order{ID: "7"})
	expectCall(t, client, maybe, order{}, nil)
	expectCall(t, client, when, holon.NoInput{}, whenAt)
}

type window struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func (w window) Validate() error {
	if w.From > w.To {
		return errors.New("from is after to")
	}
	return nil
}

type span struct {
	Min int `json:"min"`
}

func (s *span) Validate() error {
	if s.Min < 0 {
		return &holon.ToolError{Message: "min is negative", Data: map[string]any{"field": "min"}}
	}
	return nil
}

func TestInputIsValidated(t *testing.T) {
	type itemInput struct {
		Name  string           `json:"name,omitempty" minLength:"2" maxLength:"4" pattern:"^[a-z]+$"`
		Email string           `json:"email,omitempty" format:"email"`
		Count int              `json:"count,omitempty" min:"1" max:"9"`
		Big   int64            `json:"big,omitempty"`
		Small uint             `json:"small,omitempty"`
		Tags  []string         `json:"tags,omitempty" minItems:"1" maxItems:"2"`
		At    *time.Time       `json:"at,omitempty"`
		Any   json.RawMessage  `json:"any,omitempty"`
		Opt   *json.RawMessage `json:"opt,omitempty"`
		ID    *uuid.UUID       `json:"id,omitempty" format:"uuid"`
		Photo []byte           `json:"photo,omitempty"`
	}
	app := newApp()
	app.Fn.Read("Echo.", func(_ context.Context, in itemInput) (itemInput, error) { return in, nil }, holon.WithName("item"))
	app.Fn.Read("Window.", func(_ context.Context, in window) (window, error) { return in, nil }, holon.WithName("window"))
	app.Fn.Read("Span.", func(_ context.Context, in span) (span, error) { return in, nil }, holon.WithName("span"))
	app.Fn.Read("Ping.", ping)
	client := holontest.New(t, app)
	for _, tc := range []struct{ raw, want string }{
		{
			`{"name":"lamp","email":"ada@example.com","count":9,"big":9007199254740993,"tags":["a","b"],"at":"2026-12-24T15:00:00Z","any":{"x":1},"opt":[1],"id":"826d3a8c-aaaa-4709-bcc2-1eed556974a2","photo":"aGk="}`,
			`{"any":{"x":1},"at":"2026-12-24T15:00:00Z","big":9007199254740993,"count":9,"email":"ada@example.com","id":"826d3a8c-aaaa-4709-bcc2-1eed556974a2","name":"lamp","opt":[1],"photo":"aGk=","tags":["a","b"]}`,
		},
		{
			`{"count":7.0,"big":1e2,"small":3.0,"at":"2026-01-01t00:00:00z"}`,
			`{"at":"2026-01-01T00:00:00Z","big":100,"count":7,"small":3}`,
		},
	} {
		result := raw(t, client, &mcp.CallToolParams{Name: "item", Arguments: json.RawMessage(tc.raw)})
		if sent := marshal(t, result.StructuredContent); result.IsError || sent != tc.want {
			t.Errorf("valid input %s reached handler as isError=%v %s", tc.raw, result.IsError, sent)
		}
	}
	for _, tc := range []struct{ tool, input, want string }{
		{"", `{"name":"x"}`, ""},
		{"", `{"name":"lamps"}`, ""},
		{"", `{"name":"LAMP"}`, ""},
		{"", `{"email":"ada"}`, ""},
		{"", `{"count":0}`, ""},
		{"", `{"count":10}`, ""},
		{"", `{"count":7.5}`, "/count"},
		{"", `{"big":99999999999999999999}`, "/big"},
		{"", `{"big":9223372036854775808}`, "at /big: value out of range"},
		{"", `{"small":-1}`, "/small"},
		{"", `{"tags":[]}`, ""},
		{"", `{"tags":null}`, ""},
		{"", `{"count":0,"count":1}`, "duplicate"},
		{"", `{"tags":["a","b","c"]}`, ""},
		{"", `{"at":"2026-12-24"}`, "date-time"},
		{"ping", `{"extra":true}`, ""},
		{"window", `{"from":"b","to":"a"}`, "from is after to"},
		{"window", "{\"from\":\"a\xffb\",\"to\":\"b\"}", "invalid UTF-8"},
		{"span", `{"min":-1}`, `"text":"min is negative"}],"structuredContent":{"field":"min"}`},
	} {
		tool, want := cmp.Or(tc.tool, "item"), cmp.Or(tc.want, "Input validation error")
		result := raw(t, client, &mcp.CallToolParams{Name: tool, Arguments: json.RawMessage(tc.input)})
		if sent := marshal(t, result); !result.IsError || !strings.Contains(sent, want) || strings.Contains(sent, "itemInput") {
			t.Errorf("%s %s = %s, want %q without Go struct name", tool, tc.input, sent, want)
		}
	}
}

func TestEnumTag(t *testing.T) {
	type status string
	type filter struct {
		Status   status  `json:"status,omitempty" enum:"open,closed"`
		Kind     *string `json:"kind,omitempty" enum:"bug,task"`
		Priority int     `json:"priority,omitempty" enum:"1,2,3"`
		Code     uint8   `json:"code,omitempty" enum:"0,255"`
		Big      int64   `json:"big,omitempty" enum:"9007199254740993"`
	}
	type ticket struct {
		Kind     *string `json:"kind" enum:"bug,task"`
		Priority *int    `json:"priority" enum:"1,2,3"`
	}
	var next ticket
	app := newApp()
	app.Fn.Read("Filter.", func(_ context.Context, in filter) (filter, error) { return in, nil }, holon.WithName("filter"))
	show := app.Fn.Read("Ticket.", func(context.Context, holon.NoInput) (ticket, error) { return next, nil }, holon.WithName("ticket"))
	client := holontest.New(t, app)

	props := tools(t, client)["filter"].InputSchema.(map[string]any)["properties"].(map[string]any)
	for name, want := range map[string]string{"status": `["open","closed"]`, "kind": `["bug","task"]`, "priority": `[1,2,3]`, "code": `[0,255]`} {
		if got := marshal(t, props[name].(map[string]any)["enum"]); got != want {
			t.Errorf("%s enum = %s, want %s", name, got, want)
		}
	}
	if res := raw(t, client, &mcp.CallToolParams{Name: "filter", Arguments: json.RawMessage(`{"status":"open","kind":"bug","priority":2,"code":255,"big":9007199254740993}`)}); res.IsError {
		t.Errorf("valid enum input failed: %+v", res)
	}
	for _, bad := range []string{`{"status":"pending"}`, `{"kind":null}`, `{"priority":4}`, `{"priority":"2"}`, `{"big":9007199254740992}`} {
		if res := raw(t, client, &mcp.CallToolParams{Name: "filter", Arguments: json.RawMessage(bad)}); !res.IsError {
			t.Errorf("invalid enum input %s was accepted", bad)
		}
	}
	if res := raw(t, client, &mcp.CallToolParams{Name: "ticket"}); res.IsError {
		t.Errorf("nil enum pointers in a result = %+v", res)
	}
	capture(t)
	next.Kind = new("feature")
	if out, err := holontest.Call(t.Context(), client, show, holon.NoInput{}); err == nil {
		t.Errorf("result outside its enum was accepted: %+v", out)
	}
}

const secret = "password=hunter2"

type unreadable struct{ error }

func (unreadable) Unwrap() error { panic(secret) }

func TestErrors(t *testing.T) {
	refusal := &holon.ToolError{Message: "No such order.", Data: map[string]any{"code": "missing"}, Cause: errors.New(secret)}
	app := newApp()
	fail := func(name string, run func() error) holon.Func[holon.NoInput, holon.NoOutput] {
		return app.Fn.Read("Fail.", func(context.Context, holon.NoInput) (holon.NoOutput, error) { return holon.NoOutput{}, run() }, holon.WithName(name))
	}
	cases := map[string]holon.Func[holon.NoInput, holon.NoOutput]{
		"failed. The app's logs have the cause, under ":    fail("failed", func() error { return errors.New(secret) }),
		"panicked failed. The app's logs have the cause, ": fail("panicked", func() error { panic(secret) }),
		"broken failed. The app's logs have the cause, ":   fail("broken", func() error { return unreadable{} }),
		"No such order.": fail("refused", func() error { return fmt.Errorf("load: %w", refusal) }),
	}
	client := holontest.New(t, app)
	for want, function := range cases {
		t.Run(function.Name(), func(t *testing.T) {
			logs := capture(t)
			_, err := holontest.Call(t.Context(), client, function, holon.NoInput{})
			if said := fmt.Sprint(err); !strings.Contains(said, want) || strings.Contains(said, secret) {
				t.Errorf("caller saw %v", err)
			}
			if refused, ok := errors.AsType[*holon.ToolError](err); ok != (function.Name() == "refused") || ok && !reflect.DeepEqual(refused.Data, refusal.Data) {
				t.Errorf("caller saw %#v", err)
			}
			if !strings.Contains(logs.String(), secret) || function.Name() == "panicked" && !strings.Contains(logs.String(), "testing_test.go:") {
				t.Errorf("logs = %q", logs.String())
			}
		})
	}
}

func removal(app *holon.App) holon.Func[order, order] {
	return app.Fn.WriteConfirmed("Remove.",
		func(ctx holon.WriteContext, in order) (order, error) {
			return order{ID: in.ID + " for " + holon.Context(ctx).Principal.Subject}, ctx.Err()
		},
		func(ctx context.Context, _ order) (holon.Question, error) {
			if holon.Context(ctx).Principal.Subject != "ada" {
				return holon.Question{}, &holon.ToolError{Message: "You have no such order."}
			}
			return holon.Ask("Remove it?"), nil
		}, holon.WithName("remove"))
}

func answer(tool, arguments, state, action string) *mcp.CallToolParams {
	return &mcp.CallToolParams{
		Name: tool, Arguments: json.RawMessage(arguments), RequestState: state,
		InputResponses: mcp.InputResponseMap{"confirm": &mcp.ElicitResult{Action: action}},
	}
}

func TestConfirmation(t *testing.T) {
	app := newApp()
	remove, read := removal(app), app.Fn.Read("Show.", show)
	ada, ctx := holontest.New(t, app, holontest.As("ada")), t.Context()
	if got, err := holontest.CallConfirmed(ctx, ada, remove, order{ID: "7"}, "Remove it?"); err != nil || got.ID != "7 for ada" {
		t.Errorf("confirmed call = %+v, %v", got, err)
	}
	for want, call := range map[string]func() (order, error){
		"confirmation required": func() (order, error) { return holontest.Call(ctx, ada, remove, order{}) },
		`expected "Sell it?"`:   func() (order, error) { return holontest.CallConfirmed(ctx, ada, remove, order{}, "Sell it?") },
		"without asking":        func() (order, error) { return holontest.CallConfirmed(ctx, ada, read, order{}, "Show it?") },
		"You have no such order.": func() (order, error) {
			return holontest.CallConfirmed(ctx, ada.With(holontest.As("eve")), remove, order{}, "Remove it?")
		},
	} {
		if _, err := call(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %q", err, want)
		}
	}
	state := raw(t, ada, &mcp.CallToolParams{Name: "remove", Arguments: order{ID: "7"}}).RequestState
	if declined := raw(t, ada, answer("remove", `{"id":"7"}`, state, "decline")); !declined.IsError {
		t.Errorf("declined = %+v", declined)
	}
}

func TestConfirmationByTyping(t *testing.T) {
	questions := map[string]holon.Question{"tea": holon.Ask("Erase it?").Typed("tea"), "blank": holon.Ask(" "), "mute": holon.Ask("Erase it?").Typed(" ")}
	app := newApp()
	erase := app.Fn.WriteConfirmed("Erase.", save, func(_ context.Context, in order) (holon.Question, error) { return questions[in.ID], nil }, holon.WithName("erase"))
	client, ctx, logs := holontest.New(t, app), t.Context(), capture(t)
	if got, err := holontest.CallConfirmed(ctx, client, erase, order{ID: "tea"}, "Erase it?", "tea"); err != nil || got.ID != "tea" {
		t.Errorf("the text typed = %+v, %v", got, err)
	}
	expectCall(t, client, erase, order{ID: "gone"}, order{ID: "gone"})
	const refusal = "erase was not confirmed, so it did nothing. Type tea to confirm."
	if _, err := holontest.CallConfirmed(ctx, client, erase, order{ID: "tea"}, "Erase it?", "Tea"); err == nil || err.Error() != refusal {
		t.Errorf("other text typed: %v", err)
	}
	for id, want := range map[string]string{"blank": "empty question", "mute": "empty text to type"} {
		logs.Reset()
		if _, err := holontest.Call(ctx, client, erase, order{ID: id}); err == nil || !strings.Contains(logs.String(), want) {
			t.Errorf("%s: %v, logs: %s", id, err, logs)
		}
	}
	asked := raw(t, client, &mcp.CallToolParams{Name: "erase", Arguments: order{ID: "tea"}})
	if form := marshal(t, asked.InputRequests["confirm"].(*mcp.ElicitParams).RequestedSchema); form != `{"properties":{"confirmation":{"title":"Type tea to confirm","type":"string"}},"required":["confirmation"],"type":"object"}` {
		t.Errorf("form = %s", form)
	}
	if untyped := raw(t, client, answer("erase", `{"id":"tea"}`, asked.RequestState, "accept")); !untyped.IsError || untyped.Content[0].(*mcp.TextContent).Text != refusal {
		t.Errorf("accepted without the text = %+v", untyped)
	}
	const cannot = "erase asks its caller to confirm first, which this client cannot do."
	for _, tc := range []struct {
		version  string
		declared *mcp.ElicitationCapabilities
		want     string
	}{
		{"2025-11-25", nil, cannot},
		{"2026-07-28", nil, cannot},
		{"2026-07-28", &mcp.ElicitationCapabilities{URL: &mcp.URLElicitationCapabilities{}}, cannot},
		{"2026-07-28", &mcp.ElicitationCapabilities{}, ""},
	} {
		near, far := mcp.NewInMemoryTransports()
		if _, err := app.Server().Connect(ctx, far, nil); err != nil {
			t.Fatal(err)
		}
		session, err := mcp.NewClient(&mcp.Implementation{Name: "host", Version: "1"}, &mcp.ClientOptions{
			Capabilities:   &mcp.ClientCapabilities{Elicitation: tc.declared},
			MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
		}).Connect(ctx, near, &mcp.ClientSessionOptions{ProtocolVersion: tc.version})
		if err != nil {
			t.Fatal(err)
		}
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "erase", Arguments: order{ID: "tea"}})
		session.Close()
		if err != nil || res.IsError != (tc.want != "") || res.NeedsInput() != (tc.want == "") || (res.IsError && res.Content[0].(*mcp.TextContent).Text != tc.want) {
			t.Errorf("%s, declaring %+v = %+v, %v", tc.version, tc.declared, res, err)
		}
	}
	for _, action := range []string{"decline", "cancel"} {
		if refused := raw(t, client, answer("erase", `{"id":"gone"}`, asked.RequestState, action)); !refused.IsError {
			t.Errorf("%s with nothing left to ask = %+v", action, refused)
		}
	}
}

func TestConfirmationIsBound(t *testing.T) {
	type input struct {
		ID string `json:"id"`
		N  int64  `json:"n"`
	}
	base := holon.Ask("Purge it?")
	question := base
	who := holon.Principal{Issuer: "https://issuer.test", Subject: "ada", ClientID: "cli"}
	serve := func() *holontest.Client {
		app := newApp()
		for _, name := range []string{"purge", "archive"} {
			app.Fn.WriteConfirmed("Purge.",
				func(holon.WriteContext, input) (holon.NoOutput, error) { return holon.NoOutput{}, nil },
				func(context.Context, input) (holon.Question, error) { return question, nil },
				holon.WithName(name))
		}
		return holontest.New(t, app, holontest.WithPrincipal(who), holontest.FromCaller("s1", "web"))
	}
	ada := serve()
	as := func(iss, sub, cid, act string) *holontest.Client {
		return ada.With(holontest.WithPrincipal(holon.Principal{
			Issuer: cmp.Or(iss, who.Issuer), Subject: cmp.Or(sub, who.Subject), ClientID: cmp.Or(cid, who.ClientID), Actor: json.RawMessage(act),
		}))
	}
	const arguments = `{"id":"7","n":9007199254740993}`
	state := raw(t, ada, &mcp.CallToolParams{Name: "purge", Arguments: json.RawMessage(arguments)}).RequestState
	for name, tc := range map[string]struct {
		client                 *holontest.Client
		tool, arguments, state string
		question               holon.Question
	}{
		"another issuer":              {client: as("https://other.test", "", "", "")},
		"another subject":             {client: as("", "eve", "", "")},
		"another client":              {client: as("", "", "other", "")},
		"another actor":               {client: as("", "", "", `{"sub":"agent"}`)},
		"another app":                 {client: ada.With(holontest.FromCaller("s1", "other"))},
		"another session":             {client: ada.With(holontest.FromCaller("s2", "web"))},
		"another tool":                {tool: "archive"},
		"a neighboring large integer": {arguments: `{"id":"7","n":9007199254740992}`},
		"another instance":            {client: serve()},
		"a later expiry":              {state: "9" + state},
		"another question":            {question: holon.Ask("Purge it and its backups?")},
	} {
		question = cmp.Or(tc.question, base)
		if !raw(t, cmp.Or(tc.client, ada), answer(cmp.Or(tc.tool, "purge"), cmp.Or(tc.arguments, arguments), cmp.Or(tc.state, state), "accept")).NeedsInput() {
			t.Errorf("%s: ran on ada's confirmation", name)
		}
	}
	question = holon.Ask("Purge it and its backups?")
	if !raw(t, ada, answer("purge", arguments, state, "decline")).IsError {
		t.Error("another question: asked again after a refusal")
	}
	question = base.Typed("7")
	typed := answer("purge", arguments, raw(t, ada, &mcp.CallToolParams{Name: "purge", Arguments: json.RawMessage(arguments)}).RequestState, "accept")
	typed.InputResponses["confirm"] = &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirmation": "8"}}
	question = base.Typed("8")
	if !raw(t, ada, typed).NeedsInput() {
		t.Error("other text to type: ran on the old confirmation")
	}
	question = base
	if result := raw(t, ada, answer("purge", `{"n":9007199254740993, "id":"7"}`, state, "accept")); result.NeedsInput() || result.IsError {
		t.Errorf("ada's own confirmation = %+v", result)
	}
}

func TestConfirmationExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newApp()
		removal(app)
		ada := holontest.New(t, app, holontest.As("ada"))
		state := raw(t, ada, &mcp.CallToolParams{Name: "remove", Arguments: order{ID: "7"}}).RequestState
		accept := answer("remove", `{"id":"7"}`, state, "accept")
		time.Sleep(5 * time.Minute)
		if raw(t, ada, accept).NeedsInput() {
			t.Error("expired within five minutes")
		}
		time.Sleep(time.Millisecond)
		if !raw(t, ada, accept).NeedsInput() {
			t.Error("ran on an expired confirmation")
		}
	})
}

func TestCallsToOtherApps(t *testing.T) {
	var ran, unlisted atomic.Int64
	peer := newApp()
	add := func(name string, hints *mcp.ToolAnnotations) {
		mcp.AddTool(peer.Server(), &mcp.Tool{Name: name, Annotations: hints}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			ran.Add(1)
			return nil, nil, nil
		})
	}
	add("unannotated", nil)
	add("partial", &mcp.ToolAnnotations{IdempotentHint: true})
	add("save", &mcp.ToolAnnotations{DestructiveHint: new(false)})
	add("wipe", &mcp.ToolAnnotations{DestructiveHint: new(true)})
	peer.Server().AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			if code := unlisted.Load(); method == "tools/list" && code != 0 {
				return nil, &jsonrpc.Error{Code: code, Message: "not listed"}
			}
			return next(ctx, method, request)
		}
	})
	server := httptest.NewServer(peer.Handler(true))
	defer server.Close()
	t.Setenv("STOCK_MCP_URL", server.URL+"/mcp")
	stock, err := holon.Connect(t.Context(), "stock")
	if err != nil {
		t.Fatal(err)
	}
	defer stock.Close()

	call := func(ctx context.Context, tool order) error {
		_, err := stock.CallTool(ctx, &mcp.CallToolParams{Name: tool.ID, Arguments: map[string]any{}})
		return err
	}
	writeCall := func(ctx holon.WriteContext, in order) (order, error) { return in, call(ctx, in) }
	app := newApp()
	ask := app.Fn.WriteConfirmed("Ask.",
		func(ctx holon.WriteContext, _ order) (order, error) { return order{}, call(ctx, order{"wipe"}) },
		func(ctx context.Context, in order) (holon.Question, error) { return holon.Ask("Sure?"), call(ctx, in) },
		holon.WithName("ask"), holon.WithNonDestructive())
	app.Fn.Read("Read.", func(ctx context.Context, in order) (order, error) { return in, call(ctx, in) }, holon.WithName("read"))
	app.Fn.Write("Write.", writeCall, holon.WithName("write"), holon.WithNonDestructive())
	app.Fn.Write("Destroy.", writeCall, holon.WithName("destroy"))

	client, logs := holontest.New(t, app), capture(t)
	session, err := client.RawSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	calls := func(caller, tool, refusal string) {
		t.Helper()
		logs.Reset()
		before := ran.Load()
		_, _ = session.CallTool(t.Context(), &mcp.CallToolParams{Name: caller, Arguments: order{tool}})
		if refused := ran.Load() == before; refused != (refusal != "") || !strings.Contains(logs.String(), refusal) {
			t.Errorf("%s calls %s: refused %t, want %q in the logs: %s", caller, tool, refused, refusal, logs)
		}
	}
	for code, refusal := range map[int64]string{1001: "", 1002: "", jsonrpc.CodeInternalError: "stock's tools"} {
		unlisted.Store(code)
		calls("read", "save", refusal)
	}
	unlisted.Store(0)
	calls("read", "unannotated", "")
	calls("read", "save", "read is declared read and called stock.save, which is not read-only")
	calls("ask", "save", "ask's confirm is declared read and called stock.save, which is not read-only")
	calls("write", "save", "")
	calls("write", "wipe", "write is declared non-destructive and called stock.wipe, which may be destructive")
	calls("write", "partial", "write is declared non-destructive and called stock.partial, which may be destructive")
	calls("destroy", "wipe", "")
	if err := call(t.Context(), order{"wipe"}); err != nil {
		t.Errorf("outside a declared function: %v", err)
	}
	if _, err := holontest.CallConfirmed(t.Context(), client, ask, order{"unannotated"}, "Sure?"); err == nil || !strings.Contains(logs.String(), "ask is declared non-destructive and called stock.wipe") {
		t.Errorf("a confirmed write calls wipe: %v, logs: %s", err, logs)
	}
	add("save", &mcp.ToolAnnotations{ReadOnlyHint: true})
	calls("read", "save", "")
}
