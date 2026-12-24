// Package fn declares an app's functions: Read one that changes nothing, Write one that changes something, and
// Destructive one that can destroy something. Callers see which as MCP's readOnlyHint and destructiveHint.
//
// A function can't call one that does more than it declares, and a confirmation callback can call only what a Read
// function can. In the same app such a call doesn't compile, because Write functions take a [holon.WriteContext] and
// Destructive ones a [holon.DestructiveContext]. A call to another app's tool returns an error. These calls are not
// refused:
//   - to a tool without MCP annotations
//   - when the caller connects or allows the other app during the call
//   - with a context that doesn't come from the function's own, such as context.Background()
//   - to Go code that changes something but takes a context.Context
package fn

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"unicode"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/internal/effect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const fnMetaKey = "sh.holon/fn"

var anonFuncRe = regexp.MustCompile(`\.func[0-9]+(\.[0-9]+)*$`)

type config struct {
	name           string
	title          string
	page           bool
	pageVisibility []string
	idempotent     bool
	contentType    reflect.Type
	contentFn      func(any) string
	meta           map[string]any
}

type option interface{ apply(*config) }

// ReadOption configures Read and Read0 functions.
type ReadOption interface {
	option
	readOption()
}

// WriteOption configures Write, Write0, and WriteConfirmed functions.
type WriteOption interface {
	option
	writeOption()
}

// DestructiveOption configures Destructive, Destructive0, DestructiveWithoutConfirm, and Destructive0WithoutConfirm functions.
type DestructiveOption interface {
	option
	destructiveOption()
}

// Option applies to Read, Write, and Destructive functions.
type Option interface {
	ReadOption
	WriteOption
	DestructiveOption
}

// MutatingOption applies only to Write and Destructive functions.
type MutatingOption interface {
	WriteOption
	DestructiveOption
}

type universalOpt func(*config)

func (o universalOpt) apply(c *config)  { o(c) }
func (universalOpt) readOption()        {}
func (universalOpt) writeOption()       {}
func (universalOpt) destructiveOption() {}

type mutatingOpt func(*config)

func (o mutatingOpt) apply(c *config)  { o(c) }
func (mutatingOpt) writeOption()       {}
func (mutatingOpt) destructiveOption() {}

// WithName overrides the MCP tool name inferred from the Go function symbol.
func WithName(name string) Option { return universalOpt(func(c *config) { c.name = name }) }

// WithTitle sets the human-readable tool title.
func WithTitle(title string) Option { return universalOpt(func(c *config) { c.title = title }) }

// WithPage binds the tool to the application's ui://page MCP App view. Naming "model" or "app" limits which of them can
// call the tool.
func WithPage(visibility ...string) Option {
	return universalOpt(func(c *config) { c.page, c.pageVisibility = true, visibility })
}

// WithContent formats the text content returned alongside a tool's structured result.
func WithContent[Out any](format func(Out) string) Option {
	return universalOpt(func(c *config) {
		c.contentType = reflect.TypeFor[Out]()
		c.contentFn = func(v any) string { return format(v.(Out)) }
	})
}

// WithMeta attaches custom key-value pairs to mcp.Tool.Meta alongside Holon metadata.
func WithMeta(meta map[string]any) Option {
	return universalOpt(func(c *config) { c.meta = meta })
}

// WithIdempotent marks a Write or Destructive function as idempotent. It cannot be passed to Read or Read0.
func WithIdempotent() MutatingOption {
	return mutatingOpt(func(c *config) { c.idempotent = true })
}

func applyOpts[O option](opts []O) config {
	var cfg config
	for _, o := range opts {
		o.apply(&cfg)
	}
	return cfg
}

func wrap0[C, Out any](f func(C) (Out, error)) func(C, holon.NoInput) (Out, error) {
	if f == nil {
		return nil
	}
	return func(ctx C, _ holon.NoInput) (Out, error) { return f(ctx) }
}

type writing struct {
	context.Context
	effect.MayWrite
}

type destroying struct {
	writing
	effect.MayDestroy
}

func asWrite(ctx context.Context) holon.WriteContext { return writing{Context: ctx} }

func asDestructive(ctx context.Context) holon.DestructiveContext {
	return destroying{writing: writing{Context: ctx}}
}

func asConfirmedWrite[T any](confirmed *holon.Confirmed[T]) *holon.ConfirmedWrite[T] {
	return &confirmed.ConfirmedWrite
}

func taking[From, To, In, Out any](as func(From) To, f func(To, In) (Out, error)) func(From, In) (Out, error) {
	if f == nil {
		return nil
	}
	return func(ctx From, in In) (Out, error) { return f(as(ctx), in) }
}

// Func is a typed Holon function descriptor implementing holon.Function while preserving [In, Out] for holontest.
type Func[In, Out any] struct {
	name     string
	register func(app *holon.App) error
}

// Name returns the function's MCP tool name.
func (f *Func[In, Out]) Name() string { return f.name }

// Register registers the function on app.
func (f *Func[In, Out]) Register(app *holon.App) error { return f.register(app) }

func Read[In, Out any](desc string, f func(context.Context, In) (Out, error), opts ...ReadOption) *Func[In, Out] {
	return buildPlain(effect.Read, desc, f, f, applyOpts(opts))
}

func Read0[Out any](desc string, f func(context.Context) (Out, error), opts ...ReadOption) *Func[holon.NoInput, Out] {
	return buildPlain(effect.Read, desc, f, wrap0(f), applyOpts(opts))
}

func Write[In, Out any](desc string, f func(holon.WriteContext, In) (Out, error), opts ...WriteOption) *Func[In, Out] {
	return buildPlain(effect.Write, desc, f, taking(asWrite, f), applyOpts(opts))
}

func Write0[Out any](desc string, f func(holon.WriteContext) (Out, error), opts ...WriteOption) *Func[holon.NoInput, Out] {
	return buildPlain(effect.Write, desc, f, taking(asWrite, wrap0(f)), applyOpts(opts))
}

func WriteConfirmed[In, Loaded, Out any](
	desc string,
	f func(*holon.ConfirmedWrite[Loaded], In) (Out, error),
	confirm func(context.Context, In) (holon.Prompt[Loaded], error),
	opts ...WriteOption,
) *Func[In, Out] {
	return buildConfirmed(effect.Write, desc, f, taking(asConfirmedWrite, f), confirm, applyOpts(opts))
}

func Destructive[In, Loaded, Out any](
	desc string,
	f func(*holon.Confirmed[Loaded], In) (Out, error),
	confirm func(context.Context, In) (holon.Prompt[Loaded], error),
	opts ...DestructiveOption,
) *Func[In, Out] {
	return buildConfirmed(effect.Destructive, desc, f, f, confirm, applyOpts(opts))
}

func Destructive0[Loaded, Out any](
	desc string,
	f func(*holon.Confirmed[Loaded]) (Out, error),
	confirm func(context.Context) (holon.Prompt[Loaded], error),
	opts ...DestructiveOption,
) *Func[holon.NoInput, Out] {
	return buildConfirmed(effect.Destructive, desc, f, wrap0(f), wrap0(confirm), applyOpts(opts))
}

func DestructiveWithoutConfirm[In, Out any](
	desc string,
	f func(holon.DestructiveContext, In) (Out, error),
	opts ...DestructiveOption,
) *Func[In, Out] {
	return buildPlain(effect.Destructive, desc, f, taking(asDestructive, f), applyOpts(opts))
}

func Destructive0WithoutConfirm[Out any](
	desc string,
	f func(holon.DestructiveContext) (Out, error),
	opts ...DestructiveOption,
) *Func[holon.NoInput, Out] {
	return buildPlain(effect.Destructive, desc, f, taking(asDestructive, wrap0(f)), applyOpts(opts))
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

func buildTool[Out any](app *holon.App, name, desc string, does effect.Effect, outputKind string, hasConfirm bool, cfg config) (*mcp.Tool, error) {
	trimmedDesc := strings.TrimSpace(desc)
	if trimmedDesc == "" {
		return nil, fmt.Errorf("holon: %s requires a non-empty description", name)
	}
	for _, v := range cfg.pageVisibility {
		if v != "model" && v != "app" {
			return nil, fmt.Errorf("holon: %s invalid page visibility %q (expected \"model\" or \"app\")", name, v)
		}
	}
	if cfg.page && !app.HasPage() {
		return nil, fmt.Errorf("holon: %s enables WithPage(), but AppConfig.Page and PageDir are unset", name)
	}
	if cfg.contentType != nil && cfg.contentType != reflect.TypeFor[Out]() {
		return nil, fmt.Errorf("holon: %s WithContent expects %v, got %v", name, reflect.TypeFor[Out](), cfg.contentType)
	}

	meta := mcp.Meta{}
	for k, v := range cfg.meta {
		if k == fnMetaKey || k == "ui" && cfg.page {
			return nil, fmt.Errorf("holon: %s WithMeta cannot set reserved key %q", name, k)
		}
		meta[k] = v
	}
	meta[fnMetaKey] = map[string]any{"effect": does.String(), "output": outputKind, "confirm": hasConfirm}
	if cfg.page {
		ui := map[string]any{"resourceUri": app.PageURI()}
		if len(cfg.pageVisibility) > 0 {
			ui["visibility"] = cfg.pageVisibility
		}
		meta["ui"] = ui
	}

	ann := &mcp.ToolAnnotations{ReadOnlyHint: does == effect.Read, IdempotentHint: cfg.idempotent}
	if does != effect.Read {
		d := does == effect.Destructive
		ann.DestructiveHint = &d
	}
	return &mcp.Tool{
		Name:        name,
		Title:       cfg.title,
		Description: trimmedDesc,
		Annotations: ann,
		Meta:        meta,
	}, nil
}

func decodeAndValidate[In any](validateRaw func(json.RawMessage) error, raw json.RawMessage) (In, *mcp.CallToolResult) {
	var in In
	if err := validateRaw(raw); err != nil {
		return in, holon.ErrorResult("Input validation error: "+err.Error(), nil)
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return in, holon.ErrorResult("Input validation error: "+err.Error(), nil)
	}
	if v, ok := any(&in).(holon.Validator); ok {
		if err := v.Validate(); err != nil {
			if te, ok := errors.AsType[*holon.ToolError](err); ok {
				return in, holon.ErrorResult(te.Message, te.Data)
			}
			return in, holon.ErrorResult("Input validation error: "+err.Error(), nil)
		}
	}
	return in, nil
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

type finishFn[Out any] func(context.Context, Out, error) (*mcp.CallToolResult, error)

func registerFunc[In, Out any](
	does effect.Effect,
	desc string,
	nameSrc any,
	hasConfirm bool,
	cfg config,
	errMsg string,
	invoke func(*holon.App, string, context.Context, *mcp.CallToolRequest, In, finishFn[Out]) (*mcp.CallToolResult, error),
) *Func[In, Out] {
	name := cmp.Or(cfg.name, inferFuncName(nameSrc))
	return &Func[In, Out]{
		name: name,
		register: func(app *holon.App) error {
			if errMsg != "" {
				return fmt.Errorf("holon: %s %s", name, errMsg)
			}
			inSchema, validateRaw, err := inputSchema[In](name)
			if err != nil {
				return err
			}
			outputKind, outSchema, err := outputSchema[Out](name)
			if err != nil {
				return err
			}
			tool, err := buildTool[Out](app, name, desc, does, outputKind, hasConfirm, cfg)
			if err != nil {
				return err
			}
			tool.InputSchema, tool.OutputSchema = inSchema, outSchema

			finish := func(ctx context.Context, out Out, callErr error) (*mcp.CallToolResult, error) {
				if callErr != nil {
					return app.HandleError(ctx, name, callErr), nil
				}
				packed, err := packSuccess(out, outputKind, cfg.contentFn)
				if err != nil {
					return app.HandleError(ctx, name, err), nil
				}
				return packed, nil
			}
			app.Server().AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (res *mcp.CallToolResult, err error) {
				defer func() {
					if r := recover(); r != nil {
						res, err = app.HandleError(ctx, name, fmt.Errorf("panic: %v", r)), nil
					}
				}()
				if len(req.Params.Arguments) == 0 {
					req.Params.Arguments = json.RawMessage("{}")
				}
				in, bad := decodeAndValidate[In](validateRaw, req.Params.Arguments)
				if bad != nil {
					return bad, nil
				}
				return invoke(app, name, ctx, req, in, finish)
			})
			return nil
		},
	}
}

func buildPlain[In, Out any](does effect.Effect, desc string, nameSrc any, handler func(context.Context, In) (Out, error), cfg config) *Func[In, Out] {
	errMsg := ""
	if handler == nil {
		errMsg = "requires a non-nil handler"
	}
	return registerFunc[In, Out](does, desc, nameSrc, false, cfg, errMsg,
		func(_ *holon.App, name string, ctx context.Context, _ *mcp.CallToolRequest, in In, finish finishFn[Out]) (*mcp.CallToolResult, error) {
			out, err := handler(effect.Run(ctx, name, does), in)
			return finish(ctx, out, err)
		})
}

func buildConfirmed[In, Loaded, Out any](
	does effect.Effect,
	desc string,
	nameSrc any,
	handler func(*holon.Confirmed[Loaded], In) (Out, error),
	confirm func(context.Context, In) (holon.Prompt[Loaded], error),
	cfg config,
) *Func[In, Out] {
	errMsg := ""
	if handler == nil || confirm == nil {
		errMsg = "requires non-nil handler and confirm callback"
	}
	return registerFunc[In, Out](does, desc, nameSrc, true, cfg, errMsg,
		func(app *holon.App, name string, ctx context.Context, req *mcp.CallToolRequest, in In, finish finishFn[Out]) (*mcp.CallToolResult, error) {
			prompt, err := confirm(effect.Run(ctx, name+"'s confirm", effect.Read), in)
			if err != nil {
				return app.HandleError(ctx, name, err), nil
			}
			return holon.RunConfirmed(app, effect.Run(ctx, name, does), name, req, prompt, func(confirmed *holon.Confirmed[Loaded]) (*mcp.CallToolResult, error) {
				out, err := handler(confirmed, in)
				return finish(ctx, out, err)
			})
		})
}
