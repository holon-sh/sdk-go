package holon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	eventsExtension = "io.modelcontextprotocol/events"
	// nowKey is in a call that asks an event source where now is, and in the result that says it.
	nowKey = "sh.holon/now"

	sinceField = "since"

	// openTimeout bounds how long a subscription waits to be confirmed.
	openTimeout = time.Minute
	// deadHeartbeats is how many heartbeats in a row a stream can miss before it counts as lost.
	deadHeartbeats = 3
)

// Cursor is a place among the rows of an event source: in the function that [WithNow] marks, the id of the last row that
// a caller has, or empty if it has none. A caller gets its cursors from [Subscription.Cursor]. Those are Holon's, to save
// and give back unchanged, and are not the id of a row.
type Cursor string

// WithNow makes a Read function an event source, whose rows are events that callers can subscribe to. The function takes
// a place as an optional field of type [Cursor] named "since", and returns the rows after it, oldest first, as its only
// list. Each row has an "id", a string or a whole number, which is its place. Without since it returns the first page.
//
// now returns the place of the newest row, or an empty Cursor if there are no rows. A new subscriber starts there, so it
// gets only what comes next. now sees the caller's arguments and refuses a subscription by returning a [ToolError].
//
// The write that causes an event declares nothing: it stores the row. Holon reads again when a write ends or the app calls
// [App.Changed], and at least once a minute. Rows must become visible in the order of their places, or one is missed, and
// the function compares places, as in id > since, because the row at since may be gone.
func WithNow[In any](now func(context.Context, In) (Cursor, error)) ReadOption {
	return readOption(func(c *config) {
		c.nowType, c.now = reflect.TypeFor[In](), nil
		if now != nil {
			c.now = func(ctx context.Context, in any) (Cursor, error) { return now(ctx, in.(In)) }
		}
	})
}

func checkEventSource[In any](cfg config, input, output any) error {
	in := reflect.TypeFor[In]()
	switch {
	case cfg.now == nil:
		return errors.New("WithNow was given a nil function")
	case cfg.nowType != in:
		return fmt.Errorf("WithNow expects %v, got %v", in, cfg.nowType)
	case cfg.task:
		return errors.New("cannot have both WithNow and WithTask")
	}
	inputs, _ := input.(*jsonschema.Schema)
	takesPlace := slices.ContainsFunc(reflect.VisibleFields(in), func(field reflect.StructField) bool {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		return name == sinceField && field.Type == reflect.TypeFor[Cursor]()
	})
	if inputs == nil || !takesPlace || slices.Contains(inputs.Required, sinceField) {
		return errors.New("WithNow needs an input field that says where to go on: Since holon.Cursor `json:\"since,omitempty\"`")
	}
	var lists []*jsonschema.Schema
	if outputs, _ := output.(*jsonschema.Schema); outputs != nil {
		for _, property := range outputs.Properties {
			// Holon looks for the rows' schema in this type alone, and not in a list that can be null.
			if property.Type == "array" {
				lists = append(lists, property)
			}
		}
	}
	if len(lists) != 1 {
		return fmt.Errorf("WithNow needs a result that holds exactly one list, of the rows, and this one holds %d", len(lists))
	}
	row := lists[0].Items
	if row == nil || row.Properties["id"] == nil || !slices.Contains(row.Required, "id") ||
		row.Properties["id"].Type != "string" && row.Properties["id"].Type != "integer" {
		return errors.New("WithNow needs rows that each have an id, a string or a whole number")
	}
	return nil
}

func asksNow(call *mcp.CallToolParamsRaw) bool {
	asks, _ := call.Meta[nowKey].(bool)
	return asks
}

// positioned is the answer to a call that asks an event source where now is: no rows, and the place in _meta.
func positioned[Out any](at Cursor, outputKind string) (*mcp.CallToolResult, error) {
	position := map[string]any{"position": nil}
	if at != "" {
		position["position"] = string(at)
	}
	none := func(json.RawMessage) error { return nil }
	result, err := packSuccess(*new(Out), outputKind, none, nil)
	if err != nil {
		return nil, err
	}
	result.Meta = mcp.Meta{nowKey: position}
	return result, nil
}

// Event is one row of another app's event source.
type Event[Row any] struct {
	// ID is the row's id, as text.
	ID string
	// Data is the row.
	Data Row
}

// Subscription is a subscription to another app's event source, from [Subscribe].
type Subscription[Row any] struct {
	ctx    context.Context
	peer   *peer
	name   string
	params map[string]any

	mu     sync.Mutex
	cursor Cursor
}

type eventStream struct {
	*exchange

	ctx     context.Context
	cancel  context.CancelFunc
	silence time.Duration // how long the confirmed stream can be silent before it counts as lost
}

// Subscribe subscribes to another app's event source: the read that call calls, whose rows are of type Row. It is for the
// clients that holon types generate, whose Events has a method for each source.
//
// The since field of in is where the subscription goes on: a cursor that [Subscription.Cursor] gave, or empty to start
// from now. Once Subscribe returns, no later event is missed. It waits while the app can't be reached or fails, and
// returns the function's refusal as an error.
//
// Only a loop over [Subscription.All] holds anything open. The subscription is made as a plain call is, so one in a
// function that answers a request ends with the request.
func Subscribe[Row, In, Out any](ctx context.Context, caller ToolCaller, call func(context.Context, ToolCaller, In) (Out, error), in In) (*Subscription[Row], error) {
	p, session, err := peerOf(ctx, caller)
	if err != nil {
		return nil, err
	}
	params, err := paramsOf(ctx, call, in)
	if err != nil {
		return nil, err
	}
	if params, err = p.outgoing(ctx, session, params); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(params.Arguments)
	if err != nil {
		return nil, err
	}
	var arguments map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &arguments); err != nil {
		return nil, fmt.Errorf("%s.%s: %w", p.name, params.Name, err)
	}
	s := &Subscription[Row]{ctx: ctx, peer: p, name: params.Name}
	if since, ok := arguments[sinceField]; ok {
		if err := json.Unmarshal(since, &s.cursor); err != nil {
			return nil, fmt.Errorf("%s.%s: since: %w", p.name, params.Name, err)
		}
		delete(arguments, sinceField)
	}
	s.params = map[string]any{"name": params.Name, "arguments": arguments}
	stream, err := s.connect()
	if err != nil {
		return nil, err
	}
	stream.close()
	return s, nil
}

// Cursor returns where the subscription is: after the event that All yielded last, or where it started. Save it at once
// and after each event, and a later [Subscribe] with it goes on from there.
func (s *Subscription[Row]) Cursor() Cursor {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cursor
}

func (s *Subscription[Row]) move(to *Cursor) {
	if to == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cursor = *to
}

// All yields the events as they come. It connects again by itself, after growing waits, and goes on at the cursor. An
// error is the last thing it yields: a refusal, or ctx.Err() once the ctx given to [Subscribe] has ended. Another loop
// over All goes on at the cursor. Use All from one goroutine at a time.
func (s *Subscription[Row]) All() iter.Seq2[Event[Row], error] {
	return func(yield func(Event[Row], error) bool) {
		for {
			stream, err := s.connect()
			if err == nil {
				if err = s.follow(stream, yield); err == nil {
					return
				}
				if !final(stream.ctx, err) && sleep(s.ctx, backoff(0)) == nil {
					continue
				}
			}
			yield(Event[Row]{}, cmp.Or(s.ctx.Err(), err))
			return
		}
	}
}

// follow yields the events of a stream until the loop stops, or returns how the stream failed.
func (s *Subscription[Row]) follow(stream *eventStream, yield func(Event[Row], error) bool) error {
	defer stream.close()
	for {
		next, err := s.read(stream)
		switch {
		case err != nil:
			return err
		case next == nil:
			continue
		}
		event := Event[Row]{ID: next.EventID}
		if err := json.Unmarshal(next.Data, &event.Data); err != nil {
			return terminated{fmt.Errorf("%s.%s: event %q: %w", s.peer.name, s.name, next.EventID, err)}
		}
		s.move(next.Cursor)
		if !yield(event, nil) {
			return nil
		}
	}
}

// eventNotice holds the params of every notification on an events/stream.
type eventNotice struct {
	EventID     string          `json:"eventId"`
	Data        json.RawMessage `json:"data"`
	Cursor      *Cursor         `json:"cursor"`
	Truncated   bool            `json:"truncated"`
	HeartbeatMs int64           `json:"heartbeatMs"`
	Error       *jsonrpc.Error  `json:"error"`
}

// terminated is why a subscription ended for good.
type terminated struct{ error }

func (t terminated) Unwrap() error { return t.error }

// connect opens a stream at the cursor, and tries again until it works or is refused.
func (s *Subscription[Row]) connect() (*eventStream, error) {
	for failures := 0; ; failures++ {
		attempt := withStatus(s.ctx)
		stream, err := s.open(attempt)
		switch {
		case err == nil:
			return stream, nil
		case s.ctx.Err() != nil || final(attempt, err):
			return nil, err
		case failures == 0:
			slog.WarnContext(s.ctx, "subscribing to "+s.peer.name+"."+s.name+" failed and is tried again until it works", "error", err)
		}
		if err := sleep(s.ctx, backoff(failures)); err != nil {
			return nil, err
		}
	}
}

// open opens a stream at the cursor and returns once the subscription is confirmed.
func (s *Subscription[Row]) open(ctx context.Context) (*eventStream, error) {
	ctx, cancel := context.WithCancel(ctx)
	params := maps.Clone(s.params)
	if cursor := s.Cursor(); cursor != "" {
		params["cursor"] = cursor
	}
	sent, err := s.peer.open(ctx, s.peer.holon, "events/stream", s.name, params)
	if err != nil {
		cancel()
		return nil, s.peer.explain(err)
	}
	stream := &eventStream{exchange: sent, ctx: ctx, cancel: cancel}
	for stream.silence == 0 {
		if _, err := s.read(stream); err != nil {
			stream.close()
			return nil, s.peer.explain(fmt.Errorf("%s.%s: %w", s.peer.name, s.name, err))
		}
	}
	return stream, nil
}

// read reads one message of the stream, and returns it if it is an event.
func (s *Subscription[Row]) read(stream *eventStream) (*eventNotice, error) {
	ctx, cancel := context.WithTimeout(stream.ctx, cmp.Or(stream.silence, openTimeout))
	defer cancel()
	message, _, err := stream.next(ctx)
	switch {
	case err != nil:
		return nil, err
	case message == nil:
		return nil, io.ErrUnexpectedEOF
	}
	var notice eventNotice
	if err := json.Unmarshal(message.Params, &notice); err != nil {
		return nil, fmt.Errorf("%s: %w", message.Method, err)
	}
	switch message.Method {
	case "notifications/events/active":
		if notice.Truncated {
			slog.WarnContext(ctx, s.peer.name+"."+s.name+" no longer has the events after the cursor, so some were missed")
		}
		stream.silence = deadHeartbeats * time.Duration(max(notice.HeartbeatMs, 1000)) * time.Millisecond
		s.move(notice.Cursor)
	case "notifications/events/heartbeat":
		s.move(notice.Cursor)
	case "notifications/events/event":
		return &notice, nil
	case "notifications/events/terminated":
		return nil, terminated{notice.Error}
	}
	return nil, nil
}

func (e *eventStream) close() {
	e.cancel()
	e.Close()
}
