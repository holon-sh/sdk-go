package holon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// clientError, decodeResult, and call mirror what holon types generate writes in each client.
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

func decodeCall[Out any](tool string) func(*mcp.CallToolResult) (Out, error) {
	return func(result *mcp.CallToolResult) (out Out, err error) {
		if result.IsError || result.NeedsInput() {
			return out, &clientError{tool, result}
		}
		return decode[Out](result.StructuredContent)
	}
}

func call[In, Out any](tool string) func(context.Context, holon.ToolCaller, In) (Out, error) {
	dec := decodeCall[Out](tool)
	return func(ctx context.Context, caller holon.ToolCaller, in In) (out Out, err error) {
		result, err := caller.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: in})
		if err != nil {
			return out, err
		}
		return dec(result)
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
	export  *holon.WriteTask[shopIn, exported]
	wipe    *holon.WriteTask[shopIn, exported]
	audit   *holon.ReadTask[shopIn, exported]
	exports sync.Map
}

type state = holon.TaskState[exported]

func newReports() *reports {
	r := &reports{App: holon.NewApp(holon.AppConfig{Name: "com.example/shop", Version: "1", Description: "Exports orders"})}
	start := func(ctx context.Context, in shopIn) (string, error) {
		if in.Store == "closed" {
			return "", &holon.ToolError{Message: "The store is closed."}
		}
		owner, err := holon.Owner(ctx)
		if err != nil {
			return "", err
		}
		id := strings.TrimSpace(in.Store + " " + owner)
		r.exports.Store(id, &state{Status: holon.TaskWorking, Message: "Half done"})
		return id, nil
	}
	get := func(ctx context.Context, id string) (*state, error) {
		switch id {
		case "secret":
			return nil, &holon.ToolError{Message: "You can't see this store."}
		case "broken":
			panic("no database")
		case "corrupt":
			return &state{Status: "done", Message: "bogus"}, nil
		}
		owner, err := holon.Owner(ctx)
		if err != nil {
			return nil, err
		}
		export, _ := r.exports.Load(id)
		if found, ok := export.(*state); ok && strings.HasSuffix(id, owner) {
			return found, nil
		}
		return nil, nil
	}
	cancel := func(ctx context.Context, id string) error {
		r.exports.Store(id, &state{Status: holon.TaskCancelled, Message: "must not leak"})
		return nil
	}
	r.export = r.Task.Write("export", "Export a store's orders.", start, get).Cancel(cancel).NonDestructive()
	r.wipe = r.Task.Write("wipe", "Delete a store's orders.", start, get).Confirm(func(_ context.Context, in shopIn) (holon.Question, error) {
		return holon.Ask("Delete " + in.Store + "?"), nil
	})
	r.audit = r.Task.Read("audit", "Audit a store's orders.", func(ctx context.Context, in shopIn) (string, error) {
		owner, err := holon.Owner(ctx)
		if err != nil {
			return "", err
		}
		id := in.Store + " " + owner
		r.exports.Store(id, &state{Status: holon.TaskWorking, Message: "Auditing"})
		return id, nil
	}, get).Cancel(cancel)
	r.Fn.Read("hello", "Say hello.", func(context.Context, shopIn) (exported, error) { return exported{"/hello"}, nil })
	return r
}

func TestTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newReports()
		alice := holontest.New(t, app.App, holontest.As("alice"))
		aliceOwner := "user:https://issuer.test:alice"

		export, err := holontest.Start(t.Context(), alice, app.export, shopIn{"sf: 1é"})
		if want := fmt.Sprintf("export:%d:sf: 1é %s", time.Now().UnixMilli(), aliceOwner); err != nil || export.ID() != want {
			t.Fatalf("start: %v, %v, want %q", export, err, want)
		}
		st, err := export.Status(t.Context())
		if err != nil || st.Status != holon.TaskWorking || st.Message != "Half done" {
			t.Errorf("status of working task: %+v, %v", st, err)
		}
		waiting, giveUp := context.WithTimeout(t.Context(), 5*time.Second)
		defer giveUp()
		if _, err := export.Result(waiting); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("wait that gave up: %v", err)
		}
		key := "sf: 1é " + aliceOwner
		time.AfterFunc(5*time.Second, func() {
			app.exports.Store(key, &state{Status: holon.TaskCompleted, Value: exported{"/sf"}})
		})
		if out, err := export.Result(t.Context()); err != nil || out.URL != "/sf" {
			t.Errorf("result: %v, %v", out, err)
		}
		if st, err := export.Status(t.Context()); err != nil || st.Status != holon.TaskCompleted || st.Value.URL != "/sf" || st.Message != "" {
			t.Errorf("status of completed task: %+v, %v", st, err)
		}

		// holontest.Call on a task awaits the completed Out value.
		time.AfterFunc(time.Second, func() {
			app.exports.Store("la "+aliceOwner, &state{Status: holon.TaskCompleted, Value: exported{"/la"}})
		})
		if out, err := holontest.Call(t.Context(), alice, app.export, shopIn{"la"}); err != nil || out.URL != "/la" {
			t.Errorf("holontest.Call on task: %+v, %v", out, err)
		}

		app.exports.Store(key, &state{Status: holon.TaskFailed, Message: "The disk is full."})
		late := export.Cancel(t.Context())
		if st, err := export.Status(t.Context()); late != nil || err != nil || st.Status != holon.TaskFailed || st.Message != "The disk is full." {
			t.Errorf("status of failed task: cancel=%v st=%+v err=%v", late, st, err)
		}
		if _, err := export.Result(t.Context()); fmt.Sprintf("%T %v", err, err) != "*holon.ToolError The disk is full." {
			t.Errorf("result of failed task: %T %v", err, err)
		}

		app.exports.Store(key, &state{Status: holon.TaskWorking})
		cancelled := export.Cancel(t.Context())
		if st, err := export.Status(t.Context()); cancelled != nil || err != nil || st.Status != holon.TaskCancelled || st.Message != "" {
			t.Errorf("cancelled status (must not leak statusMessage): cancel=%v st=%+v err=%v", cancelled, st, err)
		}
		if _, err := export.Result(t.Context()); !errors.Is(err, holon.ErrTaskCancelled) {
			t.Errorf("result of cancelled task: %v", err)
		}

		audit, err := holontest.Start(t.Context(), alice, app.audit, shopIn{"q1"})
		if err != nil {
			t.Fatal(err)
		}
		st, err = audit.Status(t.Context())
		if cancelled := audit.Cancel(t.Context()); err != nil || st.Status != holon.TaskWorking || cancelled != nil {
			t.Errorf("status and cancel of read task: %+v, %v, %v", st, err, cancelled)
		}

		nowMs := time.Now().UnixMilli()
		for id, want := range map[string]string{
			strings.Replace(export.ID(), "export", "wipe", 1) + "x": "-32602 Task not found",
			fmt.Sprintf("hello:%d:sf", nowMs):                       "-32602 Task not found",
			"sf alice":                                              "-32602 Task not found",
			"export:0:sf":                                           "-32602 Task not found",
			fmt.Sprintf("export:%d:sf", nowMs+120_000):              "-32602 Task not found",
			fmt.Sprintf("export:%d:secret", nowMs):                  "-32602 You can't see this store.",
			fmt.Sprintf("export:%d:broken", nowMs):                  "-32603 export's task failed.",
			fmt.Sprintf("export:%d:corrupt", nowMs):                 "-32603 export's task failed.",
		} {
			_, err := holontest.Task[exported](alice, id).Status(t.Context())
			if answer, ok := errors.AsType[*jsonrpc.Error](err); !ok || !strings.HasPrefix(fmt.Sprint(answer.Code, " ", answer.Message), want) {
				t.Errorf("status of %s: %v, want %q", id, err, want)
			}
		}

		bobs := holontest.Task[exported](alice.With(holontest.As("bob")), export.ID())
		_, err = bobs.Status(t.Context())
		if cancelled := bobs.Cancel(t.Context()); err == nil || cancelled == nil {
			t.Errorf("bob sees or cancels alice's task: %v, %v", err, cancelled)
		}
	})
}

func TestTaskThatAsksFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newReports()
		client := holontest.New(t, app.App, holontest.As("alice"))
		for expected, tool := range map[string]holon.Callable[shopIn, exported]{"": app.wipe, "Delete la?": app.wipe, "Export sf?": app.export} {
			if task, err := holontest.StartConfirmed(t.Context(), client, tool, shopIn{"sf"}, expected); err == nil {
				t.Errorf("start without the question %q: %v", expected, task)
			}
		}
		wipe, err := holontest.StartConfirmed(t.Context(), client, app.wipe, shopIn{"sf"}, "Delete sf?")
		if err != nil {
			t.Fatal(err)
		}
		cancelled := wipe.Cancel(t.Context())
		if st, polled := wipe.Status(t.Context()); cancelled != nil || polled != nil || st.Status != holon.TaskWorking {
			t.Errorf("cancel without cancel callback and status: cancel=%v st=%+v err=%v", cancelled, st, polled)
		}
		// CallConfirmed awaits a confirmed task to completion.
		time.AfterFunc(time.Second, func() {
			app.exports.Store("ny user:https://issuer.test:alice", &state{Status: holon.TaskCompleted, Value: exported{"/ny"}})
		})
		if out, err := holontest.CallConfirmed(t.Context(), client, app.wipe, shopIn{"ny"}, "Delete ny?"); err != nil || out.URL != "/ny" {
			t.Errorf("CallConfirmed on task: %+v, %v", out, err)
		}
	})
}

// caller connects to app as another app does. It asks answer first, which returns true if it answered in app's place.
func caller(t *testing.T, app *holon.App, answer func(w http.ResponseWriter, r *http.Request, asked message) bool, opts ...holon.ConnectOption) *mcp.ClientSession {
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
	}), opts...)
}

func TestTaskBetweenApps(t *testing.T) {
	app := newReports()
	var asked []string
	session := caller(t, app.App, func(_ http.ResponseWriter, r *http.Request, sent message) bool {
		asked = append(asked, sent.Method+" "+r.Header.Get("Mcp-Name"))
		if sent.Method == "tasks/get" {
			app.exports.Store("sf user:i:alice", &state{Status: holon.TaskCompleted, Value: exported{"/sf"}})
		}
		return false
	})
	export, hello := call[shopIn, exported]("export"), decodeCall[exported]("hello")
	if out, err := export(t.Context(), session, shopIn{"sf"}); err != nil || out.URL != "/sf" {
		t.Errorf("plain call: %v, %v", out, err)
	}
	// Plain call advertises tasks on the very first POST (no -32021 double-send).
	if len(asked) != 2 || asked[0] != "tools/call export" || !strings.HasPrefix(asked[1], "tasks/get export:") {
		t.Errorf("the plain call sent %q, want 1 tools/call + 1 tasks/get", asked)
	}
	if out, err := export(t.Context(), session, shopIn{"closed"}); err == nil || err.Error() != "export: The store is closed." {
		t.Errorf("plain call that is refused: %v, %v", out, err)
	}
	if _, err := holon.StartTask(t.Context(), session, "hello", shopIn{"sf"}, hello); err == nil || err.Error() != "shop.hello ran, but not as a task" {
		t.Errorf("start of a function that is no task: %v", err)
	}
	if task, err := holon.StartTask(t.Context(), session, "export", shopIn{"closed"}, decodeCall[exported]("export")); err == nil || err.Error() != "export: The store is closed." {
		t.Errorf("start that is refused: %v, %v", task, err)
	}

	// MCP's own calls return what the app answers: the result of a function that is no task, or else the task.
	tasks := holon.MCPTasks{Caller: session}
	greeted, none, err := tasks.Start(t.Context(), &mcp.CallToolParams{Name: "hello", Arguments: shopIn{"sf"}})
	if out, _ := hello(greeted); err != nil || none != nil || out.URL != "/hello" {
		t.Errorf("MCP start of a function that is no task: %+v, %v, %v", greeted, none, err)
	}
	if refused, none, err := tasks.Start(t.Context(), &mcp.CallToolParams{Name: "export", Arguments: shopIn{"closed"}}); err != nil || none != nil || !refused.IsError || text(refused) != "The store is closed." {
		t.Errorf("MCP start that is refused: %+v, %v, %v", refused, none, err)
	}
	result, begun, err := tasks.Start(t.Context(), &mcp.CallToolParams{Name: "export", Arguments: shopIn{"la"}})
	if err != nil || result != nil || !strings.HasPrefix(begun.TaskID, "export:") || begun.Status != holon.TaskWorking || begun.CreatedAt.IsZero() {
		t.Fatalf("MCP start of a task: %+v, %+v, %v", result, begun, err)
	}
	asked = nil
	if working, err := tasks.Get(t.Context(), begun.TaskID); err != nil || working.TaskID != begun.TaskID || working.Status != holon.TaskWorking || working.StatusMessage != "Half done" || working.Result != nil {
		t.Errorf("MCP get of a working task: %+v, %v", working, err)
	}
	app.exports.Store("la user:i:alice", &state{Status: holon.TaskCompleted, Value: exported{"/la"}})
	done, err := tasks.Get(t.Context(), begun.TaskID)
	if err != nil || done.Status != holon.TaskCompleted || done.Result == nil {
		t.Fatalf("MCP get of a completed task: %+v, %v", done, err)
	}
	if out, err := hello(done.Result); err != nil || out.URL != "/la" || !slices.Equal(asked, []string{"tasks/get " + begun.TaskID, "tasks/get " + begun.TaskID}) {
		t.Errorf("MCP get of a completed task: %v, %v, sent %q", out, err, asked)
	}
	_, stopped, err := tasks.Start(t.Context(), &mcp.CallToolParams{Name: "export", Arguments: shopIn{"ny"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.Cancel(t.Context(), stopped.TaskID); err != nil {
		t.Errorf("MCP cancel: %v", err)
	}
	if after, err := tasks.Get(t.Context(), stopped.TaskID); err != nil || after.Status != holon.TaskCancelled {
		t.Errorf("MCP get of a cancelled task: %+v, %v", after, err)
	}
	// A call that an elicitation handler makes while a task starts waits for its own task.
	asking := caller(t, app.App, func(http.ResponseWriter, *http.Request, message) bool { return false },
		holon.WithElicitation(func(ctx context.Context, _ *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			if out, err := export(ctx, session, shopIn{"sf"}); err != nil || out.URL != "/sf" {
				t.Errorf("plain call from an elicitation handler: %v, %v", out, err)
			}
			return &mcp.ElicitResult{Action: "accept"}, nil
		}))
	if _, wiped, err := (holon.MCPTasks{Caller: asking}).Start(t.Context(), &mcp.CallToolParams{Name: "wipe", Arguments: shopIn{"sf3"}}); err != nil || wiped == nil || !strings.HasPrefix(wiped.TaskID, "wipe:") {
		t.Errorf("MCP start that asks first: %+v, %v", wiped, err)
	}

	// Client-side cancel effect enforcement uses the task tool's own declared effect.
	auditStarted, err := holon.StartTask(t.Context(), session, "audit", shopIn{"sf"}, decodeCall[exported]("audit"))
	if err != nil {
		t.Fatal(err)
	}
	exportStarted, err := holon.StartTask(t.Context(), session, "export", shopIn{"sf2"}, decodeCall[exported]("export"))
	if err != nil {
		t.Fatal(err)
	}
	web := orders("")
	reads := web.Fn.Read("reads", "Try task calls from read.", func(ctx context.Context, in shopIn) (string, error) {
		_, startErr := holon.StartTask(ctx, session, "export", in, decodeCall[exported]("export"))
		cancelWriteErr := holon.TaskOf(session, "export", exportStarted.ID(), decodeCall[exported]("export")).Cancel(ctx)
		// Mismatched read handle name with a write task's prefixed ID must still check the ID prefix ("export").
		cancelMismatchedErr := holon.TaskOf(session, "audit", exportStarted.ID(), decodeCall[exported]("audit")).Cancel(ctx)
		// Unprefixed ID falls back to the handle's tool name ("export").
		cancelFallbackErr := holon.TaskOf(session, "export", "raw-id", decodeCall[exported]("export")).Cancel(ctx)
		cancelReadErr := holon.TaskOf(session, "audit", auditStarted.ID(), decodeCall[exported]("audit")).Cancel(ctx)
		// MCP's own calls are held to the same rule, by the tool that the call or the task's ID names.
		_, _, mcpStartErr := tasks.Start(ctx, &mcp.CallToolParams{Name: "export", Arguments: in})
		mcpCancelErr := tasks.Cancel(ctx, exportStarted.ID())
		mcpCancelReadErr := tasks.Cancel(ctx, auditStarted.ID())
		mcpUpdateErr := tasks.Update(ctx, exportStarted.ID(), mcp.InputResponseMap{})
		return "", &holon.ToolError{Message: fmt.Sprintf("start=%v|cancelWrite=%v|cancelMismatched=%v|cancelFallback=%v|cancelRead=%v|mcpStart=%v|mcpCancel=%v|mcpCancelRead=%v|mcpUpdate=%v",
			startErr, cancelWriteErr, cancelMismatchedErr, cancelFallbackErr, cancelReadErr, mcpStartErr, mcpCancelErr, mcpCancelReadErr, mcpUpdateErr)}
	})
	nonDestructive := web.Fn.Write("non_destructive", "Try task cancels from non-destructive write.", func(ctx context.Context, _ struct{}) (string, error) {
		cancelExportErr := holon.TaskOf(session, "export", exportStarted.ID(), decodeCall[exported]("export")).Cancel(ctx)
		cancelWipeErr := holon.TaskOf(session, "wipe", "wipe:1:x", decodeCall[exported]("wipe")).Cancel(ctx)
		return "", &holon.ToolError{Message: fmt.Sprintf("cancelExport=%v|cancelWipe=%v", cancelExportErr, cancelWipeErr)}
	}).NonDestructive()

	webClient := holontest.New(t, web)
	if _, err := holontest.Call(t.Context(), webClient, reads, shopIn{"la"}); err == nil ||
		!strings.Contains(err.Error(), "start=reads is declared read and called shop.export") ||
		!strings.Contains(err.Error(), "cancelWrite=reads is declared read and called shop.export") ||
		!strings.Contains(err.Error(), "cancelMismatched=reads is declared read and called shop.export") ||
		!strings.Contains(err.Error(), "cancelFallback=reads is declared read and called shop.export") ||
		!strings.Contains(err.Error(), "cancelRead=<nil>") ||
		!strings.Contains(err.Error(), "mcpStart=reads is declared read and called shop.export") ||
		!strings.Contains(err.Error(), "mcpCancel=reads is declared read and called shop.export") ||
		!strings.Contains(err.Error(), "mcpCancelRead=<nil>") ||
		!strings.Contains(err.Error(), "mcpUpdate=reads is declared read and called shop.export") {
		t.Errorf("read caller task effect check: %v", err)
	}
	if _, err := holontest.Call(t.Context(), webClient, nonDestructive, struct{}{}); err == nil ||
		!strings.Contains(err.Error(), "cancelExport=<nil>") ||
		!strings.Contains(err.Error(), "cancelWipe=non_destructive is declared non-destructive and called shop.wipe") {
		t.Errorf("non-destructive caller task effect check: %v", err)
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
	if _, err := holon.StartTask(t.Context(), other, "export", shopIn{"sf"}, decodeCall[exported]("export")); err == nil || !strings.Contains(err.Error(), "the session that holon.Connect opens") {
		t.Errorf("start with another session: %v", err)
	}
}

func TestTaskHoldWithoutTasksCapability(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newReports()
		// The status callback of hung does not heed its ctx.
		asked, unblock := make(chan context.Context, 1), make(chan struct{})
		defer close(unblock)
		app.Task.Write("hung", "Hung status.",
			func(context.Context, shopIn) (string, error) { return "h1", nil },
			func(ctx context.Context, _ string) (*state, error) {
				asked <- ctx
				<-unblock
				return nil, nil
			},
		)
		// RawSession does NOT advertise io.modelcontextprotocol/tasks.
		session := connect(t, holontest.New(t, app.App, holontest.As("alice")))
		for _, tc := range []struct {
			tool, store string
			after       *state // what the task's status returns after 600 ms, or nil if it stays at work with no value
			want        string // what the call answers, or "" if it waits for as long as its caller does
		}{
			{"export", "fast", &state{Status: holon.TaskCompleted, Value: exported{"/fast"}}, `{"url":"/fast"}`},
			{"export", "bad", &state{Status: holon.TaskFailed, Message: "No orders."}, "No orders."},
			{"export", "stop", &state{Status: holon.TaskCancelled}, "export was cancelled."},
			{"export", "so far", &state{Status: holon.TaskWorking, Value: exported{"/so-far"}}, `{"url":"/so-far"}`},
			{"export", "asks", &state{Status: holon.TaskInputRequired, Value: exported{"/asks"}}, `{"url":"/asks"}`},
			{"export", "waits", &state{Status: holon.TaskInputRequired, Message: "Which year?"}, "Waiting for an answer that this client cannot give: Which year?\nIt goes on; do not start it again."},
			{"export", "slow", nil, ""},
			{"hung", "", nil, ""},
		} {
			if tc.after != nil {
				time.AfterFunc(600*time.Millisecond, func() { app.exports.Store(tc.store+" user:https://issuer.test:alice", tc.after) })
			}
			ctx, giveUp := context.WithTimeout(t.Context(), 10*time.Minute)
			began := time.Now()
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tc.tool, Arguments: shopIn{tc.store}})
			waited := time.Since(began)
			giveUp()
			if tc.want == "" {
				if !errors.Is(err, context.DeadlineExceeded) || waited != 10*time.Minute {
					t.Errorf("%s %s = %+v, %v after %v, want a wait that its caller ends", tc.tool, tc.store, res, err, waited)
				}
				continue
			}
			if failed := tc.store == "bad" || tc.store == "stop" || tc.store == "waits"; err != nil || res.IsError != failed || text(res) != tc.want || waited > 2*time.Second {
				t.Errorf("%s %s = %+v, %v after %v, want %s", tc.tool, tc.store, res, err, waited, tc.want)
			}
		}
		synctest.Wait()
		if ctx := <-asked; !errors.Is(ctx.Err(), context.Canceled) {
			t.Errorf("ctx of a status callback nobody waits for: %v", ctx.Err())
		}
	})
}

func TestTaskHoldBlockedStatusReleasesOnSIGTERM(t *testing.T) {
	entered := make(chan struct{}, 1)
	unblock := make(chan struct{})
	defer close(unblock)
	var statusCtx atomic.Pointer[context.Context]

	app := orders("")
	app.Task.Write("stuck_job", "Stuck job.",
		func(context.Context, struct{}) (string, error) { return "j1", nil },
		func(ctx context.Context, _ string) (*holon.TaskState[string], error) {
			statusCtx.Store(&ctx)
			select {
			case entered <- struct{}{}:
			default:
			}
			<-unblock
			return &holon.TaskState[string]{Status: holon.TaskWorking}, nil
		},
	)
	origin, done := serving(t.Context(), t, app.Serve)

	callDone := make(chan struct {
		res *mcp.CallToolResult
		err error
	}, 1)
	began := time.Now()
	go func() {
		res, err := tryTool(t.Context(), origin+"/mcp", nil, "stuck_job")
		callDone <- struct {
			res *mcp.CallToolResult
			err error
		}{res, err}
	}()

	receive(t, entered)
	proc, _ := os.FindProcess(os.Getpid())
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	got := receive(t, callDone)
	if got.err != nil || got.res == nil || !got.res.IsError || text(got.res) != "Still running. It goes on; do not start it again." {
		t.Errorf("SIGTERM on blocked status = %+v, %v", got.res, got.err)
	}
	if time.Since(began) > 5*time.Second {
		t.Errorf("SIGTERM on blocked status took %v", time.Since(began))
	}
	if ctxPtr := statusCtx.Load(); ctxPtr == nil || !errors.Is((*ctxPtr).Err(), context.Canceled) {
		t.Errorf("blocked status ctx was not cancelled on SIGTERM")
	}
	http.DefaultClient.CloseIdleConnections()
	if err := receive(t, done); err != nil {
		t.Errorf("Serve after SIGTERM = %v, want nil", err)
	}
}

func TestTaskHoldReleasesOnSIGTERMAndEmitsProgress(t *testing.T) {
	started := make(chan struct{}, 1)
	app := orders("")
	app.Task.Write("long_job", "Long job.",
		func(context.Context, struct{}) (string, error) {
			started <- struct{}{}
			return "job-1", nil
		},
		func(context.Context, string) (*holon.TaskState[string], error) {
			return &holon.TaskState[string]{Status: holon.TaskWorking, Message: "Working"}, nil
		},
	)

	origin, done := serving(t.Context(), t, app.Serve)

	var progressCount atomic.Int32
	client := mcp.NewClient(&mcp.Implementation{Name: "page", Version: "1"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(context.Context, *mcp.ProgressNotificationClientRequest) {
			progressCount.Add(1)
		},
	})
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:             origin + "/mcp",
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	params := &mcp.CallToolParams{Name: "long_job", Arguments: map[string]any{}}
	params.SetProgressToken("tok-1")

	callDone := make(chan struct {
		res *mcp.CallToolResult
		err error
	}, 1)
	began := time.Now()
	go func() {
		res, err := session.CallTool(t.Context(), params)
		callDone <- struct {
			res *mcp.CallToolResult
			err error
		}{res, err}
	}()

	receive(t, started)
	time.Sleep(50 * time.Millisecond)
	proc, _ := os.FindProcess(os.Getpid())
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	got := receive(t, callDone)
	elapsed := time.Since(began)
	if got.err != nil || got.res == nil || !got.res.IsError || text(got.res) != "Still running. It goes on; do not start it again." {
		t.Errorf("SIGTERM release = %+v, %v", got.res, got.err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("SIGTERM release took %v, expected immediate release", elapsed)
	}
	if progressCount.Load() == 0 {
		t.Errorf("expected at least 1 progress notification during hold, got 0")
	}
	http.DefaultClient.CloseIdleConnections()
	if err := receive(t, done); err != nil {
		t.Errorf("Serve after SIGTERM = %v, want nil", err)
	}
}

// A server that is no Holon app answers a start with a task of its own making, which asks for input.
func TestMCPTasks(t *testing.T) {
	var sent []string
	session := caller(t, nil, func(w http.ResponseWriter, r *http.Request, asked message) bool {
		delete(asked.Params, "_meta")
		params, _ := json.Marshal(asked.Params)
		sent = append(sent, fmt.Sprintf("%s %s %s", asked.Method, r.Header.Get("Mcp-Name"), params))
		answer := object{}
		switch asked.Method {
		case "tools/call":
			answer = object{"resultType": "task", "taskId": "7", "status": "working", "statusMessage": "Queued", "ttlMs": 60000, "pollIntervalMs": 250,
				"createdAt": "2026-12-28T01:00:00Z", "lastUpdatedAt": "2026-12-28T01:00:01Z"}
		case "tasks/get":
			answer = object{"taskId": "7", "status": "input_required", "createdAt": "2026-12-28T01:00:00Z", "lastUpdatedAt": "2026-12-28T01:00:02Z", "ttlMs": nil,
				"inputRequests": object{"size": object{"method": "elicitation/create", "params": object{"mode": "url", "message": "Which size?"}}}}
			if len(sent) > 3 {
				answer = object{"taskId": "7", "status": "failed", "error": rpcError{Code: -32000, Message: "It broke."}}
			}
		}
		respond(w, message{ID: asked.ID, Result: answer})
		return true
	})
	tasks := holon.MCPTasks{Caller: session}
	result, task, err := tasks.Start(t.Context(), &mcp.CallToolParams{Name: "export", Arguments: map[string]any{"store": "sf"}})
	if err != nil || result != nil || task.TaskID != "7" || task.Status != holon.TaskWorking || task.StatusMessage != "Queued" || task.PollIntervalMs != 250 ||
		task.TTLMs == nil || *task.TTLMs != 60000 || !task.CreatedAt.Equal(time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)) || !task.LastUpdatedAt.Equal(time.Date(2026, 12, 28, 1, 0, 1, 0, time.UTC)) {
		t.Fatalf("start: %+v, %+v, %v", result, task, err)
	}
	asks, err := tasks.Get(t.Context(), "7")
	if err != nil || asks.Status != holon.TaskInputRequired || asks.TTLMs != nil {
		t.Fatalf("get of a task that asks: %+v, %v", asks, err)
	}
	if question, ok := asks.InputRequests["size"].(*mcp.ElicitParams); !ok || question.Message != "Which size?" {
		t.Errorf("what the task asks: %+v", asks.InputRequests)
	}
	if err := tasks.Update(t.Context(), "7", mcp.InputResponseMap{"size": &mcp.ElicitResult{Action: "accept", Content: map[string]any{"size": "L"}}}); err != nil {
		t.Errorf("update: %v", err)
	}
	if failed, err := tasks.Get(t.Context(), "7"); err != nil || failed.Status != holon.TaskFailed || failed.Error == nil || failed.Error.Message != "It broke." {
		t.Errorf("get of a failed task: %+v, %v", failed, err)
	}
	if err := tasks.Cancel(t.Context(), "7"); err != nil {
		t.Errorf("cancel: %v", err)
	}
	want := []string{
		`tools/call export {"arguments":{"store":"sf"},"name":"export"}`,
		`tasks/get 7 {"taskId":"7"}`,
		`tasks/update 7 {"inputResponses":{"size":{"action":"accept","content":{"size":"L"}}},"taskId":"7"}`,
		`tasks/get 7 {"taskId":"7"}`,
		`tasks/cancel 7 {"taskId":"7"}`,
	}
	if !slices.Equal(sent, want) {
		t.Errorf("sent %q, want %q", sent, want)
	}
}

func TestTaskAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		answers []any // each a status of the HTTP response, a task, or nil for a lost connection
		want    string
	}{
		"lost answers": {[]any{503, nil, object{"status": "working", "pollIntervalMs": 5},
			object{"status": "completed", "result": object{"content": []any{}, "structuredContent": object{"url": "/sf"}}}}, "/sf <nil>"},
		"refused":          {[]any{403}, "rejected by transport"},
		"protocol error":   {[]any{object{"status": "failed", "error": rpcError{Code: -32000, Message: "It broke."}}}, "It broke."},
		"no result":        {[]any{object{"status": "completed"}}, "nothing to go with it"},
		"cancelled":        {[]any{object{"status": "cancelled", "inputRequests": nil}}, "cancelled"},
		"question":         {[]any{object{"status": "input_required", "inputRequests": object{"connect": object{"method": "elicitation/create", "params": object{"mode": "url", "message": "Connect."}}}}}, "export asks"},
		"unknown question": {[]any{object{"status": "input_required", "inputRequests": object{"pay": object{"method": "payment/create"}}}}, `unsupported InputRequest method: "payment/create"`},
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
			out, err := holon.TaskOf(session, "export", "1", decodeCall[exported]("export")).Result(t.Context())
			if got := fmt.Sprint(out.URL, " ", err); !strings.HasSuffix(got, tc.want) || len(tc.answers) != 0 {
				t.Errorf("result: %s, with %d answers to come", got, len(tc.answers))
			}
		})
	}
}

// A job that outlasts a call, as a run of a workflow does: it can wait for a person, and its status returns the job so far.
type (
	runIn struct {
		Workflow string `json:"workflow"`
	}
	runRef struct {
		RunID string `json:"runId"`
	}
	run struct {
		RunID    string `json:"runId"`
		Status   string `json:"status"` // running, waiting, completed or cancelled
		Output   string `json:"output,omitempty"`
		Question string `json:"question,omitempty"` // where a person answers what a waiting run asks
	}
)

func TestTaskForEveryCaller(t *testing.T) {
	var (
		mu   sync.Mutex
		runs = map[string]run{}
	)
	set := func(id, status string, change func(*run)) {
		mu.Lock()
		defer mu.Unlock()
		r := runs[id]
		r.RunID, r.Status = id, status
		if change != nil {
			change(&r)
		}
		runs[id] = r
	}
	get := func(id string) (run, bool) {
		mu.Lock()
		defer mu.Unlock()
		r, ok := runs[id]
		return r, ok
	}
	asks := func(r *run) { r.Question = "https://engine.test/connect" }
	done := func(r *run) { r.Output = "42" }
	retry := func(_ context.Context, id string) error {
		set(id, "running", func(r *run) { r.Question = "" })
		return nil
	}

	app := holon.NewApp(holon.AppConfig{Name: "com.example/engine", Version: "1", Description: "Runs workflows"})
	app.Task.Write("run_workflow", "Run a workflow.",
		func(_ context.Context, in runIn) (string, error) {
			set(in.Workflow, "running", nil)
			return in.Workflow, nil
		},
		func(_ context.Context, id string) (*holon.TaskState[run], error) {
			r, ok := get(id)
			switch {
			case !ok:
				return nil, nil
			case r.Status == "completed":
				return &holon.TaskState[run]{Status: holon.TaskCompleted, Value: r}, nil
			case r.Status == "cancelled":
				return &holon.TaskState[run]{Status: holon.TaskCancelled}, nil
			case r.Status == "waiting":
				question := &mcp.ElicitParams{Mode: "url", Message: "Connect your account.", URL: r.Question, ElicitationID: id}
				return &holon.TaskState[run]{Status: holon.TaskInputRequired, Message: question.Message, Value: r, InputRequests: mcp.InputRequestMap{"connect": question}}, nil
			}
			return &holon.TaskState[run]{Status: holon.TaskWorking, Message: "Step 1 of 2", Value: r}, nil
		},
	).NonDestructive().Cancel(func(_ context.Context, id string) error { set(id, "cancelled", nil); return nil }).Update(func(ctx context.Context, id string, answers mcp.InputResponseMap) error {
		if answer, _ := answers["connect"].(*mcp.ElicitResult); answer == nil || answer.Action != "accept" {
			return &holon.ToolError{Message: "Connect the account first."}
		}
		return retry(ctx, id)
	})
	// What a client without MCP's tasks asks again with, over the same functions.
	app.Fn.Read("get_run", "Return a run.", func(_ context.Context, in runRef) (run, error) {
		r, ok := get(in.RunID)
		if !ok {
			return run{}, &holon.ToolError{Message: "No such run."}
		}
		return r, nil
	})
	app.Fn.Write("retry_step", "Go on with a run that waited.", holon.Void(func(ctx context.Context, in runRef) error { return retry(ctx, in.RunID) })).NonDestructive()
	app.Task.Read("audit", "Audit a workflow.",
		func(_ context.Context, in runIn) (string, error) { return in.Workflow, nil },
		func(context.Context, string) (*holon.TaskState[run], error) {
			return &holon.TaskState[run]{Status: holon.TaskInputRequired, InputRequests: mcp.InputRequestMap{"connect": &mcp.ElicitParams{Message: "Connect."}}}, nil
		},
	)

	// A client without MCP's tasks gets the run so far at once, and asks again through get_run.
	plain := connect(t, holontest.New(t, app, holontest.As("alice")))
	ask := func(tool string, in any) run {
		t.Helper()
		result, err := plain.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: in})
		if err != nil || result.IsError {
			t.Fatalf("%s: %+v, %v", tool, result, err)
		}
		got, _ := decode[run](result.StructuredContent)
		return got
	}
	if started := ask("run_workflow", runIn{"a"}); started != (run{RunID: "a", Status: "running"}) {
		t.Fatalf("start without tasks: %+v", started)
	}
	set("a", "waiting", asks)
	if waiting := ask("get_run", runRef{"a"}); waiting.Status != "waiting" || waiting.Question == "" {
		t.Errorf("a waiting run without tasks: %+v", waiting)
	}
	ask("retry_step", runRef{"a"})
	set("a", "completed", done)
	if ended := ask("get_run", runRef{"a"}); ended != (run{RunID: "a", Status: "completed", Output: "42"}) {
		t.Errorf("a completed run without tasks: %+v", ended)
	}

	// A client with MCP's tasks gets a task, which says what it waits for and takes the answer.
	session := caller(t, app, func(http.ResponseWriter, *http.Request, message) bool { return false })
	tasks := holontest.New(t, app, holontest.As("alice")).Tasks()
	_, task, err := tasks.Start(t.Context(), &mcp.CallToolParams{Name: "run_workflow", Arguments: runIn{"b"}})
	if err != nil || task == nil || task.Status != holon.TaskWorking {
		t.Fatalf("start with tasks: %+v, %v", task, err)
	}
	set("b", "waiting", asks)
	waiting, err := tasks.Get(t.Context(), task.TaskID)
	if question, _ := waiting.InputRequests["connect"].(*mcp.ElicitParams); err != nil || waiting.Status != holon.TaskInputRequired ||
		waiting.StatusMessage != "Connect your account." || waiting.Result != nil || question == nil || question.URL != "https://engine.test/connect" {
		t.Fatalf("a waiting run with tasks: %+v, %v", waiting, err)
	}
	typed := holon.TaskOf(session, "run_workflow", task.TaskID, decodeCall[run]("run_workflow"))
	if state, err := typed.Status(t.Context()); err != nil || state.Status != holon.TaskInputRequired || state.InputRequests["connect"] == nil {
		t.Errorf("a waiting run through a typed handle: %+v, %v", state, err)
	}
	if err := tasks.Update(t.Context(), task.TaskID, mcp.InputResponseMap{"earlier": &mcp.ElicitResult{Action: "decline"}}); err != nil {
		t.Errorf("an answer to a question that is not open: %v", err)
	}
	if err := tasks.Update(t.Context(), task.TaskID, mcp.InputResponseMap{"connect": &mcp.ElicitResult{Action: "decline"}}); err == nil || !strings.Contains(err.Error(), "Connect the account first.") {
		t.Errorf("an answer that the app refuses: %v", err)
	}
	if err := tasks.Update(t.Context(), task.TaskID, mcp.InputResponseMap{"connect": &mcp.ElicitResult{Action: "accept"}}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if again, err := tasks.Get(t.Context(), task.TaskID); err != nil || again.Status != holon.TaskWorking || again.StatusMessage != "Step 1 of 2" || again.Result != nil {
		t.Errorf("a run after its answer: %+v, %v", again, err)
	}

	// A task without an Update function takes no answers.
	_, audit, err := tasks.Start(t.Context(), &mcp.CallToolParams{Name: "audit", Arguments: runIn{"b"}})
	if err != nil || audit == nil {
		t.Fatalf("start of audit: %+v, %v", audit, err)
	}
	if err := tasks.Update(t.Context(), audit.TaskID, mcp.InputResponseMap{"connect": &mcp.ElicitResult{Action: "accept"}}); err == nil || !strings.Contains(err.Error(), "audit takes no answers.") {
		t.Errorf("an answer to a task without Update: %v", err)
	}

	// A task that waits can be cancelled.
	set("b", "waiting", asks)
	if err := tasks.Cancel(t.Context(), task.TaskID); err != nil {
		t.Errorf("cancel of a waiting run: %v", err)
	}
	if stopped, err := tasks.Get(t.Context(), task.TaskID); err != nil || stopped.Status != holon.TaskCancelled {
		t.Errorf("a cancelled run: %+v, %v", stopped, err)
	}

	// A plain call, as a generated client makes it, waits for the task's end.
	go func() {
		for {
			if _, started := get("c"); started {
				set("c", "completed", done)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if got, err := call[runIn, run]("run_workflow")(t.Context(), session, runIn{"c"}); err != nil || got != (run{RunID: "c", Status: "completed", Output: "42"}) {
		t.Errorf("plain call: %+v, %v", got, err)
	}
}
