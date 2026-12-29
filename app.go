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
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
	"github.com/holon-sh/sdk-go/internal/file"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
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
	reservedNames = map[string]bool{
		"__proto__":            true,
		"constructor":          true,
		"events":               true,
		"hasOwnProperty":       true,
		"isPrototypeOf":        true,
		"propertyIsEnumerable": true,
		"prototype":            true,
		"resources":            true,
		"tasks":                true,
		"then":                 true,
		"toJSON":               true,
		"toLocaleString":       true,
		"toString":             true,
		"tools":                true,
		"valueOf":              true,
	}
)

// ToolError is the only error of a function whose message and optional Data are returned to callers.
// All other errors and panics are redacted behind a logged correlation UUID.
type ToolError struct {
	// Message tells callers what went wrong.
	Message string
	// Data is returned to callers with the message.
	Data any
	// Cause is written to the app's logs and never returned to callers.
	Cause error
}

func (e *ToolError) Error() string { return e.Message }
func (e *ToolError) Unwrap() error { return e.Cause }

// AppConfig configures an app made by [NewApp]. Omitted Name, Version, Description, Title, and WebsiteURL are filled
// from server.json: the nearest one in or above the directory of the source file that calls NewApp, within its module,
// or else the one in the working directory. An app built with -trimpath, or run without its source, finds only the
// second.
type AppConfig struct {
	// Name identifies the app in the form namespace/name, such as com.example/orders, in at most 200 bytes.
	Name string
	// Version is the app's version. It must not be blank.
	Version string
	// Description says what the app does, in 1 to 100 characters. It must not be blank.
	Description string
	// Title is an optional display name for the app.
	Title string
	// WebsiteURL is an optional link to the app's website.
	WebsiteURL string
	// Instructions optionally tell the clients that connect how to use the app.
	Instructions string
	// Page holds the app's built page, typically an embedded build directory. Its mcp/index.html, or else index.html,
	// is the MCP App view ui://page, and its web directory, or else its root, answers GET and HEAD requests outside the
	// MCP endpoint. If it has no mcp/index.html, index.html or web directory but its dist directory has one, dist is
	// used in its place. Set at most one of Page and PageDir.
	Page fs.FS
	// PageDir is a directory laid out as Page is, except that a dist directory in it is not used in its place. It is
	// read at each request, so it can be built after the app starts. A relative path is resolved against the working
	// directory.
	PageDir string
	// FrontendOptions configure how the page's files are served, such as [WithFallback].
	FrontendOptions []FrontendOption
	// ConfirmWithin is how long the answer to a confirmation counts, however often it is sent. It is 5 minutes if unset.
	ConfirmWithin time.Duration
}

// App wraps an *mcp.Server with typed Holon functions, tasks, events, optional UI page serving, and confirmation
// sealing. Make one with [NewApp]; the zero value is not usable.
type App struct {
	// Fn declares the functions the app offers.
	Fn Fn

	mu            sync.Mutex
	err           error
	server        *mcp.Server
	declared      sync.Map // *offered or *eventSource by name
	changes       notices
	frontend      frontendConfig
	hmacKey       []byte
	confirmWithin time.Duration
}

// NewApp validates cfg, registers any UI page, and returns the configured App. Any configuration or declaration error
// is accumulated on the App, available from [App.Err] and returned immediately by [App.Serve].
func NewApp(cfg AppConfig) *App {
	app := new(App)
	app.Fn = Fn{app}

	_, callerFile, _, _ := runtime.Caller(1)
	app.record(validateAppConfig(&cfg, callerFile))
	within := cmp.Or(cfg.ConfirmWithin, defaultConfirmWithin)

	key := make([]byte, 32)
	rand.Read(key)

	var pageFiles fs.FS
	if cfg.Page != nil {
		pageFiles = cfg.Page
		if !hasPage(cfg.Page) {
			if dist, err := fs.Sub(cfg.Page, "dist"); err == nil && hasPage(dist) {
				pageFiles = dist
			}
		}
	} else if cfg.PageDir != "" {
		pageFiles = directory(cfg.PageDir)
	}
	site := makeFrontend(pageFiles, cfg.FrontendOptions)

	serverOpts := &mcp.ServerOptions{
		Instructions: cfg.Instructions,
		Capabilities: &mcp.ServerCapabilities{
			Resources: &mcp.ResourceCapabilities{ListChanged: true, Subscribe: true}, // Even without a page, for changesURI.
		},
		SubscribeHandler:   func(context.Context, *mcp.SubscribeRequest) error { return nil },
		UnsubscribeHandler: func(context.Context, *mcp.UnsubscribeRequest) error { return nil },
	}
	if site.files != nil {
		serverOpts.Capabilities.AddExtension(uiExtension, nil)
	}

	srv := mcp.NewServer(&mcp.Implementation{
		Name:        cfg.Name,
		Version:     cfg.Version,
		Description: cfg.Description,
		Title:       cfg.Title,
		WebsiteURL:  cfg.WebsiteURL,
	}, serverOpts)
	app.server, app.frontend, app.hmacKey, app.confirmWithin = srv, site, key, within

	srv.AddReceivingMiddleware(app.middleware)
	app.record(errors.Join(
		mcp.AddReceivingCustomMethod(srv, "tasks/get", app.getTask),
		mcp.AddReceivingCustomMethod(srv, "tasks/cancel", app.cancelTask),
		mcp.AddReceivingCustomMethod(srv, "tasks/update", app.updateTask),
		mcp.AddReceivingCustomMethod(srv, "events/list", app.listEvents),
		mcp.AddReceivingCustomMethod(srv, "events/poll", app.pollEvents),
	))

	if site.files != nil {
		srv.AddResource(&mcp.Resource{URI: pageURI, Name: "Page", MIMEType: pageMIMEType},
			func(ctx context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
				page, err := fs.ReadFile(site.files, "mcp/index.html")
				if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
					page, err = fs.ReadFile(site.files, "index.html")
				}
				if err != nil {
					message := "The app's page has not been built."
					if !errors.Is(err, fs.ErrNotExist) {
						slog.ErrorContext(ctx, pageURI+" failed", "cause", fmt.Sprintf("%.4096v", err))
						message = "The app's page could not be read. The app's logs have the cause."
					}
					return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: message}
				}
				return &mcp.ReadResourceResult{
					Contents: []*mcp.ResourceContents{{URI: pageURI, MIMEType: pageMIMEType, Text: string(page)}},
				}, nil
			})
	}

	return app
}

func readPageView(ctx context.Context, uri, rawQuery, socket string) (*mcp.ReadResourceResult, error) {
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Invalid page query."}
	}
	target := (&url.URL{Scheme: "http", Host: "page", Path: "/view", RawQuery: vals.Encode()}).String()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Invalid page query."}
	}
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		slog.ErrorContext(ctx, pageURI+" dev view failed", "cause", fmt.Sprintf("%.4096v", err))
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "The development page server is unavailable."}
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		slog.ErrorContext(ctx, pageURI+" dev view failed", "status", resp.StatusCode)
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "The development page server is unavailable."}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		slog.ErrorContext(ctx, pageURI+" dev view failed", "cause", fmt.Sprintf("%.4096v", err))
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "The development page server is unavailable."}
	}
	return &mcp.ReadResourceResult{
		Cacheable: mcp.Cacheable{TTLMs: 0, CacheScope: "private"},
		Contents: []*mcp.ResourceContents{{
			URI:      uri,
			MIMEType: protocol.MIMEApplicationJSON,
			Text:     string(body),
		}},
	}, nil
}

func validateAppConfig(cfg *AppConfig, callerFile string) error {
	if err := applyServerDefaults(cfg, callerFile); err != nil {
		return err
	}
	switch {
	case len(cfg.Name) > 200 || !serverNameRe.MatchString(cfg.Name):
		return fmt.Errorf("holon: AppConfig.Name %q must match namespace/name and be at most 200 bytes", cfg.Name)
	case strings.TrimSpace(cfg.Version) == "":
		return errors.New("holon: AppConfig.Version must be non-empty")
	case strings.TrimSpace(cfg.Description) == "" || utf8.RuneCountInString(cfg.Description) > 100:
		return errors.New("holon: AppConfig.Description must be 1 to 100 runes")
	case cfg.Page != nil && cfg.PageDir != "":
		return errors.New("holon: set either AppConfig.Page or AppConfig.PageDir, not both")
	case cmp.Or(cfg.ConfirmWithin, defaultConfirmWithin) < time.Second:
		return errors.New("holon: AppConfig.ConfirmWithin must be at least 1s")
	}
	return nil
}

// Err returns any configuration or declaration error accumulated on the App.
func (a *App) Err() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.err
}

// record adds err to what [App.Err] returns, unless it is nil.
func (a *App) record(err error) {
	a.mu.Lock()
	a.err = errors.Join(a.err, err)
	a.mu.Unlock()
}

func checkDecl(kind, name, description string) error {
	switch {
	case !toolNameRe.MatchString(name):
		return fmt.Errorf("holon: invalid %s name %q", kind, name)
	case reservedNames[name]:
		return fmt.Errorf("holon: %s name %q is reserved", kind, name)
	case strings.TrimSpace(description) == "":
		return fmt.Errorf("holon: %s requires a non-empty description", name)
	}
	return nil
}

// claim keeps declared, an *offered or *eventSource, under a name that nothing else has.
func (a *App) claim(name string, declared any) error {
	if _, taken := a.declared.LoadOrStore(name, declared); taken {
		return fmt.Errorf("holon: duplicate name %q", name)
	}
	return nil
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func findServerJSON(cwd, callerFile string) string {
	if filepath.IsAbs(callerFile) && isRegularFile(callerFile) {
		for dir := filepath.Dir(callerFile); ; dir = filepath.Dir(dir) {
			if candidate := filepath.Join(dir, "server.json"); isRegularFile(candidate) {
				return candidate
			}
			if _, err := os.Lstat(filepath.Join(dir, "go.mod")); err == nil {
				break
			}
			if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil || filepath.Dir(dir) == dir {
				break
			}
		}
	}
	if candidate := filepath.Join(cwd, "server.json"); isRegularFile(candidate) {
		return candidate
	}
	return ""
}

func applyServerDefaults(cfg *AppConfig, callerFile string) error {
	if cfg.Name != "" && cfg.Version != "" && cfg.Description != "" && cfg.Title != "" && cfg.WebsiteURL != "" {
		return nil
	}
	path := findServerJSON(".", callerFile)
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("holon: read %s: %w", path, err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("holon: %s: %w", path, err)
	}
	if raw == nil {
		return fmt.Errorf("holon: %s must contain a JSON object", path)
	}
	field := func(key string) string {
		s, _ := raw[key].(string)
		return strings.TrimSpace(s)
	}
	cfg.Name = cmp.Or(cfg.Name, field("name"))
	cfg.Version = cmp.Or(cfg.Version, field("version"))
	cfg.Description = cmp.Or(cfg.Description, field("description"))
	cfg.Title = cmp.Or(cfg.Title, field("title"))
	cfg.WebsiteURL = cmp.Or(cfg.WebsiteURL, field("websiteUrl"))
	return nil
}

func (a *App) middleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if err := a.Err(); err != nil {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: err.Error()}
		}
		switch method {
		case "resources/subscribe", "resources/unsubscribe":
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound}
		case "events/poll", "tasks/get", "tasks/cancel", "tasks/update":
			if !mcp.HasParams(req) {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: method + " needs params"}
			}
		}
		about := ""
		switch params := req.GetParams().(type) {
		case *taskParams:
			about = params.TaskID
		case *pollEventsParams:
			about = params.Name
		}
		// Holon decides by the Mcp-Name header whose access rule applies.
		if http := req.GetExtra(); about != "" && http != nil && nameIn(http.Header) != about {
			return nil, &jsonrpc.Error{Code: mcp.CodeHeaderMismatch, Message: "Mcp-Name header does not match the request's body"}
		}
		if params, isTask := req.GetParams().(*taskParams); isTask {
			client := req.(interface {
				ClientCapabilities() *mcp.ClientCapabilities
			}).ClientCapabilities()
			if client == nil || client.Extensions[tasksExtension] == nil {
				required := json.RawMessage(`{"requiredCapabilities":{"extensions":{"` + tasksExtension + `":{}}}}`)
				return nil, &jsonrpc.Error{Code: mcp.CodeMissingRequiredClientCapabilities, Message: "The client does not support MCP tasks", Data: required}
			}
			params.client = client
		}
		if method == "resources/read" && a.frontend.files != nil {
			if params, ok := req.GetParams().(*mcp.ReadResourceParams); ok && params != nil {
				if rawQuery, hasQuery := strings.CutPrefix(params.URI, pageURI+"?"); hasQuery &&
					os.Getenv(runtimecontract.PageDevURLEnv) != "" {
					if socket := os.Getenv(runtimecontract.PageSocketEnv); socket != "" {
						return readPageView(ctx, params.URI, rawQuery, socket)
					}
				}
			}
		}
		result, err := next(ctx, method, req)
		if err != nil {
			return nil, err
		}
		switch r := result.(type) {
		case *mcp.InitializeResult:
			if r != nil && r.Capabilities.Resources != nil {
				r.Capabilities.Resources.Subscribe = false
			}
		case *mcp.DiscoverResult:
			if largest := a.maxInlineBytes(); largest > 0 {
				r.Capabilities.AddExtension(file.Extension, map[string]any{"maxInlineBytes": largest})
			}
			for _, declared := range a.declared.Range {
				if function, ok := declared.(*offered); !ok {
					r.Capabilities.AddExtension(eventsExtension, nil)
				} else if function.jobs != nil {
					r.Capabilities.AddExtension(tasksExtension, nil)
				}
			}
		case *mcp.CallToolResult:
			if task, ok := r.StructuredContent.(*taskWire); ok {
				return task, nil
			}
		case *mcp.ListToolsResult:
			r.Tools = a.fitted(r.Tools, req.(*mcp.ListToolsRequest).ClientCapabilities())
		}
		return result, nil
	}
}

// Server returns the underlying *mcp.Server for direct mcp.AddTool, AddResource, and AddPrompt interop. Callers see the
// errors of tools added to it as they are. A tool added under a function's name replaces the function, and the reverse.
func (a *App) Server() *mcp.Server { return a.server }

// Handler returns the HTTP handler serving /mcp, /mcp/<app>, and any configured page assets. It panics if the App has
// accumulated any configuration or declaration error.
//
// With platform set, it takes who made a request from the Txn-Token and X-Holon-Caller headers without verifying them.
// Set it only in a test, or where every request arrives through Holon's waypoint, which replaces any Txn-Token or
// X-Holon-* header a client sent. [Serve] assumes that when HOLON_PLATFORM is 1. Without platform the headers are
// ignored and [Context] returns the zero [RequestContext].
func (a *App) Handler(platform bool) http.Handler {
	if err := a.Err(); err != nil {
		panic(err)
	}
	return newHandler(a.server, platform, a.frontend, a.Err)
}

// Serve serves the app, with any page it has, as the package's [Serve] does: on HOST and PORT, until ctx ends or the
// process receives SIGTERM. If the App has any configuration or declaration error, Serve returns it immediately.
func (a *App) Serve(ctx context.Context) error {
	if err := a.Err(); err != nil {
		return err
	}
	return Serve(ctx, a.server, func(o *options) { o.frontend, o.checkErr = a.frontend, a.Err })
}

func hasRegular(files fs.FS, name string) bool {
	info, err := fs.Stat(files, name)
	return err == nil && info.Mode().IsRegular()
}

func hasPage(files fs.FS) bool {
	if hasRegular(files, "mcp/index.html") || hasRegular(files, "index.html") {
		return true
	}
	info, err := fs.Stat(files, "web")
	return err == nil && info.IsDir()
}

func handler(tool string, run mcp.ToolHandler) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (result *mcp.CallToolResult, err error) {
		defer func() {
			if r := recover(); r != nil {
				result, err = failure(ctx, tool, fmt.Errorf("panic: %v\n%s", r, debug.Stack()))
			}
		}()
		if len(req.Params.Arguments) == 0 || string(req.Params.Arguments) == "null" {
			req.Params.Arguments = json.RawMessage("{}")
		}
		if result, err = run(ctx, req); err != nil {
			return failure(ctx, tool, err)
		}
		return result, nil
	}
}

// failure answers a call that ended with err: the function's own refusal, a [ToolError], as a result, and anything else
// as a protocol error, so that who watches the function or serves its events tries again.
func failure(ctx context.Context, tool string, err error) (*mcp.CallToolResult, error) {
	shown, _ := errors.AsType[*ToolError](err)
	asks, _ := errors.AsType[*jsonrpc.Error](err)
	var problem struct{ Type string }
	if shown == nil && asks != nil && json.Unmarshal(asks.Data, &problem) == nil && strings.HasPrefix(problem.Type, "https://holonlabs.ai/problems/") {
		shown = &ToolError{Message: asks.Message, Cause: err}
	}
	switch {
	case shown != nil:
		if shown.Cause != nil {
			slog.WarnContext(ctx, tool+" refused", "message", shown.Message, "cause", fmt.Sprintf("%.4096v", shown.Cause))
		}
	case ctx.Err() != nil:
		shown = &ToolError{Message: tool + " was cancelled."}
	default:
		ref := uuid.New()
		slog.ErrorContext(ctx, tool+" failed", "reference", ref, "cause", fmt.Sprintf("%.4096v", err))
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: fmt.Sprintf("%s failed. The app's logs have the cause, under %s.", tool, ref)}
	}
	return &mcp.CallToolResult{
		IsError:           true,
		Content:           []mcp.Content{&mcp.TextContent{Text: shown.Message}},
		StructuredContent: shown.Data,
	}, nil
}

func (a *App) confirmSeal(ctx context.Context, until int64, tool string, question Question, args json.RawMessage) (string, error) {
	who := Context(ctx)
	principal, caller := cmp.Or(who.Principal, &Principal{}), cmp.Or(who.Caller, &Caller{})
	bound, err := json.Marshal([]any{
		until, tool, question.text, question.typing, question.typed, args,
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

func (a *App) confirm(ctx context.Context, req *mcp.CallToolRequest, question Question) (*mcp.CallToolResult, error) {
	if question == (Question{}) {
		return nil, nil
	}
	tool := req.Params.Name
	question.text = strings.TrimSpace(question.text)
	if question.text == "" {
		return nil, fmt.Errorf("holon: %s confirm returned empty question", tool)
	}
	form := map[string]any{"type": "object", "properties": map[string]any{}}
	if question.typing {
		if strings.TrimSpace(question.typed) == "" {
			return nil, fmt.Errorf("holon: %s confirm returned empty text to type", tool)
		}
		form["properties"] = map[string]any{"confirmation": map[string]any{"type": "string", "title": "Type " + question.typed + " to confirm"}}
		form["required"] = []string{"confirmation"}
	}
	now := time.Now()
	if answer, _ := req.Params.InputResponses["confirm"].(*mcp.ElicitResult); answer != nil {
		var until int64
		fmt.Sscanf(req.Params.RequestState, "%d.", &until)
		asked, _ := a.confirmSeal(ctx, until, tool, question, req.Params.Arguments)
		if until >= now.UnixMilli() && hmac.Equal([]byte(req.Params.RequestState), []byte(asked)) {
			if question.typing && answer.Content["confirmation"] != question.typed {
				return nil, &ToolError{Message: tool + " was not confirmed, so it did nothing. Type " + question.typed + " to confirm."}
			}
			return nil, ctx.Err()
		}
	}
	if !shows(req.ClientCapabilities(), "form") {
		return nil, &ToolError{Message: tool + " asks its caller to confirm first, which this client cannot do."}
	}
	state, err := a.confirmSeal(ctx, now.Add(a.confirmWithin).UnixMilli(), tool, question, req.Params.Arguments)
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{
		InputRequests: mcp.InputRequestMap{
			"confirm": &mcp.ElicitParams{Mode: "form", Message: question.text, RequestedSchema: form},
		},
		RequestState: state,
	}, nil
}
