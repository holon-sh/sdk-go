package holon

import (
	"cmp"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	eventsExtension = "io.modelcontextprotocol/events"
	// beginning is the wire cursor before the first row. Every other cursor is the id of a row.
	beginning = "start"

	// openTimeout bounds how long a subscription waits to be confirmed.
	openTimeout = time.Minute
	// deadHeartbeats is how many heartbeats in a row a stream can miss before it counts as lost.
	deadHeartbeats = 3
)

type sinceKey struct{}

// Event declares an event source, exposed on events/list and events/poll (never in tools/list).
//
// poll returns the rows after since, oldest first; when a subscriber starts from an empty table, since is "". Each Row
// must be a struct with a required "id" JSON field of type string or integer. now returns the ID of the newest row, or
// "" when no rows exist yet. Any declaration error is accumulated on the [App] (see [App.Err]).
func (a *App) Event[In, Row any](
	name, description string,
	poll func(context.Context, In, string) ([]Row, error),
	now func(context.Context, In) (string, error),
) {
	source, err := newEventSource(name, description, poll, now)
	if err == nil {
		err = a.claim(name, source)
	}
	if err != nil {
		a.record(err)
	}
}

func newEventSource[In, Row any](
	name, description string,
	poll func(context.Context, In, string) ([]Row, error),
	now func(context.Context, In) (string, error),
) (*eventSource, error) {
	if err := checkDecl("event", name, description); err != nil {
		return nil, err
	}
	if poll == nil || now == nil {
		return nil, fmt.Errorf("holon: %s was given a nil function", name)
	}
	inSchema, validateRaw, err := inputSchema[In](name)
	if err != nil {
		return nil, err
	}
	inputs, _ := inSchema.(*jsonschema.Schema)
	if inline, err := inlineBytes(inputs, name+" input"); err != nil {
		return nil, err
	} else if inline > 0 {
		return nil, fmt.Errorf("holon: %s event input cannot contain files", name)
	}
	rowSchema, err := buildSchema[Row](name+" row", true)
	if err != nil {
		return nil, err
	}
	idProp := rowSchema.Properties["id"]
	if rowSchema.Type != "object" || idProp == nil || !slices.Contains(rowSchema.Required, "id") ||
		idProp.Type != "string" && idProp.Type != "integer" {
		return nil, fmt.Errorf("holon: %s needs rows that each have an id, a string or a whole number", name)
	}
	validateRow, err := compileSchema(rowSchema, name+" row", "holon://"+name+"/row.json")
	if err != nil {
		return nil, err
	}
	run := func(label string, fn func(context.Context, In) (any, error)) mcp.ToolHandler {
		return handler(label, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			in, err := decodeAndValidate[In](validateRaw, req.Params.Arguments, inputUnmarshalers)
			if err != nil {
				return nil, err
			}
			out, err := fn(context.WithValue(ctx, runningKey{}, running{label, effectRead}), in)
			return &mcp.CallToolResult{StructuredContent: out}, err
		})
	}
	return &eventSource{
		listed: listedEvent{name, strings.TrimSpace(description), []string{"poll"}, inSchema, rowSchema},
		now:    run(name+"'s now", func(ctx context.Context, in In) (any, error) { return now(ctx, in) }),
		poll: run(name, func(ctx context.Context, in In) (any, error) {
			since, _ := ctx.Value(sinceKey{}).(string)
			rows, err := poll(ctx, in, since)
			if err != nil {
				return nil, err
			}
			encoded := make([]json.RawMessage, len(rows))
			for i, row := range rows {
				if encoded[i], err = jsonv2.Marshal(row, outputOptions); err != nil {
					return nil, err
				}
				if err := validateRow(encoded[i]); err != nil {
					return nil, fmt.Errorf("output validation error: %w", err)
				}
			}
			return encoded, nil
		}),
	}, nil
}

type eventSource struct {
	listed    listedEvent
	now, poll mcp.ToolHandler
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

	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Cursor    *string         `json:"cursor"`
	MaxEvents int             `json:"maxEvents"`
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

// listEvents answers events/list with declared event sources, https://modelcontextprotocol.io/seps/3415.
func (a *App) listEvents(context.Context, *mcp.ServerSession, *listEventsParams) (*listEventsResult, error) {
	listed := []listedEvent{}
	for _, declared := range a.declared.Range {
		if source, ok := declared.(*eventSource); ok {
			listed = append(listed, source.listed)
		}
	}
	slices.SortFunc(listed, func(a, b listedEvent) int { return cmp.Compare(a.Name, b.Name) })
	return &listEventsResult{ResultType: "complete", Events: listed}, nil
}

// pollEvents answers events/poll with the rows after a cursor, or without one with the cursor of the newest row.
func (a *App) pollEvents(ctx context.Context, session *mcp.ServerSession, asked *pollEventsParams) (*pollEventsResult, error) {
	declared, _ := a.declared.Load(asked.Name)
	source, ok := declared.(*eventSource)
	if !ok {
		return nil, &jsonrpc.Error{Code: -32023, Message: "There is no event " + asked.Name}
	}
	run := source.now
	if asked.Cursor != nil {
		since := *asked.Cursor
		if since == beginning {
			since = ""
		}
		ctx, run = context.WithValue(ctx, sinceKey{}, since), source.poll
	}
	result, err := run(ctx, &mcp.CallToolRequest{Session: session, Params: &mcp.CallToolParamsRaw{Name: asked.Name, Arguments: asked.Arguments}})
	if err != nil {
		return nil, err
	}
	if result.IsError {
		return nil, &jsonrpc.Error{Code: -32024, Message: textContent(result)}
	}
	if asked.Cursor == nil {
		return &pollEventsResult{ResultType: "complete", Events: []occurrence{}, Cursor: cmp.Or(result.StructuredContent.(string), beginning), NextPollMs: 10_000}, nil
	}
	rows := result.StructuredContent.([]json.RawMessage)
	hasMore := asked.MaxEvents > 0 && len(rows) > asked.MaxEvents
	if hasMore {
		rows = rows[:asked.MaxEvents]
	}
	answer := &pollEventsResult{
		ResultType: "complete",
		Events:     make([]occurrence, 0, len(rows)),
		Cursor:     cmp.Or(*asked.Cursor, beginning),
		HasMore:    hasMore,
		NextPollMs: 10_000,
	}
	for _, data := range rows {
		var row struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(data, &row); err != nil {
			return nil, err
		}
		if json.Unmarshal(row.ID, &answer.Cursor) != nil {
			answer.Cursor = string(row.ID) // integer
		}
		answer.Events = append(answer.Events, occurrence{answer.Cursor, asked.Name, time.Now(), data})
	}
	return answer, nil
}

// Event is one occurrence from another app's event source.
type Event[Row any] struct {
	// ID is the row's id, as text.
	ID string
	// Cursor is the cursor to persist after processing this event.
	Cursor string
	// Data is the row.
	Data Row
}

// EventNow returns the current cursor for another app's event source so a new subscriber starts from now. It is for
// the clients that holon types generate.
func EventNow[In any](ctx context.Context, caller ToolCaller, event string, in In) (string, error) {
	p, _, err := peerOf(caller)
	if err != nil {
		return "", err
	}
	now := subscription[struct{}]{peer: p, event: event, in: in, tell: func(*Event[struct{}]) bool { return false }}
	if err := now.follow(ctx); err != nil {
		return "", err
	}
	return cmp.Or(now.cursor, beginning), nil
}

// SubscribeEvent yields occurrences from another app's event source starting after since (a cursor from [EventNow] or a
// previous [Event.Cursor]). It reconnects after transient errors and stops on refusal, context cancellation, or loop
// exit. It is for the clients that holon types generate.
func SubscribeEvent[In, Row any](ctx context.Context, caller ToolCaller, event string, in In, since string) iter.Seq2[Event[Row], error] {
	return func(yield func(Event[Row], error) bool) {
		p, _, err := peerOf(caller)
		if err != nil {
			yield(Event[Row]{}, err)
			return
		}
		events := subscription[Row]{peer: p, event: event, in: in, cursor: since, tell: func(ev *Event[Row]) bool {
			return ev == nil || yield(*ev, nil)
		}}
		if err := events.follow(ctx); err != nil {
			yield(Event[Row]{}, err)
		}
	}
}

// subscription follows another app's event source.
type subscription[Row any] struct {
	peer     *peer
	event    string
	in       any
	cursor   string
	failures int                    // in a row
	tell     func(*Event[Row]) bool // gets nil when only the cursor may have moved, and returns false to end it
}

func (s *subscription[Row]) params() map[string]any {
	params := map[string]any{"name": s.event, "arguments": s.in}
	if s.cursor != "" {
		params["cursor"] = s.cursor
	}
	return params
}

// follow delivers events from Holon's events/stream, falling back to direct events/poll when the peer has no stream
// endpoint, until tell returns false, ctx ends, or a non-retryable error occurs.
func (s *subscription[Row]) follow(ctx context.Context) error {
	read, polling := s.stream, false
	for {
		attempt := withStatus(ctx)
		err := read(attempt)
		je, isRPC := errors.AsType[*jsonrpc.Error](err)
		switch {
		case err == nil:
			return nil
		case isRPC && je.Code == jsonrpc.CodeMethodNotFound && !polling:
			read, polling = s.poll, true
			continue
		case ctx.Err() != nil:
			return ctx.Err()
		case final(attempt, err):
			return err
		}
		if err := sleep(ctx, backoff(s.failures)); err != nil {
			return err
		}
		s.failures++
	}
}

// eventNotice holds the params of every notification on an events/stream.
type eventNotice struct {
	EventID     string          `json:"eventId"`
	Data        json.RawMessage `json:"data"`
	Cursor      *string         `json:"cursor"`
	Truncated   bool            `json:"truncated"`
	HeartbeatMs int64           `json:"heartbeatMs"`
	Error       *jsonrpc.Error  `json:"error"`
}

func (s *subscription[Row]) stream(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := s.peer.open(ctx, s.peer.holon, "events/stream", s.event, s.params())
	if err != nil {
		return err
	}
	defer stream.Close()
	for silence := openTimeout; ; {
		waiting, stop := context.WithTimeout(ctx, silence)
		message, _, err := stream.next(waiting)
		stop()
		if err == nil && message == nil {
			err = io.ErrUnexpectedEOF
		}
		var notice eventNotice
		if err == nil {
			err = json.Unmarshal(message.Params, &notice)
		}
		if err != nil {
			return fmt.Errorf("%s.%s: %w", s.peer.name, s.event, err)
		}
		var ev *Event[Row]
		switch message.Method {
		case "notifications/events/active":
			if notice.Truncated {
				slog.WarnContext(ctx, s.peer.name+"."+s.event+" no longer has the events after the cursor, so some were missed")
			}
			silence = deadHeartbeats * time.Duration(max(notice.HeartbeatMs, 1000)) * time.Millisecond
		case "notifications/events/heartbeat":
		case "notifications/events/event":
			if ev, err = s.decode(notice.EventID, notice.Data); err != nil {
				return err
			}
			s.cursor = cmp.Or(notice.EventID, s.cursor)
		case "notifications/events/terminated":
			return refusal{notice.Error}
		default:
			continue
		}
		if notice.Cursor != nil {
			s.cursor = *notice.Cursor
		}
		if ev != nil {
			ev.Cursor = s.cursor
		}
		s.failures = 0
		if !s.tell(ev) {
			return nil
		}
	}
}

func (s *subscription[Row]) decode(id string, data json.RawMessage) (*Event[Row], error) {
	ev := &Event[Row]{ID: id}
	if err := json.Unmarshal(data, &ev.Data); err != nil {
		return nil, refusal{fmt.Errorf("%s.%s: event %q: %w", s.peer.name, s.event, id, err)}
	}
	return ev, nil
}

func (s *subscription[Row]) poll(ctx context.Context) error {
	var changed <-chan struct{}
	for {
		raw, err := s.peer.request(ctx, "events/poll", s.event, s.params())
		if err != nil {
			return err
		}
		var res pollEventsResult
		if err := json.Unmarshal(raw, &res); err != nil {
			return refusal{fmt.Errorf("%s.%s: %w", s.peer.name, s.event, err)}
		}
		s.failures = 0
		if len(res.Events) == 0 {
			s.cursor = cmp.Or(res.Cursor, s.cursor)
			if !s.tell(nil) {
				return nil
			}
		}
		for _, occ := range res.Events {
			ev, err := s.decode(occ.EventID, occ.Data)
			if err != nil {
				return err
			}
			s.cursor = cmp.Or(occ.EventID, res.Cursor, s.cursor)
			ev.Cursor = s.cursor
			if !s.tell(ev) {
				return nil
			}
		}
		if res.HasMore {
			continue
		}
		if changed == nil {
			var stop func()
			changed, stop = s.peer.changes(ctx)
			defer stop()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		case <-time.After(cmp.Or(time.Duration(res.NextPollMs)*time.Millisecond, 10*time.Second)):
		}
	}
}
