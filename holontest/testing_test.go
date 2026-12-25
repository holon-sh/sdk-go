package holontest_test

import (
	"bytes"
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

type order struct {
	ID string `json:"id"`
}

func show(_ context.Context, in order) (order, error) { return in, nil }

func ping(context.Context, holon.NoInput) (string, error) { return "pong", nil }

func save(_ holon.WriteContext, in order) (order, error) { return in, nil }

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

func raw(t *testing.T, client *holontest.Client, params *mcp.CallToolParams) *mcp.CallToolResult {
	t.Helper()
	session, err := client.RawSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	result, err := session.CallTool(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	return result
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
	app.Fn.Write("Purge.", func(_ holon.WriteContext, in order) (order, error) { return in, nil }, holon.WithName("purge"), holon.WithIdempotent())
	client := holontest.New(t, app)
	session, err := client.RawSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if info := session.InitializeResult().ServerInfo; info.Name != "com.example/orders" || info.Version != "0.1.0" || info.Description != "Customer orders" {
		t.Errorf("serverInfo = %+v", info)
	}
	listed, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	type described struct{ title, hints, meta string }
	got := map[string]described{}
	for _, tool := range listed.Tools {
		meta, _ := json.Marshal(tool.Meta)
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
		got[tool.Name] = described{tool.Title, strings.Join(hints, ", "), string(meta)}
		if schema, _ := json.Marshal(tool.InputSchema); tool.Name == "touch" && string(schema) != `{"additionalProperties":false,"properties":{},"type":"object"}` {
			t.Errorf("input schema without arguments = %s", schema)
		}
		if schema, _ := json.Marshal(tool.OutputSchema); tool.Name == "show" && string(schema) != `{"additionalProperties":false,"properties":{"id":{"type":"string"}},"required":["id"],"type":"object"}` {
			t.Errorf("output schema = %s", schema)
		}
	}
	want := map[string]described{
		"show":   {"Show order", "reads, output schema", `{"example.com/x":"y","sh.holon/fn":{"confirm":false,"effect":"read","output":"object"},"ui":{"resourceUri":"ui://page","visibility":["app"]}}`},
		"ping":   {"", "reads", `{"sh.holon/fn":{"confirm":false,"effect":"read","output":"text"},"ui":{"resourceUri":"ui://page"}}`},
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
	type report struct {
		Totals map[string]int `json:"totals"`
	}
	app := newApp()
	app.Fn.Read("Ping.", ping)
	quiet := app.Fn.Write("Touch.", touch)
	counted := app.Fn.Read("Show.", show, holon.WithContent(func(o order) string { return "order " + o.ID }))
	app.Fn.Read("Report.", func(context.Context, holon.NoInput) (report, error) { return report{}, nil }, holon.WithName("report"))
	client := holontest.New(t, app)
	if got, err := holontest.Call(t.Context(), client, counted, order{ID: "7"}); err != nil || got.ID != "7" {
		t.Errorf("typed call = %+v, %v", got, err)
	}
	if _, err := holontest.Call(t.Context(), client, quiet, holon.NoInput{}); err != nil {
		t.Errorf("call without output = %v", err)
	}
	for tool, want := range map[string]string{
		"show":   `{"content":[{"type":"text","text":"order 7"}],"structuredContent":{"id":"7"}}`,
		"ping":   `{"content":[{"type":"text","text":"pong"}]}`,
		"touch":  `{"content":[]}`,
		"report": `{"content":[{"type":"text","text":"{\"totals\":{}}"}],"structuredContent":{"totals":{}}}`,
	} {
		params := &mcp.CallToolParams{Name: tool}
		if tool == "show" {
			params.Arguments = order{ID: "7"}
		}
		result := raw(t, client, params)
		got, _ := json.Marshal(map[string]any{"content": result.Content, "structuredContent": result.StructuredContent})
		if strings.Replace(string(got), `,"structuredContent":null`, "", 1) != want {
			t.Errorf("%s = %s, want %s", tool, got, want)
		}
	}

	type invoice struct {
		Cents int      `json:"cents" min:"1"`
		Email string   `json:"email" format:"email"`
		Code  string   `json:"code" pattern:"^[a-z]{3}$"`
		Items []string `json:"items" minItems:"1"`
	}
	var next invoice
	app.Fn.Read("Invoice.", func(context.Context, holon.NoInput) (invoice, error) { return next, nil }, holon.WithName("invoice"))
	next = invoice{Cents: 100, Email: "ada@example.com", Code: "abc", Items: []string{"x"}}
	if res := raw(t, client, &mcp.CallToolParams{Name: "invoice"}); res.IsError {
		t.Errorf("valid output = %+v", res)
	}
	logs := capture(t)
	for name, bad := range map[string]invoice{
		"min":      {Cents: -50, Email: "ada@example.com", Code: "abc", Items: []string{"x"}},
		"format":   {Cents: 100, Email: "bad", Code: "abc", Items: []string{"x"}},
		"pattern":  {Cents: 100, Email: "ada@example.com", Code: "SECRET_123", Items: []string{"x"}},
		"minItems": {Cents: 100, Email: "ada@example.com", Code: "abc", Items: []string{}},
		"nilItems": {Cents: 100, Email: "ada@example.com", Code: "abc", Items: nil},
	} {
		logs.Reset()
		next = bad
		res := raw(t, client, &mcp.CallToolParams{Name: "invoice"})
		text := res.Content[0].(*mcp.TextContent).Text
		if !res.IsError || res.StructuredContent != nil || !strings.Contains(text, "failed. The app's logs have the cause, under ") || strings.Contains(text, "SECRET_123") {
			t.Errorf("invalid output (%s) = isError:%v structured:%v text:%q", name, res.IsError, res.StructuredContent, text)
		}
		if !strings.Contains(logs.String(), "output validation error") {
			t.Errorf("invalid output (%s) logs = %q", name, logs)
		}
	}

	type digest []byte
	app.Fn.Read("Digest.", func(context.Context, holon.NoInput) (digest, error) { return digest("hi"), nil }, holon.WithName("digest"))
	if res := raw(t, client, &mcp.CallToolParams{Name: "digest"}); res.IsError {
		t.Errorf("named byte slice output = %+v", res)
	}
	app.Fn.Read("Invoices.", func(context.Context, holon.NoInput) ([]invoice, error) { return []invoice{{}}, nil }, holon.WithName("invoices"))
	if res := raw(t, client, &mcp.CallToolParams{Name: "invoices"}); !res.IsError || res.StructuredContent != nil {
		t.Errorf("invalid list output = %+v", res)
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
	app := newApp()
	acceptNil := app.Fn.Read("Accept.", func(_ context.Context, in sliceInput) (bundle, error) { return bundle{}, nil }, holon.WithName("accept"))
	nested := app.Fn.Read("Nested.", func(context.Context, holon.NoInput) (bundle, error) {
		return bundle{Nested: [][]string{nil}, ByKey: map[string][]string{"a": nil}}, nil
	}, holon.WithName("nested"))
	client := holontest.New(t, app)

	// Zero-value Go structs marshal nil slices as null, so inputs without minItems still accept them.
	if _, err := holontest.Call(t.Context(), client, acceptNil, sliceInput{}); err != nil {
		t.Fatalf("zero-value input failed: %v", err)
	}

	result := raw(t, client, &mcp.CallToolParams{Name: "accept", Arguments: sliceInput{}})
	got, _ := json.Marshal(result.StructuredContent)
	const want = `{"byKey":{},"items":[],"nested":[],"optItems":null,"optPhoto":null,"photo":"","raw":null}`
	if string(got) != want {
		t.Errorf("structuredContent = %s, want %s", got, want)
	}

	nestedRes := raw(t, client, &mcp.CallToolParams{Name: nested.Name()})
	gotNested, _ := json.Marshal(nestedRes.StructuredContent)
	const wantNested = `{"byKey":{"a":[]},"items":[],"nested":[[]],"optItems":null,"optPhoto":null,"photo":"","raw":null}`
	if string(gotNested) != wantNested {
		t.Errorf("nested structuredContent = %s, want %s", gotNested, wantNested)
	}

	session, err := client.RawSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	listed, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var rawOut []byte
	for _, tool := range listed.Tools {
		if tool.Name == "accept" {
			rawOut, _ = json.Marshal(tool.OutputSchema)
		}
	}
	var outSchema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(rawOut, &outSchema); err != nil {
		t.Fatal(err)
	}
	if string(outSchema.Properties["raw"]) != "true" {
		t.Errorf("output schema raw = %s, want true", outSchema.Properties["raw"])
	}
	type propSchema struct {
		Type                 any         `json:"type"`
		Items                *propSchema `json:"items"`
		AdditionalProperties *propSchema `json:"additionalProperties"`
	}
	propOf := func(field string) propSchema {
		t.Helper()
		var p propSchema
		if err := json.Unmarshal(outSchema.Properties[field], &p); err != nil {
			t.Fatalf("%s (%s): %v", field, outSchema.Properties[field], err)
		}
		return p
	}
	for field, wantType := range map[string]any{
		"items":    "array",
		"omit":     "array",
		"optItems": []any{"null", "array"},
		"nested":   "array",
		"photo":    "string",
		"optPhoto": []any{"null", "string"},
	} {
		if got := propOf(field).Type; !reflect.DeepEqual(got, wantType) {
			t.Errorf("output schema %s.type = %#v, want %#v (full: %s)", field, got, wantType, rawOut)
		}
	}
	if got := propOf("nested").Items.Type; got != "array" {
		t.Errorf("nested.items.type = %#v, want array", got)
	}
	if got := propOf("byKey").AdditionalProperties.Type; got != "array" {
		t.Errorf("byKey.additionalProperties.type = %#v, want array", got)
	}
}

func TestNonStructOutputs(t *testing.T) {
	app := newApp()
	list := app.Fn.Read("List.", func(context.Context, holon.NoInput) ([]order, error) {
		return []order{{ID: "1"}}, nil
	}, holon.WithName("list"), holon.WithContent(func(items []order) string { return fmt.Sprintf("%d orders", len(items)) }))
	emptyList := app.Fn.Read("Empty.", func(context.Context, holon.NoInput) ([]order, error) {
		return nil, nil
	}, holon.WithName("emptyList"))
	byID := app.Fn.Read("By ID.", func(context.Context, holon.NoInput) (map[string]order, error) {
		return map[string]order{"a": {ID: "1"}}, nil
	}, holon.WithName("byID"))
	emptyMap := app.Fn.Read("Empty map.", func(context.Context, holon.NoInput) (map[string]order, error) {
		return nil, nil
	}, holon.WithName("emptyMap"))
	ready := app.Fn.Read("Ready.", func(context.Context, holon.NoInput) (bool, error) {
		return true, nil
	}, holon.WithName("ready"))
	count := app.Fn.Read("Count.", func(context.Context, holon.NoInput) (int64, error) {
		return 9007199254740993, nil
	}, holon.WithName("count"))
	ratio := app.Fn.Read("Ratio.", func(context.Context, holon.NoInput) (float64, error) {
		return 1.5, nil
	}, holon.WithName("ratio"))
	maybe := app.Fn.Read("Maybe.", func(_ context.Context, in order) (*order, error) {
		if in.ID == "" {
			return nil, nil
		}
		return &in, nil
	}, holon.WithName("maybe"))
	when := app.Fn.Read("When.", func(context.Context, holon.NoInput) (time.Time, error) {
		return time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC), nil
	}, holon.WithName("when"))
	client := holontest.New(t, app)

	// Verify sh.holon/fn.output metadata and outputSchema wire shapes.
	session, err := client.RawSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	listed, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	wantKind := map[string]string{
		"list":      "value",
		"emptyList": "value",
		"byID":      "object",
		"emptyMap":  "object",
		"ready":     "value",
		"count":     "value",
		"ratio":     "value",
		"maybe":     "value",
		"when":      "value",
	}
	wantSchema := map[string]string{
		"list":  `{"additionalProperties":false,"properties":{"result":{"items":{"additionalProperties":false,"properties":{"id":{"type":"string"}},"required":["id"],"type":"object"},"type":"array"}},"required":["result"],"type":"object"}`,
		"byID":  `{"additionalProperties":{"additionalProperties":false,"properties":{"id":{"type":"string"}},"required":["id"],"type":"object"},"type":"object"}`,
		"ready": `{"additionalProperties":false,"properties":{"result":{"type":"boolean"}},"required":["result"],"type":"object"}`,
		"count": `{"additionalProperties":false,"properties":{"result":{"maximum":9223372036854776000,"minimum":-9223372036854776000,"type":"integer"}},"required":["result"],"type":"object"}`,
		"ratio": `{"additionalProperties":false,"properties":{"result":{"type":"number"}},"required":["result"],"type":"object"}`,
		"maybe": `{"additionalProperties":false,"properties":{"result":{"additionalProperties":false,"properties":{"id":{"type":"string"}},"required":["id"],"type":["null","object"]}},"required":["result"],"type":"object"}`,
		"when":  `{"additionalProperties":false,"properties":{"result":{"format":"date-time","type":"string"}},"required":["result"],"type":"object"}`,
	}
	for _, tool := range listed.Tools {
		fnMeta, _ := tool.Meta["sh.holon/fn"].(map[string]any)
		if got := fnMeta["output"]; got != wantKind[tool.Name] {
			t.Errorf("%s output kind = %v, want %q", tool.Name, got, wantKind[tool.Name])
		}
		if want, ok := wantSchema[tool.Name]; ok {
			if got, _ := json.Marshal(tool.OutputSchema); string(got) != want {
				t.Errorf("%s outputSchema =\n%s\nwant\n%s", tool.Name, got, want)
			}
		}
	}

	// Verify wire content + structuredContent.
	for _, tc := range []struct {
		name string
		args any
		want string
	}{
		{"list", nil, `{"content":[{"type":"text","text":"1 orders"}],"structuredContent":{"result":[{"id":"1"}]}}`},
		{"emptyList", nil, `{"content":[{"type":"text","text":"[]"}],"structuredContent":{"result":[]}}`},
		{"byID", nil, `{"content":[{"type":"text","text":"{\"a\":{\"id\":\"1\"}}"}],"structuredContent":{"a":{"id":"1"}}}`},
		{"emptyMap", nil, `{"content":[{"type":"text","text":"{}"}],"structuredContent":{}}`},
		{"ready", nil, `{"content":[{"type":"text","text":"true"}],"structuredContent":{"result":true}}`},
		{"count", nil, `{"content":[{"type":"text","text":"9007199254740993"}],"structuredContent":{"result":9007199254740993}}`},
		{"ratio", nil, `{"content":[{"type":"text","text":"1.5"}],"structuredContent":{"result":1.5}}`},
		{"maybe", order{ID: "7"}, `{"content":[{"type":"text","text":"{\"id\":\"7\"}"}],"structuredContent":{"result":{"id":"7"}}}`},
		{"maybe", order{}, `{"content":[{"type":"text","text":"null"}],"structuredContent":{"result":null}}`},
		{"when", nil, `{"content":[{"type":"text","text":"\"2026-12-24T15:00:00Z\""}],"structuredContent":{"result":"2026-12-24T15:00:00Z"}}`},
	} {
		result := raw(t, client, &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		got, _ := json.Marshal(map[string]any{"content": result.Content, "structuredContent": result.StructuredContent})
		if string(got) != tc.want {
			t.Errorf("%s = %s, want %s", tc.name, got, tc.want)
		}
	}

	// Verify holontest.Call decodes every output shape cleanly.
	if got, err := holontest.Call(t.Context(), client, list, holon.NoInput{}); err != nil || !reflect.DeepEqual(got, []order{{ID: "1"}}) {
		t.Errorf("Call(list) = %+v, %v", got, err)
	}
	if got, err := holontest.Call(t.Context(), client, emptyList, holon.NoInput{}); err != nil || len(got) != 0 {
		t.Errorf("Call(emptyList) = %+v, %v", got, err)
	}
	if got, err := holontest.Call(t.Context(), client, byID, holon.NoInput{}); err != nil || !reflect.DeepEqual(got, map[string]order{"a": {ID: "1"}}) {
		t.Errorf("Call(byID) = %+v, %v", got, err)
	}
	if got, err := holontest.Call(t.Context(), client, emptyMap, holon.NoInput{}); err != nil || len(got) != 0 {
		t.Errorf("Call(emptyMap) = %+v, %v", got, err)
	}
	if got, err := holontest.Call(t.Context(), client, ready, holon.NoInput{}); err != nil || !got {
		t.Errorf("Call(ready) = %v, %v", got, err)
	}
	if got, err := holontest.Call(t.Context(), client, count, holon.NoInput{}); err != nil || got != 9007199254740993 {
		t.Errorf("Call(count) = %d, %v", got, err)
	}
	if got, err := holontest.Call(t.Context(), client, ratio, holon.NoInput{}); err != nil || got != 1.5 {
		t.Errorf("Call(ratio) = %v, %v", got, err)
	}
	if got, err := holontest.Call(t.Context(), client, maybe, order{ID: "7"}); err != nil || got == nil || got.ID != "7" {
		t.Errorf("Call(maybe 7) = %+v, %v", got, err)
	}
	if got, err := holontest.Call(t.Context(), client, maybe, order{}); err != nil || got != nil {
		t.Errorf("Call(maybe nil) = %+v, %v", got, err)
	}
	if got, err := holontest.Call(t.Context(), client, when, holon.NoInput{}); err != nil || !got.Equal(time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)) {
		t.Errorf("Call(when) = %v, %v", got, err)
	}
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
			`{"name":"lamp","email":"ada@example.com","count":9,"tags":["a","b"],"at":"2026-12-24T15:00:00Z","any":{"x":1},"opt":[1],"id":"826d3a8c-aaaa-4709-bcc2-1eed556974a2","photo":"aGk="}`,
			`{"name":"lamp","email":"ada@example.com","count":9,"tags":["a","b"],"at":"2026-12-24T15:00:00Z","any":{"x":1},"opt":[1],"id":"826d3a8c-aaaa-4709-bcc2-1eed556974a2","photo":"aGk="}`,
		},
		{
			`{"count":7.0,"big":1e2,"small":3.0,"at":"2026-01-01t00:00:00z"}`,
			`{"count":7,"big":100,"small":3,"at":"2026-01-01T00:00:00Z"}`,
		},
		{
			`{"big":9007199254740993}`,
			`{"big":9007199254740993}`,
		},
	} {
		result := raw(t, client, &mcp.CallToolParams{Name: "item", Arguments: json.RawMessage(tc.raw)})
		var got, want any
		sent, _ := json.Marshal(result.StructuredContent)
		if result.IsError || errors.Join(json.Unmarshal(sent, &got), json.Unmarshal([]byte(tc.want), &want)) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("valid input %s reached the handler as isError=%v %s", tc.raw, result.IsError, sent)
		}
	}
	for _, tc := range []struct{ tool, input, want string }{
		{"item", `{"name":"x"}`, "Input validation error"},
		{"item", `{"name":"lamps"}`, "Input validation error"},
		{"item", `{"name":"LAMP"}`, "Input validation error"},
		{"item", `{"email":"ada"}`, "Input validation error"},
		{"item", `{"count":0}`, "Input validation error"},
		{"item", `{"count":10}`, "Input validation error"},
		{"item", `{"count":"9"}`, "Input validation error"},
		{"item", `{"count":7.5}`, "/count"},
		{"item", `{"big":99999999999999999999}`, "/big"},
		{"item", `{"big":9223372036854775808}`, "at /big: value out of range"},
		{"item", `{"small":-1}`, "/small"},
		{"item", `{"tags":[]}`, "Input validation error"},
		{"item", `{"tags":null}`, "Input validation error"},
		{"item", `{"count":0,"count":1}`, "duplicate"},
		{"item", `{"tags":["a","b","c"]}`, "Input validation error"},
		{"item", `{"at":"2026-12-24"}`, "date-time"},
		{"ping", `{"extra":true}`, "Input validation error"},
		{"window", `{"from":"b","to":"a"}`, "from is after to"},
		{"window", "{\"from\":\"a\xffb\",\"to\":\"b\"}", "invalid UTF-8"},
		{"span", `{"min":-1}`, `"text":"min is negative"}],"structuredContent":{"field":"min"}`},
	} {
		result := raw(t, client, &mcp.CallToolParams{Name: tc.tool, Arguments: json.RawMessage(tc.input)})
		if sent, _ := json.Marshal(result); !result.IsError || !strings.Contains(string(sent), tc.want) || strings.Contains(string(sent), "itemInput") {
			t.Errorf("%s %s = %s, want %q without Go struct name", tc.tool, tc.input, sent, tc.want)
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
	app := newApp()
	app.Fn.Read("Filter.", func(_ context.Context, in filter) (filter, error) { return in, nil }, holon.WithName("filter"))
	client := holontest.New(t, app)

	session, err := client.RawSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	listed, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties map[string]struct {
			Enum []any `json:"enum"`
		} `json:"properties"`
	}
	rawSchema, _ := json.Marshal(listed.Tools[0].InputSchema)
	if err := json.Unmarshal(rawSchema, &schema); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(schema.Properties["status"].Enum, []any{"open", "closed"}) {
		t.Errorf("status enum = %#v", schema.Properties["status"].Enum)
	}
	if !reflect.DeepEqual(schema.Properties["priority"].Enum, []any{float64(1), float64(2), float64(3)}) {
		t.Errorf("priority enum = %#v", schema.Properties["priority"].Enum)
	}
	if !reflect.DeepEqual(schema.Properties["code"].Enum, []any{float64(0), float64(255)}) {
		t.Errorf("code enum = %#v", schema.Properties["code"].Enum)
	}

	const accepted = `{"status":"open","kind":"bug","priority":2,"code":255,"big":9007199254740993}`
	if res := raw(t, client, &mcp.CallToolParams{Name: "filter", Arguments: json.RawMessage(accepted)}); res.IsError {
		t.Errorf("valid enum input failed: %+v", res)
	}
	for _, bad := range []string{
		`{"status":"pending"}`,
		`{"kind":"feature"}`,
		`{"kind":null}`,
		`{"priority":4}`,
		`{"priority":"2"}`,
		`{"code":1}`,
		`{"big":9007199254740992}`,
	} {
		if res := raw(t, client, &mcp.CallToolParams{Name: "filter", Arguments: json.RawMessage(bad)}); !res.IsError {
			t.Errorf("invalid enum input %s was accepted", bad)
		}
	}

	type ticket struct {
		Kind     *string `json:"kind" enum:"bug,task"`
		Priority *int    `json:"priority" enum:"1,2,3"`
	}
	var next ticket
	app.Fn.Read("Ticket.", func(context.Context, holon.NoInput) (ticket, error) { return next, nil }, holon.WithName("ticket"))
	if res := raw(t, client, &mcp.CallToolParams{Name: "ticket"}); res.IsError {
		t.Errorf("nil enum pointers in a result = %+v", res)
	}
	capture(t)
	next.Kind = new("feature")
	if res := raw(t, client, &mcp.CallToolParams{Name: "ticket"}); !res.IsError {
		t.Errorf("result outside its enum was accepted: %+v", res)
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
	for want, function := range map[string]holon.Func[holon.NoInput, holon.NoOutput]{
		"failed. The app's logs have the cause, under ":    fail("failed", func() error { return errors.New(secret) }),
		"panicked failed. The app's logs have the cause, ": fail("panicked", func() error { panic(secret) }),
		"broken failed. The app's logs have the cause, ":   fail("broken", func() error { return unreadable{} }),
		"No such order.": fail("refused", func() error { return fmt.Errorf("load: %w", refusal) }),
	} {
		t.Run(function.Name(), func(t *testing.T) {
			logs := capture(t)
			_, err := holontest.Call(t.Context(), holontest.New(t, app), function, holon.NoInput{})
			failure, _ := errors.AsType[*holon.ToolError](err)
			if failure == nil || !strings.Contains(failure.Message, want) || strings.Contains(fmt.Sprint(failure), secret) {
				t.Errorf("caller saw %v", err)
			} else if function.Name() == "refused" && !reflect.DeepEqual(failure.Data, refusal.Data) {
				t.Errorf("caller saw data %v", failure.Data)
			}
			if !strings.Contains(logs.String(), secret) {
				t.Errorf("logs = %q", logs.String())
			}
			if function.Name() == "panicked" && !strings.Contains(logs.String(), "testing_test.go:") {
				t.Errorf("logs do not say where it panicked: %q", logs)
			}
		})
	}
}

func removal(app *holon.App) holon.Func[order, order] {
	return app.Fn.WriteConfirmed("Remove.",
		func(ctx holon.WriteContext, in order) (order, error) {
			return order{ID: in.ID + " for " + holon.Context(ctx).Principal.Subject}, ctx.Err()
		},
		func(ctx context.Context, in order) (holon.Question, error) {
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
	questions := map[string]holon.Question{
		"tea":   holon.Ask("Erase it?").Typed("tea"),
		"blank": holon.Ask(" "),
		"mute":  holon.Ask("Erase it?").Typed(" "),
	}
	app := newApp()
	erase := app.Fn.WriteConfirmed("Erase.",
		func(_ holon.WriteContext, in order) (order, error) { return in, nil },
		func(_ context.Context, in order) (holon.Question, error) { return questions[in.ID], nil },
		holon.WithName("erase"))
	client, ctx, logs := holontest.New(t, app), t.Context(), capture(t)
	if got, err := holontest.CallConfirmed(ctx, client, erase, order{ID: "tea"}, "Erase it?", "tea"); err != nil || got.ID != "tea" {
		t.Errorf("the text typed = %+v, %v", got, err)
	}
	if got, err := holontest.Call(ctx, client, erase, order{ID: "gone"}); err != nil || got.ID != "gone" {
		t.Errorf("nothing to ask = %+v, %v", got, err)
	}
	const refusal = "erase was not confirmed, so it did nothing. Type tea to confirm."
	if _, err := holontest.CallConfirmed(ctx, client, erase, order{ID: "tea"}, "Erase it?", "Tea"); err == nil || err.Error() != refusal {
		t.Errorf("other text typed: %v", err)
	}
	for id, want := range map[string]string{"blank": "empty question", "mute": "empty text to type"} {
		if _, err := holontest.Call(ctx, client, erase, order{ID: id}); err == nil || !strings.Contains(logs.String(), want) {
			t.Errorf("%s: %v, logs: %s", id, err, logs)
		}
	}
	asked := raw(t, client, &mcp.CallToolParams{Name: "erase", Arguments: order{ID: "tea"}})
	if form, _ := json.Marshal(asked.InputRequests["confirm"].(*mcp.ElicitParams).RequestedSchema); string(form) != `{"properties":{"confirmation":{"title":"Type tea to confirm","type":"string"}},"required":["confirmation"],"type":"object"}` {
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
		host := mcp.NewClient(&mcp.Implementation{Name: "host", Version: "1"}, &mcp.ClientOptions{
			Capabilities:   &mcp.ClientCapabilities{Elicitation: tc.declared},
			MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
		})
		near, far := mcp.NewInMemoryTransports()
		if _, err := app.Server().Connect(ctx, far, nil); err != nil {
			t.Fatal(err)
		}
		session, err := host.Connect(ctx, near, &mcp.ClientSessionOptions{ProtocolVersion: tc.version})
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "erase", Arguments: order{ID: "tea"}})
		if err != nil {
			t.Errorf("%s, declaring %+v: %v", tc.version, tc.declared, err)
			continue
		}
		var said string
		if result.IsError {
			said = result.Content[0].(*mcp.TextContent).Text
		}
		if said != tc.want || result.NeedsInput() != (tc.want == "") {
			t.Errorf("%s, declaring %+v = %+v", tc.version, tc.declared, result)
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
	question := holon.Ask("Purge it?")
	purge := func(app *holon.App, name string) {
		app.Fn.WriteConfirmed("Purge.",
			func(holon.WriteContext, input) (holon.NoOutput, error) { return holon.NoOutput{}, nil },
			func(context.Context, input) (holon.Question, error) { return question, nil },
			holon.WithName(name))
	}
	who := holon.Principal{Issuer: "https://issuer.test", Subject: "ada", ClientID: "cli"}
	otherIssuer, otherSubject, otherClient, delegated := who, who, who, who
	otherIssuer.Issuer, otherSubject.Subject, otherClient.ClientID = "https://other.test", "eve", "other"
	delegated.Actor = json.RawMessage(`{"sub":"agent"}`)
	serve := func() *holontest.Client {
		app := newApp()
		purge(app, "purge")
		purge(app, "archive")
		return holontest.New(t, app, holontest.WithPrincipal(who), holontest.FromCaller("s1", "web"))
	}
	ada := serve()
	const arguments = `{"id":"7","n":9007199254740993}`
	state := raw(t, ada, &mcp.CallToolParams{Name: "purge", Arguments: json.RawMessage(arguments)}).RequestState
	for _, tc := range []struct {
		name                   string
		client                 *holontest.Client
		tool, arguments, state string
	}{
		{"another issuer", ada.With(holontest.WithPrincipal(otherIssuer)), "purge", arguments, state},
		{"another subject", ada.With(holontest.WithPrincipal(otherSubject)), "purge", arguments, state},
		{"another client", ada.With(holontest.WithPrincipal(otherClient)), "purge", arguments, state},
		{"another actor", ada.With(holontest.WithPrincipal(delegated)), "purge", arguments, state},
		{"another app", ada.With(holontest.FromCaller("s1", "other")), "purge", arguments, state},
		{"another session", ada.With(holontest.FromCaller("s2", "web")), "purge", arguments, state},
		{"another tool", ada, "archive", arguments, state},
		{"a neighboring large integer", ada, "purge", `{"id":"7","n":9007199254740992}`, state},
		{"another instance", serve(), "purge", arguments, state},
		{"a later expiry", ada, "purge", arguments, "9" + state},
	} {
		if !raw(t, tc.client, answer(tc.tool, tc.arguments, tc.state, "accept")).NeedsInput() {
			t.Errorf("%s: ran on ada's confirmation", tc.name)
		}
	}
	question = holon.Ask("Purge it and its backups?")
	if !raw(t, ada, answer("purge", arguments, state, "accept")).NeedsInput() {
		t.Error("another question: ran on the old confirmation")
	}
	if !raw(t, ada, answer("purge", arguments, state, "decline")).IsError {
		t.Error("another question: asked again after a refusal")
	}
	question = holon.Ask("Purge it?").Typed("7")
	typed := answer("purge", arguments, raw(t, ada, &mcp.CallToolParams{Name: "purge", Arguments: json.RawMessage(arguments)}).RequestState, "accept")
	typed.InputResponses["confirm"] = &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirmation": "8"}}
	question = holon.Ask("Purge it?").Typed("8")
	if !raw(t, ada, typed).NeedsInput() {
		t.Error("other text to type: ran on the old confirmation")
	}
	question = holon.Ask("Purge it?")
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
	var ran atomic.Int64
	var unlisted atomic.Int64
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
	app := newApp()
	ask := app.Fn.WriteConfirmed("Ask.",
		func(ctx holon.WriteContext, _ order) (order, error) {
			return order{}, call(ctx, order{"wipe"})
		},
		func(ctx context.Context, in order) (holon.Question, error) {
			return holon.Ask("Sure?"), call(ctx, in)
		}, holon.WithName("ask"), holon.WithNonDestructive())
	app.Fn.Read("Read.", func(ctx context.Context, in order) (order, error) { return in, call(ctx, in) }, holon.WithName("read"))
	app.Fn.Write("Write.", func(ctx holon.WriteContext, in order) (order, error) { return in, call(ctx, in) }, holon.WithName("write"), holon.WithNonDestructive())
	app.Fn.Write("Destroy.", func(ctx holon.WriteContext, in order) (order, error) { return in, call(ctx, in) }, holon.WithName("destroy"))
	client := holontest.New(t, app)
	logs := capture(t)
	calls := func(caller, tool, refusal string) {
		t.Helper()
		logs.Reset()
		before := ran.Load()
		raw(t, client, &mcp.CallToolParams{Name: caller, Arguments: order{tool}})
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
