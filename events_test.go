package holon_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/holontest"
)

func TestSubscribe(t *testing.T) {
	app := newShop()
	session, p := behindHolon(t, app.App)
	app.add()
	app.add()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()

	cursor, err := holon.EventNow(ctx, session, "placed", storeFilter{Store: "sf"})
	if err != nil {
		t.Fatal(err)
	}
	if cursor != "opaque 2" {
		t.Errorf("cursor at the start: %q", cursor)
	}
	var got []string
	take := func(n int) {
		t.Helper()
		got = nil
		for event, err := range holon.SubscribeEvent[storeFilter, row](ctx, session, "placed", storeFilter{Store: "sf"}, cursor) {
			if err != nil {
				t.Fatal(err)
			}
			if want := "opaque " + event.ID; event.Cursor != want {
				t.Errorf("cursor at event %s: %q, want %q", event.ID, event.Cursor, want)
			}
			cursor = event.Cursor
			got = append(got, event.ID)
			if len(got) == n {
				return
			}
		}
	}
	app.add()
	app.add()
	if take(1); !slices.Equal(got, []string{"3"}) {
		t.Errorf("first event: %v", got)
	}
	if take(1); !slices.Equal(got, []string{"4"}) {
		t.Errorf("event after a break: %v", got)
	}
	go func() {
		p.cut <- struct{}{}
		app.add()
	}()
	if take(1); !slices.Equal(got, []string{"5"}) {
		t.Errorf("event after the stream was cut: %v", got)
	}

	cursor = "opaque 1"
	if take(4); !slices.Equal(got, []string{"2", "3", "4", "5"}) {
		t.Errorf("events after a saved cursor: %v", got)
	}
	time.AfterFunc(20*time.Millisecond, stop)
	for _, err := range holon.SubscribeEvent[storeFilter, row](ctx, session, "placed", storeFilter{Store: "sf"}, cursor) {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("end of the context: %v", err)
		}
	}
	if _, err := holon.EventNow(t.Context(), session, "placed", storeFilter{Store: "secret"}); err == nil || !strings.Contains(err.Error(), "You can't see this store.") {
		t.Errorf("refused EventNow: %v", err)
	}
}

// Without Holon's endpoint a subscriber polls the app itself, at once when the app says that something changed, and goes
// on when the app has been away.
func TestSubscribeByPolling(t *testing.T) {
	t.Setenv("SHOP_MCP_URL", "http://shop.test/mcp")
	synctest.Test(t, func(t *testing.T) {
		app := newShop()
		handler, away := app.Handler(true), false
		session := inMemory(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if away && r.Header.Get("Mcp-Method") == "events/poll" {
				away = false
				http.Error(w, "restarting", http.StatusServiceUnavailable)
				return
			}
			handler.ServeHTTP(w, r)
		}))
		since, err := holon.EventNow(t.Context(), session, "placed", storeFilter{})
		if err != nil || since != "start" {
			t.Fatalf("cursor without rows = %q, %v; want start", since, err)
		}
		app.add()
		app.add()
		var got []holon.Event[row]
		told := time.Now()
		for event, err := range holon.SubscribeEvent[storeFilter, row](t.Context(), session, "placed", storeFilter{}, since) {
			if err != nil {
				t.Fatal(err)
			}
			if waited := time.Since(told); waited > 2*time.Second {
				t.Errorf("event %s came after %v", event.ID, waited)
			}
			if got = append(got, event); len(got) == 4 {
				break
			}
			if len(got) > 1 {
				synctest.Wait()
				away, told = len(got) == 3, time.Now()
				app.add()
				app.Changed(t.Context())
			}
		}
		want := []holon.Event[row]{{ID: "1", Cursor: "1", Data: row{1}}, {ID: "2", Cursor: "2", Data: row{2}}, {ID: "3", Cursor: "3", Data: row{3}}, {ID: "4", Cursor: "4", Data: row{4}}}
		if !reflect.DeepEqual(got, want) || away {
			t.Errorf("events = %+v, want %+v", got, want)
		}
		for _, err := range holon.SubscribeEvent[storeFilter, struct{ ID bool }](t.Context(), session, "placed", storeFilter{}, "start") {
			if err == nil || !strings.Contains(err.Error(), `shop.placed: event "1"`) {
				t.Errorf("a row of another type: %v", err)
			}
		}
	})
}

func TestSubscriptionStreams(t *testing.T) {
	t.Setenv("SHOP_MCP_URL", "http://shop.test/mcp")
	active := func(ms int, cursor any) message {
		return message{Method: "notifications/events/active", Params: object{"heartbeatMs": ms, "cursor": cursor}}
	}
	event := func(id string, data any) message {
		return message{Method: "notifications/events/event", Params: object{"eventId": id, "data": data, "cursor": id}}
	}
	ended := message{Method: "notifications/events/terminated", Params: object{"error": rpcError{Code: -32024, Message: "No longer allowed."}}}
	heartbeat := message{Method: "notifications/events/heartbeat", Params: object{"cursor": "h"}}
	failing := message{Method: "notifications/events/error", Params: object{"error": rpcError{Code: -32603, Message: "Try again."}}}
	for name, tc := range map[string]struct {
		streams [][]message
		cursors []any
		events  int
		err     string
	}{
		"terminated":      {[][]message{{active(1000, "a"), failing, event("1", row{1}), ended}}, []any{"start"}, 1, "No longer allowed."},
		"heartbeat moves": {[][]message{{active(1000, "a"), heartbeat}, {active(1000, "b"), ended}}, []any{"start", "h"}, 0, "No longer allowed."},
		"null cursor":     {[][]message{{active(1000, "a"), event("1", row{1})}, {active(1000, nil), ended}}, []any{"start", "1"}, 1, "No longer allowed."},
		"wrong row":       {[][]message{{active(1000, "a"), event("1", "text")}}, []any{"start"}, 0, `shop.placed: event "1"`},
		"later refusal": {[][]message{{active(1000, "a")}, {{ID: 1, Error: &rpcError{Code: -32023, Message: "No such event."}}}}, []any{"start", "a"}, 0,
			"No such event."},
		"away": {[][]message{{{ID: 1, Error: &rpcError{Code: -32603, Message: "Try again."}}}, {active(1000, "a")}, {ended}}, []any{"start", "start", "a"}, 0,
			"No longer allowed."},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var asked []any
				session := inMemory(t, &platform{t: t, answer: func(w http.ResponseWriter, _ *http.Request, m message) bool {
					asked = append(asked, m.Params["cursor"])
					send := stream(w)
					for _, message := range tc.streams[len(asked)-1] {
						send(message)
					}
					return true
				}})
				events := 0
				var lastErr error
				for _, err := range holon.SubscribeEvent[storeFilter, row](t.Context(), session, "placed", storeFilter{}, "start") {
					if err != nil {
						lastErr = err
					} else {
						events++
					}
				}
				if lastErr == nil || !strings.Contains(lastErr.Error(), tc.err) || events != tc.events || !slices.Equal(asked, tc.cursors) {
					t.Errorf("%d events from cursors %v (want %v), then %v", events, asked, tc.cursors, lastErr)
				}
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		opened := 0
		session := inMemory(t, &platform{t: t, answer: func(w http.ResponseWriter, r *http.Request, _ message) bool {
			send := stream(w)
			send(active(1, "a"))
			if opened++; opened < 2 {
				<-r.Context().Done()
				return true
			}
			send(ended)
			return true
		}})
		started := time.Now()
		for range holon.SubscribeEvent[storeFilter, row](t.Context(), session, "placed", storeFilter{}, "start") {
		}
		if waited := time.Since(started); waited < 3*time.Second || waited > 4*time.Second {
			t.Errorf("a silent stream was left after %v", waited)
		}
	})
}

func TestEvents(t *testing.T) {
	app := newShop()
	_, p := behindHolon(t, app.App)
	ask := func(method, name string, params object) message {
		params["_meta"] = object{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientCapabilities": object{}}
		header := http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json, text/event-stream"}, "Mcp-Protocol-Version": {"2026-07-28"}, "Mcp-Name": {name}}
		return p.forward(t.Context(), header, message{ID: 1, Method: method, Params: params})
	}
	extensions := ask("server/discover", "", object{}).Result["capabilities"].(object)["extensions"]
	if want := (object{"io.modelcontextprotocol/events": object{}}); !reflect.DeepEqual(extensions, want) {
		t.Errorf("extensions = %v, want %v", extensions, want)
	}
	// Events must NOT appear in tools/list.
	for _, tool := range ask("tools/list", "", object{}).Result["tools"].([]any) {
		if tool.(object)["name"] == "placed" {
			t.Errorf("event placed appeared in tools/list")
		}
	}
	listed, _ := json.Marshal(ask("events/list", "", object{}).Result["events"])
	if want := `[{"name": "placed", "description": "Orders placed in a store, oldest first.", "delivery": ["poll"],
		"inputSchema": {"type": "object", "properties": {"store": {"type": "string"}}, "additionalProperties": false},
		"payloadSchema": {"type": "object", "properties": {"id": {"type": "integer", "minimum": -9223372036854776000, "maximum": 9223372036854776000}}, "required": ["id"], "additionalProperties": false}}]`; !sameJSON(string(listed), want) {
		t.Errorf("events = %s, want %s", listed, want)
	}

	for _, method := range []string{"events/poll", "tasks/get", "tasks/cancel"} {
		if answer := ask(method, "quiet", object{"name": "placed", "taskId": "placed:1:a"}); answer.Error == nil || answer.Error.Code != -32020 {
			t.Errorf("%s with a header that names another function: %+v", method, answer)
		}
		if answer := p.forward(t.Context(), http.Header{"Content-Type": {"application/json"}, "Accept": {"*/*"}}, message{ID: 1, Method: method}); answer.Error == nil || answer.Error.Code != -32602 {
			t.Errorf("%s without params: %+v", method, answer)
		}
	}
	poll := func(params object) string {
		answer := ask("events/poll", params["name"].(string), params)
		if answer.Error != nil {
			return fmt.Sprint(answer.Error.Code)
		}
		ids := []any{}
		for _, event := range answer.Result["events"].([]any) {
			ids = append(ids, event.(object)["eventId"], event.(object)["data"].(object)["id"])
		}
		return fmt.Sprintf("%v %v %v", ids, answer.Result["cursor"], answer.Result["hasMore"])
	}
	if got := poll(object{"name": "placed"}); got != "[] start false" {
		t.Errorf("without rows: %s", got)
	}
	app.add()
	app.add()
	app.Event("quiet", "Say nothing.",
		func(context.Context, storeFilter, string) ([]row, error) { return nil, nil },
		func(context.Context, storeFilter) (string, error) { return "", nil },
	)
	for _, tc := range []struct {
		params object
		want   string
	}{
		{object{"name": "placed", "cursor": nil, "arguments": nil}, "[] 2 false"},
		{object{"name": "placed", "cursor": ""}, "[1 1 2 2] 2 false"},
		{object{"name": "placed", "cursor": "start"}, "[1 1 2 2] 2 false"},
		{object{"name": "placed", "cursor": "start", "maxEvents": 2}, "[1 1 2 2] 2 false"},
		{object{"name": "placed", "cursor": "start", "maxEvents": 1}, "[1 1] 1 true"},
		{object{"name": "placed", "cursor": "1", "arguments": object{"store": "sf"}}, "[2 2] 2 false"},
		{object{"name": "placed", "cursor": "2"}, "[] 2 false"},
		{object{"name": "quiet", "cursor": "start"}, "[] start false"},
		{object{"name": "quiet", "cursor": ""}, "[] start false"},
		{object{"name": "place"}, "-32023"},
		{object{"name": "placed", "arguments": object{"store": "secret"}}, "-32024"},
		{object{"name": "placed", "arguments": object{"store": "broken"}}, "-32603"},
	} {
		if got := poll(tc.params); got != tc.want {
			t.Errorf("%v: %s, want %s", tc.params, got, tc.want)
		}
	}
}

func TestHolonAsksOutsideACall(t *testing.T) {
	const asks = "Let reports act as you to continue: https://console.example.com/#/delegations"
	missing := &rpcError{Code: 1002, Message: asks, Data: object{"type": "https://holonlabs.ai/problems/delegation-required"}}
	session := caller(t, nil, func(w http.ResponseWriter, _ *http.Request, asked message) bool {
		switch {
		case asked.Method == "events/stream" && asked.Params["name"] == "polled":
			respond(w, message{ID: asked.ID, Error: &rpcError{Code: -32601, Message: "Method not found"}})
		case asked.Method == "events/stream":
			send := stream(w)
			send(message{Method: "notifications/events/active", Params: object{"cursor": "1"}})
			send(message{Method: "notifications/events/terminated", Params: object{"error": missing}})
		default:
			respond(w, message{ID: asked.ID, Error: missing})
		}
		return true
	})
	follow := func(event string) func(context.Context) error {
		return func(ctx context.Context) (last error) {
			for _, err := range holon.SubscribeEvent[storeFilter, row](ctx, session, event, storeFilter{}, "start") {
				last = err
			}
			return last
		}
	}
	for name, ask := range map[string]func(context.Context) error{
		"polled":   follow("polled"),
		"streamed": follow("streamed"),
		"task": func(ctx context.Context) error {
			_, err := holon.TaskOf(session, "export", "export:1:a", decodeCall[exported]("export")).Result(ctx)
			return err
		},
	} {
		app := orders("")
		fn := app.Fn.Read(name, "Follow it.", func(ctx context.Context, _ struct{}) (string, error) { return "", ask(ctx) })
		if _, err := holontest.Call(t.Context(), holontest.New(t, app), fn, struct{}{}); err == nil || !strings.HasSuffix(err.Error(), asks) {
			t.Errorf("%s: the caller reads %v", name, err)
		}
	}
}
