package holontest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/fn"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type order struct {
	ID string `json:"id"`
}

func show(_ context.Context, in order) (order, error) { return in, nil }

func ping(context.Context) (string, error) { return "pong", nil }

func save(_ holon.WriteContext, in order) (order, error) { return in, nil }

func touch(holon.WriteContext) (holon.NoOutput, error) { return holon.NoOutput{}, nil }

func newApp(functions ...holon.Function) *holon.App {
	return holon.MustNewApp(holon.AppConfig{
		Name: "com.example/orders", Version: "0.1.0", Description: "Customer orders",
		Page: fstest.MapFS{"index.html": {}}, Functions: functions,
	})
}

func raw(t *testing.T, client *holontest.Client, params *mcp.CallToolParams) *mcp.CallToolResult {
	t.Helper()
	result, err := holontest.CallRaw(t.Context(), client, params)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestListedTools(t *testing.T) {
	ask := func(context.Context, order) (holon.Prompt[string], error) { return holon.Ask("Sure?", ""), nil }
	ask0 := func(context.Context) (holon.Prompt[string], error) { return holon.Ask("Sure?", ""), nil }
	confirmed := func(_ *holon.Confirmed[string], in order) (order, error) { return in, nil }
	client := holontest.New(t, newApp(
		fn.Read("Show.", show, fn.WithTitle("Show order"), fn.WithPage("app"), fn.WithMeta(map[string]any{"example.com/x": "y"})),
		fn.Read0("Ping.", ping, fn.WithPage()),
		fn.Write("Save.", save, fn.WithIdempotent()),
		fn.Write0("Touch.", touch),
		fn.WriteConfirmed("Send.", func(_ *holon.ConfirmedWrite[string], in order) (order, error) { return in, nil }, ask, fn.WithName("send")),
		fn.Destructive("Remove.", confirmed, ask, fn.WithName("remove")),
		fn.Destructive0("Wipe.", func(*holon.Confirmed[string]) (string, error) { return "", nil }, ask0, fn.WithName("wipe")),
		fn.DestructiveWithoutConfirm("Purge.", func(_ holon.DestructiveContext, in order) (order, error) { return in, nil }, fn.WithName("purge")),
		fn.Destructive0WithoutConfirm("Clear.", func(holon.DestructiveContext) (holon.NoOutput, error) { return holon.NoOutput{}, nil }, fn.WithName("clear")),
	))
	session, err := client.RawSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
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
		if schema, _ := json.Marshal(tool.InputSchema); tool.Name == "clear" && string(schema) != `{"additionalProperties":false,"properties":{},"type":"object"}` {
			t.Errorf("input schema without arguments = %s", schema)
		}
	}
	want := map[string]described{
		"show":   {"Show order", "reads, output schema", `{"example.com/x":"y","sh.holon/fn":{"confirm":false,"effect":"read","output":"object"},"ui":{"resourceUri":"ui://page","visibility":["app"]}}`},
		"ping":   {"", "reads", `{"sh.holon/fn":{"confirm":false,"effect":"read","output":"text"},"ui":{"resourceUri":"ui://page"}}`},
		"save":   {"", "idempotent, output schema", `{"sh.holon/fn":{"confirm":false,"effect":"write","output":"object"}}`},
		"touch":  {"", "", `{"sh.holon/fn":{"confirm":false,"effect":"write","output":"void"}}`},
		"send":   {"", "output schema", `{"sh.holon/fn":{"confirm":true,"effect":"write","output":"object"}}`},
		"remove": {"", "destroys, output schema", `{"sh.holon/fn":{"confirm":true,"effect":"destructive","output":"object"}}`},
		"wipe":   {"", "destroys", `{"sh.holon/fn":{"confirm":true,"effect":"destructive","output":"text"}}`},
		"purge":  {"", "destroys, output schema", `{"sh.holon/fn":{"confirm":false,"effect":"destructive","output":"object"}}`},
		"clear":  {"", "destroys", `{"sh.holon/fn":{"confirm":false,"effect":"destructive","output":"void"}}`},
	}
	if !maps.Equal(got, want) {
		t.Errorf("listed tools =\n%v, want\n%v", got, want)
	}
}

func TestCallsCarryIdentity(t *testing.T) {
	whoami := fn.Read0("Who is calling?", func(ctx context.Context) (string, error) {
		who, err := json.Marshal(holon.Context(ctx))
		return string(who), err
	}, fn.WithName("whoami"))
	principal := holon.Principal{
		Issuer: "https://auth.example", Subject: "ada", ClientID: "cli", Scopes: []string{"read", "write"},
		Claims: map[string]json.RawMessage{"name": json.RawMessage(`"Ada"`)}, Actor: json.RawMessage(`{"sub":"agent"}`),
	}
	caller := &holon.Caller{App: "web", Session: "s1"}
	ada := holontest.New(t, newApp(whoami), holontest.WithPrincipal(principal), holontest.FromCaller("s1", "web"))
	for name, tc := range map[string]struct {
		client *holontest.Client
		want   holon.RequestContext
	}{
		"principal": {ada, holon.RequestContext{Principal: &principal, Caller: caller}},
		"anonymous": {ada.With(holontest.As("")), holon.RequestContext{Caller: caller}},
	} {
		text, err := holontest.Call0(t.Context(), tc.client, whoami)
		var got holon.RequestContext
		if err := errors.Join(err, json.Unmarshal([]byte(text), &got)); err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s = %s, %v", name, text, err)
		}
	}
}

func TestResults(t *testing.T) {
	quiet := fn.Write0("Touch.", touch)
	counted := fn.Read("Show.", show, fn.WithContent(func(o order) string { return "order " + o.ID }))
	client := holontest.New(t, newApp(quiet, counted, fn.Read0("Ping.", ping)))
	if got, err := holontest.Call(t.Context(), client, counted, order{ID: "7"}); err != nil || got.ID != "7" {
		t.Errorf("typed call = %+v, %v", got, err)
	}
	if _, err := holontest.Call0(t.Context(), client, quiet); err != nil {
		t.Errorf("call without output = %v", err)
	}
	for tool, want := range map[string]string{
		"show":  `{"content":[{"type":"text","text":"order 7"}],"structuredContent":{"id":"7"}}`,
		"ping":  `{"content":[{"type":"text","text":"pong"}]}`,
		"touch": `{"content":[]}`,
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
	type item struct {
		Name  string          `json:"name,omitempty" minLength:"2" maxLength:"4" pattern:"^[a-z]+$"`
		Email string          `json:"email,omitempty" format:"email"`
		Count int             `json:"count,omitempty" min:"1" max:"9"`
		Tags  []string        `json:"tags,omitempty" minItems:"1" maxItems:"2"`
		At    *time.Time      `json:"at,omitempty"`
		Any   json.RawMessage `json:"any,omitempty"`
	}
	client := holontest.New(t, newApp(
		fn.Read("Echo.", func(_ context.Context, in item) (item, error) { return in, nil }, fn.WithName("item")),
		fn.Read("Window.", func(_ context.Context, in window) (window, error) { return in, nil }, fn.WithName("window")),
		fn.Read("Span.", func(_ context.Context, in span) (span, error) { return in, nil }, fn.WithName("span")),
		fn.Read0("Ping.", ping),
	))
	const accepted = `{"name":"lamp","email":"ada@example.com","count":9,"tags":["a","b"],"at":"2026-12-24T15:00:00Z","any":{"x":1}}`
	result := raw(t, client, &mcp.CallToolParams{Name: "item", Arguments: json.RawMessage(accepted)})
	var got, want any
	sent, _ := json.Marshal(result.StructuredContent)
	if errors.Join(json.Unmarshal(sent, &got), json.Unmarshal([]byte(accepted), &want)) != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("valid input reached the handler as %s", sent)
	}
	for _, tc := range []struct{ tool, input, want string }{
		{"item", `{"name":"x"}`, "Input validation error"},
		{"item", `{"name":"lamps"}`, "Input validation error"},
		{"item", `{"name":"LAMP"}`, "Input validation error"},
		{"item", `{"email":"ada"}`, "Input validation error"},
		{"item", `{"count":0}`, "Input validation error"},
		{"item", `{"count":10}`, "Input validation error"},
		{"item", `{"count":"9"}`, "Input validation error"},
		{"item", `{"tags":[]}`, "Input validation error"},
		{"item", `{"tags":["a","b","c"]}`, "Input validation error"},
		{"item", `{"at":"2026-12-24"}`, "date-time"},
		{"ping", `{"extra":true}`, "Input validation error"},
		{"window", `{"from":"b","to":"a"}`, "from is after to"},
		{"span", `{"min":-1}`, `"text":"min is negative"}],"structuredContent":{"field":"min"}`},
	} {
		result := raw(t, client, &mcp.CallToolParams{Name: tc.tool, Arguments: json.RawMessage(tc.input)})
		if sent, _ := json.Marshal(result); !result.IsError || !strings.Contains(string(sent), tc.want) {
			t.Errorf("%s %s = %s, want %q", tc.tool, tc.input, sent, tc.want)
		}
	}
}

func TestErrors(t *testing.T) {
	const secret = "password=hunter2"
	refusal := &holon.ToolError{Message: "No such order.", Data: map[string]any{"code": "missing"}, Cause: errors.New(secret)}
	fail := func(name string, run func() error) *fn.Func[holon.NoInput, holon.NoOutput] {
		return fn.Read0("Fail.", func(context.Context) (holon.NoOutput, error) { return holon.NoOutput{}, run() }, fn.WithName(name))
	}
	for want, function := range map[string]*fn.Func[holon.NoInput, holon.NoOutput]{
		"failed. The app's logs have the cause, under ":    fail("failed", func() error { return errors.New(secret) }),
		"panicked failed. The app's logs have the cause, ": fail("panicked", func() error { panic(secret) }),
		"No such order.": fail("refused", func() error { return fmt.Errorf("load: %w", refusal) }),
	} {
		t.Run(function.Name(), func(t *testing.T) {
			var logs bytes.Buffer
			app := newApp(function)
			app.Stderr = &logs
			_, err := holontest.Call0(t.Context(), holontest.New(t, app), function)
			failure, _ := errors.AsType[*holontest.ToolCallError](err)
			if failure == nil || !strings.Contains(failure.Message, want) || strings.Contains(fmt.Sprint(failure), secret) {
				t.Errorf("caller saw %v", err)
			} else if function.Name() == "refused" && !reflect.DeepEqual(failure.Data, refusal.Data) {
				t.Errorf("caller saw data %v", failure.Data)
			}
			if !strings.Contains(logs.String(), secret) {
				t.Errorf("logs = %q", logs.String())
			}
		})
	}
}

func removal() *fn.Func[order, order] {
	return fn.Destructive("Remove.",
		func(c *holon.Confirmed[string], _ order) (order, error) {
			return order{ID: c.Data() + " for " + holon.Context(c).Principal.Subject}, c.Err()
		},
		func(ctx context.Context, in order) (holon.Prompt[string], error) {
			if holon.Context(ctx).Principal.Subject != "ada" {
				return holon.Prompt[string]{}, &holon.ToolError{Message: "You have no such order."}
			}
			return holon.Ask("Remove it?", "loaded "+in.ID), nil
		}, fn.WithName("remove"))
}

func answer(tool, arguments, state, action string) *mcp.CallToolParams {
	return &mcp.CallToolParams{
		Name: tool, Arguments: json.RawMessage(arguments), RequestState: state,
		InputResponses: mcp.InputResponseMap{"confirm": &mcp.ElicitResult{Action: action}},
	}
}

func TestConfirmation(t *testing.T) {
	remove, read := removal(), fn.Read("Show.", show)
	ada, ctx := holontest.New(t, newApp(remove, read), holontest.As("ada")), t.Context()
	if got, err := holontest.CallConfirmed(ctx, ada, remove, order{ID: "7"}, "Remove it?"); err != nil || got.ID != "loaded 7 for ada" {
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

func TestConfirmationIsBound(t *testing.T) {
	type input struct {
		ID string `json:"id"`
		N  int64  `json:"n"`
	}
	question := "Purge it?"
	purge := func(name string) holon.Function {
		return fn.Destructive("Purge.",
			func(*holon.Confirmed[string], input) (holon.NoOutput, error) { return holon.NoOutput{}, nil },
			func(context.Context, input) (holon.Prompt[string], error) { return holon.Ask(question, ""), nil },
			fn.WithName(name))
	}
	who := holon.Principal{Issuer: "https://issuer.test", Subject: "ada", ClientID: "cli"}
	otherIssuer, otherSubject, otherClient, delegated := who, who, who, who
	otherIssuer.Issuer, otherSubject.Subject, otherClient.ClientID = "https://other.test", "eve", "other"
	delegated.Actor = json.RawMessage(`{"sub":"agent"}`)
	serve := func() *holontest.Client {
		return holontest.New(t, newApp(purge("purge"), purge("archive")), holontest.WithPrincipal(who), holontest.FromCaller("s1", "web"))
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
	question = "Purge it and its backups?"
	if !raw(t, ada, answer("purge", arguments, state, "accept")).NeedsInput() {
		t.Error("another question: ran on the old confirmation")
	}
	question = "Purge it?"
	if result := raw(t, ada, answer("purge", `{"n":9007199254740993, "id":"7"}`, state, "accept")); result.NeedsInput() || result.IsError {
		t.Errorf("ada's own confirmation = %+v", result)
	}
}

func TestConfirmationExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ada := holontest.New(t, newApp(removal()), holontest.As("ada"))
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
	run := func() (holon.NoOutput, error) { ran.Add(1); return holon.NoOutput{}, nil }
	peer := newApp(
		fn.Read0("Look.", func(context.Context) (holon.NoOutput, error) { return run() }, fn.WithName("look")),
		fn.Write0("Save.", func(holon.WriteContext) (holon.NoOutput, error) { return run() }, fn.WithName("save")),
		fn.Destructive0WithoutConfirm("Wipe.", func(holon.DestructiveContext) (holon.NoOutput, error) { return run() }, fn.WithName("wipe")),
	)
	add := func(name string, hints *mcp.ToolAnnotations) {
		mcp.AddTool(peer.Server(), &mcp.Tool{Name: name, Annotations: hints}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			ran.Add(1)
			return nil, nil, nil
		})
	}
	add("unannotated", nil)
	add("partial", &mcp.ToolAnnotations{IdempotentHint: true})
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
	ask := fn.WriteConfirmed("Ask.",
		func(ctx *holon.ConfirmedWrite[string], _ order) (order, error) {
			return order{}, call(ctx, order{"wipe"})
		},
		func(ctx context.Context, in order) (holon.Prompt[string], error) {
			return holon.Ask("Sure?", ""), call(ctx, in)
		}, fn.WithName("ask"))
	app := newApp(ask,
		fn.Read("Read.", func(ctx context.Context, in order) (order, error) { return in, call(ctx, in) }, fn.WithName("read")),
		fn.Write("Write.", func(ctx holon.WriteContext, in order) (order, error) { return in, call(ctx, in) }, fn.WithName("write")),
		fn.DestructiveWithoutConfirm("Destroy.", func(ctx holon.DestructiveContext, in order) (order, error) { return in, call(ctx, in) }, fn.WithName("destroy")),
	)
	var logs bytes.Buffer
	app.Stderr = &logs
	client := holontest.New(t, app)
	calls := func(caller, tool, refusal string) {
		t.Helper()
		logs.Reset()
		before := ran.Load()
		raw(t, client, &mcp.CallToolParams{Name: caller, Arguments: order{tool}})
		if refused := ran.Load() == before; refused != (refusal != "") || !strings.Contains(logs.String(), refusal) {
			t.Errorf("%s calls %s: refused %t, want %q in the logs: %s", caller, tool, refused, refusal, &logs)
		}
	}
	for code, refusal := range map[int64]string{1001: "", 1002: "", jsonrpc.CodeInternalError: "stock's tools"} {
		unlisted.Store(code)
		calls("read", "save", refusal)
	}
	unlisted.Store(0)
	for _, tool := range []string{"look", "unannotated"} {
		calls("read", tool, "")
		calls("ask", tool, "")
	}
	calls("read", "save", "read is declared read and called stock.save, which is not read-only")
	calls("ask", "save", "ask's confirm is declared read and called stock.save, which is not read-only")
	calls("write", "save", "")
	for _, tool := range []string{"wipe", "partial"} {
		calls("read", tool, "read is declared read and called stock."+tool+", which may be destructive")
		calls("write", tool, "write is declared write and called stock."+tool+", which may be destructive")
		calls("destroy", tool, "")
	}
	if _, err := holontest.CallConfirmed(t.Context(), client, ask, order{"look"}, "Sure?"); err == nil || !strings.Contains(logs.String(), "ask is declared write and called stock.wipe") {
		t.Errorf("a confirmed write calls wipe: %v, logs: %s", err, &logs)
	}

	add("save", &mcp.ToolAnnotations{ReadOnlyHint: true})
	calls("read", "save", "")
}
