package holon_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
		make(chan string, 4), make(chan error, 4), make(chan error, 4),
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
	if _, err := cancelled.Result(t.Context()); !errors.Is(err, holon.ErrTaskCancelled) {
		t.Errorf("result of a cancelled task: %v", err)
	}

	for name, ask := range map[string]func(*holon.Task[exported]) error{
		"result": func(unknown *holon.Task[exported]) error { _, err := unknown.Result(t.Context()); return err },
		"poll":   func(unknown *holon.Task[exported]) error { _, _, err := unknown.Poll(t.Context()); return err },
		"cancel": func(unknown *holon.Task[exported]) error { return unknown.Cancel(t.Context()) },
	} {
		if err := ask(export.Get("else's")); !errors.Is(err, holon.ErrTaskGone) {
			t.Errorf("%s of an unknown task: %v", name, err)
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
	}{
		"interrupted":   {get: ending(-32603, object{"reason": "interrupted"}), want: holon.ErrTaskInterrupted, not: holon.ErrTaskTimedOut},
		"timed out":     {get: ending(-32603, object{"reason": "timed_out"}), want: holon.ErrTaskTimedOut},
		"also cut":      {get: ending(-32603, object{"reason": "timed_out"}), want: holon.ErrTaskInterrupted},
		"large result":  {get: ending(-32025, object{"limit": "result"}), want: holon.ErrTaskLimit},
		"own error":     {get: ending(-32602, nil), not: holon.ErrTaskGone},
		"refused":       {get: ending(-32603, object{"reason": "refused", "status": 403}), not: holon.ErrTaskInterrupted},
		"no error":      {get: message{Result: object{"status": "failed"}}},
		"no result":     {get: message{Result: object{"status": "completed"}}},
		"a question":    {get: message{Result: object{"status": "input_required"}}},
		"too many":      {start: message{Error: &rpcError{-32025, "Too many.", object{"limit": "tasks"}}}, want: holon.ErrTaskLimit},
		"not a task":    {start: message{Error: &rpcError{-32602, "Not a task.", object{"reason": "not_a_task"}}}, want: holon.ErrNotATask},
		"bad arguments": {start: message{Error: &rpcError{-32602, "Bad.", nil}}, not: holon.ErrNotATask},
		"plain result":  {start: message{Result: object{"content": []any{}, "structuredContent": object{"url": "/sf"}}}, want: holon.ErrNotATask},
	} {
		t.Run(name, func(t *testing.T) {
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
			started, err := export.Start(t.Context(), shopIn{"sf"})
			if err == nil {
				_, err = started.Result(t.Context())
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
	session := open(t, "shop")
	_, err := holon.NewTaskFunc(session, call[shopIn, exported]("export")).Start(t.Context(), shopIn{"sf"})
	if !errors.Is(err, holon.ErrNotATask) || !strings.Contains(err.Error(), "only Holon keeps tasks") {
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
	_, err := session.CallTool(t.Context(), &mcp.CallToolParams{Meta: mcp.Meta{"sh.holon/task": true}, Name: "export", Arguments: shopIn{"sf"}})
	refused, _ := errors.AsType[*jsonrpc.Error](err)
	if refused == nil || refused.Code != jsonrpc.CodeInvalidParams || !sameJSON(string(refused.Data), `{"reason":"not_a_task"}`) {
		t.Errorf("start at the app: %v", err)
	}
	if len(app.started) != 0 {
		t.Error("a refused call ran")
	}

	// Raw tasks/cancel calls guard nil/empty params and cancel all concurrent runs sharing a sh.holon/run ID.
	srv := httptest.NewServer(app.Handler(true))
	defer srv.Close()
	cancelReq := func(rawParams string) string {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tasks/cancel"`
		if rawParams != "" {
			body += `,"params":` + rawParams
		}
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/mcp", strings.NewReader(body+"}"))
		req.Header = http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json, text/event-stream"}}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		got, _ := io.ReadAll(resp.Body)
		return string(got)
	}
	for _, rawParams := range []string{"", "null", "{}"} {
		if got := cancelReq(rawParams); !strings.Contains(got, `"code":-32602`) || !strings.Contains(got, "Task not found") {
			t.Errorf("tasks/cancel params=%q => %s", rawParams, got)
		}
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			_, _ = session.CallTool(t.Context(), &mcp.CallToolParams{Meta: mcp.Meta{"sh.holon/run": "dup"}, Name: "export", Arguments: shopIn{"sf"}})
		})
	}
	receive(t, app.started)
	receive(t, app.started)
	app.finish <- nil // first call finishes; second must still be cancellable
	time.Sleep(20 * time.Millisecond)
	if got := cancelReq(`{"taskId":"dup"}`); !strings.Contains(got, `"resultType":"complete"`) {
		t.Fatalf("cancel remaining duplicate run: %s", got)
	}
	if err := receive(t, app.stopped); !errors.Is(err, context.Canceled) {
		t.Errorf("second duplicate run stopped with %v", err)
	}
	wg.Wait()
	if got := cancelReq(`{"taskId":"dup"}`); !strings.Contains(got, "Task not found") {
		t.Errorf("cancel after both exited: %s", got)
	}
}
