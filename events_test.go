package holon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/holontest"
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
	active := func(ms int, cursor any) message {
		return message{Method: "notifications/events/active", Params: object{"heartbeatMs": ms, "cursor": cursor}}
	}
	event := func(id string, data any) message {
		return message{Method: "notifications/events/event", Params: object{"eventId": id, "data": data, "cursor": id}}
	}
	ended := message{Method: "notifications/events/terminated", Params: object{"error": rpcError{Code: -32024, Message: "No longer allowed."}}}
	heartbeat := message{Method: "notifications/events/heartbeat", Params: object{"cursor": "h"}}
	failing := message{Method: "notifications/events/error", Params: object{"error": rpcError{Code: -32603, Message: "Try again."}}}
	broken := message{ID: 1, Error: &rpcError{Code: -32603, Message: "Try again."}}
	for name, tc := range map[string]struct {
		streams [][]message // the messages of each stream of a loop, the first of which then ends
		cursors []any       // what each of them was asked to go on from
		events  int
		err     string
	}{
		"terminated":      {[][]message{{active(1000, "a"), failing, event("1", row{1}), ended}}, []any{"start"}, 1, "No longer allowed."},
		"heartbeat moves": {[][]message{{active(1000, "a"), heartbeat}, {active(1000, "b"), ended}}, []any{"start", "h"}, 0, "No longer allowed."},
		"null cursor":     {[][]message{{active(1000, "a"), event("1", row{1})}, {active(1000, nil), ended}}, []any{"start", "1"}, 1, "No longer allowed."},
		"wrong row":       {[][]message{{active(1000, "a"), event("1", "text")}}, []any{"start"}, 0, `shop.placed: event "1"`},
		"later refusal": {[][]message{{active(1000, "a")}, {{ID: 1, Error: &rpcError{Code: -32023, Message: "No such event."}}}}, []any{"start", "a"}, 0,
			"No such event."},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var asked []any
				session := inMemory(t, &platform{t: t, answer: func(w http.ResponseWriter, _ *http.Request, m message) bool {
					send := stream(w)
					if m.Params["cursor"] == nil {
						send(active(1000, "start"))
						return true
					}
					asked = append(asked, m.Params["cursor"])
					for _, message := range tc.streams[len(asked)-1] {
						send(message)
					}
					return true
				}})
				sub, err := subscribe(t.Context(), session, after{})
				if err != nil {
					t.Fatal(err)
				}
				events := 0
				for _, err = range sub.All() {
					if err == nil {
						events++
					}
				}
				if err == nil || !strings.Contains(err.Error(), tc.err) || events != tc.events || !slices.Equal(asked, tc.cursors) {
					t.Errorf("%d events from cursors %v, then %v", events, asked, err)
				}
			})
		})
	}
	t.Run("silent", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			opened, open := 0, 0
			session := inMemory(t, &platform{t: t, answer: func(w http.ResponseWriter, r *http.Request, _ message) bool {
				opened++
				open++
				defer func() { open-- }()
				send := stream(w)
				send(active(1, "a"))
				if opened < 3 {
					<-r.Context().Done()
				} else {
					send(ended)
				}
				return true
			}})
			sub, err := subscribe(t.Context(), session, after{})
			if err != nil {
				t.Fatal(err)
			}
			if synctest.Wait(); open != 0 {
				t.Error("a subscription that nothing loops over holds a stream open")
			}
			started := time.Now()
			for range sub.All() {
			}
			if waited := time.Since(started); waited < 3*time.Second || waited > 4*time.Second || opened != 3 {
				t.Errorf("a silent stream was left after %v, %d opened", waited, opened)
			}
		})
	})
	t.Run("away", func(t *testing.T) {
		var logs bytes.Buffer
		before := slog.Default()
		defer slog.SetDefault(before)
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		synctest.Test(t, func(t *testing.T) {
			asked := 0
			session := inMemory(t, &platform{t: t, answer: func(w http.ResponseWriter, _ *http.Request, _ message) bool {
				switch asked++; asked {
				case 1, 2:
					http.Error(w, "no app here yet", http.StatusBadGateway)
				case 3:
					respond(w, broken)
				default:
					stream(w)(active(1000, "a"))
				}
				return true
			}})
			sub, err := subscribe(t.Context(), session, after{})
			if err != nil || sub.Cursor() != "a" || asked != 4 {
				t.Errorf("after %d requests: %v", asked, err)
			}
		})
		if got := strings.Count(logs.String(), "subscribing to shop.placed failed and is tried again until it works"); got != 1 {
			t.Errorf("%d warnings:\n%s", got, logs.String())
		}
	})
}

func TestNow(t *testing.T) {
	app := newShop()
	session := connect(t, holontest.New(t, app.App))
	ask := func(store string) *mcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Meta: mcp.Meta{"sh.holon/now": true}, Name: "placed", Arguments: after{Store: store},
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	for _, position := range []any{nil, "1"} {
		result := ask("sf")
		got, _ := json.Marshal([]any{result.Meta["sh.holon/now"], result.StructuredContent, result.IsError})
		if want, _ := json.Marshal([]any{object{"position": position}, object{"result": []any{}}, false}); !sameJSON(string(got), string(want)) {
			t.Errorf("now = %s, want %s", got, want)
		}
		app.add()
	}
	if refused := ask("secret"); !refused.IsError || text(refused) != "You can't see this store." || refused.Meta["sh.holon/failed"] != nil {
		t.Errorf("refusing now: %+v", refused)
	}
	if failed := ask("broken"); !failed.IsError || failed.Meta["sh.holon/failed"] != true {
		t.Errorf("failing now: %+v", failed)
	}
}
