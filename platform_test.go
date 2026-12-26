package holon_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type (
	object   = map[string]any
	rpcError struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    object `json:"data,omitempty"`
	}
	message struct {
		ID     any       `json:"id,omitempty"`
		Method string    `json:"method,omitempty"`
		Params object    `json:"params,omitempty"`
		Result object    `json:"result,omitempty"`
		Error  *rpcError `json:"error,omitempty"`
	}
	task struct {
		state  object
		cancel context.CancelFunc
	}
	// platform stands in for Holon's endpoint in front of one app. It keeps tasks and passes other calls through.
	platform struct {
		t      *testing.T
		app    string
		mu     sync.Mutex
		tasks  map[string]*task
		starts []http.Header
		cut    chan struct{} // ends one stream
		// answer, if it returns true, has answered the request in the endpoint's place.
		answer func(w http.ResponseWriter, r *http.Request, asked message) bool
	}
)

func (p *platform) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var asked message
	if err := json.Unmarshal(body, &asked); err != nil {
		p.t.Error(err)
	}
	p.mu.Lock()
	answer := p.answer
	p.mu.Unlock()
	meta, _ := asked.Params["_meta"].(object)
	wantName := map[string]any{"tools/call": asked.Params["name"], "events/stream": asked.Params["name"]}[asked.Method]
	if strings.HasPrefix(asked.Method, "tasks/") {
		wantName = asked.Params["taskId"]
	}
	got := r.Header.Get("Mcp-Name")
	if encoded, ok := strings.CutPrefix(got, "=?base64?"); ok {
		decoded, _ := base64.StdEncoding.DecodeString(strings.TrimSuffix(encoded, "?="))
		got = string(decoded)
	}
	if got != wantName || r.Header.Get("Mcp-Method") != asked.Method {
		p.t.Errorf("%s of %v has headers %q", asked.Method, wantName, r.Header)
	}
	switch id, _ := asked.Params["taskId"].(string); {
	case answer != nil && answer(w, r, asked):
	case asked.Method == "tools/call" && meta["sh.holon/task"] == true:
		extensions := meta["io.modelcontextprotocol/clientCapabilities"].(object)["extensions"].(object)
		if extensions["io.modelcontextprotocol/tasks"] == nil {
			p.t.Errorf("start without the extension: %v", extensions)
		}
		delete(extensions, "io.modelcontextprotocol/tasks")
		delete(meta, "sh.holon/task")
		p.start(w, r, asked)
	case asked.Method == "tasks/get" || asked.Method == "tasks/cancel":
		p.mu.Lock()
		found := p.tasks[id]
		var state object
		if found != nil {
			state = maps.Clone(found.state)
		}
		p.mu.Unlock()
		if found == nil {
			respond(w, message{ID: asked.ID, Error: &rpcError{Code: -32602, Message: "Task not found"}})
			return
		}
		if asked.Method == "tasks/cancel" {
			state = object{"resultType": "complete"}
			p.mu.Lock()
			found.state["cancelled"] = true
			p.mu.Unlock()
			if told := p.forward(r.Context(), r.Header, message{ID: 1, Method: "tasks/cancel", Params: asked.Params}); told.Error != nil {
				p.t.Errorf("tasks/cancel at the app: %+v", told.Error)
				found.cancel()
			}
		}
		respond(w, message{ID: asked.ID, Result: state})
	case asked.Method == "events/stream":
		p.stream(w, r, asked)
	default:
		p.t.Errorf("%s reached Holon", asked.Method)
	}
}

// stream serves the rows of an event source as Holon does: from now, or after the cursor.
func (p *platform) stream(w http.ResponseWriter, r *http.Request, asked message) {
	arguments, _ := asked.Params["arguments"].(object)
	if _, ok := arguments["since"]; ok {
		p.t.Errorf("since is sent as an argument: %v", arguments)
	}
	read := func(meta object) message {
		meta["io.modelcontextprotocol/protocolVersion"] = "2026-07-28"
		meta["io.modelcontextprotocol/clientCapabilities"] = object{}
		return p.forward(r.Context(), r.Header, message{
			ID: 1, Method: "tools/call", Params: object{"name": asked.Params["name"], "arguments": arguments, "_meta": meta},
		})
	}
	position, resumed := asked.Params["cursor"].(string)
	position = strings.TrimPrefix(position, "opaque ")
	if !resumed {
		now := read(object{"sh.holon/now": true})
		if now.Result["isError"] == true {
			reason := now.Result["content"].([]any)[0].(object)["text"].(string)
			respond(w, message{ID: asked.ID, Error: &rpcError{Code: -32024, Message: reason}})
			return
		}
		position, _ = now.Result["_meta"].(object)["sh.holon/now"].(object)["position"].(string)
	}
	send := stream(w)
	send(message{Method: "notifications/events/active", Params: object{"cursor": "opaque " + position, "heartbeatMs": 1000}})
	for {
		if position != "" {
			arguments["since"] = position
		}
		rows, _ := read(object{}).Result["structuredContent"].(object)["result"].([]any)
		for _, row := range rows {
			position = fmt.Sprint(row.(object)["id"])
			send(message{Method: "notifications/events/event", Params: object{
				"eventId": position, "name": asked.Params["name"], "timestamp": "2026-12-25T00:00:00Z", "data": row, "cursor": "opaque " + position,
			}})
		}
		select {
		case <-r.Context().Done():
			return
		case <-p.cut:
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// start holds a plain call at the app for a new task, as Holon does.
func (p *platform) start(w http.ResponseWriter, r *http.Request, asked message) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	p.mu.Lock()
	if p.tasks == nil {
		p.tasks = map[string]*task{}
	}
	id := fmt.Sprintf("tâche-%d", len(p.tasks)+1)
	started := &task{object{"resultType": "complete", "taskId": id, "status": "working", "pollIntervalMs": 10}, cancel}
	p.starts = append(p.starts, r.Header)
	p.mu.Unlock()
	asked.Params["_meta"].(object)["sh.holon/run"] = id
	asked.Params["_meta"].(object)["progressToken"] = id
	settle := func(ended message) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch {
		case ended.Error != nil:
			started.state["status"], started.state["error"] = "failed", ended.Error
		case started.state["cancelled"] == true && ended.Result["isError"] == true:
			started.state["status"] = "cancelled"
		default:
			started.state["status"], started.state["result"] = "completed", ended.Result
		}
	}
	first := make(chan message, 1) // the notice that the function began, or an answer that came before it
	go func() {
		began := false
		ended := p.forward(ctx, r.Header, asked, func(notice message) {
			if meta, _ := notice.Params["_meta"].(object); meta["sh.holon/began"] == true {
				began = true
				first <- notice
			}
		})
		if began {
			settle(ended)
		} else {
			first <- ended
		}
	}()
	if answered := <-first; answered.Method == "" {
		answered.ID = asked.ID
		respond(w, answered)
		return
	}
	p.mu.Lock()
	p.tasks[id] = started
	p.mu.Unlock()
	respond(w, message{ID: asked.ID, Result: object{"resultType": "task", "taskId": id, "status": "working"}})
}

func (p *platform) forward(ctx context.Context, header http.Header, asked message, noticed ...func(message)) message {
	body, _ := json.Marshal(object{"jsonrpc": "2.0", "id": asked.ID, "method": asked.Method, "params": asked.Params})
	r, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.app, bytes.NewReader(body))
	r.Header = header.Clone()
	r.Header.Set("Mcp-Method", asked.Method)
	r.Header.Del("Content-Length")
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		return message{Error: &rpcError{Code: -32603, Message: "cut", Data: object{"reason": "interrupted"}}}
	}
	defer response.Body.Close()
	lines := bufio.NewScanner(response.Body)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var got message
		if json.Unmarshal(bytes.TrimPrefix(lines.Bytes(), []byte("data: ")), &got) != nil {
			continue
		}
		if got.Method == "" {
			return got
		}
		for _, tell := range noticed {
			tell(got)
		}
	}
	return message{Error: &rpcError{Code: -32603, Message: "cut", Data: object{"reason": "interrupted"}}}
}

func respond(w http.ResponseWriter, answer message) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Version string `json:"jsonrpc"`
		message
	}{"2.0", answer})
}

// stream answers with server-sent events until the request ends.
func stream(w http.ResponseWriter) func(message) {
	w.Header().Set("Content-Type", "text/event-stream")
	return func(m message) {
		data, _ := json.Marshal(struct {
			Version string `json:"jsonrpc"`
			message
		}{"2.0", m})
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
		w.(http.Flusher).Flush()
	}
}

// behindHolon serves app, puts a platform in front of it, and connects to it as another app does.
func behindHolon(t *testing.T, app *holon.App, opts ...holon.ConnectOption) (*mcp.ClientSession, *platform) {
	t.Helper()
	direct := httptest.NewServer(app.Handler(true))
	t.Cleanup(direct.Close)
	p := &platform{t: t, app: direct.URL + "/mcp", cut: make(chan struct{})}
	mux := http.NewServeMux()
	mux.Handle("POST /shop/mcp", p)
	endpoint := httptest.NewServer(mux)
	t.Cleanup(endpoint.Close)
	t.Setenv("SHOP_MCP_URL", direct.URL+"/mcp")
	t.Setenv("SHOP_MCP_TOKEN", "secret")
	t.Setenv("HOLON_APPS_URL", endpoint.URL)
	session, err := holon.Connect(t.Context(), "shop", opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session, p
}
