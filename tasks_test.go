package holon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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

// reports is an app that keeps its exports by the ID of their tasks, and ends one when a test says so.
type reports struct {
	*holon.App
	export, wipe, audit holon.Func[shopIn, string]
	exports             sync.Map
}

type state = holon.TaskState[exported]

func newReports() *reports {
	r := &reports{App: holon.MustNewApp(holon.AppConfig{Name: "com.example/shop", Version: "1", Description: "Exports orders"})}
	start := func(ctx holon.WriteContext, in shopIn) (string, error) {
		if in.Store == "closed" {
			return "", &holon.ToolError{Message: "The store is closed."}
		}
		id := strings.TrimSpace(in.Store + " " + holon.Context(ctx).Principal.Subject)
		r.exports.Store(id, &state{Status: holon.TaskWorking, Message: "Half done"})
		return id, nil
	}
	get := func(ctx context.Context, id string) (*state, error) {
		switch id {
		case "secret":
			return nil, &holon.ToolError{Message: "You can't see this store."}
		case "broken":
			panic("no database")
		}
		export, _ := r.exports.Load(id)
		if found, ok := export.(*state); ok && strings.HasSuffix(id, holon.Context(ctx).Principal.Subject) {
			return found, nil
		}
		return nil, nil
	}
	cancel := func(ctx holon.WriteContext, id string) error {
		r.exports.Store(id, &state{Status: holon.TaskCancelled, Message: holon.Context(ctx).Principal.Subject})
		return nil
	}
	r.export = r.Fn.Write("Export a store's orders.", start, holon.WithName("export"), holon.WithTask(get, cancel))
	r.wipe = r.Fn.WriteConfirmed("Delete a store's orders.", start, func(_ context.Context, in shopIn) (holon.Question, error) {
		return holon.Ask("Delete " + in.Store + "?"), nil
	}, holon.WithName("wipe"), holon.WithTask(get, nil))
	r.audit = r.Fn.Read("Audit a store's orders.", func(ctx context.Context, in shopIn) (string, error) {
		r.exports.Store(in.Store, &state{Status: holon.TaskWorking})
		return in.Store, nil
	}, holon.WithName("audit"), holon.WithTask(get, cancel))
	r.Fn.Read("Say hello.", func(context.Context, shopIn) (exported, error) { return exported{"/hello"}, nil }, holon.WithName("hello"))
	return r
}

func TestTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newReports()
		alice := holontest.New(t, app.App, holontest.As("alice"))
		id, err := holontest.Call(t.Context(), alice, app.export, shopIn{"sf: 1é"})
		if want := fmt.Sprintf("export:%d:sf: 1é alice", time.Now().UnixMilli()); id != want || err != nil {
			t.Fatalf("start: %q, %v, want %q", id, err, want)
		}
		export := holontest.Task[exported](alice, id)
		if out, done, err := export.Poll(t.Context()); done || err != nil {
			t.Errorf("poll of a running task: %v, %v, %v", out, done, err)
		}
		waiting, giveUp := context.WithTimeout(t.Context(), 5*time.Second)
		defer giveUp()
		if _, err := export.Result(waiting); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("wait that gave up: %v", err)
		}
		time.AfterFunc(5*time.Second, func() {
			app.exports.Store("sf: 1é alice", &state{Status: holon.TaskCompleted, Value: exported{"/sf"}})
		})
		if out, err := export.Result(t.Context()); err != nil || out.URL != "/sf" {
			t.Errorf("result: %v, %v", out, err)
		}
		if out, done, err := export.Poll(t.Context()); !done || err != nil || out.URL != "/sf" {
			t.Errorf("poll of an ended task: %v, %v, %v", out, done, err)
		}
		app.exports.Store("sf: 1é alice", &state{Status: holon.TaskFailed, Message: "The disk is full."})
		if _, err := export.Result(t.Context()); fmt.Sprintf("%T %v", err, err) != "*holon.ToolError The disk is full." {
			t.Errorf("result of a failed task: %T %v", err, err)
		}
		if err := export.Cancel(t.Context()); err != nil {
			t.Error(err)
		}
		if _, done, err := export.Poll(t.Context()); !done || !errors.Is(err, holon.ErrTaskCancelled) {
			t.Errorf("poll of a cancelled task: %v, %v", done, err)
		}

		reading, _ := holontest.Call(t.Context(), alice, app.audit, shopIn{"alice"})
		audit := holontest.Task[exported](alice, reading)
		_, done, err := audit.Poll(t.Context())
		if cancelled := audit.Cancel(t.Context()); done || err != nil || cancelled != nil {
			t.Errorf("poll and cancel of a task that a read started: %v, %v, %v", done, err, cancelled)
		}

		for id, want := range map[string]string{
			strings.Replace(id, "export", "wipe", 1) + "x": "-32602 Task not found",
			"hello:1766700000000:sf alice":                 "-32602 Task not found",
			"sf alice":                                     "-32602 Task not found",
			"export:1766700000000:secret":                  "-32602 You can't see this store.",
			"export:1766700000000:broken":                  "-32603 export's task failed.",
		} {
			_, done, err := holontest.Task[exported](alice, id).Poll(t.Context())
			if answer, ok := errors.AsType[*jsonrpc.Error](err); done || !ok || !strings.HasPrefix(fmt.Sprint(answer.Code, " ", answer.Message), want) {
				t.Errorf("poll of %s: %v, %v", id, done, err)
			}
		}
		bobs := holontest.Task[exported](alice.With(holontest.As("bob")), id)
		_, _, err = bobs.Poll(t.Context())
		if cancelled := bobs.Cancel(t.Context()); err == nil || cancelled == nil {
			t.Errorf("bob sees or cancels alice's task: %v, %v", err, cancelled)
		}
	})
}

func TestTaskThatAsksFirst(t *testing.T) {
	app := newReports()
	client := holontest.New(t, app.App, holontest.As("alice"))
	for expected, tool := range map[string]holon.Func[shopIn, string]{"": app.wipe, "Delete la?": app.wipe, "Export sf?": app.export} {
		if id, err := holontest.CallConfirmed(t.Context(), client, tool, shopIn{"sf"}, expected); err == nil {
			t.Errorf("start without the question %q: %v", expected, id)
		}
	}
	id, err := holontest.CallConfirmed(t.Context(), client, app.wipe, shopIn{"sf"}, "Delete sf?")
	if err != nil {
		t.Fatal(err)
	}
	wipe := holontest.Task[exported](client, id)
	if err := wipe.Cancel(t.Context()); err != nil {
		t.Errorf("cancel without a function for it: %v", err)
	}
	if _, done, err := wipe.Poll(t.Context()); done || err != nil {
		t.Errorf("poll after a cancel that did nothing: %v, %v", done, err)
	}
}

// caller connects to app as another app does. It asks answer first, which returns true if it answered in app's place.
func caller(t *testing.T, app *holon.App, answer func(w http.ResponseWriter, r *http.Request, asked message) bool) *mcp.ClientSession {
	t.Setenv("SHOP_MCP_URL", "http://shop.test/mcp")
	return inMemory(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var asked message
		if err := json.Unmarshal(body, &asked); err != nil {
			t.Error(err)
		}
		if !answer(w, r, asked) {
			r.Header.Set("Txn-Token", token(`{"sub_id":{"iss":"i","sub":"alice"}}`))
			app.Handler(true).ServeHTTP(w, r)
		}
	}))
}

func TestTaskBetweenApps(t *testing.T) {
	app := newReports()
	var asked []string
	session := caller(t, app.App, func(_ http.ResponseWriter, r *http.Request, sent message) bool {
		asked = append(asked, sent.Method+" "+r.Header.Get("Mcp-Name"))
		if sent.Method == "tasks/get" {
			app.exports.Store("sf alice", &state{Status: holon.TaskCompleted, Value: exported{"/sf"}})
		}
		return false
	})
	export, hello := call[shopIn, exported]("export"), call[shopIn, exported]("hello")
	if out, err := export(t.Context(), session, shopIn{"sf"}); err != nil || out.URL != "/sf" {
		t.Errorf("plain call: %v, %v", out, err)
	}
	if len(asked) != 3 || asked[0] != "tools/call export" || asked[1] != asked[0] || !strings.HasPrefix(asked[2], "tasks/get export:") {
		t.Errorf("the plain call sent %q", asked)
	}
	if out, err := export(t.Context(), session, shopIn{"closed"}); err == nil || err.Error() != "export: The store is closed." {
		t.Errorf("plain call that is refused: %v, %v", out, err)
	}
	if _, err := holon.NewTaskFunc(session, hello).Start(t.Context(), shopIn{"sf"}); err == nil || err.Error() != "shop.hello ran, but not as a task" {
		t.Errorf("start of a function that is no task: %v", err)
	}
	web := holon.MustNewApp(holon.AppConfig{Name: "com.example/web", Version: "1", Description: "Starts exports"})
	reads := web.Fn.Read("Start an export.", func(ctx context.Context, in shopIn) (string, error) {
		exports := holon.NewTaskFunc(session, export)
		_, err := exports.Start(ctx, in)
		return "", &holon.ToolError{Message: fmt.Sprint(err, exports.Get("1").Cancel(ctx))}
	}, holon.WithName("reads"))
	if _, err := holontest.Call(t.Context(), holontest.New(t, web), reads, shopIn{"la"}); strings.Count(err.Error(), "reads is declared read and called shop.") != 2 {
		t.Errorf("start and cancel from a read: %v", err)
	}
	answers := mcp.InputResponseMap{"confirm": &mcp.ElicitResult{Action: "decline"}}
	if answered, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "wipe", Arguments: shopIn{"sf"}, InputResponses: answers}); err != nil || !answered.IsError {
		t.Errorf("a call with its own answer: %+v, %v", answered, err)
	}
	discovered, err := session.Discover(t.Context(), nil)
	if err != nil || discovered.Capabilities.Extensions["io.modelcontextprotocol/tasks"] == nil {
		t.Errorf("discover: %v, %v", discovered, err)
	}

	other := connect(t, holontest.New(t, app.App))
	_, err = other.CallTool(t.Context(), &mcp.CallToolParams{Name: "wipe", Arguments: shopIn{"ny"}})
	if refused, _ := errors.AsType[*jsonrpc.Error](err); refused == nil || refused.Code != -32021 ||
		refused.Message != "wipe answers with a task, so it needs a client that supports MCP tasks" ||
		!sameJSON(string(refused.Data), `{"requiredCapabilities": {"extensions": {"io.modelcontextprotocol/tasks": {}}}}`) {
		t.Errorf("call by a client without tasks: %+v", refused)
	}
	if _, err := holon.NewTaskFunc(other, export).Start(t.Context(), shopIn{"sf"}); err == nil || !strings.Contains(err.Error(), "the session that holon.Connect opens") {
		t.Errorf("start with another session: %v", err)
	}
}

func TestTaskAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		answers []any // each a status of the HTTP response, a task, or nil for a lost connection
		want    string
	}{
		"lost answers": {[]any{503, nil, object{"status": "working", "pollIntervalMs": 5},
			object{"status": "completed", "result": object{"content": []any{}, "structuredContent": object{"url": "/sf"}}}}, "/sf <nil>"},
		"refused":        {[]any{403}, "rejected by transport"},
		"protocol error": {[]any{object{"status": "failed", "error": rpcError{Code: -32000, Message: "It broke."}}}, "It broke."},
		"no result":      {[]any{object{"status": "input_required"}}, "nothing to go with it"},
	} {
		t.Run(name, func(t *testing.T) {
			session := caller(t, nil, func(w http.ResponseWriter, _ *http.Request, asked message) bool {
				next := tc.answers[0]
				tc.answers = tc.answers[1:]
				switch next := next.(type) {
				case int:
					w.WriteHeader(next)
				case object:
					respond(w, message{ID: asked.ID, Result: next})
				default:
					panic(http.ErrAbortHandler)
				}
				return true
			})
			out, err := holon.NewTaskFunc(session, call[shopIn, exported]("export")).Get("1").Result(t.Context())
			if got := fmt.Sprint(out.URL, " ", err); !strings.HasSuffix(got, tc.want) || len(tc.answers) != 0 {
				t.Errorf("result: %s, with %d answers to come", got, len(tc.answers))
			}
		})
	}
}
