package holon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"math"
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
	// beginning is the cursor before the first row. Every other cursor is the id of a row.
	beginning = "start"

	sinceField = "since"

	// openTimeout bounds how long a subscription waits to be confirmed.
	openTimeout = time.Minute
	// deadHeartbeats is how many heartbeats in a row a stream can miss before it counts as lost.
	deadHeartbeats = 3
	maxHeartbeatMs = math.MaxInt64 / int64(deadHeartbeats*time.Millisecond)
)

// Cursor is a place among the rows of an event source: the id of the last row that a caller has, or empty if it has none.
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

// checkEventSource returns the field of the function's result that holds the rows, and the schema of a row.
func checkEventSource[In any](cfg config, input, output any) (string, *jsonschema.Schema, error) {
	in := reflect.TypeFor[In]()
	switch {
	case cfg.now == nil:
		return "", nil, errors.New("WithNow was given a nil function")
	case cfg.nowType != in:
		return "", nil, fmt.Errorf("WithNow expects %v, got %v", in, cfg.nowType)
	case cfg.task:
		return "", nil, errors.New("cannot have both WithNow and WithTask")
	}
	inputs, _ := input.(*jsonschema.Schema)
	takesPlace := slices.ContainsFunc(reflect.VisibleFields(in), func(field reflect.StructField) bool {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		return name == sinceField && field.Type == reflect.TypeFor[Cursor]()
	})
	if inputs == nil || !takesPlace || slices.Contains(inputs.Required, sinceField) {
		return "", nil, errors.New("WithNow needs an input field that says where to go on: Since holon.Cursor `json:\"since,omitempty\"`")
	}
	var field string
	var lists []*jsonschema.Schema
	if outputs, _ := output.(*jsonschema.Schema); outputs != nil {
		for name, property := range outputs.Properties {
			// A list that can be null has another type.
			if property.Type == "array" {
				field, lists = name, append(lists, property)
			}
		}
	}
	if len(lists) != 1 {
		return "", nil, fmt.Errorf("WithNow needs a result that holds exactly one list, of the rows, and this one holds %d", len(lists))
	}
	row := lists[0].Items
	if row == nil || row.Properties["id"] == nil || !slices.Contains(row.Required, "id") ||
		row.Properties["id"].Type != "string" && row.Properties["id"].Type != "integer" {
		return "", nil, errors.New("WithNow needs rows that each have an id, a string or a whole number")
	}
	return field, row, nil
}

// eventSource is a function with WithNow, as its app answers for it.
type eventSource struct {
	listed    listedEvent
	rows      string          // the field of its result that holds the rows
	now, read mcp.ToolHandler // now has the place of the newest row as its structured content
}

type listedEvent struct {
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	Delivery      []string `json:"delivery"`
	InputSchema   any      `json:"inputSchema"`
	PayloadSchema any      `json:"payloadSchema"`
}

type listEventsParams struct{ mcp.ParamsBase }

type listEventsResult struct {
	mcp.ResultBase

	ResultType string        `json:"resultType"`
	Events     []listedEvent `json:"events"`
}

type pollEventsParams struct {
	mcp.ParamsBase

	Name      string                     `json:"name"`
	Arguments map[string]json.RawMessage `json:"arguments"`
	Cursor    string                     `json:"cursor"`
	MaxEvents int                        `json:"maxEvents"`
}

type pollEventsResult struct {
	mcp.ResultBase

	ResultType string       `json:"resultType"`
	Events     []occurrence `json:"events"`
	Cursor     string       `json:"cursor"`
	Truncated  bool         `json:"truncated"`
	HasMore    bool         `json:"hasMore"`
	NextPollMs int          `json:"nextPollMs"`
}

type occurrence struct {
	EventID   string          `json:"eventId"`
	Name      string          `json:"name"`
	Timestamp time.Time       `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
}

// events lists the functions that have WithNow, as events/list does, https://modelcontextprotocol.io/seps/3415.
func (a *App) events() []listedEvent {
	listed := []listedEvent{}
	for _, function := range a.functions.Range {
		if source := function.(offered).source; source != nil {
			listed = append(listed, source.listed)
		}
	}
	slices.SortFunc(listed, func(a, b listedEvent) int { return cmp.Compare(a.Name, b.Name) })
	return listed
}

func (a *App) listEvents(context.Context, *mcp.ServerSession, *listEventsParams) (*listEventsResult, error) {
	return &listEventsResult{ResultType: "complete", Events: a.events()}, nil
}

// pollEvents answers events/poll with the rows after a cursor, or without one with the cursor of the newest row.
func (a *App) pollEvents(ctx context.Context, session *mcp.ServerSession, asked *pollEventsParams) (*pollEventsResult, error) {
	function, _ := a.functions.Load(asked.Name)
	known, _ := function.(offered)
	source := known.source
	if source == nil {
		return nil, &jsonrpc.Error{Code: -32023, Message: "There is no event " + asked.Name}
	}
	arguments, read := map[string]any{}, source.read
	for name, value := range asked.Arguments {
		arguments[name] = value
	}
	if asked.Cursor == "" {
		read = source.now
	} else if asked.Cursor != beginning {
		arguments[sinceField] = asked.Cursor
	}
	encoded, err := json.Marshal(arguments)
	if err != nil {
		return nil, err
	}
	result, err := read(ctx, &mcp.CallToolRequest{Session: session, Params: &mcp.CallToolParamsRaw{Name: asked.Name, Arguments: encoded}})
	if err != nil {
		return nil, err
	}
	if result.IsError {
		return nil, &jsonrpc.Error{Code: -32024, Message: result.Content[0].(*mcp.TextContent).Text}
	}
	answer := &pollEventsResult{ResultType: "complete", Events: []occurrence{}, Cursor: asked.Cursor, NextPollMs: 10_000}
	if at, ok := result.StructuredContent.(Cursor); ok {
		answer.Cursor = cmp.Or(string(at), beginning)
		return answer, nil
	}
	var fields map[string]json.RawMessage
	var rows []json.RawMessage
	err = json.Unmarshal(result.StructuredContent.(json.RawMessage), &fields)
	if listed := fields[source.rows]; listed != nil { // an empty list can be left out
		err = json.Unmarshal(listed, &rows)
	}
	if err != nil {
		return nil, err
	}
	if asked.MaxEvents > 0 {
		rows = rows[:min(asked.MaxEvents, len(rows))]
	}
	for _, data := range rows {
		var row struct{ ID json.RawMessage }
		if err := json.Unmarshal(data, &row); err != nil {
			return nil, err
		}
		if json.Unmarshal(row.ID, &answer.Cursor) != nil {
			answer.Cursor = string(row.ID) // a number
		}
		answer.Events = append(answer.Events, occurrence{answer.Cursor, asked.Name, time.Now(), data})
	}
	answer.HasMore = answer.Cursor != asked.Cursor
	return answer, nil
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

// Subscribe subscribes to another app's event source: the read that call calls, whose rows are of type Row. It is for the
// clients that holon types generate, whose Events has a method for each source.
//
// The since field of in is where the subscription goes on: a cursor that [Subscription.Cursor] gave, or empty to start
// from now. Once Subscribe returns, no later event is missed. It waits for an app that is away, and returns the
// function's refusal as an error. The subscription is made as a plain call is, so one in a function that answers a request
// ends with the request.
func Subscribe[Row, In, Out any](ctx context.Context, caller ToolCaller, call func(context.Context, ToolCaller, In) (Out, error), in In) (*Subscription[Row], error) {
	p, session, err := peerOf(caller)
	if err != nil {
		return nil, err
	}
	params, err := paramsOf(func(c ToolCaller) error { _, err := call(ctx, c, in); return err })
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
	if arguments == nil {
		arguments = map[string]json.RawMessage{}
	}
	s := &Subscription[Row]{ctx: ctx, peer: p, name: params.Name}
	if since, ok := arguments[sinceField]; ok {
		if err := json.Unmarshal(since, &s.cursor); err != nil {
			return nil, fmt.Errorf("%s.%s: since: %w", p.name, params.Name, err)
		}
		delete(arguments, sinceField)
	}
	s.params = map[string]any{"name": params.Name, "arguments": arguments}
	if err := s.follow(nil); err != nil {
		return nil, err
	}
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
	s.cursor = *to
	s.mu.Unlock()
}

// All yields the events as they come. It connects again by itself, after growing waits, and goes on at the cursor. An
// error is the last thing it yields: a refusal, or ctx.Err() once the ctx given to [Subscribe] has ended. A loop that
// breaks closes the stream, and another over All goes on at the cursor. Use All from one goroutine at a time.
func (s *Subscription[Row]) All() iter.Seq2[Event[Row], error] {
	return func(yield func(Event[Row], error) bool) {
		if err := s.follow(yield); err != nil {
			yield(Event[Row]{}, err)
		}
	}
}

// follow confirms the subscription (when yield is nil) or yields each event until yield returns false. It opens another
// stream at the cursor when one is lost.
func (s *Subscription[Row]) follow(yield func(Event[Row], error) bool) error {
	for failures := 0; ; failures++ {
		attempt := withStatus(s.ctx)
		err := s.read(attempt, yield, func() { failures = 0 })
		if err == nil || s.ctx.Err() == nil && final(attempt, err) {
			return err
		}
		if err := sleep(s.ctx, backoff(failures)); err != nil {
			return err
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

// read opens one stream at the cursor and reads it for [Subscription.follow].
func (s *Subscription[Row]) read(ctx context.Context, yield func(Event[Row], error) bool, active func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	params := maps.Clone(s.params)
	if cursor := s.Cursor(); cursor != "" {
		params["cursor"] = cursor
	}
	stream, err := s.peer.open(ctx, s.peer.holon, "events/stream", s.name, params)
	if err != nil {
		return err
	}
	defer stream.Close()
	openDeadline := time.Now().Add(openTimeout)
	for silence := time.Duration(0); ; {
		var waiting context.Context
		var stop context.CancelFunc
		if silence == 0 {
			waiting, stop = context.WithDeadline(ctx, openDeadline)
		} else {
			waiting, stop = context.WithTimeout(ctx, silence)
		}
		message, _, err := stream.next(waiting)
		stop()
		if err != nil {
			return fmt.Errorf("%s.%s: %w", s.peer.name, s.name, err)
		}
		if message == nil {
			return refusal{fmt.Errorf("%s.%s: events/stream ended unexpectedly", s.peer.name, s.name)}
		}
		var notice eventNotice
		if len(message.Params) > 0 {
			if err := json.Unmarshal(message.Params, &notice); err != nil {
				return refusal{fmt.Errorf("%s.%s: %s: %w", s.peer.name, s.name, message.Method, err)}
			}
		}
		switch message.Method {
		case "notifications/events/active":
			if notice.Truncated {
				slog.WarnContext(ctx, s.peer.name+"."+s.name+" no longer has the events after the cursor, so some were missed")
			}
			silence = time.Duration(min(max(notice.HeartbeatMs, 1000), maxHeartbeatMs)) * (deadHeartbeats * time.Millisecond)
			s.move(notice.Cursor)
			active()
			if yield == nil {
				return nil
			}
		case "notifications/events/heartbeat":
			if silence > 0 {
				s.move(notice.Cursor)
			}
		case "notifications/events/event":
			if yield == nil {
				continue
			}
			event := Event[Row]{ID: notice.EventID}
			if err := json.Unmarshal(notice.Data, &event.Data); err != nil {
				return refusal{fmt.Errorf("%s.%s: event %q: %w", s.peer.name, s.name, notice.EventID, err)}
			}
			s.move(notice.Cursor)
			if !yield(event, nil) {
				return nil
			}
		case "notifications/events/terminated":
			if notice.Error != nil {
				return refusal{notice.Error}
			}
			return refusal{errors.New("the event stream was terminated")}
		}
	}
}
