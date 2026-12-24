package holon

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/holon-sh/sdk-go/internal/effect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	uiExtension          = "io.modelcontextprotocol/ui"
	pageURI              = "ui://page"
	pageMIMEType         = "text/html;profile=mcp-app"
	confirmMetaKey       = "sh.holon/confirm"
	confirmSealPrefix    = "holon-confirm."
	defaultConfirmWithin = 5 * time.Minute
)

var (
	serverNameRe  = regexp.MustCompile(`^[a-zA-Z0-9.-]+/[a-zA-Z0-9._-]+$`)
	toolNameRe    = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
	logSanitizer  = strings.NewReplacer("\n", `\n`, "\r", `\r`)
	reservedNames = map[string]bool{
		"__proto__":            true,
		"constructor":          true,
		"hasOwnProperty":       true,
		"isPrototypeOf":        true,
		"propertyIsEnumerable": true,
		"prototype":            true,
		"then":                 true,
		"toJSON":               true,
		"toLocaleString":       true,
		"toString":             true,
		"valueOf":              true,
	}
)

// NoInput represents an empty input object (`additionalProperties: false`) for zero-argument functions.
type NoInput struct{}

// NoOutput represents a function that returns no structured output (`output: "void"`).
type NoOutput struct{}

// Validator may be implemented by an input struct (value or pointer receiver) for cross-field validation.
type Validator interface {
	Validate() error
}

// Function is implemented by typed function descriptors from package fn.
type Function interface {
	Name() string
	Register(app *App) error
}

// WriteContext is the context of a running write or destructive function. Go code that takes one, such as a store's
// method, can be called from those and not from a read function or a confirmation callback.
type WriteContext interface {
	context.Context
	effect.Writer
}

// DestructiveContext is the context of a running destructive function. Go code that takes one can be called only from
// those.
type DestructiveContext interface {
	WriteContext
	effect.Destroyer
}

type (
	mayWrite   = effect.MayWrite
	mayDestroy = effect.MayDestroy
)

// ConfirmedWrite is the WriteContext of a function whose caller confirmed it. It carries what the confirmation callback
// loaded.
type ConfirmedWrite[T any] struct {
	mayWrite
	ctx    context.Context
	sealed bool
	data   T
}

// Confirmed is the DestructiveContext of a function whose caller confirmed it. It carries what the confirmation callback
// loaded.
type Confirmed[T any] struct {
	ConfirmedWrite[T]
	mayDestroy
}

var _ DestructiveContext = (*Confirmed[struct{}])(nil)

func (c *ConfirmedWrite[T]) mustValid() {
	if c == nil || !c.sealed || c.ctx == nil {
		panic("holon: unsealed Confirmed token")
	}
}

func (c *ConfirmedWrite[T]) Deadline() (time.Time, bool) { c.mustValid(); return c.ctx.Deadline() }
func (c *ConfirmedWrite[T]) Done() <-chan struct{}       { c.mustValid(); return c.ctx.Done() }
func (c *ConfirmedWrite[T]) Err() error                  { c.mustValid(); return c.ctx.Err() }
func (c *ConfirmedWrite[T]) Value(key any) any           { c.mustValid(); return c.ctx.Value(key) }

// Data returns the value loaded and authorized by the confirmation callback.
func (c *ConfirmedWrite[T]) Data() T { c.mustValid(); return c.data }

// Principal returns a defensive copy of the authenticated principal for the confirmed call.
func (c *ConfirmedWrite[T]) Principal() *Principal { c.mustValid(); return Context(c.ctx).Principal }

// Caller returns a defensive copy of the calling app and session for the confirmed call.
func (c *ConfirmedWrite[T]) Caller() *Caller { c.mustValid(); return Context(c.ctx).Caller }

// Prompt pairs a confirmation question with the value loaded during confirmation.
type Prompt[T any] struct {
	question string
	data     T
}

// Ask constructs a confirmation prompt carrying data to the confirmed handler via *Confirmed[T].
func Ask[T any](question string, data T) Prompt[T] {
	return Prompt[T]{question: question, data: data}
}

func (p Prompt[T]) Question() string { return p.question }
func (p Prompt[T]) Data() T          { return p.data }

// ToolError is the only error whose message and optional Data are returned to callers.
// All other errors and panics are redacted behind a logged correlation UUID.
type ToolError struct {
	Message string
	Data    any
	Cause   error
}

func (e *ToolError) Error() string { return e.Message }
func (e *ToolError) Unwrap() error { return e.Cause }

// ToolErrorOption configures a ToolError.
type ToolErrorOption func(*ToolError)

// WithErrorData attaches structured error data returned in the tool error result.
func WithErrorData(data any) ToolErrorOption {
	return func(e *ToolError) { e.Data = data }
}

// WithCause records an internal cause logged to the app's Stderr without exposing it to callers.
func WithCause(err error) ToolErrorOption {
	return func(e *ToolError) { e.Cause = err }
}

// NewToolError constructs a caller-visible ToolError.
func NewToolError(message string, opts ...ToolErrorOption) *ToolError {
	e := &ToolError{Message: message}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// AppConfig configures a Holon application constructed by NewApp.
type AppConfig struct {
	Name            string
	Version         string
	Description     string
	Title           string
	WebsiteURL      string
	Instructions    string
	Page            fs.FS
	PageDir         string
	FrontendOptions []FrontendOption
	ConfirmWithin   time.Duration
	Functions       []Function
}

// App wraps an *mcp.Server with typed Holon functions, optional UI page serving, and confirmation sealing.
type App struct {
	server        *mcp.Server
	frontend      frontendConfig
	hmacKey       []byte
	confirmWithin time.Duration
	Stderr        io.Writer
}

// NewApp validates cfg, registers any UI page and typed functions, and returns the configured App.
func NewApp(cfg AppConfig) (*App, error) {
	if len(cfg.Name) > 200 || !serverNameRe.MatchString(cfg.Name) {
		return nil, fmt.Errorf("holon: AppConfig.Name %q must match namespace/name and be at most 200 bytes", cfg.Name)
	}
	if strings.TrimSpace(cfg.Version) == "" {
		return nil, errors.New("holon: AppConfig.Version must be non-empty")
	}
	if n := utf8.RuneCountInString(cfg.Description); strings.TrimSpace(cfg.Description) == "" || n < 1 || n > 100 {
		return nil, errors.New("holon: AppConfig.Description must be 1 to 100 runes")
	}
	if cfg.Page != nil && cfg.PageDir != "" {
		return nil, errors.New("holon: set either AppConfig.Page or AppConfig.PageDir, not both")
	}
	within := cmp.Or(cfg.ConfirmWithin, defaultConfirmWithin)
	if within < time.Second {
		return nil, errors.New("holon: AppConfig.ConfirmWithin must be at least 1s")
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}

	fe := frontendConfig{dir: cfg.PageDir}
	if cfg.Page != nil {
		fe.fsys = unwrapPageFS(cfg.Page)
	}
	for _, opt := range cfg.FrontendOptions {
		if opt != nil {
			opt(&fe)
		}
	}

	serverOpts := &mcp.ServerOptions{Instructions: cfg.Instructions}
	if fe.enabled() {
		caps := &mcp.ServerCapabilities{}
		caps.AddExtension(uiExtension, nil)
		serverOpts.Capabilities = caps
	}

	srv := mcp.NewServer(&mcp.Implementation{
		Name:        cfg.Name,
		Version:     cfg.Version,
		Description: cfg.Description,
		Title:       cfg.Title,
		WebsiteURL:  cfg.WebsiteURL,
	}, serverOpts)

	app := &App{
		server:        srv,
		frontend:      fe,
		hmacKey:       key,
		confirmWithin: within,
		Stderr:        os.Stderr,
	}

	if fe.enabled() {
		srv.AddResource(&mcp.Resource{URI: pageURI, Name: "Page", MIMEType: pageMIMEType},
			func(_ context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
				var (
					data []byte
					err  = fs.ErrNotExist
				)
				app.frontend.withFS(func(fsys fs.FS) {
					if fsys != nil {
						data, err = fs.ReadFile(fsys, "index.html")
					}
				})
				if err != nil {
					return nil, errors.New("The app's page has not been built.")
				}
				return &mcp.ReadResourceResult{
					Contents: []*mcp.ResourceContents{{URI: pageURI, MIMEType: pageMIMEType, Text: string(data)}},
				}, nil
			})
	}

	seen := make(map[string]bool, len(cfg.Functions))
	for _, f := range cfg.Functions {
		if f == nil {
			return nil, errors.New("holon: nil Function in AppConfig.Functions")
		}
		name := f.Name()
		if name == "" {
			return nil, errors.New("holon: anonymous function requires fn.WithName(...)")
		}
		if !toolNameRe.MatchString(name) {
			return nil, fmt.Errorf("holon: invalid function name %q", name)
		}
		if reservedNames[name] {
			return nil, fmt.Errorf("holon: function name %q is reserved", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("holon: duplicate function name %q", name)
		}
		seen[name] = true
		if err := f.Register(app); err != nil {
			return nil, err
		}
	}

	return app, nil
}

// MustNewApp calls NewApp and panics on configuration error.
func MustNewApp(cfg AppConfig) *App {
	app, err := NewApp(cfg)
	if err != nil {
		panic(err)
	}
	return app
}

// Server returns the underlying *mcp.Server for direct mcp.AddTool, AddResource, and AddPrompt interop.
func (a *App) Server() *mcp.Server { return a.server }

// HasPage reports whether the application was configured with a UI page.
func (a *App) HasPage() bool { return a.frontend.enabled() }

// PageURI returns the MCP resource URI registered for the application's UI page.
func (a *App) PageURI() string { return pageURI }

// Handler returns the HTTP handler serving /mcp, /mcp/<app>, and any configured page assets.
func (a *App) Handler(platform bool) http.Handler {
	return newHandler(a.server, platform, a.frontend)
}

// Serve serves the application over HTTP until ctx ends or SIGTERM is received.
func (a *App) Serve(ctx context.Context) error {
	return Serve(ctx, a.server, withFrontendConfig(a.frontend))
}

func unwrapPageFS(fsys fs.FS) fs.FS {
	if info, err := fs.Stat(fsys, "index.html"); err == nil && info.Mode().IsRegular() {
		return fsys
	}
	if info, err := fs.Stat(fsys, "dist/index.html"); err == nil && info.Mode().IsRegular() {
		if sub, err := fs.Sub(fsys, "dist"); err == nil {
			return sub
		}
	}
	return fsys
}

// ErrorResult builds a tool error CallToolResult carrying msg and optional structured data.
func ErrorResult(msg string, data any) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError:           true,
		Content:           []mcp.Content{&mcp.TextContent{Text: msg}},
		StructuredContent: data,
	}
}

// HandleError converts an error returned by a tool or confirmation callback into a safe CallToolResult.
// ToolError messages pass through; all other errors are logged under a correlation UUID and redacted.
func (a *App) HandleError(ctx context.Context, tool string, err error) *mcp.CallToolResult {
	out := cmp.Or(a.Stderr, io.Writer(os.Stderr))
	if te, ok := errors.AsType[*ToolError](err); ok {
		if te.Cause != nil {
			fmt.Fprintf(out, "%s refused: %s\n  cause: %s\n", tool, sanitizeLogLine(te.Message), sanitizeLogLine(te.Cause.Error()))
		}
		return ErrorResult(te.Message, te.Data)
	}
	if ctx.Err() != nil {
		return ErrorResult(fmt.Sprintf("%s was cancelled.", tool), nil)
	}
	ref := randomUUID()
	fmt.Fprintf(out, "%s failed (%s)\n  %s\n", tool, ref, sanitizeLogLine(err.Error()))
	return ErrorResult(fmt.Sprintf("%s failed. The app's logs have the cause, under %s.", tool, ref), nil)
}

func sanitizeLogLine(s string) string {
	if len(s) > 4096 {
		s = s[:4096]
	}
	return logSanitizer.Replace(s)
}

func randomUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

type confirmBinding struct {
	Tool     string `json:"t"`
	ArgsHash string `json:"a"`
	QHash    string `json:"q"`
	WhoHash  string `json:"w"`
}

type sealedConfirmPayload struct {
	confirmBinding
	UntilMs int64 `json:"u"`
}

func sha256B64(b []byte) string {
	sum := sha256.Sum256(b)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// canonicalJSON canonicalizes raw JSON per [RFC 8785] (JCS) while preserving raw integer representation.
//
// [RFC 8785]: https://www.rfc-editor.org/rfc/rfc8785.html
func canonicalJSON(raw json.RawMessage) ([]byte, error) {
	v := jsontext.Value(bytes.TrimSpace(raw))
	if len(v) == 0 {
		return []byte("{}"), nil
	}
	v = slices.Clone(v)
	if err := v.Canonicalize(jsontext.CanonicalizeRawInts(false)); err != nil {
		return nil, err
	}
	return v, nil
}

func whoDigest(ctx context.Context) string {
	rc := Context(ctx)
	var tuple [6]string
	if rc.Principal != nil {
		tuple[0], tuple[1], tuple[2] = rc.Principal.Issuer, rc.Principal.Subject, rc.Principal.ClientID
		if len(bytes.TrimSpace(rc.Principal.Actor)) > 0 {
			if canon, err := canonicalJSON(rc.Principal.Actor); err == nil {
				tuple[3] = string(canon)
			} else {
				tuple[3] = string(rc.Principal.Actor)
			}
		}
	}
	if rc.Caller != nil {
		tuple[4], tuple[5] = rc.Caller.App, rc.Caller.Session
	}
	b, _ := json.Marshal(tuple)
	return sha256B64(b)
}

func (a *App) signSeal(enc string) string {
	mac := hmac.New(sha256.New, a.hmacKey)
	mac.Write([]byte(enc))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *App) mintConfirmSeal(p sealedConfirmPayload) string {
	body, _ := json.Marshal(p)
	enc := base64.RawURLEncoding.EncodeToString(body)
	return confirmSealPrefix + enc + "." + a.signSeal(enc)
}

func (a *App) verifyConfirmSeal(token string) (sealedConfirmPayload, bool) {
	rest, ok := strings.CutPrefix(token, confirmSealPrefix)
	if !ok {
		return sealedConfirmPayload{}, false
	}
	enc, sig, ok := strings.Cut(rest, ".")
	if !ok || enc == "" || !hmac.Equal([]byte(sig), []byte(a.signSeal(enc))) {
		return sealedConfirmPayload{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return sealedConfirmPayload{}, false
	}
	var p sealedConfirmPayload
	return p, json.Unmarshal(raw, &p) == nil
}

func extractConfirmResponse(req *mcp.CallToolRequest) (token, action string, ok bool) {
	if req == nil || req.Params == nil {
		return "", "", false
	}
	p := req.Params
	if p.RequestState != "" {
		if resp, ok := p.InputResponses["confirm"].(*mcp.ElicitResult); ok && resp != nil {
			return p.RequestState, resp.Action, true
		}
	}
	if m, ok := p.Meta[confirmMetaKey].(map[string]any); ok {
		tok, _ := m["token"].(string)
		if tok == "" {
			tok, _ = m["requestState"].(string)
		}
		if act, _ := m["action"].(string); tok != "" && act != "" {
			return tok, act, true
		}
	}
	return "", "", false
}

// RunConfirmed verifies confirmation for req against prompt and invokes run with a sealed *Confirmed[T]
// only after the client confirms the exact tool, raw wire arguments, question, principal, app, and session.
func RunConfirmed[T any](
	app *App,
	ctx context.Context,
	tool string,
	req *mcp.CallToolRequest,
	prompt Prompt[T],
	run func(*Confirmed[T]) (*mcp.CallToolResult, error),
) (*mcp.CallToolResult, error) {
	q := strings.TrimSpace(prompt.Question())
	if q == "" {
		return app.HandleError(ctx, tool, fmt.Errorf("holon: %s confirm returned empty question", tool)), nil
	}
	var rawArgs json.RawMessage
	if req != nil && req.Params != nil {
		rawArgs = req.Params.Arguments
	}
	canonArgs, err := canonicalJSON(rawArgs)
	if err != nil {
		return app.HandleError(ctx, tool, err), nil
	}
	binding := confirmBinding{
		Tool:     tool,
		ArgsHash: sha256B64(canonArgs),
		QHash:    sha256B64([]byte(q)),
		WhoHash:  whoDigest(ctx),
	}
	now := time.Now().UnixMilli()

	if tok, action, hasResp := extractConfirmResponse(req); hasResp {
		if sealed, valid := app.verifyConfirmSeal(tok); valid && sealed.UntilMs >= now && sealed.confirmBinding == binding {
			if action != "accept" {
				return ErrorResult(fmt.Sprintf("%s was not confirmed, so it did nothing.", tool), nil), nil
			}
			if ctx.Err() != nil {
				return ErrorResult(fmt.Sprintf("%s was cancelled.", tool), nil), nil
			}
			return run(&Confirmed[T]{ConfirmedWrite: ConfirmedWrite[T]{ctx: ctx, sealed: true, data: prompt.Data()}})
		}
	}

	state := app.mintConfirmSeal(sealedConfirmPayload{
		confirmBinding: binding,
		UntilMs:        now + app.confirmWithin.Milliseconds(),
	})
	return &mcp.CallToolResult{
		Meta: mcp.Meta{confirmMetaKey: map[string]any{"token": state, "question": q}},
		InputRequests: mcp.InputRequestMap{
			"confirm": &mcp.ElicitParams{
				Mode:            "form",
				Message:         q,
				RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{}},
			},
		},
		RequestState: state,
	}, nil
}
