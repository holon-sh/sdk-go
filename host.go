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

type options struct{ frontend string }

// WithFrontend serves dir, such as a built view, as the application's page: its files answer every GET and HEAD outside
// the MCP endpoint. A relative dir is resolved against the working directory.
func WithFrontend(dir string) Option {
	return func(o *options) { o.frontend = dir }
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
			case o.frontend != "" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
				frontend(w, r, o.frontend)
			default:
				missing(w, r, o.frontend)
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

// frontend serves the file at the request's path in directory, or a directory's index.html. Like Holon, it serves
// nothing hidden, however its dot is encoded, and nothing a symlink leads to outside directory. An HTML page names its
// Markdown twin ([RFC 8288 §3]), and which of the two a request gets depends on its Accept ([RFC 9110 §12.5.5]).
//
// [RFC 8288 §3]: https://www.rfc-editor.org/rfc/rfc8288.html#section-3
// [RFC 9110 §12.5.5]: https://www.rfc-editor.org/rfc/rfc9110.html#section-12.5.5
func frontend(w http.ResponseWriter, r *http.Request, directory string) {
	escaped := r.URL.EscapedPath()
	file, found := page(directory, r.URL.Path)
	if !found && escaped == "/og-player.html" {
		if preview, _ := previewed(directory); preview.video {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			_, _ = io.WriteString(w, player)
			return
		}
	}
	if !found {
		source, twin := pageFile{}, false
		if strings.HasSuffix(escaped, ".md") {
			source, twin = twinned(directory, r.URL.Path)
		}
		if !twin {
			missing(w, r, directory)
			return
		}
		defer source.file.Close()
		if contents, read := readAll(w, source.file); read {
			writeMarkdown(w, http.StatusOK, toMarkdown(contents))
		}
		return
	}
	defer file.file.Close()
	var content io.ReadSeeker = file.file
	w.Header().Set("Content-Type", fileType(file.name))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if hypertext(file.name) {
		last := escaped[strings.LastIndex(escaped, "/")+1:]
		reference := last + ".md"
		if file.index {
			reference = strings.TrimPrefix(last+"/index.md", "/")
		}
		w.Header().Set("Vary", "Accept")
		w.Header().Set("Link", "<./"+reference+`>; rel="alternate"; type="text/markdown"`)
		if prefersMarkdown(r.Header.Values("Accept")) {
			twin := r.URL.Path + ".md"
			if file.index {
				twin = strings.TrimSuffix(r.URL.Path, "/") + "/index.md"
			}
			w.Header().Del("Link")
			if own, found := page(directory, twin); found {
				defer own.file.Close()
				if !own.index {
					if contents, read := readAll(w, own.file); read {
						writeMarkdown(w, http.StatusOK, string(contents))
					}
					return
				}
			}
			if contents, read := readAll(w, file.file); read {
				writeMarkdown(w, http.StatusOK, toMarkdown(contents))
			}
			return
		}
		if preview, previewing := previewed(directory); previewing {
			contents, read := readAll(w, file.file)
			if !read {
				return
			}
			content = strings.NewReader(withPreview(string(contents), r, preview))
		}
	}
	http.ServeContent(w, r, file.name, file.info.ModTime(), content)
}

type pageFile struct {
	file  *os.File
	info  os.FileInfo
	name  string
	index bool
}

func page(directory, urlPath string) (pageFile, bool) {
	name, err := filepath.Localize(cmp.Or(strings.TrimSuffix(strings.TrimPrefix(urlPath, "/"), "/"), "."))
	if err != nil || strings.Contains("/"+urlPath, "/.") {
		return pageFile{}, false
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return pageFile{}, false
	}
	defer root.Close()
	info, err := root.Stat(name)
	index := err == nil && info.IsDir()
	if index {
		name = filepath.Join(name, "index.html")
		info, err = root.Stat(name)
	}
	if err != nil || !info.Mode().IsRegular() {
		return pageFile{}, false
	}
	file, err := root.Open(name)
	if err != nil {
		return pageFile{}, false
	}
	return pageFile{file, info, name, index}, true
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

func hypertext(name string) bool {
	mediaType, _, _ := mime.ParseMediaType(fileType(name))
	return mediaType == "text/html"
}

func twinned(directory, urlPath string) (pageFile, bool) {
	base := strings.TrimSuffix(urlPath, ".md")
	index := strings.HasSuffix(base, "/index")
	if index {
		base = strings.TrimSuffix(base, "index")
	}
	source, found := page(directory, base)
	if found && (source.index != index || !hypertext(source.name)) {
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
	if home, found := page(directory, "/"); found {
		home.file.Close()
		up := cmp.Or(strings.Repeat("../", max(0, strings.Count(r.URL.EscapedPath(), "/")-1)), "./")
		next = "\n\nThe home page is at [" + up + "index.md](" + up + "index.md)."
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
