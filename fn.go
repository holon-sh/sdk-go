package holon

import (
	"cmp"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/holon-sh/sdk-go/internal/file"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const fnMetaKey = "sh.holon/fn"

var anonFuncRe = regexp.MustCompile(`\.func[0-9]+(\.[0-9]+)*$`)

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

// Fn declares the functions an app offers: Read one that changes nothing and Write one that changes something. Callers
// see which as MCP's readOnlyHint and destructiveHint: a write may destroy something unless it has WithNonDestructive.
//
// A function can't call one that does more than it declares, and a confirmation callback can call only what a Read
// function can. In the same app a read that calls a write doesn't compile, because Write functions take a
// [WriteContext]. A call to another app's tool returns an error. These calls are not refused:
//   - to a tool without MCP annotations, or whose annotations changed since the app last listed them
//   - when the caller connects or allows the other app during the call
//   - with a context that doesn't come from the function's own, such as context.Background()
//   - to Go code that changes something but takes a context.Context
//   - in the same app, from a write with WithNonDestructive to one without
//
// A function that asks its caller first runs only as a tool call; code it shares goes in a function that takes a
// WriteContext. A function declared in another package is offered once the program imports that package.
//
// Its methods panic if the function can't be offered, for example because another function has that name. An Fn comes
// from [App.Fn]; the methods of the zero value always panic.
type Fn struct{ app *App }

// Func is a function an app offers, which package holontest can call.
type Func[In, Out any] struct{ name string }

// Name returns the function's MCP tool name.
func (f Func[In, Out]) Name() string { return f.name }

// Read declares a function that changes nothing.
func (f Fn) Read[In, Out any](description string, function func(context.Context, In) (Out, error), opts ...ReadOption) Func[In, Out] {
	return offer(f.app, description, function, nil, function, configured(effectRead, opts, ReadOption.applyRead))
}

// Write declares a function that changes something.
func (f Fn) Write[In, Out any](description string, function func(WriteContext, In) (Out, error), opts ...MutatingOption) Func[In, Out] {
	return offer(f.app, description, function, nil, writes(function), configured(effectDestructive, opts, MutatingOption.applyWrite))
}

// WriteConfirmed declares a function that changes something once the caller accepts the question confirm asks.
func (f Fn) WriteConfirmed[In, Out any](
	description string,
	function func(WriteContext, In) (Out, error),
	confirm func(context.Context, In) (Question, error),
	opts ...MutatingOption,
) Func[In, Out] {
	cfg := configured(effectDestructive, opts, MutatingOption.applyWrite)
	cfg.confirms = true
	return offer(f.app, description, function, confirm, writes(function), cfg)
}

// offered is what an app keeps of a function it offers.
type offered struct {
	inline int64        // the most bytes of files a call can hold
	files  bool         // whether it takes any file
	source *eventSource // set if it has WithNow
}

type config struct {
	effect         effect
	name           string
	title          string
	page           bool
	pageVisibility []string
	idempotent     bool
	contentType    reflect.Type
	contentFn      func(any) string
	meta           map[string]any
	confirms       bool
	task           bool
	nowType        reflect.Type
	now            func(context.Context, any) (Cursor, error)
}

// ReadOption configures a Read function.
type ReadOption interface{ applyRead(*config) }

// MutatingOption configures a Write function.
type MutatingOption interface{ applyWrite(*config) }

// FnOption configures any function.
type FnOption interface {
	ReadOption
	MutatingOption
}

type readOption func(*config)

func (o readOption) applyRead(c *config) { o(c) }

type mutatingOption func(*config)

func (o mutatingOption) applyWrite(c *config) { o(c) }

type fnOption func(*config)

func (o fnOption) applyRead(c *config)  { o(c) }
func (o fnOption) applyWrite(c *config) { o(c) }

// WithName overrides the MCP tool name inferred from the Go function symbol.
func WithName(name string) FnOption { return fnOption(func(c *config) { c.name = name }) }

// WithTitle sets the human-readable tool title.
func WithTitle(title string) FnOption { return fnOption(func(c *config) { c.title = title }) }

// WithPage binds the tool to the application's ui://page MCP App view. Naming "model" or "app" limits which of them can
// call the tool.
func WithPage(visibility ...string) FnOption {
	visibility = slices.Clone(visibility)
	return fnOption(func(c *config) { c.page, c.pageVisibility = true, visibility })
}

// WithContent formats the text content returned alongside a tool's structured result.
func WithContent[Out any](format func(Out) string) FnOption {
	return fnOption(func(c *config) {
		c.contentType = reflect.TypeFor[Out]()
		c.contentFn = func(v any) string { return format(v.(Out)) }
	})
}

// WithMeta attaches custom key-value pairs to mcp.Tool.Meta alongside Holon metadata.
func WithMeta(meta map[string]any) FnOption {
	return fnOption(func(c *config) { c.meta = meta })
}

// WithTask marks a function whose work a caller can start and collect the result of later, as an MCP [task]. The function
// stays an ordinary one that returns its value: Holon runs it once, keeps the task and its result, and answers for it. The
// ctx of a started function ends when a caller cancels the task or Holon cuts the run, and not when the caller leaves. A
// function without WithTask is never a task, and a plain call of one with it still waits for the result.
//
// [task]: https://tasks.extensions.modelcontextprotocol.io/specification/2026-07-28/tasks
func WithTask() FnOption { return fnOption(func(c *config) { c.task = true }) }

// WithIdempotent marks a Write function as idempotent. It cannot be passed to Read.
func WithIdempotent() MutatingOption {
	return mutatingOption(func(c *config) { c.idempotent = true })
}

// WithNonDestructive marks a Write function as only adding. It cannot be passed to Read.
func WithNonDestructive() MutatingOption {
	return mutatingOption(func(c *config) { c.effect = effectWrite })
}

func configured[O any](does effect, opts []O, apply func(O, *config)) config {
	cfg := config{effect: does}
	for _, o := range opts {
		apply(o, &cfg)
	}
	return cfg
}

// WriteContext is the context of a running write function. Go code that takes one, such as a store's method, can be
// called from those and not from a read function or a confirmation callback. A context derived from one, as by
// context.WithTimeout, is an ordinary context.Context.
type WriteContext interface {
	context.Context
	declaredWrite()
}

func verifyWrite(ctx context.Context) {
	if w, ok := ctx.(WriteContext); ok {
		w.declaredWrite()
		if r := runningIn(ctx); r.effect < effectWrite {
			panic(fmt.Sprintf("holon: WriteContext used inside a %s function", r.effect))
		}
	}
}

type callContext = context.Context

type writing struct {
	callContext
	ended *atomic.Bool
}

func (w *writing) declaredWrite() {
	if w == nil || w.callContext == nil || w.ended == nil || w.ended.Load() {
		panic("holon: unsealed WriteContext")
	}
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

func writes[In, Out any](function func(WriteContext, In) (Out, error)) func(context.Context, In) (Out, error) {
	return func(ctx context.Context, in In) (Out, error) {
		ended := new(atomic.Bool)
		defer ended.Store(true)
		return function(&writing{ctx, ended}, in)
	}
}

func offer[In, Out any](
	app *App,
	description string,
	named any,
	confirm func(context.Context, In) (Question, error),
	run func(context.Context, In) (Out, error),
	cfg config,
) Func[In, Out] {
	name := cmp.Or(cfg.name, inferFuncName(named))
	fail := func(format string, args ...any) { panic(fmt.Errorf("holon: "+format, args...)) }
	switch {
	case name == "":
		fail("anonymous function requires holon.WithName(...)")
	case !toolNameRe.MatchString(name):
		fail("invalid function name %q", name)
	case reservedNames[name]:
		fail("function name %q is reserved", name)
	case reflect.ValueOf(named).IsNil() || cfg.confirms && confirm == nil:
		fail("%s was given a nil function", name)
	case strings.TrimSpace(description) == "":
		fail("%s requires a non-empty description", name)
	case cfg.contentType != nil && cfg.contentType != reflect.TypeFor[Out]():
		fail("%s WithContent expects %v, got %v", name, reflect.TypeFor[Out](), cfg.contentType)
	}
	inSchema, validateRaw, err := inputSchema[In](name)
	if err != nil {
		panic(err)
	}
	outputKind, outSchema, validateOut, err := outputSchema[Out](name)
	if err != nil {
		panic(err)
	}
	meta := mcp.Meta{}
	for k, v := range cfg.meta {
		if k == fnMetaKey || k == "ui" && cfg.page {
			fail("%s WithMeta cannot set reserved key %q", name, k)
		}
		meta[k] = v
	}
	marks := map[string]any{"effect": cfg.effect.String(), "output": outputKind, "confirm": cfg.confirms}
	if cfg.task {
		marks["task"] = true
	}
	if cfg.nowType != nil {
		marks["now"] = true
	}
	meta[fnMetaKey] = marks
	if cfg.page {
		if app.frontend.files == nil {
			fail("%s enables WithPage(), but AppConfig.Page and PageDir are unset", name)
		}
		ui := map[string]any{"resourceUri": pageURI}
		for _, v := range cfg.pageVisibility {
			if v != "model" && v != "app" {
				fail("%s invalid page visibility %q (expected \"model\" or \"app\")", name, v)
			}
		}
		if len(cfg.pageVisibility) > 0 {
			ui["visibility"] = cfg.pageVisibility
		}
		meta["ui"] = ui
	}
	inputs, _ := inSchema.(*jsonschema.Schema)
	inline, hasFiles, err := inlineBytes(inputs, name+" input")
	if err != nil {
		panic(err)
	}
	if inline > 0 {
		fileApps.Store(app.server, app)
	}
	hints := &mcp.ToolAnnotations{ReadOnlyHint: cfg.effect == effectRead, IdempotentHint: cfg.idempotent || cfg.effect == effectRead}
	if cfg.effect != effectRead {
		hints.DestructiveHint = new(cfg.effect == effectDestructive)
	}
	description = strings.TrimSpace(description)
	decode := func(raw json.RawMessage, readable *bool) (In, error) {
		unmarshalers := inputUnmarshalers
		if inline > 0 {
			unmarshalers = fileUnmarshalers(inputs, readable)
		}
		return decodeAndValidate[In](validateRaw, raw, unmarshalers)
	}
	serve := handler(name, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		readable := false
		in, err := decode(req.Params.Arguments, &readable)
		if err != nil {
			return nil, err
		}
		if cfg.confirms {
			if answer, _ := req.Params.InputResponses["confirm"].(*mcp.ElicitResult); answer != nil && answer.Action != "accept" {
				return nil, &ToolError{Message: name + " was not confirmed, so it did nothing."}
			}
			question, err := confirm(context.WithValue(ctx, runningKey{}, running{name + "'s confirm", effectRead}), in)
			if err != nil {
				return nil, err
			}
			if asked, err := app.confirm(ctx, req, question); asked != nil || err != nil {
				return asked, err
			}
		}
		readable = true
		if cfg.effect != effectRead {
			defer app.Changed(ctx)
		}
		out, err := run(context.WithValue(ctx, runningKey{}, running{name, cfg.effect}), in)
		if err != nil {
			return nil, err
		}
		if returned, ok := any(out).(file.File); ok {
			return embedFile(ctx, returned, cfg.contentFn)
		}
		return packSuccess(out, outputKind, validateOut, cfg.contentFn)
	})
	offers := offered{inline: int64(inline), files: hasFiles}
	if cfg.nowType != nil {
		rows, row, err := checkEventSource[In](cfg, inSchema, outSchema)
		if err != nil {
			fail("%s %w", name, err)
		}
		takes := *inputs
		takes.Properties = maps.Clone(inputs.Properties)
		delete(takes.Properties, sinceField)
		now := handler(name+"'s now", func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in, err := decode(req.Params.Arguments, new(bool))
			if err != nil {
				return nil, err
			}
			at, err := cfg.now(context.WithValue(ctx, runningKey{}, running{name + "'s now", effectRead}), in)
			return &mcp.CallToolResult{StructuredContent: at}, err
		})
		offers.source = &eventSource{listedEvent{name, description, []string{"poll"}, &takes, row}, rows, now, serve}
	}
	if _, taken := app.functions.LoadOrStore(name, offers); taken {
		fail("duplicate function name %q", name)
	}
	app.server.AddTool(&mcp.Tool{
		Name:         name,
		Title:        cfg.title,
		Description:  description,
		Annotations:  hints,
		Meta:         meta,
		InputSchema:  inSchema,
		OutputSchema: outSchema,
	}, serve)
	return Func[In, Out]{name}
}

func inferFuncName(f any) string {
	name := strings.ReplaceAll(strings.TrimSuffix(runtime.FuncForPC(reflect.ValueOf(f).Pointer()).Name(), "-fm"), "[...]", "")
	if anonFuncRe.MatchString(name) {
		return ""
	}
	return toLowerCamel(name[strings.LastIndexByte(name, '.')+1:])
}

func toLowerCamel(s string) string {
	runes := []rune(s)
	upper := 0
	for upper < len(runes) && unicode.IsUpper(runes[upper]) {
		upper++
	}
	if upper == 0 {
		return s
	}
	if upper > 1 && upper < len(runes) {
		upper--
	}
	for i := range upper {
		runes[i] = unicode.ToLower(runes[i])
	}
	return string(runes)
}

func decodeAndValidate[In any](validateRaw func(json.RawMessage) error, raw json.RawMessage, unmarshalers *jsonv2.Unmarshalers) (In, error) {
	var in In
	err := validateRaw(raw)
	if err == nil {
		err = unmarshalInput(raw, &in, unmarshalers)
	}
	if v, ok := any(&in).(Validator); ok && err == nil {
		err = v.Validate()
	}
	if _, ok := errors.AsType[*ToolError](err); err != nil && !ok {
		err = &ToolError{Message: "Input validation error: " + err.Error()}
	}
	return in, err
}

func packSuccess[Out any](out Out, outputKind string, validateOut func(json.RawMessage) error, contentFn func(any) string) (*mcp.CallToolResult, error) {
	if outputKind == "void" && contentFn == nil {
		return &mcp.CallToolResult{Content: []mcp.Content{}}, nil
	}
	var (
		text       string
		structured any
	)
	if outputKind != "void" {
		// Output schemas declare maps as objects and non-pointer slices as arrays (or strings for []byte), so nil values are written as {}, [] or "" rather than null.
		encoded, err := jsonv2.Marshal(out, json.DefaultOptionsV1(), jsonv2.FormatNilMapAsNull(false), jsonv2.FormatNilSliceAsNull(false))
		if err != nil {
			return nil, err
		}
		text = string(encoded)
		if outputKind == "value" {
			encoded = []byte(`{"result":` + text + `}`)
		}
		if err := validateOut(encoded); err != nil {
			return nil, fmt.Errorf("output validation error: %w", err)
		}
		structured = json.RawMessage(encoded)
		if bare, ok := any(out).(string); ok {
			text = bare
		}
	}
	if contentFn != nil {
		text = contentFn(out)
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: text}},
		StructuredContent: structured,
	}, nil
}
