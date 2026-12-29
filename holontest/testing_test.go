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
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/holon-sh/protocol/runtimecontract"
	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const orderSchema = `{"additionalProperties":false,"properties":{"id":{"type":"string"}},"required":["id"],"title":"order","type":"object"}`

type order struct {
	ID string `json:"id"`
}

func show(_ context.Context, in order) (order, error) { return in, nil }
func ping(context.Context, struct{}) (string, error)  { return "pong", nil }
func save(_ context.Context, in order) (order, error) { return in, nil }
func touch(context.Context, struct{}) error           { return nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newApp() *holon.App {
	return holon.NewApp(holon.AppConfig{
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

func expectCall[In, Out any](t *testing.T, client *holontest.Client, fn holon.Callable[In, Out], in In, want Out) {
	t.Helper()
	if got, err := holontest.Call(t.Context(), client, fn, in); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Call(%s) = %#v, %v, want %#v", fn.Name(), got, err, want)
	}
}

type (
	jobRef struct {
		JobID holon.TaskID `json:"job_id"`
	}
	job struct {
		JobID holon.TaskID    `json:"job_id"`
		State holon.TaskState `json:"state"`
	}
)

func begin(ctx context.Context, _ order) (job, error) {
	id, err := holon.NewTaskID(ctx)
	return job{id, holon.TaskState{Status: holon.TaskWorking}}, err
}

func look(_ context.Context, in jobRef) (*job, error) {
	return &job{in.JobID, holon.TaskState{Status: holon.TaskWorking}}, nil
}

func TestListedTools(t *testing.T) {
	type page[T any] struct {
		Items []T `json:"items"`
	}
	ask := func(context.Context, order) (holon.Question, error) { return holon.Ask("Sure?"), nil }
	app := newApp()
	visibility := []string{"app"}
	app.Fn.Read("show", "Show.", show).PageVisibility(visibility...)
	visibility[0] = "model"
	app.Fn.Read("ping", "Ping.", ping).Page()
	app.Fn.Read("page", "Page.", func(context.Context, struct{}) (page[order], error) { return page[order]{}, nil })
	app.Fn.Write("save", "Save.", save).Idempotent().NonDestructive()
	app.Fn.Write("touch", "Touch.", holon.Void(touch)).NonDestructive()
	app.Fn.Write("send", "Send.", save).Confirm(ask).NonDestructive()
	app.Fn.Write("remove", "Remove.", save).Confirm(ask)
	app.Fn.Write("purge", "Purge.", save).Idempotent()
	export := app.Fn.Write("export", "Export.", begin)
	app.Task(export, app.Fn.Read("get_export", "Look at an export.", look)).
		Cancel("stop_export", "Stop an export.", func(context.Context, job) error { return nil })
	export.NonDestructive()
	app.Event("unlisted", "An event is not a tool.",
		func(context.Context, order, string) ([]order, error) { return nil, nil },
		func(context.Context, order) (string, error) { return "", nil },
	)

	listed := tools(t, holontest.New(t, app))
	type described struct{ hints, meta string }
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
		got[tool.Name] = described{strings.Join(hints, ", "), marshal(t, tool.Meta)}
	}
	if schema := marshal(t, listed["touch"].InputSchema); schema != `{"additionalProperties":false,"properties":{},"type":"object"}` {
		t.Errorf("input schema without arguments = %s", schema)
	}
	if schema := marshal(t, listed["show"].OutputSchema); schema != orderSchema {
		t.Errorf("output schema = %s", schema)
	}
	if schema := marshal(t, listed["page"].OutputSchema); schema != `{"additionalProperties":false,"properties":{"items":{"items":`+orderSchema+`,"type":"array"}},"required":["items"],"type":"object"}` {
		t.Errorf("generic output schema = %s", schema)
	}
	if schema := marshal(t, listed["touch"].OutputSchema); schema != `{"properties":{"result":{"type":"null"}},"required":["result"],"type":"object"}` {
		t.Errorf("output schema of a function that returns nothing = %s", schema)
	}
	want := map[string]described{
		"show":   {"reads, idempotent, output schema", `{"ui":{"resourceUri":"ui://page","visibility":["app"]}}`},
		"ping":   {"reads, idempotent, output schema", `{"ui":{"resourceUri":"ui://page"}}`},
		"page":   {"reads, idempotent, output schema", "null"},
		"save":   {"idempotent, output schema", "null"},
		"touch":  {"output schema", "null"},
		"send":   {"output schema", "null"},
		"remove": {"destroys, output schema", "null"},
		"purge":  {"destroys, idempotent, output schema", "null"},
		// What a caller does to a task has the effect of the function that starts it.
		"export":      {"output schema", "null"},
		"get_export":  {"reads, idempotent, output schema", "null"},
		"stop_export": {"output schema", "null"},
	}
	if !maps.Equal(got, want) {
		t.Errorf("listed tools =\n%v, want\n%v", got, want)
	}
}

func TestCallsCarryIdentity(t *testing.T) {
	app := newApp()
	whoami := app.Fn.Read("whoami", "Who is calling?", func(ctx context.Context, _ struct{}) (*holon.Principal, error) {
		return holon.Context(ctx).Principal()
	})
	principal := holon.Principal{
		Issuer: "https://auth.example", Subject: "ada", ClientID: "cli", Scopes: []string{"read", "write"},
		Claims: map[string]json.RawMessage{"name": json.RawMessage(`"Ada"`)}, Actor: json.RawMessage(`{"sub":"agent"}`),
	}
	ada := holontest.New(t, app, holontest.WithPrincipal(principal), holontest.FromCaller("s1", "web"))
	if got, err := holontest.Call(t.Context(), ada, whoami, struct{}{}); err != nil || !reflect.DeepEqual(got, &principal) || got.Claim("name") != "Ada" || got.Claim("email") != "" {
		t.Errorf("principal = %+v, %v", got, err)
	}
	if _, err := holontest.Call(t.Context(), ada.With(holontest.As("")), whoami, struct{}{}); err == nil || err.Error() != "Sign in first." {
		t.Errorf("anonymous: %v", err)
	}
	if text, err := holontest.Call(t.Context(), ada.With(holontest.FromCaller("", "web")), whoami, struct{}{}); err == nil {
		t.Errorf("an app without a session called as %s", text)
	}

	type seen struct {
		Principal *holon.Principal `json:"principal"`
		Caller    *holon.Caller    `json:"caller"`
	}
	app.Fn.Read("peer_who", "Report peer caller.", func(ctx context.Context, _ struct{}) (string, error) {
		p, _ := holon.Context(ctx).Principal()
		raw, err := json.Marshal(seen{Principal: p, Caller: holon.Context(ctx).Caller})
		return string(raw), err
	})
	caller := &holon.Caller{App: "web", Session: "s1"}
	peer := ada.With(holontest.WithPrincipal(holon.Principal{}))
	if first, second := peer.URL(), peer.URL(); first != second || !strings.HasSuffix(first, "/mcp") {
		t.Fatalf("peer.URL() = %q then %q", first, second)
	}
	configured := peer.With(holontest.FromCaller("", ""), holontest.WithPrincipal(holon.Principal{Issuer: "https://auth.example", Subject: "default", ClientID: "cli"}))
	var dep *mcp.ClientSession
	var wrap func(context.Context) context.Context
	front := newApp()
	callPeer := front.Fn.Read("call", "Call peer.", func(ctx context.Context, _ struct{}) (string, error) {
		res, err := dep.CallTool(wrap(ctx), &mcp.CallToolParams{Name: "peer_who", Arguments: map[string]any{}})
		if err != nil {
			return "", err
		}
		return res.Content[0].(*mcp.TextContent).Text, nil
	})
	frontClient := holontest.New(t, front, holontest.WithPrincipal(principal))
	sendCaller := func(value string) holon.ConnectOption {
		return holon.WithTransport(func(next http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(r *http.Request) (*http.Response, error) {
				r = r.Clone(r.Context())
				r.Header.Set(runtimecontract.CallerHeader, value)
				return next.RoundTrip(r)
			})
		})
	}
	for name, tc := range map[string]struct {
		url  string
		opts []holon.ConnectOption
		wrap func(context.Context) context.Context
		want seen
	}{
		"inherited": {peer.URL(), nil, func(ctx context.Context) context.Context { return ctx }, seen{Principal: &principal, Caller: caller}},
		"actAs default": {peer.URL(), nil, func(ctx context.Context) context.Context {
			return holon.ActAs(ctx, "bob", holon.WithActor("scheduler"))
		}, seen{Principal: &holon.Principal{Issuer: "https://issuer.test", Subject: "bob", ClientID: "holon-testing", Scopes: []string{}, Actor: json.RawMessage(`{"sub":"scheduler"}`)}, Caller: caller}},
		"asApp":                 {peer.URL(), nil, holon.AsApp, seen{Caller: caller}},
		"caller override":       {peer.URL(), []holon.ConnectOption{sendCaller("s1/billing")}, holon.AsApp, seen{Caller: caller}},
		"blank caller override": {peer.URL(), []holon.ConnectOption{sendCaller("")}, holon.AsApp, seen{Caller: caller}},
		"caller passthrough":    {configured.URL(), []holon.ConnectOption{sendCaller("s1/billing")}, holon.AsApp, seen{Principal: &holon.Principal{Issuer: "https://auth.example", Subject: "default", ClientID: "cli", Scopes: []string{}}, Caller: &holon.Caller{App: "billing", Session: "s1"}}},
		"actAs custom":          {configured.URL(), nil, func(ctx context.Context) context.Context { return holon.ActAs(ctx, "bob") }, seen{Principal: &holon.Principal{Issuer: "https://auth.example", Subject: "bob", ClientID: "cli", Scopes: []string{}}}},
		"default on URL":        {configured.URL(), nil, holon.AsApp, seen{Principal: &holon.Principal{Issuer: "https://auth.example", Subject: "default", ClientID: "cli", Scopes: []string{}}}},
	} {
		t.Setenv("TASKS_MCP_URL", tc.url)
		var err error
		if dep, err = holon.Connect(t.Context(), "tasks", tc.opts...); err != nil {
			t.Fatal(err)
		}
		wrap = tc.wrap
		text, err := holontest.Call(t.Context(), frontClient, callPeer, struct{}{})
		var got seen
		if err != nil || json.Unmarshal([]byte(text), &got) != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("peer %s = %s, %v; want %+v", name, text, err, tc.want)
		}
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
	app.Fn.Read("ping", "Ping.", ping)
	quiet := app.Fn.Write("touch", "Touch.", holon.Void(touch))
	shown := app.Fn.Read("show", "Show.", show)
	showInvoice := app.Fn.Read("invoice", "Invoice.", func(context.Context, struct{}) (invoice, error) { return next, nil })
	app.Fn.Read("digest", "Digest.", func(context.Context, struct{}) (digest, error) { return digest("hi"), nil })
	listInvoices := app.Fn.Read("invoices", "Invoices.", func(context.Context, struct{}) ([]invoice, error) { return []invoice{{}}, nil })

	client := holontest.New(t, app)
	expectCall(t, client, shown, order{ID: "7"}, order{ID: "7"})
	expectCall(t, client, quiet, struct{}{}, struct{}{})
	for _, tc := range []struct {
		name string
		args any
		want string
	}{
		{"show", order{ID: "7"}, `{"content":[{"type":"text","text":"{\"id\":\"7\"}"}],"structuredContent":{"id":"7"}}`},
		{"ping", nil, `{"content":[{"type":"text","text":"pong"}],"structuredContent":{"result":"pong"}}`},
		{"touch", nil, `{"content":[],"structuredContent":{"result":null}}`},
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
		"pattern":  {func() error { _, err := holontest.Call(t.Context(), client, showInvoice, struct{}{}); return err }, invoice{Cents: 100, Email: "ada@example.com", Code: "SECRET_123", Items: []string{"x"}}},
		"nilItems": {func() error { _, err := holontest.Call(t.Context(), client, showInvoice, struct{}{}); return err }, invoice{Cents: 100, Email: "ada@example.com", Code: "abc"}},
		"list":     {func() error { _, err := holontest.Call(t.Context(), client, listInvoices, struct{}{}); return err }, invoice{}},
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
	accept := app.Fn.Read("accept", "Accept.", func(context.Context, sliceInput) (bundle, error) { return out, nil })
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
	const wantSchema = `{"additionalProperties":false,"properties":{"byKey":{"additionalProperties":{"items":{"type":"string"},"type":"array"},"type":"object"},"items":{"items":{"type":"string"},"type":"array"},"nested":{"items":{"items":{"type":"string"},"type":"array"},"type":"array"},"omit":{"items":{"type":"string"},"type":"array"},"optItems":{"items":{"type":"string"},"type":["null","array"]},"optPhoto":{"type":["null","string"]},"photo":{"type":"string"},"raw":true},"required":["items","optItems","nested","byKey","photo","optPhoto","raw"],"title":"bundle","type":"object"}`
	if schema := marshal(t, tools(t, client)["accept"].OutputSchema); schema != wantSchema {
		t.Errorf("output schema = %s, want %s", schema, wantSchema)
	}
}

func TestNonStructOutputs(t *testing.T) {
	whenAt := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	app := newApp()
	list := app.Fn.Read("list", "List.", func(context.Context, struct{}) ([]order, error) { return []order{{ID: "1"}}, nil })
	byID := app.Fn.Read("byID", "By ID.", func(context.Context, struct{}) (map[string]order, error) {
		return map[string]order{"a": {ID: "1"}}, nil
	})
	count := app.Fn.Read("count", "Count.", func(context.Context, struct{}) (int64, error) { return 9007199254740993, nil })
	maybe := app.Fn.Read("maybe", "Maybe.", func(_ context.Context, in order) (*order, error) {
		if in.ID == "" {
			return nil, nil
		}
		return &in, nil
	})
	when := app.Fn.Read("when", "When.", func(context.Context, struct{}) (time.Time, error) { return whenAt, nil })
	client := holontest.New(t, app)

	listed := tools(t, client)
	wrap := func(s string) string {
		return `{"additionalProperties":false,"properties":{"result":` + s + `},"required":["result"],"type":"object"}`
	}
	for _, tc := range []struct {
		name, schema, want string
		args               any
	}{
		{"list", wrap(`{"items":` + orderSchema + `,"type":"array"}`), `{"content":[{"type":"text","text":"[{\"id\":\"1\"}]"}],"structuredContent":{"result":[{"id":"1"}]}}`, nil},
		{"byID", `{"additionalProperties":` + orderSchema + `,"type":"object"}`, `{"content":[{"type":"text","text":"{\"a\":{\"id\":\"1\"}}"}],"structuredContent":{"a":{"id":"1"}}}`, nil},
		{"count", wrap(`{"maximum":9223372036854776000,"minimum":-9223372036854776000,"type":"integer"}`), `{"content":[{"type":"text","text":"9007199254740993"}],"structuredContent":{"result":9007199254740993}}`, nil},
		{"maybe", wrap(`{"additionalProperties":false,"properties":{"id":{"type":"string"}},"required":["id"],"title":"order","type":["null","object"]}`), `{"content":[{"type":"text","text":"{\"id\":\"7\"}"}],"structuredContent":{"result":{"id":"7"}}}`, order{ID: "7"}},
		{"maybe", "", `{"content":[{"type":"text","text":"null"}],"structuredContent":{"result":null}}`, order{}},
		{"when", wrap(`{"format":"date-time","type":"string"}`), `{"content":[{"type":"text","text":"\"2026-12-24T15:00:00Z\""}],"structuredContent":{"result":"2026-12-24T15:00:00Z"}}`, nil},
	} {
		if schema := marshal(t, listed[tc.name].OutputSchema); tc.schema != "" && schema != tc.schema {
			t.Errorf("%s output = %s, want %s", tc.name, schema, tc.schema)
		}
		if got := wire(t, raw(t, client, &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})); got != tc.want {
			t.Errorf("%s = %s, want %s", tc.name, got, tc.want)
		}
	}
	expectCall(t, client, list, struct{}{}, []order{{ID: "1"}})
	expectCall(t, client, byID, struct{}{}, map[string]order{"a": {ID: "1"}})
	expectCall(t, client, count, struct{}{}, int64(9007199254740993))
	expectCall(t, client, maybe, order{ID: "7"}, &order{ID: "7"})
	expectCall(t, client, maybe, order{}, nil)
	expectCall(t, client, when, struct{}{}, whenAt)
}

type window struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func (w *window) Validate() error {
	if w.From == "" {
		return &holon.ToolError{Message: "from is empty", Data: map[string]any{"field": "from"}}
	}
	if w.From > w.To {
		return errors.New("from is after to")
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
	app.Fn.Read("item", "Echo.", func(_ context.Context, in itemInput) (itemInput, error) { return in, nil })
	app.Fn.Read("show", "Show.", show)
	app.Fn.Read("ping", "Ping.", ping)
	app.Fn.Read("window", "Window.", func(_ context.Context, in window) (window, error) { return in, nil })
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
		{"show", "{\"id\":\"a\xffb\"}", "invalid UTF-8"},
		{"ping", `{"extra":true}`, ""},
		{"window", `{"from":"b","to":"a"}`, "Input validation error: from is after to"},
		{"window", `{"from":"","to":"a"}`, `"text":"from is empty"}],"structuredContent":{"field":"from"}`},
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
	app.Fn.Read("filter", "Filter.", func(_ context.Context, in filter) (filter, error) { return in, nil })
	show := app.Fn.Read("ticket", "Ticket.", func(context.Context, struct{}) (ticket, error) { return next, nil })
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
	if out, err := holontest.Call(t.Context(), client, show, struct{}{}); err == nil {
		t.Errorf("result outside its enum was accepted: %+v", out)
	}
}

const secret = "password=hunter2"

type unreadable struct{ error }

func (unreadable) Unwrap() error { panic(secret) }

func TestErrors(t *testing.T) {
	refusal := &holon.ToolError{Message: "No such order.", Data: map[string]any{"code": "missing"}, Cause: errors.New(secret)}
	app := newApp()
	fail := func(name string, run func() error) *holon.ReadFn[struct{}, struct{}] {
		return app.Fn.Read(name, "Fail.", holon.Void(func(context.Context, struct{}) error { return run() }))
	}
	cases := map[string]*holon.ReadFn[struct{}, struct{}]{
		"failed. The app's logs have the cause, under ":    fail("failed", func() error { return errors.New(secret) }),
		"panicked failed. The app's logs have the cause, ": fail("panicked", func() error { panic(secret) }),
		"broken failed. The app's logs have the cause, ":   fail("broken", func() error { return unreadable{} }),
		"No such order.": fail("refused", func() error { return fmt.Errorf("load: %w", refusal) }),
		"foreign failed. The app's logs have the cause, ": fail("foreign", func() error {
			return &jsonrpc.Error{Message: secret, Data: json.RawMessage(`{"type":"about:blank","see":"https://holonlabs.ai/problems/"}`)}
		}),
		"Let reports act as you.": fail("unallowed", func() error {
			return fmt.Errorf("%s: %w", secret, &jsonrpc.Error{Message: "Let reports act as you.", Data: json.RawMessage(`{"type":"https://holonlabs.ai/problems/delegation-required"}`)})
		}),
	}
	client := holontest.New(t, app)
	for want, function := range cases {
		t.Run(function.Name(), func(t *testing.T) {
			logs := capture(t)
			_, err := holontest.Call(t.Context(), client, function, struct{}{})
			if said := fmt.Sprint(err); !strings.Contains(said, want) || strings.Contains(said, secret) {
				t.Errorf("caller saw %v", err)
			}
			if refused, ok := errors.AsType[*holon.ToolError](err); ok == strings.Contains(want, "logs") || function.Name() == "refused" && !reflect.DeepEqual(refused.Data, refusal.Data) {
				t.Errorf("caller saw %#v", err)
			}
			if !strings.Contains(logs.String(), secret) || function.Name() == "panicked" && !strings.Contains(logs.String(), "testing_test.go:") {
				t.Errorf("logs = %q", logs.String())
			}
		})
	}
}

func removal(app *holon.App) *holon.WriteFn[order, order] {
	return app.Fn.Write("remove", "Remove.",
		func(ctx context.Context, in order) (order, error) {
			principal, _ := holon.Context(ctx).Principal()
			return order{ID: in.ID + " for " + string(principal.Subject)}, ctx.Err()
		}).
		Confirm(func(ctx context.Context, _ order) (holon.Question, error) {
			if principal, _ := holon.Context(ctx).Principal(); principal.Subject != "ada" {
				return holon.Question{}, &holon.ToolError{Message: "You have no such order."}
			}
			return holon.Ask("Remove it?"), nil
		})
}

func answer(tool, arguments, state, action string) *mcp.CallToolParams {
	return &mcp.CallToolParams{
		Name: tool, Arguments: json.RawMessage(arguments), RequestState: state,
		InputResponses: mcp.InputResponseMap{"confirm": &mcp.ElicitResult{Action: action}},
	}
}

func TestConfirmation(t *testing.T) {
	app := newApp()
	remove, read := removal(app), app.Fn.Read("show", "Show.", show)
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
}

func TestConfirmationByTyping(t *testing.T) {
	questions := map[string]holon.Question{"tea": holon.Ask("Erase it?").Typed("tea"), "blank": holon.Ask(" "), "mute": holon.Ask("Erase it?").Typed(" ")}
	app := newApp()
	erase := app.Fn.Write("erase", "Erase.", save).Confirm(func(_ context.Context, in order) (holon.Question, error) { return questions[in.ID], nil })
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
			app.Fn.Write(name, "Purge.", holon.Void(func(context.Context, input) error { return nil })).
				Confirm(func(context.Context, input) (holon.Question, error) { return question, nil })
		}
		return holontest.New(t, app, holontest.WithPrincipal(who), holontest.FromCaller("s1", "web"))
	}
	ada := serve()
	as := func(iss string, sub holon.Subject, cid, act string) *holontest.Client {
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
	t.Setenv("STOCK_MCP_URL", holontest.New(t, peer).URL())
	stock, err := holon.Connect(t.Context(), "stock")
	if err != nil {
		t.Fatal(err)
	}
	defer stock.Close()

	call := func(ctx context.Context, tool order) error {
		_, err := stock.CallTool(ctx, &mcp.CallToolParams{Name: tool.ID, Arguments: map[string]any{}})
		return err
	}
	writeCall := func(ctx context.Context, in order) (order, error) { return in, call(ctx, in) }
	app := newApp()
	ask := app.Fn.Write("ask", "Ask.",
		func(ctx context.Context, _ order) (order, error) { return order{}, call(ctx, order{"wipe"}) }).
		Confirm(func(ctx context.Context, in order) (holon.Question, error) { return holon.Ask("Sure?"), call(ctx, in) }).
		NonDestructive()
	app.Fn.Read("read", "Read.", func(ctx context.Context, in order) (order, error) { return in, call(ctx, in) })
	app.Fn.Write("write", "Write.", writeCall).NonDestructive()
	app.Fn.Write("destroy", "Destroy.", writeCall)
	scan := app.Fn.Read("scan", "Scan.", begin)
	app.Task(scan, app.Fn.Read("get_scan", "Look at a scan.", look)).
		Cancel("stop_scan", "Stop a scan.", func(ctx context.Context, _ job) error { return call(ctx, order{"wipe"}) })

	client, logs := holontest.New(t, app, holontest.As("alice")), capture(t)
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
	scanning, err := holontest.Start(t.Context(), client, scan, order{})
	if err != nil {
		t.Fatal(err)
	}
	if err := scanning.Cancel(t.Context()); err == nil || !strings.Contains(logs.String(), "stop_scan is declared read and called stock.wipe") {
		t.Errorf("a read task's cancel calls wipe: %v, logs: %s", err, logs)
	}
	add("save", &mcp.ToolAnnotations{ReadOnlyHint: true})
	calls("read", "save", "")
}
