package holon

import (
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
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/holon-sh/sdk-go/internal/effect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	uiExtension          = "io.modelcontextprotocol/ui"
	pageURI              = "ui://page"
	pageMIMEType         = "text/html;profile=mcp-app"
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
	callContext = context.Context
	mayWrite    = effect.MayWrite
	mayDestroy  = effect.MayDestroy
)

// ConfirmedWrite is the WriteContext of a function whose caller confirmed it. It carries what the confirmation callback
// loaded.
type ConfirmedWrite[T any] struct {
	callContext
	mayWrite
	data T
}

// Confirmed is the DestructiveContext of a function whose caller confirmed it. It carries what the confirmation callback
// loaded.
type Confirmed[T any] struct {
	mayDestroy
	ConfirmedWrite[T]
}

// Data returns the value loaded and authorized by the confirmation callback.
func (c *ConfirmedWrite[T]) Data() T {
	if c.callContext == nil {
		panic("holon: unsealed Confirmed token")
	}
	return c.data
}

// Prompt pairs a confirmation question with the value loaded during confirmation.
type Prompt[T any] struct {
	question string
	data     T
}

// Ask constructs a confirmation prompt carrying data to the confirmed handler via *Confirmed[T].
func Ask[T any](question string, data T) Prompt[T] {
	return Prompt[T]{question: question, data: data}
}

// ToolError is the only error whose message and optional Data are returned to callers.
// All other errors and panics are redacted behind a logged correlation UUID.
type ToolError struct {
	Message string
	// Data is returned to callers with the message.
	Data any
	// Cause is written to the app's logs and never returned to callers.
	Cause error
}

func (e *ToolError) Error() string { return e.Message }
func (e *ToolError) Unwrap() error { return e.Cause }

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
	if n := utf8.RuneCountInString(cfg.Description); strings.TrimSpace(cfg.Description) == "" || n > 100 {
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
	rand.Read(key)

	var site frontendConfig
	if cfg.Page != nil {
		site.files = unwrapPageFS(cfg.Page)
	} else if cfg.PageDir != "" {
		site.files = directory{root: cfg.PageDir}
	}
	for _, opt := range cfg.FrontendOptions {
		opt(&site)
	}

	serverOpts := &mcp.ServerOptions{Instructions: cfg.Instructions}
	if site.files != nil {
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
		frontend:      site,
		hmacKey:       key,
		confirmWithin: within,
		Stderr:        os.Stderr,
	}

	if site.files != nil {
		srv.AddResource(&mcp.Resource{URI: pageURI, Name: "Page", MIMEType: pageMIMEType},
			func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
				page, err := readPage(site.files)
				if err != nil {
					return nil, errors.New("The app's page has not been built.")
				}
				return &mcp.ReadResourceResult{
					Contents: []*mcp.ResourceContents{{URI: pageURI, MIMEType: pageMIMEType, Text: string(page)}},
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
func (a *App) HasPage() bool { return a.frontend.files != nil }

// PageURI returns the MCP resource URI registered for the application's UI page.
func (a *App) PageURI() string { return pageURI }

// Handler returns the HTTP handler serving /mcp, /mcp/<app>, and any configured page assets.
func (a *App) Handler(platform bool) http.Handler {
	return newHandler(a.server, platform, a.frontend)
}

// Serve serves the application over HTTP until ctx ends or SIGTERM is received.
func (a *App) Serve(ctx context.Context) error {
	return Serve(ctx, a.server, func(o *options) { o.frontend = a.frontend })
}

func readPage(files fs.FS) ([]byte, error) {
	if page, err := fs.ReadFile(files, "mcp/index.html"); err == nil {
		return page, nil
	}
	return fs.ReadFile(files, "index.html")
}

func hasPage(files fs.FS) bool {
	for _, name := range []string{"mcp/index.html", "index.html"} {
		if info, err := fs.Stat(files, name); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	info, err := fs.Stat(files, "web")
	return err == nil && info.IsDir()
}

func unwrapPageFS(files fs.FS) fs.FS {
	if hasPage(files) {
		return files
	}
	if dist, err := fs.Sub(files, "dist"); err == nil && hasPage(dist) {
		return dist
	}
	return files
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
	if te, ok := errors.AsType[*ToolError](err); ok {
		if te.Cause != nil {
			fmt.Fprintf(a.Stderr, "%s refused: %s\n  cause: %s\n", tool, sanitizeLogLine(te.Message), sanitizeLogLine(te.Cause.Error()))
		}
		return ErrorResult(te.Message, te.Data)
	}
	if ctx.Err() != nil {
		return ErrorResult(fmt.Sprintf("%s was cancelled.", tool), nil)
	}
	ref := uuid.New()
	fmt.Fprintf(a.Stderr, "%s failed (%s)\n  %s\n", tool, ref, sanitizeLogLine(err.Error()))
	return ErrorResult(fmt.Sprintf("%s failed. The app's logs have the cause, under %s.", tool, ref), nil)
}

func sanitizeLogLine(s string) string {
	if len(s) > 4096 {
		s = s[:4096]
	}
	return logSanitizer.Replace(s)
}

func (a *App) confirmSeal(ctx context.Context, until int64, tool, question string, args json.RawMessage) (string, error) {
	who := Context(ctx)
	principal, caller := cmp.Or(who.Principal, &Principal{}), cmp.Or(who.Caller, &Caller{})
	bound, err := json.Marshal([]any{
		until, tool, question, args,
		principal.Issuer, principal.Subject, principal.ClientID, principal.Actor, caller.App, caller.Session,
	})
	if err != nil {
		return "", err
	}
	// https://www.rfc-editor.org/rfc/rfc8785.html
	canonical := jsontext.Value(bound)
	if err := canonical.Canonicalize(jsontext.CanonicalizeRawInts(false)); err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, a.hmacKey)
	mac.Write(canonical)
	return fmt.Sprintf("%d.%s", until, base64.RawURLEncoding.EncodeToString(mac.Sum(nil))), nil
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
	question := strings.TrimSpace(prompt.question)
	if question == "" {
		return app.HandleError(ctx, tool, fmt.Errorf("holon: %s confirm returned empty question", tool)), nil
	}
	now := time.Now()
	state, err := app.confirmSeal(ctx, now.Add(app.confirmWithin).UnixMilli(), tool, question, req.Params.Arguments)
	if err != nil {
		return app.HandleError(ctx, tool, err), nil
	}
	if answer, _ := req.Params.InputResponses["confirm"].(*mcp.ElicitResult); answer != nil {
		var until int64
		fmt.Sscanf(req.Params.RequestState, "%d.", &until)
		asked, _ := app.confirmSeal(ctx, until, tool, question, req.Params.Arguments)
		if until >= now.UnixMilli() && hmac.Equal([]byte(req.Params.RequestState), []byte(asked)) {
			if answer.Action != "accept" {
				return ErrorResult(fmt.Sprintf("%s was not confirmed, so it did nothing.", tool), nil), nil
			}
			if ctx.Err() != nil {
				return ErrorResult(fmt.Sprintf("%s was cancelled.", tool), nil), nil
			}
			return run(&Confirmed[T]{ConfirmedWrite: ConfirmedWrite[T]{callContext: ctx, data: prompt.data}})
		}
	}
	return &mcp.CallToolResult{
		InputRequests: mcp.InputRequestMap{
			"confirm": &mcp.ElicitParams{
				Mode:            "form",
				Message:         question,
				RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{}},
			},
		},
		RequestState: state,
	}, nil
}
