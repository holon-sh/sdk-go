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
	txnTokenHeader  = "Txn-Token" // https://datatracker.ietf.org/doc/html/draft-ietf-oauth-transaction-tokens-11#section-12.1
)

// Subject is a principal's ID at its issuer.
type Subject string

// Principal is the signed-in person or service that made a request.
type Principal struct {
	// Issuer is the identity provider that vouches for the principal. Neither it nor Subject is empty in a request's
	// Principal.
	Issuer string `json:"issuer"`
	// Subject is the principal's ID at Issuer. Another issuer may give the same ID to someone else, so compare both.
	Subject Subject `json:"subject"`
	// ClientID is the OAuth client the principal signed in through.
	ClientID string `json:"clientId"`
	// Scopes are the OAuth scopes the request was granted.
	Scopes []string `json:"scopes"`
	// Name, Email, and PreferredUsername are the standard OIDC string claims parsed from Claims, or empty if absent or non-string.
	Name, Email, PreferredUsername string `json:"-"`
	// Claims are further claims about the principal, including custom claims, as raw JSON by name.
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

// Binding is what a binding provider's bind tool returns for the calling app: Env, the environment variables to set for
// that app, and Egress, the network destinations to let it reach.
type Binding = protocol.Binding

// EgressDestination is a network destination in a [Binding]: Host, an exact DNS name or public IP address, and Ports,
// the TCP ports to allow on it, of which there must be at least one.
type EgressDestination = protocol.EgressDestination

// RequestContext says who made a request. Principal fails for one that is not signed in. Caller is nil for one no app
// made. Caller is also nil when an app whose server.json says reach: person acts for the person, with [ActAs], on an app
// that it does not require. Then [Principal.Actor] names it.
type RequestContext struct {
	principal *Principal
	Caller    *Caller `json:"caller"`
}

// Principal returns who is signed in, or a [ToolError] asking the caller to sign in first.
func (c RequestContext) Principal() (*Principal, error) {
	if c.principal == nil {
		return nil, &ToolError{Message: "Sign in first."}
	}
	return c.principal, nil
}

type scopeKey struct{}

type requestScope struct {
	token     string
	identity  RequestContext
	trace     http.Header
	expiresAt time.Time
	ended     atomic.Bool
}

// Context returns who made the request a function is running for. It returns the zero [RequestContext] if ctx does not
// belong to a request, or if the app does not run on the platform (see [App.Handler]). The result shares memory with
// the request, so it must not be modified.
func Context(ctx context.Context) RequestContext {
	if scope, ok := ctx.Value(scopeKey{}).(*requestScope); ok {
		return scope.identity
	}
	return RequestContext{}
}

// Owner returns a stable identifier for who made the request ctx belongs to: "user:<issuer>:<subject>" for a signed-in
// principal, or [Caller.Identifier] when an app called without one. If neither is present, it returns a [ToolError]
// asking the caller to sign in first.
func Owner(ctx context.Context) (string, error) {
	who := Context(ctx)
	if who.principal != nil {
		return "user:" + who.principal.Issuer + ":" + string(who.principal.Subject), nil
	}
	if who.Caller != nil {
		return who.Caller.Identifier()
	}
	return "", &ToolError{Message: "Sign in first."}
}

var (
	tokenForm = regexp.MustCompile(`^[A-Za-z0-9_-]+\.([A-Za-z0-9_-]+)\.[A-Za-z0-9_-]+$`)
	// qvalue is at most three decimals between 0 and 1 ([RFC 9110 §12.4.2]).
	//
	// [RFC 9110 §12.4.2]: https://www.rfc-editor.org/rfc/rfc9110.html#section-12.4.2
	qvalue = regexp.MustCompile(`^(0(\.[0-9]{0,3})?|1(\.0{0,3})?)$`)
)

func stringClaim(claims map[string]json.RawMessage, key string) (s string) {
	if raw := claims[key]; len(raw) > 0 {
		_ = jsonv2.Unmarshal(raw, &s)
	}
	return s
}

func admit(r *http.Request) (*requestScope, bool) {
	tokens, callers := r.Header.Values(txnTokenHeader), r.Header.Values(runtimecontract.CallerHeader)
	if len(tokens) > 1 || len(callers) > 1 {
		return nil, false
	}
	scope := &requestScope{}
	if len(callers) == 1 {
		session, app, ok := runtimecontract.ParseCallerHeader(callers[0])
		if !ok {
			return nil, false
		}
		scope.identity.Caller = &Caller{App: app, Session: session}
	}
	if len(tokens) == 0 {
		return scope, true
	}
	scope.token = tokens[0]
	form := tokenForm.FindStringSubmatch(scope.token)
	if form == nil {
		return nil, false
	}
	var claims *struct {
		Exp       float64         `json:"exp"`
		ClientID  string          `json:"client_id"`
		Scope     string          `json:"scope"`
		Actor     *jsontext.Value `json:"act"`
		SubjectID *struct {
			Issuer  string  `json:"iss"`
			Subject Subject `json:"sub"`
		} `json:"sub_id"`
		Context struct {
			Claims map[string]json.RawMessage `json:"claims"`
		} `json:"tctx"`
	}
	payload, err := base64.RawURLEncoding.DecodeString(form[1])
	if err != nil || jsonv2.Unmarshal(payload, &claims) != nil || claims == nil {
		return nil, false
	}
	if claims.Exp != 0 {
		scope.expiresAt = time.Unix(int64(claims.Exp), 0)
	}
	if id := claims.SubjectID; id != nil {
		if id.Issuer == "" || id.Subject == "" || claims.Actor != nil && claims.Actor.Kind() != jsontext.KindBeginObject {
			return nil, false
		}
		extra := claims.Context.Claims
		scope.identity.principal = &Principal{
			Issuer: id.Issuer, Subject: id.Subject, ClientID: claims.ClientID, Claims: extra,
			Scopes: strings.FieldsFunc(claims.Scope, func(char rune) bool { return char == ' ' }),
			Name:   stringClaim(extra, "name"), Email: stringClaim(extra, "email"), PreferredUsername: stringClaim(extra, "preferred_username"),
		}
		if claims.Actor != nil {
			scope.identity.principal.Actor = *claims.Actor
		}
	}
	return scope, true
}

// Option configures Serve.
type Option func(*options)

type options struct {
	frontend frontendConfig
	checkErr func() error
}

// FrontendOption configures how a frontend's files are served, by [WithFrontend] or [AppConfig.FrontendOptions].
type FrontendOption func(*frontendConfig)

type frontendConfig struct {
	files    fs.FS
	fallback func(url.URL) Fallback
}

type directory string

func (d directory) Open(name string) (fs.File, error) {
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.FS().Open(name)
}

func openWebRoot(files fs.FS) (fs.FS, func()) {
	if dir, ok := files.(directory); ok {
		root, err := os.OpenRoot(string(dir))
		if err != nil {
			return dir, func() {}
		}
		if sub, err := root.OpenRoot("web"); err == nil {
			root.Close()
			root = sub
		}
		return root.FS(), func() { root.Close() }
	}
	if info, err := fs.Stat(files, "web"); err == nil && info.IsDir() {
		if sub, err := fs.Sub(files, "web"); err == nil {
			return sub, func() {}
		}
	}
	return files, func() {}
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

func makeFrontend(files fs.FS, opts []FrontendOption) frontendConfig {
	cfg := frontendConfig{files: files}
	for _, opt := range opts {
		opt(&cfg)
	}
	return cfg
}

// WithFrontend serves dir, such as a built view, as the application's page: its files answer every GET and HEAD outside
// the MCP endpoint. A relative dir is resolved against the working directory.
func WithFrontend(dir string, opts ...FrontendOption) Option {
	return func(o *options) { o.frontend = makeFrontend(directory(dir), opts) }
}

// Serve serves server at /mcp and /mcp/<app> on HOST and PORT, 127.0.0.1:3000 unless they are set, until ctx ends or
// the process receives SIGTERM, after which subscriptions end and other requests in flight finish.
//
// Those requests have 50 seconds to finish. Then their ctx ends, and they have 3 more to clean up. Serve returns nil if
// they finish in time and [context.DeadlineExceeded] if they do not. It returns a failure to listen or serve as it is.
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
		Handler:           newHandler(server, platform, o.frontend, o.checkErr),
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
		_ = app.Close() // ends the ctx of the calls that are left
		time.Sleep(3 * time.Second)
	}
	return err
}

func newHandler(server *mcp.Server, platform bool, site frontendConfig, checkErr func() error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if checkErr != nil {
			if err := checkErr(); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		escaped := r.URL.EscapedPath()
		switch {
		case escaped == protocol.MCPPath || strings.HasPrefix(escaped, protocol.MCPPathPrefix) &&
			path.Dir(r.URL.Path) == protocol.MCPPath && path.Clean(r.URL.Path) == r.URL.Path:
			scope := &requestScope{}
			if platform {
				var ok bool
				// A context the waypoint could not have sent is a malformed request (RFC 9110 §15.5.1).
				if scope, ok = admit(r); !ok {
					http.Error(w, "Malformed Holon context", http.StatusBadRequest)
					return
				}
			}
			scope.trace = http.Header{"Traceparent": r.Header["Traceparent"], "Tracestate": r.Header["Tracestate"]}
			defer scope.ended.Store(true)
			r = r.Clone(context.WithValue(r.Context(), scopeKey{}, scope))
			for name := range r.Header {
				if strings.EqualFold(name, protocol.HeaderAuthorization) || strings.EqualFold(name, txnTokenHeader) || strings.HasPrefix(strings.ToLower(name), "x-holon-") {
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
		case site.files == nil:
			missing(w, r, nil)
		default:
			root, closeRoot := openWebRoot(site.files)
			defer closeRoot()
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				frontend(w, r, root, site.fallback)
			} else {
				missing(w, r, root)
			}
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
func frontend(w http.ResponseWriter, r *http.Request, root fs.FS, fallback func(url.URL) Fallback) {
	escaped := r.URL.EscapedPath()
	file, found := page(root, r.URL.Path)
	switch {
	case found:
	case strings.HasSuffix(escaped, ".md"):
		file, found = twinned(root, r.URL, fallback)
	case fallback != nil && !hiddenPath(r.URL.Path):
		fb := fallback(*r.URL)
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
	if file, ok := opened.(io.ReadSeekCloser); err == nil && info.Mode().IsRegular() && ok {
		return pageFile{file: file, info: info, name: name}, true
	}
	opened.Close()
	return pageFile{}, false
}

func page(root fs.FS, urlPath string) (pageFile, bool) {
	name := cmp.Or(strings.TrimSuffix(strings.TrimPrefix(urlPath, "/"), "/"), ".")
	if !fs.ValidPath(name) || hiddenPath(urlPath) || strings.Contains(name, `\`) {
		return pageFile{}, false
	}
	if file, ok := openRegular(root, name); ok {
		return file, true
	}
	file, ok := openRegular(root, path.Join(name, "index.html"))
	file.index = true
	return file, ok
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
	if !found {
		return pageFile{}, false
	}
	defer source.file.Close()
	if source.index != index || !hypertext(fileType(source.name)) {
		return pageFile{}, false
	}
	return markdownTwin(root, source)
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
		for _, candidate := range []string{name, "text/*", "*/*"} {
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
	if root != nil && hasRegular(root, "index.md") {
		up := cmp.Or(strings.Repeat("../", max(0, strings.Count(r.URL.EscapedPath(), "/")-1)), "./")
		next = "\n\nThe home page is at [" + up + "index.md](" + up + "index.md)."
	}
	w.Header().Set("Content-Type", markdownType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, "# Not found\n\nThere is no page at this address."+next+"\n")
}
