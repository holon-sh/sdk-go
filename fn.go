package holon

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/holon-sh/sdk-go/internal/file"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const fnMetaKey = "sh.holon/fn"

type effect int

const (
	effectRead effect = iota
	effectWrite
	effectDestructive
)

func (e effect) String() string { return [...]string{"read", "write", "destructive"}[e] }

type runningKey struct{}

type running struct {
	name   string
	effect effect
}

func runningIn(ctx context.Context) running {
	if function, ok := ctx.Value(runningKey{}).(running); ok {
		return function
	}
	return running{effect: effectDestructive}
}

// Void adapts a function that returns only an error to return struct{}, so it can be declared with [Fn.Write] or
// [Fn.Read] as a void tool.
func Void[In any](fn func(context.Context, In) error) func(context.Context, In) (struct{}, error) {
	if fn == nil {
		return nil
	}
	return func(ctx context.Context, in In) (struct{}, error) {
		return struct{}{}, fn(ctx, in)
	}
}

// Callable is a function or task declared on an [App], which package holontest can call.
type Callable[In, Out any] interface {
	Name() string
	callable(In, Out)
}

// Fn declares the functions an app offers: Read one that changes nothing and Write one that changes something. Callers
// see which as MCP's readOnlyHint and destructiveHint: a write may destroy something unless it is marked
// [WriteFn.NonDestructive].
//
// A function cannot call another app's tool that does more than it declares, and a confirmation callback can call only
// what a Read function can. Any declaration error is accumulated on the [App] (see [App.Err]).
type Fn struct{ app *App }

// Read declares a function that changes nothing. name is what callers call it by, and description tells them, and the
// models that choose between functions, what it does.
func (f Fn) Read[In, Out any](name, description string, fn func(context.Context, In) (Out, error)) *ReadFn[In, Out] {
	return &ReadFn[In, Out]{decl[In, Out]{offer[In, Out](f.app, name, description, effectRead, fn, nil)}}
}

// Write declares a function that changes something. name is what callers call it by, and description tells them, and the
// models that choose between functions, what it does.
func (f Fn) Write[In, Out any](name, description string, fn func(context.Context, In) (Out, error)) *WriteFn[In, Out] {
	return &WriteFn[In, Out]{decl[In, Out]{offer[In, Out](f.app, name, description, effectDestructive, fn, nil)}}
}

// Tasks declares the long-running tasks an app offers: Read one that changes nothing and Write one that changes
// something. The app does the work and keeps its state itself, and callers see it as an MCP [task].
//
// [task]: https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks
type Tasks struct{ app *App }

// Read declares a task that changes nothing. start begins the work and returns a random ID that it has stored, and status
// returns the state of the task with that ID, or nil if the caller has no such task. Callers who can start a task may
// ask about any ID, so status must check whose it is.
func (t Tasks) Read[In, Out any](
	name, description string,
	start func(context.Context, In) (string, error),
	status func(context.Context, string) (*TaskState[Out], error),
) *ReadTask[In, Out] {
	return &ReadTask[In, Out]{decl[In, Out]{offerTask(t.app, name, description, effectRead, start, status)}}
}

// Write declares a task that changes something. start begins the work and returns a random ID that it has stored, and
// status returns the state of the task with that ID, or nil if the caller has no such task. Callers who can start a task
// may ask about any ID, so status must check whose it is.
func (t Tasks) Write[In, Out any](
	name, description string,
	start func(context.Context, In) (string, error),
	status func(context.Context, string) (*TaskState[Out], error),
) *WriteTask[In, Out] {
	return &WriteTask[In, Out]{decl[In, Out]{offerTask(t.app, name, description, effectDestructive, start, status)}}
}

type decl[In, Out any] struct{ fn *offered }

// Name returns the function or task's MCP tool name.
func (d *decl[In, Out]) Name() string   { return d.fn.name }
func (*decl[In, Out]) callable(In, Out) {}

func (d *decl[In, Out]) setConfirm(fn func(context.Context, In) (Question, error)) {
	if fn == nil {
		d.fn.app.record(fmt.Errorf("holon: %s Confirm was given a nil function", d.fn.name))
		return
	}
	d.fn.mutate(func() {
		d.fn.confirm = func(ctx context.Context, in any) (Question, error) { return fn(ctx, in.(In)) }
	})
}

// ReadFn is a declared read function.
type ReadFn[In, Out any] struct{ decl[In, Out] }

// Page shows the app's page with the function's result in hosts that have MCP Apps. The app needs an [AppConfig.Page] or an
// [AppConfig.PageDir].
func (r *ReadFn[In, Out]) Page() *ReadFn[In, Out] { r.fn.setPage(nil); return r }

// PageVisibility is Page and says who may call the function: "model", the page ("app"), or both, as with Page.
func (r *ReadFn[In, Out]) PageVisibility(visibility ...string) *ReadFn[In, Out] {
	r.fn.setPage(slices.Clone(visibility))
	return r
}

// WriteFn is a declared write function.
type WriteFn[In, Out any] struct{ decl[In, Out] }

// NonDestructive says that the function only adds something, such as an order. Clients often ask the person before each
// call of one that is not marked.
func (w *WriteFn[In, Out]) NonDestructive() *WriteFn[In, Out] {
	w.fn.mutate(func() { w.fn.effect = effectWrite })
	return w
}

// Idempotent says that calling the function again with the same input changes nothing more, so a client may retry it.
func (w *WriteFn[In, Out]) Idempotent() *WriteFn[In, Out] {
	w.fn.mutate(func() { w.fn.idempotent = true })
	return w
}

// Confirm asks the caller the question that fn returns, made by [Ask], before the function runs. fn gets the function's
// input, and a [ToolError] from it refuses the call. A client that cannot ask gets an error, and the function does not run.
func (w *WriteFn[In, Out]) Confirm(fn func(context.Context, In) (Question, error)) *WriteFn[In, Out] {
	w.setConfirm(fn)
	return w
}

// Page shows the app's page with the function's result in hosts that have MCP Apps. The app needs an [AppConfig.Page] or an
// [AppConfig.PageDir].
func (w *WriteFn[In, Out]) Page() *WriteFn[In, Out] { w.fn.setPage(nil); return w }

// PageVisibility is Page and says who may call the function: "model", the page ("app"), or both, as with Page.
func (w *WriteFn[In, Out]) PageVisibility(visibility ...string) *WriteFn[In, Out] {
	w.fn.setPage(slices.Clone(visibility))
	return w
}

// ReadTask is a declared read-only task.
type ReadTask[In, Out any] struct{ decl[In, Out] }

// Cancel takes the function that stops the work when a caller cancels the task, given the task's ID. It runs only for
// a task that status says is not at its end. Without it the work goes on.
func (r *ReadTask[In, Out]) Cancel(fn func(context.Context, string) error) *ReadTask[In, Out] {
	r.fn.setCancel(fn)
	return r
}

// Update takes the function that gets the answers to what a task with [TaskInputRequired] asked, given the task's ID.
// It runs only for a task that status says waits for them.
func (r *ReadTask[In, Out]) Update(fn func(context.Context, string, mcp.InputResponseMap) error) *ReadTask[In, Out] {
	r.fn.setUpdate(fn)
	return r
}

// Page shows the app's page with the task's result in hosts that have MCP Apps. The app needs an [AppConfig.Page] or an
// [AppConfig.PageDir].
func (r *ReadTask[In, Out]) Page() *ReadTask[In, Out] { r.fn.setPage(nil); return r }

// PageVisibility is Page and says who may call the task: "model", the page ("app"), or both, as with Page.
func (r *ReadTask[In, Out]) PageVisibility(visibility ...string) *ReadTask[In, Out] {
	r.fn.setPage(slices.Clone(visibility))
	return r
}

// WriteTask is a declared mutating task.
type WriteTask[In, Out any] struct{ decl[In, Out] }

// NonDestructive says that the task only adds something, such as an export. Clients often ask the person before each call
// of one that is not marked.
func (w *WriteTask[In, Out]) NonDestructive() *WriteTask[In, Out] {
	w.fn.mutate(func() { w.fn.effect = effectWrite })
	return w
}

// Idempotent says that starting the task again with the same input changes nothing more, so a client may retry it.
func (w *WriteTask[In, Out]) Idempotent() *WriteTask[In, Out] {
	w.fn.mutate(func() { w.fn.idempotent = true })
	return w
}

// Confirm asks the caller the question that fn returns, made by [Ask], before the task starts. fn gets the task's input,
// and a [ToolError] from it refuses the call. A client that cannot ask gets an error, and the task does not start.
func (w *WriteTask[In, Out]) Confirm(fn func(context.Context, In) (Question, error)) *WriteTask[In, Out] {
	w.setConfirm(fn)
	return w
}

// Cancel takes the function that stops the work when a caller cancels the task, given the task's ID. It runs only for
// a task that status says is not at its end. Without it the work goes on.
func (w *WriteTask[In, Out]) Cancel(fn func(context.Context, string) error) *WriteTask[In, Out] {
	w.fn.setCancel(fn)
	return w
}

// Update takes the function that gets the answers to what a task with [TaskInputRequired] asked, given the task's ID.
// It runs only for a task that status says waits for them.
func (w *WriteTask[In, Out]) Update(fn func(context.Context, string, mcp.InputResponseMap) error) *WriteTask[In, Out] {
	w.fn.setUpdate(fn)
	return w
}

// Page shows the app's page with the task's result in hosts that have MCP Apps. The app needs an [AppConfig.Page] or an
// [AppConfig.PageDir].
func (w *WriteTask[In, Out]) Page() *WriteTask[In, Out] { w.fn.setPage(nil); return w }

// PageVisibility is Page and says who may call the task: "model", the page ("app"), or both, as with Page.
func (w *WriteTask[In, Out]) PageVisibility(visibility ...string) *WriteTask[In, Out] {
	w.fn.setPage(slices.Clone(visibility))
	return w
}

// Question is what a confirmation callback asks the caller before a function runs. The zero Question asks nothing, and
// the function runs at once.
type Question struct {
	asked, typing bool
	text, typed   string
}

// Ask returns a question the caller accepts or declines. The callback runs again when the caller answers, so name in the
// question whatever must not change in between.
func Ask(question string) Question {
	return Question{asked: true, text: question}
}

// Typed returns the question that the caller accepts only by typing text exactly.
func (q Question) Typed(text string) Question {
	q.typing, q.typed = true, text
	return q
}

// offered is what an app keeps of a function or task it offers.
type offered struct {
	app            *App
	name           string
	description    string
	effect         effect
	idempotent     bool
	page           bool
	pageVisibility []string
	confirm        func(context.Context, any) (Question, error)
	inline         int64 // the most bytes of files a call can hold
	task           *taskFuncs
	output         output
	inSchema       any
	serve          mcp.ToolHandler
}

func (o *offered) publish() {
	if o.serve == nil || o.app.server == nil {
		return
	}
	marks := map[string]any{"effect": o.effect.String(), "output": o.output.kind, "confirm": o.confirm != nil}
	if o.task != nil {
		marks["task"] = true
	}
	meta := mcp.Meta{fnMetaKey: marks}
	if o.page {
		ui := map[string]any{"resourceUri": pageURI}
		if len(o.pageVisibility) > 0 {
			ui["visibility"] = o.pageVisibility
		}
		meta["ui"] = ui
	}
	hints := &mcp.ToolAnnotations{ReadOnlyHint: o.effect == effectRead, IdempotentHint: o.idempotent || o.effect == effectRead}
	if o.effect != effectRead {
		hints.DestructiveHint = new(o.effect == effectDestructive)
	}
	o.app.server.AddTool(&mcp.Tool{
		Name:         o.name,
		Description:  o.description,
		Annotations:  hints,
		Meta:         meta,
		InputSchema:  o.inSchema,
		OutputSchema: o.output.schema,
	}, o.serve)
}

func (o *offered) mutate(fn func()) {
	o.app.mu.Lock()
	fn()
	o.publish()
	o.app.mu.Unlock()
}

func (o *offered) setCancel(fn func(context.Context, string) error) {
	if fn == nil {
		o.app.record(fmt.Errorf("holon: %s Cancel was given a nil function", o.name))
		return
	}
	o.app.mu.Lock()
	if o.task != nil {
		o.task.cancel = fn
	}
	o.app.mu.Unlock()
}

func (o *offered) setUpdate(fn func(context.Context, string, mcp.InputResponseMap) error) {
	if fn == nil {
		o.app.record(fmt.Errorf("holon: %s Update was given a nil function", o.name))
		return
	}
	o.app.mu.Lock()
	if o.task != nil {
		o.task.update = fn
	}
	o.app.mu.Unlock()
}

func (o *offered) setPage(visibility []string) {
	if o.app.server != nil && o.app.frontend.files == nil {
		o.app.record(fmt.Errorf("holon: %s enables Page(), but AppConfig.Page and PageDir are unset", o.name))
		return
	}
	for _, v := range visibility {
		if v != "model" && v != "app" {
			o.app.record(fmt.Errorf("holon: %s invalid page visibility %q (expected \"model\" or \"app\")", o.name, v))
			return
		}
	}
	o.mutate(func() {
		o.page = true
		if visibility != nil {
			o.pageVisibility = visibility
		}
	})
}

func offerTask[In, Out any](
	app *App,
	name, description string,
	does effect,
	start func(context.Context, In) (string, error),
	status func(context.Context, string) (*TaskState[Out], error),
) *offered {
	if status == nil {
		app.record(fmt.Errorf("holon: %s was given a nil status function", name))
		return &offered{app: app, name: name}
	}
	tf := &taskFuncs{
		output: outputOf[Out],
		get: func(ctx context.Context, id string) (*TaskState[any], error) {
			state, err := status(ctx, id)
			if state == nil || err != nil {
				return nil, err
			}
			return &TaskState[any]{Status: state.Status, Message: state.Message, Value: state.Value, InputRequests: state.InputRequests}, nil
		},
	}
	return offer[In, string](app, name, description, does, start, tf)
}

func offer[In, Out any](
	app *App,
	name, description string,
	does effect,
	run func(context.Context, In) (Out, error),
	task *taskFuncs,
) *offered {
	fail := func(err error) *offered {
		app.record(err)
		return &offered{app: app, name: name}
	}
	if err := checkDecl("function", name, description); err != nil {
		return fail(err)
	}
	if run == nil {
		return fail(fmt.Errorf("holon: %s was given a nil function", name))
	}
	inSchema, validateRaw, err := inputSchema[In](name)
	if err != nil {
		return fail(err)
	}
	describe := outputOf[Out]
	if task != nil {
		describe = task.output
	}
	out, err := describe(name)
	if err != nil {
		return fail(err)
	}
	inputs, _ := inSchema.(*jsonschema.Schema)
	inline, err := inlineBytes(inputs, name+" input")
	if err != nil {
		return fail(err)
	}
	if inline > 0 && app.server != nil {
		fileApps.Store(app.server, app)
	}
	o := &offered{
		app:         app,
		name:        name,
		description: strings.TrimSpace(description),
		effect:      does,
		inline:      int64(inline),
		task:        task,
		output:      out,
		inSchema:    inSchema,
	}
	o.serve = handler(name, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		readable := false
		unmarshalers := inputUnmarshalers
		if inline > 0 {
			unmarshalers = fileUnmarshalers(inputs, &readable)
		}
		in, err := decodeAndValidate[In](validateRaw, req.Params.Arguments, unmarshalers)
		if err != nil {
			return nil, err
		}
		app.mu.Lock()
		does, confirmFn := o.effect, o.confirm
		app.mu.Unlock()
		if confirmFn != nil {
			if answer, _ := req.Params.InputResponses["confirm"].(*mcp.ElicitResult); answer != nil && answer.Action != "accept" {
				return nil, &ToolError{Message: name + " was not confirmed, so it did nothing."}
			}
			question, err := confirmFn(context.WithValue(ctx, runningKey{}, running{name + "'s confirm", effectRead}), in)
			if err != nil {
				return nil, err
			}
			if asked, err := app.confirm(ctx, req, question); asked != nil || err != nil {
				return asked, err
			}
		}
		readable = true
		if does != effectRead {
			defer app.Changed(ctx)
		}
		result, err := run(context.WithValue(ctx, runningKey{}, running{name, does}), in)
		if err != nil {
			return nil, err
		}
		if o.task != nil {
			rawID := any(result).(string)
			if client := req.ClientCapabilities(); client != nil && client.Extensions[tasksExtension] != nil {
				return started(name, rawID), nil
			}
			return app.holdTask(ctx, req, o, rawID)
		}
		return o.output.pack(ctx, result)
	})
	if err := app.claim(name, o); err != nil {
		return fail(err)
	}
	app.mu.Lock()
	defer app.mu.Unlock()
	o.publish()
	return o
}

func decodeAndValidate[In any](validateRaw func(json.RawMessage) error, raw json.RawMessage, unmarshalers *jsonv2.Unmarshalers) (In, error) {
	var in In
	err := validateRaw(raw)
	if err == nil {
		err = unmarshalInput(raw, &in, unmarshalers)
	}
	if v, ok := any(&in).(interface{ Validate() error }); ok && err == nil {
		err = v.Validate()
	}
	if _, ok := errors.AsType[*ToolError](err); err != nil && !ok {
		err = &ToolError{Message: "Input validation error: " + err.Error()}
	}
	return in, err
}

// outputOptions write nil values as {}, [] or "" rather than null, because output schemas declare maps as objects and
// non-pointer slices as arrays (or strings for []byte).
var outputOptions = jsonv2.JoinOptions(json.DefaultOptionsV1(), jsonv2.FormatNilMapAsNull(false), jsonv2.FormatNilSliceAsNull(false))

// output is how callers get a value that a function returns.
type output struct {
	kind     string
	schema   any
	validate func(json.RawMessage) error
}

func (o output) pack(ctx context.Context, out any) (*mcp.CallToolResult, error) {
	if returned, ok := out.(file.File); ok {
		return embedFile(ctx, returned)
	}
	if o.kind == "void" {
		return &mcp.CallToolResult{Content: []mcp.Content{}}, nil
	}
	encoded, err := jsonv2.Marshal(out, outputOptions)
	if err != nil {
		return nil, err
	}
	text := string(encoded)
	if o.kind == "value" {
		encoded = []byte(`{"result":` + text + `}`)
	}
	if err := o.validate(encoded); err != nil {
		return nil, fmt.Errorf("output validation error: %w", err)
	}
	if bare, ok := out.(string); ok {
		text = bare
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: text}},
		StructuredContent: json.RawMessage(encoded),
	}, nil
}
