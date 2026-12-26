package holon_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type page struct{ Result []row }

func subscribe(ctx context.Context, session holon.ToolCaller, in after) (*holon.Subscription[row], error) {
	return holon.Subscribe[row](ctx, session, call[after, page]("placed"), in)
}

func TestSubscribe(t *testing.T) {
	app := newShop()
	session, p := behindHolon(t, app.App)
	app.add()
	app.add()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	sub, err := subscribe(ctx, session, after{Store: "sf"})
	if err != nil {
		t.Fatal(err)
	}
	if sub.Cursor() != "opaque 2" {
		t.Errorf("cursor at the start: %q", sub.Cursor())
	}
	var got []string
	take := func(n int) {
		t.Helper()
		got = nil
		for event, err := range sub.All() {
			if err != nil {
				t.Fatal(err)
			}
			if want := holon.Cursor("opaque " + event.ID); sub.Cursor() != want {
				t.Errorf("cursor at event %s: %q", event.ID, sub.Cursor())
			}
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

	later, err := subscribe(ctx, session, after{Since: "opaque 1"})
	if err != nil {
		t.Fatal(err)
	}
	sub = later
	if take(4); !slices.Equal(got, []string{"2", "3", "4", "5"}) {
		t.Errorf("events after a saved cursor: %v", got)
	}
	time.AfterFunc(20*time.Millisecond, stop)
	for _, err := range sub.All() {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("end of the context: %v", err)
		}
	}
	if _, err := subscribe(t.Context(), session, after{Store: "secret"}); err == nil || !strings.Contains(err.Error(), "You can't see this store.") {
		t.Errorf("refused subscription: %v", err)
	}
}

func TestSubscriptionStreams(t *testing.T) {
	t.Setenv("SHOP_MCP_URL", "http://shop.test/mcp")
	active := func(ms int64, cursor any) message {
		return message{Method: "notifications/events/active", Params: object{"heartbeatMs": ms, "cursor": cursor}}
	}
	event := func(id string, data any) message {
		return message{Method: "notifications/events/event", Params: object{"eventId": id, "data": data, "cursor": id}}
	}
	ended := message{Method: "notifications/events/terminated", Params: object{"error": rpcError{Code: -32024, Message: "No longer allowed."}}}
	heartbeat := message{Method: "notifications/events/heartbeat", Params: object{"cursor": "h"}}
	failing := message{Method: "notifications/events/error", Params: object{"error": rpcError{Code: -32603, Message: "Try again."}}}
	for name, tc := range map[string]struct {
		streams [][]message // the messages of each stream, the first of which is sent twice: to Subscribe and to All
		cursors []any       // what each stream was asked to go on from
		ids     []string
		err     string
	}{
		"terminated":            {[][]message{{active(1000, "a"), failing, event("1", row{1}), ended}}, []any{nil, "a"}, []string{"1"}, "No longer allowed."},
		"terminated null error": {[][]message{{active(1000, "a"), {Method: "notifications/events/terminated", Params: object{"error": nil}}}}, []any{nil, "a"}, nil, "terminated"},
		"terminated no params":  {[][]message{{active(1000, "a"), {Method: "notifications/events/terminated"}}}, []any{nil, "a"}, nil, "terminated"},
		"malformed params":      {[][]message{{active(1000, "a"), {Method: "notifications/events/heartbeat", Params: object{"heartbeatMs": "bad"}}}}, []any{nil, "a"}, nil, "heartbeat"},
		"empty result":          {[][]message{{active(1000, "a"), {ID: 1, Result: object{}}}}, []any{nil, "a"}, nil, "ended unexpectedly"},
		"pre-active event":      {[][]message{{event("0", row{1}), active(1000, "a"), event("1", row{2}), ended}}, []any{nil, "a"}, []string{"0", "1"}, "No longer allowed."},
		"heartbeat moves":       {[][]message{{active(1000, "a"), heartbeat}, {active(1000, "b"), ended}}, []any{nil, "a", "h"}, nil, "No longer allowed."},
		"null cursor":           {[][]message{{active(1000, "a"), event("1", row{1})}, {active(1000, nil), ended}}, []any{nil, "a", "1"}, []string{"1"}, "No longer allowed."},
		"wrong row":             {[][]message{{active(1000, "a"), event("1", "text")}}, []any{nil, "a"}, nil, `shop.placed: event "1"`},
		"later refusal": {[][]message{{active(1000, "a")}, {{ID: 1, Error: &rpcError{Code: -32023, Message: "No such event."}}}}, []any{nil, "a", "a"}, nil,
			"No such event."},
		"away": {[][]message{{{ID: 1, Error: &rpcError{Code: -32603, Message: "Try again."}}}, {active(1000, "a")}, {ended}}, []any{nil, nil, nil, "a"}, nil,
			"No longer allowed."},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var asked []any
				session := inMemory(t, &platform{t: t, answer: func(w http.ResponseWriter, _ *http.Request, m message) bool {
					asked = append(asked, m.Params["cursor"])
					send := stream(w)
					for _, msg := range tc.streams[max(len(asked)-2, 0)] {
						send(msg)
					}
					return true
				}})
				sub, err := subscribe(t.Context(), session, after{})
				if err != nil {
					t.Fatal(err)
				}
				var ids []string
				for ev, err2 := range sub.All() {
					err = err2
					if err == nil {
						ids = append(ids, ev.ID)
					}
				}
				if err == nil || !strings.Contains(err.Error(), tc.err) || !slices.Equal(ids, tc.ids) || !slices.Equal(asked, tc.cursors) {
					t.Errorf("events %v from cursors %v, then %v", ids, asked, err)
				}
			})
		})
	}

	// Silent stream reconnects after 3 heartbeats; Subscribe leaves no stream open; huge heartbeatMs clamps without overflow.
	synctest.Test(t, func(t *testing.T) {
		opened, open := 0, 0
		session := inMemory(t, &platform{t: t, answer: func(w http.ResponseWriter, r *http.Request, _ message) bool {
			send := stream(w)
			if opened++; opened < 3 {
				send(active(1, "a"))
				open++
				<-r.Context().Done()
				open--
				return true
			}
			send(active(math.MaxInt64, "b"))
			time.Sleep(10 * time.Second)
			send(event("1", row{1}))
			send(ended)
			return true
		}})
		sub, err := subscribe(t.Context(), session, after{})
		if synctest.Wait(); err != nil || open != 0 {
			t.Fatalf("%d streams are open before a loop: %v", open, err)
		}
		started := time.Now()
		var ids []string
		for ev, err2 := range sub.All() {
			err = err2
			if err == nil {
				ids = append(ids, ev.ID)
			}
		}
		if waited := time.Since(started); waited < 13*time.Second || waited > 15*time.Second || !slices.Equal(ids, []string{"1"}) || err == nil {
			t.Errorf("waited %v, ids=%v, err=%v", waited, ids, err)
		}
	})

	// Repeated heartbeats before active cannot extend openTimeout past 1 minute, and nil arguments are normalized to {}.
	synctest.Test(t, func(t *testing.T) {
		var sawArgs any
		attempts := 0
		session := inMemory(t, &platform{t: t, answer: func(w http.ResponseWriter, r *http.Request, m message) bool {
			sawArgs = m.Params["arguments"]
			send := stream(w)
			if attempts++; attempts > 1 {
				send(active(1000, "a"))
				return true
			}
			for {
				send(heartbeat)
				select {
				case <-r.Context().Done():
					return true
				case <-time.After(15 * time.Second):
				}
			}
		}})
		started := time.Now()
		_, err := holon.Subscribe[row](t.Context(), session, func(ctx context.Context, caller holon.ToolCaller, _ holon.NoInput) (page, error) {
			_, err := caller.CallTool(ctx, &mcp.CallToolParams{Name: "placed"})
			return page{}, err
		}, holon.NoInput{})
		if err != nil || attempts != 2 || time.Since(started) < time.Minute || time.Since(started) > time.Minute+2*time.Second {
			t.Errorf("stalled open: attempts=%d err=%v after %v", attempts, err, time.Since(started))
		}
		if args, ok := sawArgs.(object); !ok || args == nil {
			t.Errorf("nil arguments sent as %#v, want empty object", sawArgs)
		}
	})
}

func TestEvents(t *testing.T) {
	app := newShop()
	_, p := behindHolon(t, app.App)
	ask := func(method string, params object) message {
		params["_meta"] = object{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientCapabilities": object{}}
		header := http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json, text/event-stream"}, "Mcp-Protocol-Version": {"2026-07-28"}}
		return p.forward(t.Context(), header, message{ID: 1, Method: method, Params: params})
	}
	extensions := ask("server/discover", object{}).Result["capabilities"].(object)["extensions"]
	if want := (object{"io.modelcontextprotocol/events": object{}}); !reflect.DeepEqual(extensions, want) {
		t.Errorf("extensions = %v, want %v", extensions, want)
	}
	listed, _ := json.Marshal(ask("events/list", object{}).Result["events"])
	if want := `[{"name": "placed", "description": "Orders placed in a store, oldest first.", "delivery": ["poll"],
		"inputSchema": {"type": "object", "properties": {"store": {"type": "string"}}, "additionalProperties": false},
		"payloadSchema": {"type": "object", "properties": {"id": {"type": "integer", "minimum": -9223372036854776000, "maximum": 9223372036854776000}}, "required": ["id"], "additionalProperties": false}}]`; !sameJSON(string(listed), want) {
		t.Errorf("events = %s, want %s", listed, want)
	}

	poll := func(params object) string {
		answer := ask("events/poll", params)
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
	type quiet struct {
		Rows []row `json:"rows,omitempty"`
	}
	app.Fn.Read("Say nothing.", func(context.Context, after) (quiet, error) { return quiet{}, nil }, holon.WithName("quiet"),
		holon.WithNow(func(context.Context, after) (holon.Cursor, error) { return "", nil }))
	for _, tc := range []struct {
		params object
		want   string
	}{
		{object{"name": "placed", "cursor": nil, "arguments": nil}, "[] 2 false"},
		{object{"name": "placed", "cursor": "start"}, "[1 1 2 2] 2 true"},
		{object{"name": "placed", "cursor": "start", "maxEvents": 1}, "[1 1] 1 true"},
		{object{"name": "placed", "cursor": "1", "arguments": object{"store": "sf"}}, "[2 2] 2 true"},
		{object{"name": "placed", "cursor": "2"}, "[] 2 false"},
		{object{"name": "quiet", "cursor": "start"}, "[] start false"},
		{object{"name": "place"}, "-32023"},
		{object{"name": "placed", "arguments": object{"store": "secret"}}, "-32024"},
		{object{"name": "placed", "arguments": object{"store": "broken"}}, "-32603"},
	} {
		if got := poll(tc.params); got != tc.want {
			t.Errorf("%v: %s, want %s", tc.params, got, tc.want)
		}
	}
}
