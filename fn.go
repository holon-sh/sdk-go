package holon

import (
	"cmp"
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

type effect int

const (
	effectRead effect = iota
	effectWrite
	effectDestructive
)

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

// Callable is a function declared on an [App], which package holontest can call and [App.Task] makes a task of.
type Callable[In, Out any] interface {
	Name() string
	callable(In, Out) *offered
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
	return &ReadFn[In, Out]{decl[In, Out]{offer(f.app, name, description, effectRead, fn)}}
}

// Write declares a function that changes something. name is what callers call it by, and description tells them, and the
// models that choose between functions, what it does.
func (f Fn) Write[In, Out any](name, description string, fn func(context.Context, In) (Out, error)) *WriteFn[In, Out] {
	return &WriteFn[In, Out]{decl[In, Out]{offer(f.app, name, description, effectDestructive, fn)}}
}

type decl[In, Out any] struct{ fn *offered }

// Name returns the function's MCP tool name.
func (d *decl[In, Out]) Name() string              { return d.fn.name }
func (d *decl[In, Out]) callable(In, Out) *offered { return d.fn }

func (d *decl[In, Out]) setConfirm(fn func(context.Context, In) (Question, error)) {
	d.fn.set("Confirm", fn == nil, func() {
		d.fn.confirm = func(ctx context.Context, in any) (Question, error) { return fn(ctx, in.(In)) }
		d.fn.publish()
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

// offered is what an app keeps of a function it offers.
type offered struct {
	app            *App
	name           string
	description    string
	effect         effect
	idempotent     bool
	page           bool
	pageVisibility []string
	confirm        func(context.Context, any) (Question, error)
	inline         int64      // the most bytes of files a call can hold
	jobs           *jobs      // of a function that starts a task, and of the get that finds its jobs
	followers      []*offered // what a caller does to a task has the effect of the function that starts it
	answer         *answer
	output         output
	inSchema       *jsonschema.Schema
	decode         func(ctx context.Context, raw json.RawMessage, readable *bool) (any, error)
	run            func(ctx context.Context, in any) (any, error)
	serve          mcp.ToolHandler
}

func (o *offered) publish() {
	if o.serve == nil {
		return
	}
	var meta mcp.Meta
	if o.page {
		ui := map[string]any{"resourceUri": pageURI}
		if len(o.pageVisibility) > 0 {
			ui["visibility"] = o.pageVisibility
		}
		meta = mcp.Meta{"ui": ui}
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
	defer o.app.mu.Unlock()
	fn()
	o.publish()
	for _, follower := range o.followers {
		follower.effect = o.effect
		follower.publish()
	}
}

// set keeps the callback that the declaration's method was given, unless it is missing.
func (o *offered) set(method string, missing bool, keep func()) {
	if missing {
		o.app.record(fmt.Errorf("holon: %s %s was given a nil function", o.name, method))
		return
	}
	o.app.mu.Lock()
	defer o.app.mu.Unlock()
	keep()
}

func (o *offered) setPage(visibility []string) {
	if o.app.frontend.files == nil {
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

func offer[In, Out any](app *App, name, description string, does effect, run func(context.Context, In) (Out, error)) *offered {
	inSchema, validateRaw, err := inputSchema[In](name)
	out, failed := outputOf[Out](name)
	o := &offered{app: app, name: name, description: description, effect: does, output: out, inSchema: inSchema}
	o.decode = func(ctx context.Context, raw json.RawMessage, readable *bool) (any, error) {
		unmarshalers := inputUnmarshalers
		if o.inline > 0 {
			unmarshalers = fileUnmarshalers(inSchema, readable)
		}
		return decodeAndValidate[In](ctx, validateRaw, raw, unmarshalers)
	}
	o.run = func(ctx context.Context, in any) (any, error) { return run(ctx, in.(In)) }
	app.add(o, run == nil, cmp.Or(err, failed))
	return o
}

// add offers o, unless err or a check says why it can't be.
func (a *App) add(o *offered, missing bool, err error) {
	o.app = a
	o.description = strings.TrimSpace(o.description)
	if missing {
		err = fmt.Errorf("holon: %s was given a nil function", o.name)
	}
	err = cmp.Or(checkDecl("function", o.name, o.description), err)
	inline := 0.0
	if err == nil {
		inline, err = inlineBytes(o.inSchema, o.name+" input")
	}
	if err == nil {
		err = a.claim(o.name, o)
	}
	if err != nil {
		a.record(err)
		return
	}
	if inline > 0 {
		o.inline = int64(inline)
		fileApps.Store(a.server, a)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	o.serve = handler(o.name, o.call)
	if o.answer != nil {
		o.serve = handler(o.name, o.answer.ask)
	}
	o.publish()
}

func (o *offered) call(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	readable := false
	in, err := o.decode(ctx, req.Params.Arguments, &readable)
	if err != nil {
		return nil, err
	}
	o.app.mu.Lock()
	now := *o
	o.app.mu.Unlock()
	if now.confirm != nil {
		if answer, _ := req.Params.InputResponses["confirm"].(*mcp.ElicitResult); answer != nil && answer.Action != "accept" {
			return nil, &ToolError{Message: o.name + " was not confirmed, so it did nothing."}
		}
		question, err := now.confirm(context.WithValue(ctx, runningKey{}, running{o.name + "'s confirm", effectRead}), in)
		if err != nil {
			return nil, err
		}
		if asked, err := o.app.confirm(ctx, req, question); asked != nil || err != nil {
			return asked, err
		}
	}
	readable = true
	if now.effect != effectRead {
		defer o.app.Changed(ctx)
	}
	result, err := now.run(context.WithValue(ctx, runningKey{}, running{o.name, now.effect}), in)
	if err != nil {
		return nil, err
	}
	if now.jobs != nil {
		return now.jobs.pack(ctx, req, o, result)
	}
	return now.output.pack(ctx, result)
}

func decodeAndValidate[In any](ctx context.Context, validateRaw func(json.RawMessage) error, raw json.RawMessage, unmarshalers *jsonv2.Unmarshalers) (In, error) {
	var in In
	var err error
	if validateRaw != nil {
		err = validateRaw(raw)
	}
	if err == nil {
		err = unmarshalInput(raw, &in, jsonv2.JoinUnmarshalers(callersTaskID(ctx), unmarshalers))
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
		return &mcp.CallToolResult{Content: []mcp.Content{}, StructuredContent: map[string]any{"result": nil}}, nil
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
