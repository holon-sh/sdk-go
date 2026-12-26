package holon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
	// platform stands in for Holon's endpoint in front of one app, which serves its events.
	platform struct {
		t   *testing.T
		app string
		cut chan struct{} // ends one stream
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
	if r.Header.Get("Mcp-Name") != asked.Params["name"] || r.Header.Get("Mcp-Method") != asked.Method {
		p.t.Errorf("%s of %v has headers %q", asked.Method, asked.Params["name"], r.Header)
	}
	switch {
	case p.answer != nil && p.answer(w, r, asked):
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
	poll := func(cursor any) message {
		header := r.Header.Clone()
		header.Set("Mcp-Method", "events/poll")
		return p.forward(r.Context(), header, message{ID: 1, Method: "events/poll", Params: object{
			"name": asked.Params["name"], "arguments": arguments, "cursor": cursor, "_meta": asked.Params["_meta"],
		}})
	}
	cursor := asked.Params["cursor"]
	if saved, ok := cursor.(string); ok {
		cursor = strings.TrimPrefix(saved, "opaque ")
	} else {
		now := poll(nil)
		if now.Error != nil {
			respond(w, message{ID: asked.ID, Error: now.Error})
			return
		}
		cursor = now.Result["cursor"]
	}
	send := stream(w)
	send(message{Method: "notifications/events/active", Params: object{"cursor": fmt.Sprint("opaque ", cursor), "heartbeatMs": 1000}})
	for {
		read := poll(cursor).Result
		events, _ := read["events"].([]any)
		for _, event := range events {
			params := event.(object)
			params["cursor"] = fmt.Sprint("opaque ", params["eventId"])
			send(message{Method: "notifications/events/event", Params: params})
		}
		if events != nil {
			cursor = read["cursor"]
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

func (p *platform) forward(ctx context.Context, header http.Header, asked message) message {
	body, _ := json.Marshal(object{"jsonrpc": "2.0", "id": asked.ID, "method": asked.Method, "params": asked.Params})
	r, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.app, bytes.NewReader(body))
	r.Header = header.Clone()
	r.Header.Set("Mcp-Method", asked.Method)
	r.Header.Del("Content-Length")
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		return message{Error: &rpcError{Code: -32603, Message: "cut"}}
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(response.Body)
	if _, data, streamed := bytes.Cut(answer, []byte("data: ")); streamed {
		answer = data
	}
	var got message
	if err := json.Unmarshal(answer, &got); err != nil {
		return message{Error: &rpcError{Code: -32603, Message: "cut"}}
	}
	return got
}

func encodeRPC(m message) []byte {
	data, _ := json.Marshal(struct {
		Version string `json:"jsonrpc"`
		message
	}{"2.0", m})
	return data
}

func respond(w http.ResponseWriter, answer message) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(encodeRPC(answer))
}

// stream answers with server-sent events until the request ends.
func stream(w http.ResponseWriter) func(message) {
	w.Header().Set("Content-Type", "text/event-stream")
	return func(m message) {
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", encodeRPC(m))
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
	return open(t, "shop", opts...), p
}
