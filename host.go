package holon

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Principal struct {
	Issuer   string                     `json:"issuer"`
	Subject  string                     `json:"subject"`
	ClientID string                     `json:"clientId"`
	Scopes   []string                   `json:"scopes"`
	Claims   map[string]json.RawMessage `json:"claims"`
	Actor    json.RawMessage            `json:"actor,omitempty"`
}

// Caller is the app of the same session that made a request. A lifecycle hook's job calls as its app.
type Caller struct {
	App     string `json:"app"`
	Session string `json:"session"`
}

type RequestContext struct {
	Principal *Principal `json:"principal"`
	Caller    *Caller    `json:"caller"`
}

type scopeKey struct{}

type requestScope struct {
	ctx      context.Context //nolint:containedctx
	token    string
	identity RequestContext
}

func Context(ctx context.Context) RequestContext {
	if scope, ok := ctx.Value(scopeKey{}).(*requestScope); ok {
		return scope.identity
	}
	return RequestContext{}
}

// The forms of the headers Holon's waypoint sets: a context is a compact JWS, whose payload segment is matched, and a
// caller is an app of the session, as <session>/<app>.
var (
	contextForm = regexp.MustCompile(`^[A-Za-z0-9_-]+\.([A-Za-z0-9_-]+)\.[A-Za-z0-9_-]+$`)
	callerForm  = regexp.MustCompile(`^([^/]+)/([^/]+)$`)
)

// admit reads the caller from the headers Holon's waypoint sets once it has verified the context's signature and
// expiry, and reports false when they are malformed. The waypoint names the calling app of the session, a lifecycle
// hook's job as its app.
func admit(r *http.Request) (*requestScope, bool) {
	contexts, callers := r.Header.Values(runtimecontract.ContextHeader), r.Header.Values(runtimecontract.CallerHeader)
	if len(contexts) > 1 || len(callers) > 1 {
		return nil, false
	}
	var claims *struct {
		Principal *struct {
			Issuer   string                     `json:"iss"`
			Subject  string                     `json:"sub"`
			ClientID string                     `json:"client_id"`
			Scope    string                     `json:"scope"`
			Claims   map[string]json.RawMessage `json:"claims"`
			Actor    map[string]json.RawMessage `json:"act"`
		} `json:"principal"`
	}
	scope := &requestScope{ctx: r.Context()}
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
	}
	if len(callers) == 1 {
		caller := callerForm.FindStringSubmatch(callers[0])
		if caller == nil {
			return nil, false
		}
		scope.identity.Caller = &Caller{App: caller[2], Session: caller[1]}
	}
	if claims != nil && claims.Principal != nil {
		p := claims.Principal
		scope.identity.Principal = &Principal{
			Issuer: p.Issuer, Subject: p.Subject, ClientID: p.ClientID, Claims: p.Claims,
			Scopes: strings.FieldsFunc(p.Scope, func(char rune) bool { return char == ' ' }),
		}
		if p.Actor != nil {
			scope.identity.Principal.Actor, _ = json.Marshal(p.Actor)
		}
	}
	return scope, true
}

// Option configures Serve.
type Option func(*options)

type options struct{ frontend frontendConfig }

type FrontendOption func(*frontendConfig)

type frontendConfig struct {
	dir      string
	fallback func(url.URL) Fallback
}

type fallbackKind uint8

const (
	fallbackNone fallbackKind = iota
	fallbackFile
	fallbackRedirect
)

// Fallback is how a frontend answers a GET or HEAD request that matches no file on disk. The zero value answers 404.
type Fallback struct {
	kind   fallbackKind
	target string
	status int
}

// ServeFile answers a missing request with path inside the frontend directory.
func ServeFile(path string) Fallback {
	if path == "" {
		return Fallback{}
	}
	return Fallback{kind: fallbackFile, target: path}
}

// Redirect answers a missing request with a 302 redirect to location.
func Redirect(location string) Fallback {
	if location == "" {
		return Fallback{}
	}
	return Fallback{kind: fallbackRedirect, target: location, status: http.StatusFound}
}

// PermanentRedirect answers a missing request with a 301 redirect to location.
func PermanentRedirect(location string) Fallback {
	if location == "" {
		return Fallback{}
	}
	return Fallback{kind: fallbackRedirect, target: location, status: http.StatusMovedPermanently}
}

// WithFallback resolves GET and HEAD requests that match no file in the frontend directory.
func WithFallback(resolve func(url.URL) Fallback) FrontendOption {
	return func(c *frontendConfig) { c.fallback = resolve }
}

// WithFrontend serves dir, such as a built view, as the application's page: its files answer every GET and HEAD outside
// the MCP endpoint. A relative dir is resolved against the working directory.
func WithFrontend(dir string, opts ...FrontendOption) Option {
	return func(o *options) {
		cfg := frontendConfig{dir: dir}
		for _, opt := range opts {
			opt(&cfg)
		}
		o.frontend = cfg
	}
}

// Serve serves server at /mcp and /mcp/<app> on HOST and PORT, 127.0.0.1:3000 unless they are set, until ctx ends or
// the process receives SIGTERM, after which requests in flight finish.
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
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, PropagateRequestCancellation: true})
	app := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dir, file := path.Split(r.URL.Path)
			switch {
			case r.URL.EscapedPath() == "/mcp" || strings.HasPrefix(r.URL.EscapedPath(), "/mcp/") && dir == "/mcp/" &&
				file != "" && file != "." && file != "..":
				scope := &requestScope{ctx: r.Context()}
				if platform {
					var ok bool
					// A context the waypoint could not have sent is a malformed request (RFC 9110 §15.5.1).
					if scope, ok = admit(r); !ok {
						http.Error(w, "Malformed Holon context", http.StatusBadRequest)
						return
					}
				}
				r = r.Clone(context.WithValue(r.Context(), scopeKey{}, scope))
				for name := range r.Header {
					if credentialHeader(name) {
						r.Header.Del(name)
					}
				}
				handler.ServeHTTP(w, r)
			case o.frontend.dir != "" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
				frontend(w, r, o.frontend)
			default:
				missing(w, r, o.frontend.dir)
			}
		}),
	}
	defer app.Close()
	done := make(chan error, 1)
	go func() { done <- app.Serve(listener) }()
	select {
	case err := <-done:
		return err
	case <-terminated.Done():
	}
	stop()
	err = app.Shutdown(ctx)
	return cmp.Or(ctx.Err(), err)
}

func credentialHeader(name string) bool {
	return strings.EqualFold(name, protocol.HeaderAuthorization) || strings.HasPrefix(strings.ToLower(name), "x-holon-")
}

func hiddenPath(urlPath string) bool {
	return strings.Contains("/"+urlPath, "/.")
}

func markdownTwin(root *os.Root, file pageFile) (pageFile, bool) {
	twin := file.name + ".md"
	if file.index || filepath.Base(file.name) == "index.html" {
		twin = strings.TrimSuffix(file.name, "html") + "md"
	}
	return openRegular(root, twin)
}

func frontend(w http.ResponseWriter, r *http.Request, cfg frontendConfig) {
	root, err := os.OpenRoot(cfg.dir)
	if err != nil {
		missing(w, r, "")
		return
	}
	defer root.Close()
	escaped := r.URL.EscapedPath()
	file, found := page(root, r.URL.Path)
	if !found {
		if escaped == "/og-player.html" {
			if preview, _ := previewed(root); preview.video {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("X-Content-Type-Options", "nosniff")
				_, _ = io.WriteString(w, player)
				return
			}
		}
		if strings.HasSuffix(escaped, ".md") {
			if source, ok := twinned(root, r.URL, cfg.fallback); ok {
				defer source.file.Close()
				if own, ok := markdownTwin(root, source); ok {
					defer own.file.Close()
					w.Header().Set("Content-Type", markdownType)
					w.Header().Set("X-Content-Type-Options", "nosniff")
					http.ServeContent(w, r, own.name, own.info.ModTime(), own.file)
					return
				}
				if contents, read := readAll(w, source.file); read {
					writeMarkdown(w, http.StatusOK, toMarkdown(contents))
				}
				return
			}
			missing(w, r, cfg.dir)
			return
		}
		if cfg.fallback != nil && !hiddenPath(r.URL.Path) {
			fb := cfg.fallback(*r.URL)
			switch fb.kind {
			case fallbackRedirect:
				http.Redirect(w, r, fb.target, fb.status)
				return
			case fallbackFile:
				file, found = page(root, fb.target)
				if found && strings.HasSuffix(r.URL.Path, "/") {
					file.index = true
				}
			}
		}
		if !found {
			missing(w, r, cfg.dir)
			return
		}
	}
	defer file.file.Close()
	contentType := fileType(file.name)
	var content io.ReadSeeker = file.file
	if hypertext(contentType) {
		w.Header().Set("Vary", "Accept")
		if prefersMarkdown(r.Header.Values("Accept")) {
			if own, ok := markdownTwin(root, file); ok {
				defer own.file.Close()
				file, content, contentType = own, own.file, markdownType
			} else {
				if contents, read := readAll(w, file.file); read {
					writeMarkdown(w, http.StatusOK, toMarkdown(contents))
				}
				return
			}
		} else {
			last := escaped[strings.LastIndex(escaped, "/")+1:]
			reference := last + ".md"
			if file.index {
				reference = strings.TrimPrefix(last+"/index.md", "/")
			}
			w.Header().Set("Link", "<./"+reference+`>; rel="alternate"; type="text/markdown"`)
			if preview, ok := previewed(root); ok {
				contents, read := readAll(w, file.file)
				if !read {
					return
				}
				content = strings.NewReader(withPreview(string(contents), r, preview))
			}
		}
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, file.name, file.info.ModTime(), content)
}

type pageFile struct {
	file  *os.File
	info  os.FileInfo
	name  string
	index bool
}

func openRegular(root *os.Root, name string) (pageFile, bool) {
	info, err := root.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		return pageFile{}, false
	}
	file, err := root.Open(name)
	if err != nil {
		return pageFile{}, false
	}
	return pageFile{file, info, name, false}, true
}

func page(root *os.Root, urlPath string) (pageFile, bool) {
	name, err := filepath.Localize(cmp.Or(strings.TrimSuffix(strings.TrimPrefix(urlPath, "/"), "/"), "."))
	if err != nil || hiddenPath(urlPath) {
		return pageFile{}, false
	}
	if info, err := root.Stat(name); err == nil && info.IsDir() {
		file, ok := openRegular(root, filepath.Join(name, "index.html"))
		file.index = true
		return file, ok
	}
	return openRegular(root, name)
}

// fileType is a file's media type by its extension, with .md registered as Markdown's by [RFC 7763 §2].
//
// [RFC 7763 §2]: https://www.rfc-editor.org/rfc/rfc7763.html#section-2
func fileType(name string) string {
	if filepath.Ext(name) == ".md" {
		return markdownType
	}
	return cmp.Or(mime.TypeByExtension(filepath.Ext(name)), "application/octet-stream")
}

func hypertext(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	return strings.TrimSpace(mediaType) == "text/html"
}

func twinned(root *os.Root, reqURL *url.URL, fallback func(url.URL) Fallback) (pageFile, bool) {
	if hiddenPath(reqURL.Path) {
		return pageFile{}, false
	}
	base := strings.TrimSuffix(reqURL.Path, ".md")
	index := strings.HasSuffix(base, "/index")
	if index {
		base = strings.TrimSuffix(base, "index")
	}
	source, found := page(root, base)
	if !found && fallback != nil && !hiddenPath(base) {
		candidate := *reqURL
		candidate.Path = base
		if fb := fallback(candidate); fb.kind == fallbackFile {
			source, found = page(root, fb.target)
			if found && strings.HasSuffix(base, "/") {
				source.index = true
			}
		}
	}
	if found && (source.index != index || !hypertext(fileType(source.name))) {
		source.file.Close()
		return pageFile{}, false
	}
	return source, found
}

// missing answers a 404 that explains itself to a request that prefers Markdown ([RFC 9110 §15.5.5]).
//
// [RFC 9110 §15.5.5]: https://www.rfc-editor.org/rfc/rfc9110.html#section-15.5.5
func missing(w http.ResponseWriter, r *http.Request, directory string) {
	w.Header().Set("Vary", "Accept")
	if !prefersMarkdown(r.Header.Values("Accept")) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	next := ""
	if root, err := os.OpenRoot(directory); err == nil {
		defer root.Close()
		if info, err := root.Stat("index.html"); err == nil && info.Mode().IsRegular() {
			up := cmp.Or(strings.Repeat("../", max(0, strings.Count(r.URL.EscapedPath(), "/")-1)), "./")
			next = "\n\nThe home page is at [" + up + "index.md](" + up + "index.md)."
		}
	}
	writeMarkdown(w, http.StatusNotFound, "# Not found\n\nThere is no page at this address."+next+"\n")
}

// readAll reads a page's file, or answers 500 when it cannot ([RFC 9110 §15.6.1]).
//
// [RFC 9110 §15.6.1]: https://www.rfc-editor.org/rfc/rfc9110.html#section-15.6.1
func readAll(w http.ResponseWriter, file *os.File) ([]byte, bool) {
	contents, err := io.ReadAll(file)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
	}
	return contents, err == nil
}

func writeMarkdown(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", markdownType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}
