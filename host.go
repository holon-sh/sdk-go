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
	markdownType    = "text/markdown; charset=utf-8"
	shutdownTimeout = 5 * time.Second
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
	token     string
	identity  RequestContext
	expiresAt time.Time
	ended     atomic.Bool
}

func Context(ctx context.Context) RequestContext {
	if scope, ok := ctx.Value(scopeKey{}).(*requestScope); ok {
		return scope.identity
	}
	return RequestContext{}
}

var (
	contextForm = regexp.MustCompile(`^[A-Za-z0-9_-]+\.([A-Za-z0-9_-]+)\.[A-Za-z0-9_-]+$`)
	callerForm  = regexp.MustCompile(`^([^/]+)/([^/]+)$`)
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
			Actor    map[string]json.RawMessage `json:"act"`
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
		caller := callerForm.FindStringSubmatch(callers[0])
		if caller == nil {
			return nil, false
		}
		scope.identity.Caller = &Caller{App: caller[2], Session: caller[1]}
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
// When HOLON_EXTRACT=1 is set, Serve writes the server's MCP catalog as JSON to stdout over an in-memory transport and
// returns without opening a network listener.
func Serve(ctx context.Context, server *mcp.Server, opts ...Option) error {
	if os.Getenv(extractEnv) == "1" {
		return extractCatalog(ctx, server, os.Stdout, os.Getenv(extractExtensionsEnv))
	}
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
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	err = app.Shutdown(shutdownCtx)
	return cmp.Or(ctx.Err(), err)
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

// An HTML page names its Markdown twin ([RFC 8288 §3]), and which of the two a request gets depends on its Accept
// ([RFC 9110 §12.5.5]).
//
// [RFC 8288 §3]: https://www.rfc-editor.org/rfc/rfc8288.html#section-3
// [RFC 9110 §12.5.5]: https://www.rfc-editor.org/rfc/rfc9110.html#section-12.5.5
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
	file  *os.File
	info  os.FileInfo
	name  string
	index bool
}

func openRegular(root *os.Root, name string) (pageFile, bool) {
	file, err := root.Open(name)
	if err != nil {
		return pageFile{}, false
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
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
func missing(w http.ResponseWriter, r *http.Request, directory string) {
	w.Header().Set("Vary", "Accept")
	if !prefersMarkdown(r.Header.Values("Accept")) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	next := ""
	if root, err := os.OpenRoot(directory); err == nil {
		defer root.Close()
		if info, err := root.Stat("index.md"); err == nil && info.Mode().IsRegular() {
			up := cmp.Or(strings.Repeat("../", max(0, strings.Count(r.URL.EscapedPath(), "/")-1)), "./")
			next = "\n\nThe home page is at [" + up + "index.md](" + up + "index.md)."
		}
	}
	w.Header().Set("Content-Type", markdownType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, "# Not found\n\nThere is no page at this address."+next+"\n")
}
