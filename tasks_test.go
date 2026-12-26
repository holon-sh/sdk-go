package holon_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// clientError and call are what holon types generate writes in each client.
type clientError struct {
	Tool   string
	Result *mcp.CallToolResult
}

func (e *clientError) Error() string {
	if e.Result.NeedsInput() {
		return e.Tool + " asks"
	}
	return e.Tool + ": " + text(e.Result)
}

func call[In, Out any](tool string) func(context.Context, holon.ToolCaller, In) (Out, error) {
	return func(ctx context.Context, caller holon.ToolCaller, in In) (out Out, err error) {
		result, err := caller.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: in})
		if err != nil {
			return out, err
		}
		if result.IsError || result.NeedsInput() {
			return out, &clientError{tool, result}
		}
		data, err := json.Marshal(result.StructuredContent)
		if err != nil {
			return out, err
		}
		return out, json.Unmarshal(data, &out)
	}
}

type (
	shopIn struct {
		Store string `json:"store"`
	}
	exported struct {
		URL string `json:"url"`
	}
)

// reports is an app whose task functions end when the test says so.
type reports struct {
	*holon.App
	started chan string
	finish  chan error
	stopped chan error
}

func newReports() *reports {
	r := &reports{
		holon.MustNewApp(holon.AppConfig{Name: "com.example/shop", Version: "1", Description: "Exports orders"}),
		make(chan string, 1), make(chan error, 1), make(chan error, 1),
	}
	run := func(ctx context.Context, in shopIn) (exported, error) {
		who := "nobody"
		if principal := holon.Context(ctx).Principal; principal != nil {
			who = principal.Subject
		}
		r.started <- who
		select {
		case err := <-r.finish:
			return exported{"/" + in.Store}, err
		case <-ctx.Done():
			r.stopped <- ctx.Err()
			return exported{}, ctx.Err()
		}
	}
	r.Fn.Write("Export a store's orders.", func(ctx holon.WriteContext, in shopIn) (exported, error) { return run(ctx, in) },
		holon.WithName("export"), holon.WithTask())
	r.Fn.WriteConfirmed("Delete a store's orders.",
		func(_ holon.WriteContext, in shopIn) (exported, error) { return exported{"/gone/" + in.Store}, nil },
		func(_ context.Context, in shopIn) (holon.Question, error) {
			return holon.Ask("Delete " + in.Store + "?"), nil
		},
		holon.WithName("wipe"), holon.WithTask())
	r.Fn.Read("Say hello.", func(context.Context, shopIn) (exported, error) { return exported{"/hello"}, nil }, holon.WithName("hello"))
	return r
}

func TestTask(t *testing.T) {
	app := newReports()
	session, p := behindHolon(t, app.App)
	export := holon.NewTaskFunc(session, call[shopIn, exported]("export"))

	starting, hangUp := context.WithCancel(holon.ActAs(t.Context(), "alice", holon.WithActor("web")))
	started, err := export.Start(starting, shopIn{"sf"})
	if err != nil {
		t.Fatal(err)
	}
	receive(t, app.started)
	hangUp()
	if header := p.starts[0]; header.Get("X-Holon-Subject") != "alice" || header.Get("X-Holon-Actor") != "web" || header.Get("Authorization") != "" {
		t.Errorf("start sent %v", header)
	}
	again := export.Get(started.ID())
	if out, done, err := again.Poll(t.Context()); done || err != nil {
		t.Errorf("poll of a running task: %v, %v, %v", out, done, err)
	}
	waiting, giveUp := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer giveUp()
	if _, err := again.Result(waiting); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("wait that gave up: %v", err)
	}
	app.finish <- nil
	if out, err := again.Result(t.Context()); err != nil || out.URL != "/sf" {
		t.Errorf("result: %v, %v", out, err)
	}
	if out, done, err := again.Poll(t.Context()); !done || err != nil || out.URL != "/sf" {
		t.Errorf("poll of an ended task: %v, %v, %v", out, done, err)
	}

	refused, err := export.Start(t.Context(), shopIn{"la"})
	if err != nil {
		t.Fatal(err)
	}
	receive(t, app.started)
	app.finish <- &holon.ToolError{Message: "la is closed."}
	if _, err := refused.Result(t.Context()); err == nil || err.Error() != "export: la is closed." {
		t.Errorf("the function's own error: %v", err)
	}

	cancelled, err := export.Start(t.Context(), shopIn{"ny"})
	if err != nil {
		t.Fatal(err)
	}
	receive(t, app.started)
	if err := cancelled.Cancel(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, app.stopped); !errors.Is(err, context.Canceled) {
		t.Errorf("the function's ctx ended with %v", err)
	}
	if _, err := cancelled.Result(t.Context()); !errors.Is(err, holon.ErrTaskCancelled) || !errors.Is(err, holon.ErrTaskEnded) {
		t.Errorf("result of a cancelled task: %v", err)
	}

	for name, ask := range map[string]func(*holon.Task[exported]) error{
		"result": func(unknown *holon.Task[exported]) error { _, err := unknown.Result(t.Context()); return err },
		"poll": func(unknown *holon.Task[exported]) error {
			_, done, err := unknown.Poll(t.Context())
			if !done {
				t.Error("an unknown task is still running")
			}
			return err
		},
		"cancel": func(unknown *holon.Task[exported]) error { return unknown.Cancel(t.Context()) },
	} {
		for _, id := range []string{"else's", ""} {
			if err := ask(export.Get(id)); !errors.Is(err, holon.ErrTaskEnded) || errors.Is(err, holon.ErrTaskCancelled) {
				t.Errorf("%s of task %q, which is unknown: %v", name, id, err)
			}
		}
	}
}

func TestTaskThatAsksFirst(t *testing.T) {
	session, _ := behindHolon(t, newReports().App)
	wipe := call[shopIn, exported]("wipe")
	_, err := holon.NewTaskFunc(session, wipe).Start(t.Context(), shopIn{"sf"})
	if asked, ok := errors.AsType[*clientError](err); !ok || !asked.Result.NeedsInput() {
		t.Errorf("start without an elicitation handler: %v", err)
	}
	for action, want := range map[string]string{"accept": "", "decline": "wipe: wipe was not confirmed, so it did nothing."} {
		var question string
		session, _ := behindHolon(t, newReports().App, holon.WithElicitation(func(_ context.Context, r *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			question = r.Params.Message
			return &mcp.ElicitResult{Action: action}, nil
		}))
		started, err := holon.NewTaskFunc(session, wipe).Start(t.Context(), shopIn{"sf"})
		if question != "Delete sf?" || fmt.Sprint(err) != want && (err != nil || want != "") {
			t.Errorf("%s of %q: %v", action, question, err)
		}
		if err == nil {
			if out, err := started.Result(t.Context()); err != nil || out.URL != "/gone/sf" {
				t.Errorf("result: %v, %v", out, err)
			}
		}
	}
}

func TestTaskEndings(t *testing.T) {
	session, p := behindHolon(t, newReports().App)
	export := holon.NewTaskFunc(session, call[shopIn, exported]("export"))
	ending := func(code int, data object) message {
		return message{Result: object{"status": "failed", "error": rpcError{code, "It ended.", data}}}
	}
	for name, tc := range map[string]struct {
		start, get message
		want       error
		not        error
		shown      string // what a function that returns the error tells its caller, if not that its app's logs have it
	}{
		"cancelled":     {get: message{Result: object{"status": "cancelled"}}, want: holon.ErrTaskCancelled, shown: "shop: the task was cancelled"},
		"interrupted":   {get: ending(-32603, object{"reason": "interrupted"}), want: holon.ErrTaskEnded, not: holon.ErrTaskCancelled, shown: "shop: It ended."},
		"timed out":     {get: ending(-32603, object{"reason": "timed_out"}), want: holon.ErrTaskEnded, shown: "shop: It ended."},
		"large result":  {get: ending(-32603, object{"reason": "too_large"}), want: holon.ErrTaskEnded, shown: "shop: It ended."},
		"new reason":    {get: ending(-32603, object{"reason": "new"}), want: holon.ErrTaskEnded, shown: "shop: It ended."},
		"unknown":       {get: message{Error: &rpcError{-32602, "Task not found", nil}}, want: holon.ErrTaskEnded, shown: "shop: Task not found"},
		"own error":     {get: ending(-32602, nil), not: holon.ErrTaskEnded},
		"own crash":     {get: ending(-32603, nil), not: holon.ErrTaskEnded},
		"no error":      {get: message{Result: object{"status": "failed"}}},
		"no result":     {get: message{Result: object{"status": "completed"}}},
		"too many":      {start: message{Error: &rpcError{-32025, "Too many.", object{"limit": "tasks"}}}, want: holon.ErrTaskLimit, shown: "shop: Too many."},
		"not a task":    {start: message{Error: &rpcError{-32602, "Not a task.", object{"reason": "not_a_task"}}}, want: holon.ErrNotATask},
		"bad arguments": {start: message{Error: &rpcError{-32602, "Bad.", nil}}, not: holon.ErrNotATask},
		"plain result":  {start: message{Result: object{"content": []any{}, "structuredContent": object{"url": "/sf"}}}, want: holon.ErrNotATask},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			web := holon.MustNewApp(holon.AppConfig{Name: "com.example/web", Version: "1", Description: "Collects exports"})
			collect := web.Fn.Write("Export and wait.", func(ctx holon.WriteContext, in shopIn) (exported, error) {
				started, startErr := export.Start(ctx, in)
				if err = startErr; err != nil {
					return exported{}, err
				}
				var out exported
				out, err = started.Result(ctx)
				return out, err
			}, holon.WithName("collect"))
			p.answer = func(w http.ResponseWriter, _ *http.Request, asked message) bool {
				answer := tc.get
				if asked.Method == "tools/call" {
					answer = tc.start
					if answer.Result == nil && answer.Error == nil {
						answer = message{Result: object{"resultType": "task", "taskId": "1"}}
					}
				}
				answer.ID = asked.ID
				respond(w, answer)
				return true
			}
			_, shown := holontest.Call(t.Context(), holontest.New(t, web), collect, shopIn{"sf"})
			if want := cmp.Or(tc.shown, "collect failed. The app's logs have the cause"); shown == nil || !strings.Contains(shown.Error(), want) {
				t.Errorf("its caller is told %v, not %q", shown, want)
			}
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) || tc.not != nil && errors.Is(err, tc.not) {
				t.Errorf("ended with %v", err)
			}
		})
	}
}

func TestTaskOutlastsLostAnswers(t *testing.T) {
	app := newReports()
	session, p := behindHolon(t, app.App)
	started, err := holon.NewTaskFunc(session, call[shopIn, exported]("export")).Start(t.Context(), shopIn{"sf"})
	if err != nil {
		t.Fatal(err)
	}
	receive(t, app.started)
	app.finish <- nil
	failures := []func(http.ResponseWriter){
		func(w http.ResponseWriter) { http.Error(w, "restarting", http.StatusServiceUnavailable) },
		func(http.ResponseWriter) { panic(http.ErrAbortHandler) },
	}
	p.answer = func(w http.ResponseWriter, _ *http.Request, _ message) bool {
		if len(failures) == 0 {
			return false
		}
		fail := failures[0]
		failures = failures[1:]
		fail(w)
		return true
	}
	if out, err := started.Result(t.Context()); err != nil || out.URL != "/sf" || len(failures) != 0 {
		t.Errorf("result: %v, %v, with %d failures to come", out, err, len(failures))
	}
	p.answer = func(w http.ResponseWriter, _ *http.Request, _ message) bool {
		http.Error(w, "no", http.StatusForbidden)
		return true
	}
	if _, err := started.Result(t.Context()); err == nil || !strings.Contains(err.Error(), "Forbidden") {
		t.Errorf("result that Holon refuses: %v", err)
	}
}

func TestTasksNeedHolon(t *testing.T) {
	served := httptest.NewServer(newReports().Handler(true))
	defer served.Close()
	t.Setenv("SHOP_MCP_URL", served.URL+"/mcp")
	session, err := holon.Connect(t.Context(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	_, err = holon.NewTaskFunc(session, call[shopIn, exported]("export")).Start(t.Context(), shopIn{"sf"})
	if !errors.Is(err, holon.ErrNotATask) || !strings.Contains(err.Error(), "HOLON_APPS_URL is not set") {
		t.Errorf("start at the app itself: %v", err)
	}
	other := connect(t, holontest.New(t, newReports().App))
	_, err = holon.NewTaskFunc(other, call[shopIn, exported]("export")).Start(t.Context(), shopIn{"sf"})
	if err == nil || !strings.Contains(err.Error(), "the session that holon.Connect opens") {
		t.Errorf("start with another session: %v", err)
	}
}

func TestStartIsCheckedAsACall(t *testing.T) {
	app := newReports()
	session, p := behindHolon(t, app.App)
	caller := holon.MustNewApp(holon.AppConfig{Name: "com.example/web", Version: "1", Description: "Starts exports"})
	start := func(ctx context.Context, in shopIn) (string, error) {
		_, err := holon.NewTaskFunc(session, call[shopIn, exported]("export")).Start(ctx, in)
		if err != nil {
			return "", &holon.ToolError{Message: err.Error()}
		}
		return "started", nil
	}
	reads := caller.Fn.Read("Start an export.", start, holon.WithName("reads"))
	client := holontest.New(t, caller)
	if _, err := holontest.Call(t.Context(), client, reads, shopIn{"sf"}); err == nil || !strings.Contains(err.Error(), "reads is declared read and called shop.export") {
		t.Errorf("start from a read: %v", err)
	}
	if len(p.starts) != 0 {
		t.Error("the start was sent")
	}
}

func TestCallsForHolon(t *testing.T) {
	app := newReports()
	session := connect(t, holontest.New(t, app.App))
	refused := func(meta mcp.Meta, tool string) *jsonrpc.Error {
		_, err := session.CallTool(t.Context(), &mcp.CallToolParams{Meta: meta, Name: tool, Arguments: shopIn{"sf"}})
		answer, _ := errors.AsType[*jsonrpc.Error](err)
		if answer == nil || answer.Code != jsonrpc.CodeInvalidParams {
			t.Fatalf("%s with %v: %v", tool, meta, err)
		}
		return answer
	}
	if answer := refused(mcp.Meta{"sh.holon/task": true}, "export"); !sameJSON(string(answer.Data), `{"reason":"not_a_task"}`) {
		t.Errorf("start at the app has data %s", answer.Data)
	}
	refused(mcp.Meta{"sh.holon/now": true}, "export")
	refused(mcp.Meta{"sh.holon/now": true}, "unknown")
	if len(app.started) != 0 {
		t.Error("a refused call ran")
	}
}
