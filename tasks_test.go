package holon_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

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

type (
	exportRef struct {
		ExportID holon.TaskID `json:"export_id"`
	}
	exporting struct {
		ExportID holon.TaskID    `json:"export_id"`
		Store    string          `json:"store"`
		State    holon.TaskState `json:"state"`
		Drive    *string         `json:"drive"`
	}
	drive struct {
		Drive *string `json:"drive" maxLength:"5"`
	}
	place struct {
		Drive *drive `json:"drive"`
	}
)

// reports is an app that keeps its jobs in memory, and ends one when a test says so.
type reports struct {
	*holon.App
	export *holon.WriteFn[shopIn, exporting]
	wipe   *holon.WriteFn[shopIn, exporting]
	audit  *holon.ReadFn[shopIn, exporting]
	get    *holon.ReadFn[exportRef, *exporting]
	jobs   sync.Map
}

func (r *reports) find(id holon.TaskID) (*exporting, error) {
	kept, _ := r.jobs.Load(id)
	job, _ := kept.(exporting)
	switch job.Store {
	case "":
		return nil, nil
	case "secret":
		return nil, &holon.ToolError{Message: "You can't see this store."}
	case "broken":
		panic("no database")
	}
	return &job, nil
}

// set changes the state of the jobs of a store, and returns one.
func (r *reports) set(store string, state holon.TaskState) (changed exporting) {
	r.jobs.Range(func(id, kept any) bool {
		if job := kept.(exporting); job.Store == store {
			job.State = state
			r.jobs.Store(id, job)
			changed = job
		}
		return true
	})
	return changed
}

func newReports() *reports {
	r := &reports{App: holon.NewApp(holon.AppConfig{Name: "com.example/shop", Version: "1", Description: "Exports orders"})}
	start := func(ctx context.Context, in shopIn) (exporting, error) {
		id, err := holon.NewTaskID(ctx)
		job := exporting{ExportID: id, Store: in.Store, State: holon.TaskState{Status: holon.TaskWorking, Message: "Half done"}}
		switch in.Store {
		case "closed":
			return job, &holon.ToolError{Message: "The store is closed."}
		case "quick":
			job.State = holon.TaskState{Status: holon.TaskCompleted}
		case "unsaved":
			return job, nil
		}
		if err == nil {
			r.jobs.Store(id, job)
		}
		return job, err
	}
	cancel := func(_ context.Context, job exporting) error {
		job.State = holon.TaskState{Status: holon.TaskCancelled, Message: "must not leak"}
		r.jobs.Store(job.ExportID, job)
		return nil
	}
	get := func(_ context.Context, in exportRef) (*exporting, error) { return r.find(in.ExportID) }
	r.get = r.Fn.Read("get_export", "Look at an export.", get)
	r.export = r.Fn.Write("export", "Export a store's orders.", start)
	r.Task(r.export, r.get).
		Update("pick_drive", "Pick the drive of an export.", func(_ context.Context, job exporting, in drive) error {
			job.Drive, job.State = in.Drive, holon.TaskState{Status: holon.TaskCompleted}
			r.jobs.Store(job.ExportID, job)
			return nil
		}).
		Cancel("stop_export", "Stop an export.", cancel).
		Result("find_export", "Get the address of an export that is ready.", func(_ context.Context, job exporting) (exported, error) {
			if job.Drive != nil && *job.Drive == "gone" {
				return exported{}, &holon.ToolError{Message: "The drive is gone."}
			}
			return exported{"/" + job.Store}, nil
		})
	r.export.NonDestructive()
	r.wipe = r.Fn.Write("wipe", "Delete a store's orders.", start).Confirm(func(_ context.Context, in shopIn) (holon.Question, error) {
		return holon.Ask("Delete " + in.Store + "?"), nil
	})
	r.Task(r.wipe, r.Fn.Read("get_wipe", "Look at a deletion.", get)).
		Update("approve_wipe", "Approve a deletion.", func(_ context.Context, job exporting, in struct{ Yes bool }) error {
			job.State = holon.TaskState{Status: holon.TaskFailed, Message: fmt.Sprint("approved: ", in.Yes)}
			r.jobs.Store(job.ExportID, job)
			return nil
		})
	r.audit = r.Fn.Read("audit", "Audit a store's orders.", start)
	r.Task(r.audit, r.Fn.Read("get_audit", "Look at an audit.", get)).
		Update("pick_place", "Pick the place of an audit.", func(_ context.Context, job exporting, in place) error {
			job.Drive, job.State = in.Drive.Drive, holon.TaskState{Status: holon.TaskCompleted}
			r.jobs.Store(job.ExportID, job)
			return nil
		}).
		Cancel("stop_audit", "Stop an audit.", cancel)
	r.Fn.Read("hello", "Say hello.", func(context.Context, shopIn) (exported, error) { return exported{"/hello"}, nil })
	return r
}

func TestTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newReports()
		alice := holontest.New(t, app.App, holontest.As("alice"))
		working, completed := holon.TaskState{Status: holon.TaskWorking}, holon.TaskState{Status: holon.TaskCompleted}

		begun, err := holontest.Start(t.Context(), alice, app.export, shopIn{"sf"})
		if err != nil {
			t.Fatal(err)
		}
		sf := app.set("sf", holon.TaskState{Status: holon.TaskWorking, Message: "Reading"})
		if begun.ID() != "export:"+string(sf.ExportID) {
			t.Errorf("task ID %q of job %q", begun.ID(), sf.ExportID)
		}
		task := holontest.Task[exported](alice, begun.ID())
		st, err := task.Status(t.Context())
		if err != nil || st.Status != holon.TaskWorking || st.Message != "Reading" {
			t.Errorf("status of working task: %+v, %v", st, err)
		}
		waiting, giveUp := context.WithTimeout(t.Context(), 5*time.Second)
		defer giveUp()
		if _, err := task.Result(waiting); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("wait that gave up: %v", err)
		}
		time.AfterFunc(5*time.Second, func() { app.set("sf", completed) })
		if out, err := task.Result(t.Context()); err != nil || out.URL != "/sf" {
			t.Errorf("result: %v, %v", out, err)
		}
		if st, err := task.Status(t.Context()); err != nil || st.Status != holon.TaskCompleted || st.Value.URL != "/sf" || st.Message != "" {
			t.Errorf("status of completed task: %+v, %v", st, err)
		}

		// A task without a Result comes to its job.
		time.AfterFunc(time.Second, func() { app.set("la", completed) })
		if job, err := holontest.Call(t.Context(), alice, app.audit, shopIn{"la"}); err != nil || job.Store != "la" || job.State != completed {
			t.Errorf("holontest.Call on task: %+v, %v", job, err)
		}

		app.set("sf", holon.TaskState{Status: holon.TaskFailed, Message: "The disk is full."})
		late := task.Cancel(t.Context())
		if st, err := task.Status(t.Context()); late != nil || err != nil || st.Status != holon.TaskFailed || st.Message != "The disk is full." {
			t.Errorf("status of failed task: cancel=%v st=%+v err=%v", late, st, err)
		}
		if _, err := task.Result(t.Context()); fmt.Sprintf("%T %v", err, err) != "*holon.ToolError The disk is full." {
			t.Errorf("result of failed task: %T %v", err, err)
		}
		sf.Drive, sf.State = new("gone"), completed
		app.jobs.Store(sf.ExportID, sf)
		if st, err := task.Status(t.Context()); err != nil || st.Status != holon.TaskFailed || st.Message != "The drive is gone." {
			t.Errorf("status of a task whose result is refused: %+v, %v", st, err)
		}

		app.set("sf", working)
		cancelled := task.Cancel(t.Context())
		if st, err := task.Status(t.Context()); cancelled != nil || err != nil || st.Status != holon.TaskCancelled || st.Message != "" {
			t.Errorf("cancelled status (must not leak statusMessage): cancel=%v st=%+v err=%v", cancelled, st, err)
		}
		if _, err := task.Result(t.Context()); !errors.Is(err, holon.ErrTaskCancelled) {
			t.Errorf("result of cancelled task: %v", err)
		}

		if _, err := holontest.Start(t.Context(), alice, app.export, shopIn{"unsaved"}); err == nil || !strings.Contains(err.Error(), "export failed. The app's logs have the cause") {
			t.Errorf("start of a job that get does not find: %v", err)
		}
		for _, id := range []string{begun.ID() + "x", "hello:" + string(sf.ExportID), "get_export:" + string(sf.ExportID), "sf alice"} {
			_, err := holontest.Task[exported](alice, id).Status(t.Context())
			if answer, ok := errors.AsType[*jsonrpc.Error](err); !ok || fmt.Sprint(answer.Code, " ", answer.Message) != "-32602 Task not found" {
				t.Errorf("status of %s: %v", id, err)
			}
		}
		for change, want := range map[*exporting]string{
			{Store: "secret"}: "-32602 You can't see this store.",
			{Store: "broken"}: "-32603 export's task failed.",
			{Store: "sf", State: holon.TaskState{Status: "done"}}:                                                            "-32603 export's task failed.",
			{Store: "sf", State: holon.TaskState{Status: holon.TaskWorking, Question: "Which drive?"}}:                       "-32603 export's task failed.",
			{Store: "sf", State: holon.TaskState{Status: holon.TaskInputRequired, Question: "Which drive?"}}:                 "-32603 export's task failed.",
			{Store: "sf", State: holon.TaskState{Status: holon.TaskInputRequired, Question: "?", QuestionID: "1", URL: "/"}}: "-32603 export's task failed.",
			{}: "-32602 Task not found",
		} {
			app.jobs.Store(sf.ExportID, *change)
			_, err := task.Status(t.Context())
			if answer, ok := errors.AsType[*jsonrpc.Error](err); !ok || !strings.HasPrefix(fmt.Sprint(answer.Code, " ", answer.Message), want) {
				t.Errorf("status of %+v: %v, want %q", change, err, want)
			}
		}
	})
}

func TestTaskBelongsToItsCaller(t *testing.T) {
	app := newReports()
	alice := holontest.New(t, app.App, holontest.As("alice"))
	if _, err := holontest.Start(t.Context(), alice.With(holontest.As("")), app.export, shopIn{"sf"}); err == nil || err.Error() != "Sign in first." {
		t.Errorf("start by nobody: %v", err)
	}
	task, err := holontest.Start(t.Context(), alice, app.export, shopIn{"sf"})
	if err != nil {
		t.Fatal(err)
	}
	id := app.set("sf", holon.TaskState{Status: holon.TaskWorking}).ExportID
	for _, who := range []string{"bob", ""} {
		other := alice.With(holontest.As(who))
		theirs := holontest.Task[exported](other, task.ID())
		_, err := theirs.Status(t.Context())
		if cancelled := theirs.Cancel(t.Context()); !strings.Contains(fmt.Sprint(err, cancelled), "Task not found") || err == nil || cancelled == nil {
			t.Errorf("%q sees or cancels alice's task: %v, %v", who, err, cancelled)
		}
		for _, tool := range []string{"get_export", "stop_export", "find_export"} {
			if got, err := connect(t, other).CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: exportRef{id}}); err != nil || !got.IsError {
				t.Errorf("%q calls %s for alice's job: %+v, %v", who, tool, got, err)
			}
		}
	}
	if job, err := holontest.Call(t.Context(), alice, app.get, exportRef{id}); err != nil || job.State.Status != holon.TaskWorking {
		t.Errorf("alice's job: %+v, %v", job, err)
	}
}

func TestTaskThatNobodyCalled(t *testing.T) {
	app := newReports()
	started, own := time.Now().Add(-time.Hour), uuid.New()
	nightly := app.Fn.Read("nightly", "Look at last night's export.", func(ctx context.Context, _ struct{}) (exporting, error) {
		id, err := holon.TaskIDOf(ctx, started, own)
		return exporting{ExportID: id, State: holon.TaskState{Status: holon.TaskCompleted}}, err
	})
	get := app.Fn.Read("get_nightly", "Look at a nightly export.", func(_ context.Context, in exportRef) (*exporting, error) {
		if in.ExportID.UUID() != own {
			return nil, nil
		}
		return &exporting{ExportID: in.ExportID, State: holon.TaskState{Status: holon.TaskCompleted}}, nil
	})
	app.Task(nightly, get)
	alice := holontest.New(t, app.App, holontest.As("alice"))
	first, err := holontest.Call(t.Context(), alice, nightly, struct{}{})
	again, _ := holontest.Call(t.Context(), alice, nightly, struct{}{})
	if err != nil || first.ExportID == "" || again.ExportID != first.ExportID {
		t.Fatalf("alice gets the IDs %q and %q, %v", first.ExportID, again.ExportID, err)
	}
	if found, err := holontest.Call(t.Context(), alice, get, exportRef{first.ExportID}); err != nil || found.ExportID != first.ExportID {
		t.Errorf("alice finds %+v, %v", found, err)
	}
	if _, err := holontest.Call(t.Context(), alice.With(holontest.As("bob")), get, exportRef{first.ExportID}); err == nil {
		t.Error("bob finds it by alice's ID")
	}
}

func TestTaskThatAsksFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newReports()
		client := holontest.New(t, app.App, holontest.As("alice"))
		for expected, tool := range map[string]holon.Callable[shopIn, exporting]{"": app.wipe, "Delete la?": app.wipe, "Export sf?": app.export} {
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
			t.Errorf("cancel of a task that has none, and status: cancel=%v st=%+v err=%v", cancelled, st, polled)
		}
		app.set("sf", holon.NewTaskQuestion(t.Context(), "Sure?"))
		asks, _ := wipe.Status(t.Context())
		for key := range asks.InputRequests {
			err = client.Tasks().Update(t.Context(), wipe.ID(), mcp.InputResponseMap{key: &mcp.ElicitResult{Action: "decline"}})
		}
		if st, polled := wipe.Status(t.Context()); err != nil || polled != nil || st.Message != "approved: false" {
			t.Errorf("a no: %v, %+v, %v", err, st, polled)
		}
		time.AfterFunc(time.Second, func() { app.set("ny", holon.TaskState{Status: holon.TaskCompleted}) })
		if job, err := holontest.CallConfirmed(t.Context(), client, app.wipe, shopIn{"ny"}, "Delete ny?"); err != nil || job.Store != "ny" {
			t.Errorf("CallConfirmed on task: %+v, %v", job, err)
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
			app.set("sf", holon.TaskState{Status: holon.TaskCompleted})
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
	if greeting, err := holon.StartTask(t.Context(), session, "hello", shopIn{"sf"}, hello); err != nil {
		t.Errorf("start of a function that is no task: %v", err)
	} else if out, err := greeting.Result(t.Context()); err != nil || out.URL != "/hello" {
		t.Errorf("result of a function that is no task: %v, %v", out, err)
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

	// A function's effect bounds the tasks it may start, answer and cancel, by the tool that a task's ID or else its handle names.
	auditStarted, err := holon.StartTask(t.Context(), session, "audit", shopIn{"sf"}, decodeCall[exported]("audit"))
	if err != nil {
		t.Fatal(err)
	}
	exportStarted, err := holon.StartTask(t.Context(), session, "export", shopIn{"sf2"}, decodeCall[exported]("export"))
	if err != nil {
		t.Fatal(err)
	}
	web := orders("")
	var attempt func(context.Context) error
	try := func(ctx context.Context, _ struct{}) (struct{}, error) {
		if err := attempt(ctx); err != nil {
			return struct{}{}, &holon.ToolError{Message: err.Error()}
		}
		return struct{}{}, nil
	}
	reads := web.Fn.Read("reads", "Try task calls from a read.", try)
	adds := web.Fn.Write("adds", "Try task calls from a non-destructive write.", try).NonDestructive()
	webClient := holontest.New(t, web)
	cancel := func(tool, id string) func(context.Context) error {
		return holon.TaskOf(session, tool, id, decodeCall[exported](tool)).Cancel
	}
	const readCallsExport = "reads is declared read and called shop.export"
	for name, tc := range map[string]struct {
		from    holon.Callable[struct{}, struct{}]
		attempt func(context.Context) error
		refusal string
	}{
		"start": {reads, func(ctx context.Context) error {
			_, err := holon.StartTask(ctx, session, "export", shopIn{"la"}, decodeCall[exported]("export"))
			return err
		}, readCallsExport},
		"update":                           {reads, func(ctx context.Context) error { return tasks.Update(ctx, exportStarted.ID(), nil) }, readCallsExport},
		"cancel by the ID over the handle": {reads, cancel("audit", exportStarted.ID()), readCallsExport},
		"cancel by the handle":             {reads, cancel("export", "raw-id"), readCallsExport},
		"cancel a read":                    {reads, cancel("audit", auditStarted.ID()), ""},
		"cancel a non-destructive write":   {adds, cancel("export", exportStarted.ID()), ""},
		"cancel a destructive write":       {adds, cancel("wipe", "wipe:1:x"), "adds is declared non-destructive and called shop.wipe"},
	} {
		attempt = tc.attempt
		if _, err := holontest.Call(t.Context(), webClient, tc.from, struct{}{}); (err == nil) != (tc.refusal == "") || err != nil && !strings.Contains(err.Error(), tc.refusal) {
			t.Errorf("%s: %v, want %q", name, err, tc.refusal)
		}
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

func TestTaskWithoutTasksCapability(t *testing.T) {
	app := newReports()
	// No form can be shown either, so the agent asks the person.
	session := connect(t, holontest.New(t, app.App, holontest.As("alice")))
	call := func(tool string, arguments object) (string, object) {
		t.Helper()
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Meta: undeclared, Name: tool, Arguments: arguments})
		if err != nil {
			t.Fatal(tool, err)
		}
		var said []string
		for _, each := range res.Content {
			said = append(said, each.(*mcp.TextContent).Text)
		}
		out, _ := res.StructuredContent.(object)
		return strings.Join(said, "\n"), out
	}
	expect := func(tool string, arguments object, want string) {
		t.Helper()
		if said, _ := call(tool, arguments); !strings.Contains(said, want) {
			t.Errorf("%s %v said %q, want %q", tool, arguments, said, want)
		}
	}

	const goesOn = "It is still working, so don't start it again. Look at it later with get_export."
	said, started := call("export", object{"store": "sf"})
	if !strings.HasSuffix(said, goesOn) {
		t.Errorf("export said %q", said)
	}
	job := object{"export_id": started["export_id"]}
	expect("find_export", job, goesOn)
	kept, _ := app.jobs.Load(holon.TaskID(started["export_id"].(string)))
	waiting := kept.(exporting)
	waiting.State = holon.NewTaskQuestion(t.Context(), "Which drive?")
	app.jobs.Store(waiting.ExportID, waiting)

	const waits = "It waits for a person's answer: Which drive? Ask them, then call pick_drive."
	expect("get_export", job, waits)
	expect("find_export", job, waits)
	asked := func(change object) object {
		sent := object{"export_id": waiting.ExportID, "question_id": waiting.State.QuestionID, "question": "Which drive?", "drive": "C"}
		maps.Copy(sent, change)
		return sent
	}
	expect("pick_drive", asked(object{"question_id": "other"}), "It asks another question now. Look at it with get_export.")
	expect("pick_drive", asked(object{"question": "Which car?"}), "It asks another question now.")
	expect("pick_drive", asked(object{"drive": "too long"}), "Input validation error")
	expect("pick_drive", asked(nil), "Taken. Look at how it goes on with get_export.")
	expect("pick_drive", asked(object{"drive": nil}), "It waits for no answer.")
	expect("get_export", job, "It is done. Get what it made with find_export.")
	expect("find_export", job, `{"url":"/sf"}`)
	expect("stop_export", job, "It has already ended.")
	waiting.State = holon.TaskState{Status: holon.TaskWorking}
	app.jobs.Store(waiting.ExportID, waiting)
	expect("stop_export", job, "Taken.")
	expect("find_export", job, "It was cancelled.")
	app.jobs.Clear()
	expect("get_export", job, "You have no such export_id.")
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

func TestTaskThatWaitsForAPerson(t *testing.T) {
	app := newReports()
	alice := holontest.New(t, app.App, holontest.As("alice"))
	tasks := alice.Tasks()
	begun, err := holontest.Start(t.Context(), alice, app.export, shopIn{"sf"})
	if err != nil {
		t.Fatal(err)
	}
	task := holontest.Task[exported](alice, begun.ID())
	ask := func(question holon.TaskState) string {
		t.Helper()
		app.set("sf", question)
		st, err := task.Status(t.Context())
		if err != nil || st.Status != holon.TaskInputRequired || st.Message != question.Question || len(st.InputRequests) != 1 {
			t.Fatalf("status of a task that asks: %+v, %v", st, err)
		}
		for key := range st.InputRequests {
			return key
		}
		return ""
	}
	question := holon.NewTaskQuestion(t.Context(), "Which drive?")
	reworded := question
	reworded.Question = "Which car?"
	old, key := ask(reworded), ask(question)
	st, _ := task.Status(t.Context())
	want := object{"type": "object", "properties": object{"drive": object{"type": "string", "maxLength": 5.0}}, "required": []any{"drive"}}
	if form, ok := st.InputRequests[key].(*mcp.ElicitParams); !ok || form.Mode != "form" || !reflect.DeepEqual(form.RequestedSchema, want) {
		t.Errorf("form: %+v, want %v", st.InputRequests[key], want)
	}
	page := question
	page.URL = "https://shop.test/connect"
	for _, tc := range []struct {
		name       string
		state      holon.TaskState
		key        string
		said       mcp.ElicitResult
		want       holon.TaskStatus
		drive, err string
	}{
		{"an answer to an earlier question", question, old, mcp.ElicitResult{Action: "accept", Content: object{"drive": "A"}}, holon.TaskInputRequired, "", ""},
		{"a question that was dismissed", question, key, mcp.ElicitResult{Action: "cancel"}, holon.TaskInputRequired, "", ""},
		{"an answer without its value", question, key, mcp.ElicitResult{Action: "accept"}, holon.TaskInputRequired, "", "Input validation error"},
		{"an answer that is too long", question, key, mcp.ElicitResult{Action: "accept", Content: object{"drive": "too long"}}, holon.TaskInputRequired, "", "Input validation error"},
		{"an answer", question, key, mcp.ElicitResult{Action: "accept", Content: object{"drive": "C"}}, holon.TaskCompleted, "C", ""},
		{"a late answer", holon.TaskState{Status: holon.TaskCompleted}, key, mcp.ElicitResult{Action: "accept", Content: object{"drive": "D"}}, holon.TaskCompleted, "", ""},
		{"a no", question, key, mcp.ElicitResult{Action: "decline"}, holon.TaskCompleted, "", ""},
		{"a page that was opened", page, ask(page), mcp.ElicitResult{Action: "accept"}, holon.TaskInputRequired, "", ""},
		{"a page that was refused", page, ask(page), mcp.ElicitResult{Action: "decline"}, holon.TaskCancelled, "", ""},
	} {
		job := app.set("sf", tc.state)
		job.Drive = nil
		app.jobs.Store(job.ExportID, job)
		err := tasks.Update(t.Context(), task.ID(), mcp.InputResponseMap{tc.key: &tc.said})
		now, _ := app.find(job.ExportID)
		if got := cmp.Or(now.Drive, new("")); now.State.Status != tc.want || *got != tc.drive || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %+v with drive %q, %v", tc.name, now.State, *got, err)
		}
	}

	app.set("sf", question)
	if _, err := task.Result(t.Context()); err == nil || !strings.Contains(err.Error(), "Which drive?") {
		t.Errorf("result of a task that asks: %v", err)
	}
	for action, want := range map[string]string{"cancel": "export asks", "accept": "<nil>"} {
		asks := 0
		session := caller(t, app.App, func(_ http.ResponseWriter, _ *http.Request, sent message) bool {
			if sent.Method == "tasks/get" && asks == 0 {
				app.set(action, question)
			}
			return false
		}, holon.WithElicitation(func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			asks++
			return &mcp.ElicitResult{Action: action, Content: object{"drive": "C"}}, nil
		}))
		out, err := call[shopIn, exported]("export")(t.Context(), session, shopIn{action})
		if fmt.Sprint(err) != want || asks != 1 || err == nil && out.URL != "/accept" {
			t.Errorf("plain call with a person who says %s: %v, %v after %d questions", action, out, err, asks)
		}
	}
}

// Where the client can show a form, the person fills in what the agent can't.
func TestPersonAnswersThePlainFunction(t *testing.T) {
	app := newReports()
	alice := holontest.New(t, app.App, holontest.As("alice"))
	for tool, start := range map[string]holon.Callable[shopIn, exporting]{"pick_drive": app.export, "pick_place": app.audit} {
		if _, err := holontest.Start(t.Context(), alice, start, shopIn{tool}); err != nil {
			t.Fatal(err)
		}
		question := holon.NewTaskQuestion(t.Context(), "Which drive?")
		job := app.set(tool, question)
		session := connect(t, alice)
		listed, err := session.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, each := range listed.Tools {
			if asks, _ := each.InputSchema.(object)["properties"].(object); each.Name == tool && (len(asks) != 1 || asks["export_id"] == nil) {
				t.Errorf("%s takes %v", tool, asks)
			}
		}
		params := &mcp.CallToolParams{Name: tool, Arguments: object{"export_id": job.ExportID, "drive": "agent"}}
		var key string
		answer := func(said *mcp.ElicitResult) *mcp.CallToolResult {
			t.Helper()
			if said != nil {
				params.InputResponses = mcp.InputResponseMap{key: said}
			}
			got, err := session.CallTool(t.Context(), params)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		for id, asks := range answer(nil).InputRequests {
			if asked, _ := asks.(*mcp.ElicitParams); asked != nil && asked.Message == "Which drive?" {
				key = id
			}
		}
		if got := answer(&mcp.ElicitResult{Action: "cancel"}); text(got) != "Nobody answered, so it still waits." {
			t.Errorf(tool+": a form that was dismissed: %+v", got)
		}
		if now, _ := app.find(job.ExportID); now.State != question {
			t.Errorf(tool+": the job before the answer: %+v", now)
		}
		if got := answer(&mcp.ElicitResult{Action: "accept", Content: object{"drive": "C"}}); got.IsError {
			t.Errorf(tool+": a form that was filled in: %+v", got)
		}
		if now, _ := app.find(job.ExportID); now.State.Status != holon.TaskCompleted || *now.Drive != "C" {
			t.Errorf(tool+": the job after the answer: %+v", now)
		}
	}
}
