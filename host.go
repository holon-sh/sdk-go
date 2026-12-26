package holon

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// markdownType is Markdown's media type with the charset that [RFC 7763 §2] requires.
	//
	// [RFC 7763 §2]: https://www.rfc-editor.org/rfc/rfc7763.html#section-2
	markdownType = "text/markdown; charset=utf-8"
	// shutdownTimeout is what Holon leaves a pod after SIGTERM, 55 of its 60 seconds, less the time to exit.
	shutdownTimeout = 50 * time.Second
	// cleanupTimeout is how long the functions of the calls that are cut then have to clean up.
	cleanupTimeout = 3 * time.Second
)

// Principal is the signed-in person or service that made a request.
type Principal struct {
	// Issuer is the identity provider that vouches for the principal. Neither it nor Subject is empty in a request's
	// Principal.
	Issuer string `json:"issuer"`
	// Subject is the principal's ID at Issuer. Another issuer may give the same ID to someone else, so compare both.
	Subject string `json:"subject"`
	// ClientID is the OAuth client the principal signed in through.
	ClientID string `json:"clientId"`
	// Scopes are the OAuth scopes the request was granted.
	Scopes []string `json:"scopes"`
	// Claims are further claims about the principal, such as email, as raw JSON by name.
	Claims map[string]json.RawMessage `json:"claims"`
	// Actor is the act claim of RFC 8693 §4.1 as a raw JSON object, which names the party acting for the principal. It
	// is nil if there is none.
	Actor json.RawMessage `json:"actor,omitempty"`
}

// Caller is the app of the same session that made a request. A lifecycle hook's job calls as its app.
type Caller struct {
	App     string `json:"app"`
	Session string `json:"session"`
}

// Identifier returns a stable name for the caller, which a binding provider can give to what it provisions, such as a
// database. The name is at most 63 lowercase letters, digits and underscores: app_<app> in production, and
// dev_<app>_<session>_<hash>, with a long app or session cut short, in any other session. It returns an error if App or
// Session is not a valid name, which those of a request's caller always are.
func (c Caller) Identifier() (string, error) {
	return protocol.BindingIdentifier(c.App, c.Session)
}

// Binding is what a binding provider's bind tool returns for the app that [RequireCaller] names: Env, the environment
// variables to set for that app, and Egress, the network destinations to let it reach.
type Binding = protocol.Binding

// EgressDestination is a network destination in a [Binding]: Host, an exact DNS name or public IP address, and Ports,
// the TCP ports to allow on it, of which there must be at least one.
type EgressDestination = protocol.EgressDestination

// RequestContext says who made a request. Principal is nil for one that is not signed in, and Caller for one that no app
// made.
type RequestContext struct {
	Principal *Principal `json:"principal"`
	Caller    *Caller    `json:"caller"`
}

type scopeKey struct{}

type requestScope struct {
	token     string
	identity  RequestContext
	expiresAt time.Time
	ended     atomic.Bool
}

// Context returns who made the request a function is running for. It returns the zero [RequestContext] if ctx does not
// belong to a request, or if the app does not run on the platform (see [App.Handler]). The result shares memory with
// the request, so it must not be modified.
func Context(ctx context.Context) RequestContext {
	verifyWrite(ctx)
	if scope, ok := ctx.Value(scopeKey{}).(*requestScope); ok {
		return scope.identity
	}
	return RequestContext{}
}

// RequireCaller returns the app that made the request ctx belongs to. It is for the bind and unbind tools of a binding
// provider, which the platform calls as the app being bound. If [Context] gives no Caller for ctx, it returns a
// [ToolError] that says those tools need one.
func RequireCaller(ctx context.Context) (Caller, error) {
	caller := Context(ctx).Caller
	if caller == nil {
		return Caller{}, &ToolError{Message: "Binding tools require a Holon caller context."}
	}
	return *caller, nil
}

var (
	contextForm = regexp.MustCompile(`^[A-Za-z0-9_-]+\.([A-Za-z0-9_-]+)\.[A-Za-z0-9_-]+$`)
	// qvalue is at most three decimals between 0 and 1 ([RFC 9110 §12.4.2]).
	//
	// [RFC 9110 §12.4.2]: https://www.rfc-editor.org/rfc/rfc9110.html#section-12.4.2
	qvalue = regexp.MustCompile(`^(0(\.[0-9]{0,3})?|1(\.0{0,3})?)$`)
)

func admit(r *http.Request) (*requestScope, bool) {
	contexts, callers := r.Header.Values(runtimecontract.ContextHeader), r.Header.Values(runtimecontract.CallerHeader)
	if len(contexts) > 1 || len(callers) > 1 {
		return nil, false
	}
	var claims *struct {
		Exp       float64 `json:"exp"`
		Principal *struct {
			Issuer   string                     `json:"iss"`
			Subject  string                     `json:"sub"`
			ClientID string                     `json:"client_id"`
			Scope    string                     `json:"scope"`
			Claims   map[string]json.RawMessage `json:"claims"`
			Actor    jsontext.Value             `json:"act"`
		} `json:"principal"`
	}
	scope := &requestScope{}
	if len(contexts) == 1 {
		scope.token = contexts[0]
		form := contextForm.FindStringSubmatch(scope.token)
		if form == nil {
			return nil, false
		}
		payload, err := base64.RawURLEncoding.DecodeString(form[1])
		if err != nil || jsonv2.Unmarshal(payload, &claims) != nil || claims == nil {
			return nil, false
		}
		if claims.Exp != 0 {
			scope.expiresAt = time.Unix(int64(claims.Exp), 0)
		}
	}
	if len(callers) == 1 {
		session, app, ok := runtimecontract.ParseCallerHeader(callers[0])
		if !ok {
			return nil, false
		}
		scope.identity.Caller = &Caller{App: app, Session: session}
	}
	if claims != nil && claims.Principal != nil {
		p := claims.Principal
		if p.Issuer == "" || p.Subject == "" {
			return nil, false
		}
		scope.identity.Principal = &Principal{
			Issuer: p.Issuer, Subject: p.Subject, ClientID: p.ClientID, Claims: p.Claims,
			Scopes: strings.FieldsFunc(p.Scope, func(char rune) bool { return char == ' ' }),
		}
		switch p.Actor.Kind() {
		case jsontext.KindBeginObject:
			scope.identity.Principal.Actor = p.Actor
		case jsontext.KindInvalid, jsontext.KindNull: // An absent claim has no kind.
		default:
			return nil, false
		}
	}
	return scope, true
}

// Option configures Serve.
type Option func(*options)

type options struct{ frontend frontendConfig }

// FrontendOption configures how a frontend's files are served, by [WithFrontend] or [AppConfig.FrontendOptions].
type FrontendOption func(*frontendConfig)

type frontendConfig struct {
	files    fs.FS
	fallback func(url.URL) Fallback
}

type directory struct {
	root string
	sub  string
}

func (d directory) Open(name string) (fs.File, error) {
	root, err := os.OpenRoot(d.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if d.sub != "" {
		sub, err := root.OpenRoot(d.sub)
		if err != nil {
			return nil, err
		}
		defer sub.Close()
		root = sub
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	return file, nil
}

func (d directory) Sub(name string) (fs.FS, error) {
	return directory{root: d.root, sub: path.Join(d.sub, name)}, nil
}

func webRoot(root fs.FS) fs.FS {
	if root == nil {
		return nil
	}
	if info, err := fs.Stat(root, "web"); err == nil && info.IsDir() {
		if sub, err := fs.Sub(root, "web"); err == nil {
			return sub
		}
	}
	return root
}

// Fallback is how a frontend answers a GET or HEAD request that matches no file on disk. The zero value answers 404.
type Fallback struct {
	target   string // A file or location. Empty answers 404.
	redirect int    // The status to redirect with, or 0 to serve target as a file.
}

// ServeFile answers a missing request with path inside the frontend directory.
func ServeFile(path string) Fallback { return Fallback{target: path} }

// Redirect answers a missing request with a 302 redirect to location.
func Redirect(location string) Fallback { return Fallback{location, http.StatusFound} }

// PermanentRedirect answers a missing request with a 301 redirect to location.
func PermanentRedirect(location string) Fallback {
	return Fallback{location, http.StatusMovedPermanently}
}

func (f Fallback) open(root fs.FS, urlPath string) (pageFile, bool) {
	if f.target == "" || f.redirect != 0 {
		return pageFile{}, false
	}
	file, found := page(root, f.target)
	file.index = file.index || strings.HasSuffix(urlPath, "/")
	return file, found
}

// WithFallback resolves GET and HEAD requests that match no file in the frontend directory.
func WithFallback(resolve func(url.URL) Fallback) FrontendOption {
	return func(c *frontendConfig) { c.fallback = resolve }
}

// WithFrontend serves dir, such as a built view, as the application's page: its files answer every GET and HEAD outside
// the MCP endpoint. A relative dir is resolved against the working directory.
func WithFrontend(dir string, opts ...FrontendOption) Option {
	return func(o *options) {
		cfg := frontendConfig{files: directory{root: dir}}
		for _, opt := range opts {
			opt(&cfg)
		}
		o.frontend = cfg
	}
}

// Serve serves server at /mcp and /mcp/<app> on HOST and PORT, 127.0.0.1:3000 unless they are set, until ctx ends or
// the process receives SIGTERM, after which subscriptions end and other requests in flight finish.
//
// Those requests have 50 seconds to finish. Their connections are then closed, which ends their ctx, and their functions
// have 3 seconds to clean up. After SIGTERM, Serve returns nil if they finish in time and [context.DeadlineExceeded] if
// they do not. When ctx ends, it returns ctx.Err() either way. It
// returns a failure to listen or serve as it is.
func Serve(ctx context.Context, server *mcp.Server, opts ...Option) error {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	platform := os.Getenv(protocol.PlatformEnv) == "1"
	terminated, stop := signal.NotifyContext(ctx, syscall.SIGTERM)
	defer stop()
	address := net.JoinHostPort(cmp.Or(os.Getenv("HOST"), "127.0.0.1"), cmp.Or(os.Getenv("PORT"), "3000"))
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", address)
	if err != nil {
		return err
	}
	app := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
		Handler:           newHandler(server, platform, o.frontend),
	}
	defer app.Close()
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "subscriptions/listen" && ctx.Value(http.ServerContextKey) == app {
				var end context.CancelFunc
				ctx, end = context.WithCancel(ctx)
				defer end()
				defer context.AfterFunc(terminated, end)()
			}
			return next(ctx, method, req)
		}
	})
	done := make(chan error, 1)
	go func() { done <- app.Serve(listener) }()
	select {
	case err := <-done:
		return err
	case <-terminated.Done():
	}
	stop()
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err = app.Shutdown(shutdownCtx); err != nil {
		_ = app.Close() // ends the ctx of the calls that are left, whose functions may still clean up
		time.Sleep(cleanupTimeout)
	}
	return cmp.Or(ctx.Err(), err)
}

func newHandler(server *mcp.Server, platform bool, site frontendConfig) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dir, file := path.Split(r.URL.Path)
		switch {
		case r.URL.EscapedPath() == protocol.MCPPath || strings.HasPrefix(r.URL.EscapedPath(), protocol.MCPPathPrefix) && dir == protocol.MCPPathPrefix &&
			file != "" && file != "." && file != "..":
			scope := &requestScope{}
			if platform {
				var ok bool
				// A context the waypoint could not have sent is a malformed request (RFC 9110 §15.5.1).
				if scope, ok = admit(r); !ok {
					http.Error(w, "Malformed Holon context", http.StatusBadRequest)
					return
				}
			}
			defer scope.ended.Store(true)
			r = r.Clone(context.WithValue(r.Context(), scopeKey{}, scope))
			for name := range r.Header {
				if strings.EqualFold(name, protocol.HeaderAuthorization) || strings.HasPrefix(strings.ToLower(name), "x-holon-") {
					delete(r.Header, name)
				}
			}
			limit := int64(mcp.DefaultMaxRequestBodyBytes)
			if app, ok := fileApps.Load(server); ok {
				limit += (app.(*App).maxInlineBytes() + 2) / 3 * 4
			}
			mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
				// On the platform, an app run from source listens on loopback behind a proxy that keeps its cluster Host.
				&mcp.StreamableHTTPOptions{Stateless: true, PropagateRequestCancellation: true, MaxRequestBodyBytes: limit, DisableLocalhostProtection: platform}).ServeHTTP(w, r)
		case site.files != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead):
			frontend(w, r, site)
		default:
			missing(w, r, webRoot(site.files))
		}
	})
}

func hiddenPath(urlPath string) bool {
	return strings.Contains("/"+urlPath, "/.")
}

func markdownTwin(root fs.FS, file pageFile) (pageFile, bool) {
	twin := file.name + ".md"
	if file.index || path.Base(file.name) == "index.html" {
		twin = strings.TrimSuffix(file.name, path.Ext(file.name)) + ".md"
	}
	return openRegular(root, twin)
}

// An HTML page names its Markdown twin ([RFC 8288 §3]), and which of the two a request gets depends on its Accept
// ([RFC 9110 §12.5.5]).
//
// [RFC 8288 §3]: https://www.rfc-editor.org/rfc/rfc8288.html#section-3
// [RFC 9110 §12.5.5]: https://www.rfc-editor.org/rfc/rfc9110.html#section-12.5.5
func frontend(w http.ResponseWriter, r *http.Request, cfg frontendConfig) {
	root := webRoot(cfg.files)
	escaped := r.URL.EscapedPath()
	file, found := page(root, r.URL.Path)
	switch {
	case found:
	case strings.HasSuffix(escaped, ".md"):
		if source, ok := twinned(root, r.URL, cfg.fallback); ok {
			defer source.file.Close()
			file, found = markdownTwin(root, source)
		}
	case cfg.fallback != nil && !hiddenPath(r.URL.Path):
		fb := cfg.fallback(*r.URL)
		if fb.target != "" && fb.redirect != 0 {
			http.Redirect(w, r, fb.target, fb.redirect)
			return
		}
		file, found = fb.open(root, r.URL.Path)
	}
	if !found {
		missing(w, r, root)
		return
	}
	defer file.file.Close()
	contentType := fileType(file.name)
	if hypertext(contentType) {
		if md, hasTwin := markdownTwin(root, file); hasTwin {
			defer md.file.Close()
			w.Header().Set("Vary", "Accept")
			if prefersMarkdown(r.Header.Values("Accept")) {
				file, contentType = md, markdownType
			} else {
				last := escaped[strings.LastIndex(escaped, "/")+1:]
				reference := last + ".md"
				if file.index {
					reference = strings.TrimPrefix(last+"/index.md", "/")
				}
				w.Header().Set("Link", "<./"+reference+`>; rel="alternate"; type="text/markdown"`)
			}
		}
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, file.name, file.info.ModTime(), file.file)
}

type pageFile struct {
	file  io.ReadSeekCloser
	info  os.FileInfo
	name  string
	index bool
}

func openRegular(root fs.FS, name string) (pageFile, bool) {
	opened, err := root.Open(name)
	if err != nil {
		return pageFile{}, false
	}
	info, err := opened.Stat()
	file, seekable := opened.(io.ReadSeekCloser)
	if err != nil || !info.Mode().IsRegular() || !seekable {
		opened.Close()
		return pageFile{}, false
	}
	return pageFile{file, info, name, false}, true
}

func page(root fs.FS, urlPath string) (pageFile, bool) {
	name := cmp.Or(strings.TrimSuffix(strings.TrimPrefix(urlPath, "/"), "/"), ".")
	if !fs.ValidPath(name) || hiddenPath(urlPath) || strings.Contains(name, `\`) {
		return pageFile{}, false
	}
	if info, err := fs.Stat(root, name); err == nil && info.IsDir() {
		file, ok := openRegular(root, path.Join(name, "index.html"))
		file.index = true
		return file, ok
	}
	return openRegular(root, name)
}

// fileType is a file's media type by its extension, with .md registered as Markdown's by [RFC 7763 §2].
//
// [RFC 7763 §2]: https://www.rfc-editor.org/rfc/rfc7763.html#section-2
func fileType(name string) string {
	if path.Ext(name) == ".md" {
		return markdownType
	}
	return cmp.Or(mime.TypeByExtension(path.Ext(name)), "application/octet-stream")
}

func hypertext(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	return strings.TrimSpace(mediaType) == "text/html"
}

func twinned(root fs.FS, reqURL *url.URL, fallback func(url.URL) Fallback) (pageFile, bool) {
	if hiddenPath(reqURL.Path) {
		return pageFile{}, false
	}
	base := strings.TrimSuffix(reqURL.Path, ".md")
	index := strings.HasSuffix(base, "/index")
	if index {
		base = strings.TrimSuffix(base, "index")
	}
	source, found := page(root, base)
	if !found && fallback != nil {
		candidate := *reqURL
		candidate.Path = base
		source, found = fallback(candidate).open(root, base)
	}
	if found && (source.index != index || !hypertext(fileType(source.name))) {
		source.file.Close()
		return pageFile{}, false
	}
	return source, found
}

// prefersMarkdown reports whether a request's [Accept] prefers Markdown to HTML, by the quality of each one's most
// specific range, with a tie going to Markdown only when the field names it.
//
// [Accept]: https://www.rfc-editor.org/rfc/rfc9110.html#section-12.5.1
func prefersMarkdown(accept []string) bool {
	ranges := map[string]float64{}
	for field := range strings.SplitSeq(strings.Join(accept, ","), ",") {
		mediaRange, parameters, _ := strings.Cut(strings.ToLower(field), ";")
		name, q := strings.Trim(mediaRange, " \t"), "1"
		for parameter := range strings.SplitSeq(parameters, ";") {
			if value, found := strings.CutPrefix(strings.Trim(parameter, " \t"), "q="); found {
				q = value
				break
			}
		}
		if _, seen := ranges[name]; !seen && qvalue.MatchString(q) {
			ranges[name], _ = strconv.ParseFloat(q, 64)
		}
	}
	quality := func(name string) (float64, bool) {
		major, _, _ := strings.Cut(name, "/")
		for _, candidate := range []string{name, major + "/*", "*/*"} {
			if q, found := ranges[candidate]; found {
				return q, candidate == name
			}
		}
		return 0, false
	}
	markdown, named := quality("text/markdown")
	html, _ := quality("text/html")
	return markdown > 0 && (markdown > html || markdown == html && named)
}

// missing answers a 404 that explains itself to a request that prefers Markdown ([RFC 9110 §15.5.5]).
//
// [RFC 9110 §15.5.5]: https://www.rfc-editor.org/rfc/rfc9110.html#section-15.5.5
func missing(w http.ResponseWriter, r *http.Request, root fs.FS) {
	w.Header().Set("Vary", "Accept")
	if !prefersMarkdown(r.Header.Values("Accept")) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	next := ""
	if root != nil {
		if info, err := fs.Stat(root, "index.md"); err == nil && info.Mode().IsRegular() {
			up := cmp.Or(strings.Repeat("../", max(0, strings.Count(r.URL.EscapedPath(), "/")-1)), "./")
			next = "\n\nThe home page is at [" + up + "index.md](" + up + "index.md)."
		}
	}
	w.Header().Set("Content-Type", markdownType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, "# Not found\n\nThere is no page at this address."+next+"\n")
}
