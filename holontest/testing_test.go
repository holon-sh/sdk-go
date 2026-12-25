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
	"net/http"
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
	app.Fn.Write("Purge.", func(_ holon.WriteContext, in order) (order, error) { return in, nil }, holon.WithName("purge"))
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
	}
	want := map[string]described{
		"show":   {"Show order", "reads, output schema", `{"example.com/x":"y","sh.holon/fn":{"confirm":false,"effect":"read","output":"object"},"ui":{"resourceUri":"ui://page","visibility":["app"]}}`},
		"ping":   {"", "reads", `{"sh.holon/fn":{"confirm":false,"effect":"read","output":"text"},"ui":{"resourceUri":"ui://page"}}`},
		"save":   {"", "idempotent, output schema", `{"sh.holon/fn":{"confirm":false,"effect":"write","output":"object"}}`},
		"touch":  {"", "", `{"sh.holon/fn":{"confirm":false,"effect":"write","output":"void"}}`},
		"send":   {"", "output schema", `{"sh.holon/fn":{"confirm":true,"effect":"write","output":"object"}}`},
		"remove": {"", "destroys, output schema", `{"sh.holon/fn":{"confirm":true,"effect":"destructive","output":"object"}}`},
		"purge":  {"", "destroys, output schema", `{"sh.holon/fn":{"confirm":false,"effect":"destructive","output":"object"}}`},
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
		Name  string           `json:"name,omitempty" minLength:"2" maxLength:"4" pattern:"^[a-z]+$"`
		Email string           `json:"email,omitempty" format:"email"`
		Count int              `json:"count,omitempty" min:"1" max:"9"`
		Tags  []string         `json:"tags,omitempty" minItems:"1" maxItems:"2"`
		At    *time.Time       `json:"at,omitempty"`
		Any   json.RawMessage  `json:"any,omitempty"`
		Opt   *json.RawMessage `json:"opt,omitempty"`
		ID    *uuid.UUID       `json:"id,omitempty" format:"uuid"`
		Photo []byte           `json:"photo,omitempty"`
	}
	app := newApp()
	app.Fn.Read("Echo.", func(_ context.Context, in item) (item, error) { return in, nil }, holon.WithName("item"))
	app.Fn.Read("Window.", func(_ context.Context, in window) (window, error) { return in, nil }, holon.WithName("window"))
	app.Fn.Read("Span.", func(_ context.Context, in span) (span, error) { return in, nil }, holon.WithName("span"))
	app.Fn.Read("Ping.", ping)
	client := holontest.New(t, app)
	const accepted = `{"name":"lamp","email":"ada@example.com","count":9,"tags":["a","b"],"at":"2026-12-24T15:00:00Z","any":{"x":1},"opt":[1],"id":"826d3a8c-aaaa-4709-bcc2-1eed556974a2","photo":"aGk="}`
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
		if sent, _ := json.Marshal(result); !result.IsError || !strings.Contains(string(sent), tc.want) {
			t.Errorf("%s %s = %s, want %q", tc.tool, tc.input, sent, tc.want)
		}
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

func TestEmptyToolAnnotations(t *testing.T) {
	const toolsJSON = `[{"name":"omitted","inputSchema":{"type":"object"}},` +
		`{"name":"empty","inputSchema":{"type":"object"},"annotations":{}},` +
		`{"name":"titled","inputSchema":{"type":"object"},"annotations":{"title":"Search"}},` +
		`{"name":"readOnly","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}},` +
		`{"name":"nonDestructive","inputSchema":{"type":"object"},"annotations":{"destructiveHint":false}},` +
		`{"name":"explicitWrite","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":false,"destructiveHint":false}},` +
		`{"name":"explicitFalse","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":false}},` +
		`{"name":"destructive","inputSchema":{"type":"object"},"annotations":{"destructiveHint":true}}]`
	for _, tc := range []struct {
		name        string
		contentType string
		write       func(w http.ResponseWriter, payload string)
	}{
		{
			name:        "json",
			contentType: "application/json",
			write: func(w http.ResponseWriter, payload string) {
				fmt.Fprint(w, payload)
			},
		},
		{
			name:        "sse",
			contentType: "text/event-stream",
			write: func(w http.ResponseWriter, payload string) {
				fmt.Fprintf(w, "event: message\r\ndata: %s\r\n\r\n", payload)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ran atomic.Int64
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				w.Header().Set("Content-Type", tc.contentType)
				var result string
				switch req.Method {
				case "server/discover":
					result = `{"resultType":"complete","supportedVersions":["2026-07-28"],"capabilities":{"tools":{}},"serverInfo":{"name":"raw","version":"1"}}`
				case "tools/list":
					result = `{"resultType":"complete","ttlMs":0,"cacheScope":"private","tools":` + toolsJSON + `}`
				case "tools/call":
					ran.Add(1)
					result = `{"resultType":"complete","content":[]}`
				default:
					t.Errorf("unexpected method %q", req.Method)
					return
				}
				tc.write(w, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result))
			}))
			defer peer.Close()
			t.Setenv("RAW_MCP_URL", peer.URL+"/mcp")
			session, err := holon.Connect(t.Context(), "raw")
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()

			call := func(ctx context.Context, tool order) error {
				_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool.ID, Arguments: map[string]any{}})
				return err
			}
			app := newApp()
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
					t.Errorf("%s calls %s: refused %t, want %q in logs: %s", caller, tool, refused, refusal, logs)
				}
			}
			calls("read", "omitted", "")
			calls("read", "empty", "")
			calls("read", "titled", "")
			calls("read", "readOnly", "")
			calls("read", "nonDestructive", "read is declared read and called raw.nonDestructive, which is not read-only")
			calls("read", "explicitWrite", "read is declared read and called raw.explicitWrite, which is not read-only")
			calls("read", "explicitFalse", "read is declared read and called raw.explicitFalse, which may be destructive")
			calls("read", "destructive", "read is declared read and called raw.destructive, which may be destructive")
			calls("write", "nonDestructive", "")
			calls("write", "explicitWrite", "")
			calls("write", "explicitFalse", "write is declared non-destructive and called raw.explicitFalse, which may be destructive")
			calls("write", "destructive", "write is declared non-destructive and called raw.destructive, which may be destructive")
			calls("destroy", "explicitFalse", "")
		})
	}
}
