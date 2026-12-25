package holon

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"unicode"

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
func (f Fn) Read[In, Out any](description string, function func(context.Context, In) (Out, error), opts ...FnOption) Func[In, Out] {
	return declare(f.app, effectRead, description, function, function, configured(opts))
}

// Write declares a function that changes something.
func (f Fn) Write[In, Out any](description string, function func(WriteContext, In) (Out, error), opts ...MutatingOption) Func[In, Out] {
	return declare(f.app, effectDestructive, description, function, func(ctx context.Context, in In) (Out, error) {
		s := new(seal)
		defer s.ended.Store(true)
		w := &writing{ctx, s}
		w.declaredWrite()
		return function(w, in)
	}, configured(opts))
}

// WriteConfirmed declares a function that changes something once the caller accepts the question confirm asks.
func (f Fn) WriteConfirmed[In, Loaded, Out any](
	description string,
	function func(*Confirmed[Loaded], In) (Out, error),
	confirm func(context.Context, In) (Prompt[Loaded], error),
	opts ...MutatingOption,
) Func[In, Out] {
	return declareConfirmed(f.app, description, function, confirm, configured(opts))
}

type config struct {
	name           string
	title          string
	page           bool
	pageVisibility []string
	idempotent     bool
	additive       bool
	contentType    reflect.Type
	contentFn      func(any) string
	meta           map[string]any
	confirms       bool
}

// MutatingOption configures a Write function.
type MutatingOption interface{ apply(*config) }

// FnOption configures any function.
type FnOption interface {
	MutatingOption
	readOption()
}

type mutatingOption func(*config)

func (o mutatingOption) apply(c *config) { o(c) }

type fnOption struct{ mutatingOption }

func (fnOption) readOption() {}

// WithName overrides the MCP tool name inferred from the Go function symbol.
func WithName(name string) FnOption { return fnOption{func(c *config) { c.name = name }} }

// WithTitle sets the human-readable tool title.
func WithTitle(title string) FnOption { return fnOption{func(c *config) { c.title = title }} }

// WithPage binds the tool to the application's ui://page MCP App view. Naming "model" or "app" limits which of them can
// call the tool.
func WithPage(visibility ...string) FnOption {
	return fnOption{func(c *config) { c.page, c.pageVisibility = true, visibility }}
}

// WithContent formats the text content returned alongside a tool's structured result.
func WithContent[Out any](format func(Out) string) FnOption {
	return fnOption{func(c *config) {
		c.contentType = reflect.TypeFor[Out]()
		c.contentFn = func(v any) string { return format(v.(Out)) }
	}}
}

// WithMeta attaches custom key-value pairs to mcp.Tool.Meta alongside Holon metadata.
func WithMeta(meta map[string]any) FnOption {
	return fnOption{func(c *config) { c.meta = meta }}
}

// WithIdempotent marks a Write function as idempotent. It cannot be passed to Read.
func WithIdempotent() MutatingOption {
	return mutatingOption(func(c *config) { c.idempotent = true })
}

// WithNonDestructive marks a Write function as only adding. It cannot be passed to Read.
func WithNonDestructive() MutatingOption {
	return mutatingOption(func(c *config) { c.additive = true })
}

func configured[O MutatingOption](opts []O) config {
	var cfg config
	for _, o := range opts {
		o.apply(&cfg)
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

type seal struct {
	ended atomic.Bool
}

func checkContextEffect(ctx context.Context) {
	if ctx == nil {
		return
	}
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
	seal *seal
}

func (w *writing) declaredWrite() {
	if w == nil || w.callContext == nil || w.seal == nil || w.seal.ended.Load() {
		panic("holon: unsealed WriteContext")
	}
	if r := runningIn(w.callContext); r.effect < effectWrite {
		panic(fmt.Sprintf("holon: WriteContext used inside a %s function", r.effect))
	}
}

// Confirmed is the WriteContext of a function whose caller confirmed it. It carries what the confirmation callback
// loaded.
type Confirmed[T any] struct {
	writing
	data T
}

// Data returns the value loaded and authorized by the confirmation callback.
func (c *Confirmed[T]) Data() T {
	if c == nil || c.callContext == nil || c.seal == nil || c.seal.ended.Load() {
		panic("holon: unsealed Confirmed token")
	}
	if r := runningIn(c.callContext); r.effect < effectWrite {
		panic(fmt.Sprintf("holon: WriteContext used inside a %s function", r.effect))
	}
	return c.data
}

// Prompt pairs a confirmation question with the value loaded during confirmation.
type Prompt[T any] struct {
	question string
	data     T
}

// Ask returns the question to put to the caller, and the data the function receives once it is accepted. The callback
// runs again then, and the function receives the latest data, so name in the question whatever must not change in
// between.
func Ask[T any](question string, data T) Prompt[T] {
	return Prompt[T]{question: question, data: data}
}

type runner[In, Out any] func(context.Context, *mcp.CallToolRequest, In) (Out, *mcp.CallToolResult, error)

func declare[In, Out any](app *App, does effect, description string, named any, function func(context.Context, In) (Out, error), cfg config) Func[In, Out] {
	return offer(app, does, description, named, cfg, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (Out, *mcp.CallToolResult, error) {
		out, err := function(ctx, in)
		return out, nil, err
	})
}

func declareConfirmed[In, Loaded, Out any](
	app *App,
	description string,
	function func(*Confirmed[Loaded], In) (Out, error),
	confirm func(context.Context, In) (Prompt[Loaded], error),
	cfg config,
) Func[In, Out] {
	cfg.confirms = true
	run := runner[In, Out](nil)
	if confirm != nil {
		run = func(ctx context.Context, req *mcp.CallToolRequest, in In) (out Out, asked *mcp.CallToolResult, err error) {
			asking := context.WithValue(ctx, runningKey{}, running{req.Params.Name + "'s confirm", effectRead})
			prompt, err := confirm(asking, in)
			if err != nil {
				return out, nil, err
			}
			if asked, err = app.confirm(ctx, req, prompt.question); asked != nil || err != nil {
				return out, asked, err
			}
			s := new(seal)
			defer s.ended.Store(true)
			c := &Confirmed[Loaded]{writing{ctx, s}, prompt.data}
			c.declaredWrite()
			out, err = function(c, in)
			return out, nil, err
		}
	}
	return offer(app, effectDestructive, description, function, cfg, run)
}

func offer[In, Out any](app *App, does effect, description string, named any, cfg config, run runner[In, Out]) Func[In, Out] {
	name := cmp.Or(cfg.name, inferFuncName(named))
	if cfg.additive && does != effectRead {
		does = effectWrite
	}
	fail := func(format string, args ...any) { panic(fmt.Errorf("holon: "+format, args...)) }
	switch {
	case name == "":
		fail("anonymous function requires holon.WithName(...)")
	case !toolNameRe.MatchString(name):
		fail("invalid function name %q", name)
	case reservedNames[name]:
		fail("function name %q is reserved", name)
	case reflect.ValueOf(named).IsNil() || run == nil:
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
	outputKind, outSchema, err := outputSchema[Out](name)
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
	meta[fnMetaKey] = map[string]any{"effect": does.String(), "output": outputKind, "confirm": cfg.confirms}
	if cfg.page {
		if app.frontend.files == nil {
			fail("%s enables WithPage(), but AppConfig.Page and PageDir are unset", name)
		}
		ui := map[string]any{"resourceUri": pageURI}
		for _, v := range cfg.pageVisibility {
			if v != "model" && v != "app" {
				fail("%s invalid page visibility %q (expected \"model\" or \"app\")", name, v)
			}
			ui["visibility"] = cfg.pageVisibility
		}
		meta["ui"] = ui
	}
	hints := &mcp.ToolAnnotations{ReadOnlyHint: does == effectRead, IdempotentHint: cfg.idempotent}
	if does != effectRead {
		hints.DestructiveHint = new(does == effectDestructive)
	}
	if _, taken := app.functions.LoadOrStore(name, true); taken {
		fail("duplicate function name %q", name)
	}
	app.server.AddTool(&mcp.Tool{
		Name:         name,
		Title:        cfg.title,
		Description:  strings.TrimSpace(description),
		Annotations:  hints,
		Meta:         meta,
		InputSchema:  inSchema,
		OutputSchema: outSchema,
	}, handler(name, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		in, err := decodeAndValidate[In](validateRaw, req.Params.Arguments)
		if err != nil {
			return nil, err
		}
		out, asked, err := run(context.WithValue(ctx, runningKey{}, running{name, does}), req, in)
		if err != nil || asked != nil {
			return asked, err
		}
		return packSuccess(out, outputKind, cfg.contentFn)
	}))
	return Func[In, Out]{name}
}

func inferFuncName(f any) string {
	value := reflect.ValueOf(f)
	if value.IsNil() {
		return ""
	}
	name := strings.ReplaceAll(strings.TrimSuffix(runtime.FuncForPC(value.Pointer()).Name(), "-fm"), "[...]", "")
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

func decodeAndValidate[In any](validateRaw func(json.RawMessage) error, raw json.RawMessage) (In, error) {
	var in In
	err := validateRaw(raw)
	if err == nil {
		err = jsonv2.Unmarshal(raw, &in, json.DefaultOptionsV1(), jsontext.AllowDuplicateNames(false))
	}
	if v, ok := any(&in).(Validator); ok && err == nil {
		err = v.Validate()
	}
	if _, ok := errors.AsType[*ToolError](err); err != nil && !ok {
		err = &ToolError{Message: "Input validation error: " + err.Error()}
	}
	return in, err
}

func packSuccess[Out any](out Out, outputKind string, contentFn func(any) string) (*mcp.CallToolResult, error) {
	if outputKind == "void" && contentFn == nil {
		return &mcp.CallToolResult{Content: []mcp.Content{}}, nil
	}
	var (
		text       string
		structured any
	)
	switch outputKind {
	case "text":
		text = any(out).(string)
	case "object":
		encoded, err := json.Marshal(out)
		if err != nil {
			return nil, err
		}
		text, structured = string(encoded), json.RawMessage(encoded)
	}
	if contentFn != nil {
		text = contentFn(out)
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: text}},
		StructuredContent: structured,
	}, nil
}
