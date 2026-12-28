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
	"maps"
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
	var cursor string
	if err := followEvent[struct{}](ctx, p, event, map[string]any{"name": event, "arguments": in}, &cursor, func(*Event[struct{}]) bool { return false }); err != nil {
		return "", err
	}
	return cmp.Or(cursor, beginning), nil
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
		cursor := since
		if err := followEvent(ctx, p, event, map[string]any{"name": event, "arguments": in}, &cursor, func(ev *Event[Row]) bool {
			return ev == nil || yield(*ev, nil)
		}); err != nil {
			yield(Event[Row]{}, err)
		}
	}
}

// followEvent delivers events from Holon's events/stream, falling back to direct events/poll when the peer has no
// stream endpoint, until tell returns false, ctx ends, or a non-retryable error occurs.
func followEvent[Row any](
	ctx context.Context,
	p *peer,
	eventName string,
	baseParams map[string]any,
	cursor *string,
	tell func(*Event[Row]) bool,
) error {
	for failures := 0; ; failures++ {
		attempt := withStatus(ctx)
		err := readEventStream(attempt, p, eventName, baseParams, cursor, func(ev *Event[Row]) bool {
			failures = 0
			return tell(ev)
		})
		je, isRPC := errors.AsType[*jsonrpc.Error](err)
		switch {
		case err == nil:
			return nil
		case isRPC && je.Code == jsonrpc.CodeMethodNotFound:
			return pollEventLoop(ctx, p, eventName, baseParams, cursor, tell)
		case ctx.Err() != nil:
			return ctx.Err()
		case final(attempt, err):
			return err
		}
		if err := sleep(ctx, backoff(failures)); err != nil {
			return err
		}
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

func readEventStream[Row any](
	ctx context.Context,
	p *peer,
	eventName string,
	baseParams map[string]any,
	cursor *string,
	tell func(*Event[Row]) bool,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	params := maps.Clone(baseParams)
	if *cursor != "" {
		params["cursor"] = *cursor
	}
	stream, err := p.open(ctx, p.holon, "events/stream", eventName, params)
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
			return fmt.Errorf("%s.%s: %w", p.name, eventName, err)
		}
		var ev *Event[Row]
		switch message.Method {
		case "notifications/events/active":
			if notice.Truncated {
				slog.WarnContext(ctx, p.name+"."+eventName+" no longer has the events after the cursor, so some were missed")
			}
			silence = deadHeartbeats * time.Duration(max(notice.HeartbeatMs, 1000)) * time.Millisecond
		case "notifications/events/heartbeat":
		case "notifications/events/event":
			c := cmp.Or(notice.EventID, *cursor)
			if notice.Cursor != nil {
				c = *notice.Cursor
			}
			ev = &Event[Row]{ID: notice.EventID, Cursor: c}
			if err := json.Unmarshal(notice.Data, &ev.Data); err != nil {
				return refusal{fmt.Errorf("%s.%s: event %q: %w", p.name, eventName, notice.EventID, err)}
			}
		case "notifications/events/terminated":
			return refusal{notice.Error}
		default:
			continue
		}
		if notice.Cursor != nil {
			*cursor = *notice.Cursor
		} else if ev != nil {
			*cursor = ev.Cursor
		}
		if !tell(ev) {
			return nil
		}
	}
}

func pollEventLoop[Row any](
	ctx context.Context,
	p *peer,
	eventName string,
	baseParams map[string]any,
	cursor *string,
	tell func(*Event[Row]) bool,
) error {
	listening, stop := context.WithCancel(ctx)
	changed := make(chan struct{}, 1)
	var listener sync.WaitGroup
	var started bool
	defer listener.Wait()
	defer stop()

	for failures := 0; ; {
		params := maps.Clone(baseParams)
		if *cursor != "" {
			params["cursor"] = *cursor
		}
		attempt := withStatus(ctx)
		raw, err := p.request(attempt, "events/poll", eventName, params)
		if err != nil {
			if ctx.Err() != nil || final(attempt, err) {
				return cmp.Or(ctx.Err(), err)
			}
			if err := sleep(ctx, backoff(failures)); err != nil {
				return err
			}
			failures++
			continue
		}
		var res pollEventsResult
		if err := json.Unmarshal(raw, &res); err != nil {
			return fmt.Errorf("%s.%s: %w", p.name, eventName, err)
		}
		failures = 0
		if len(res.Events) == 0 {
			*cursor = cmp.Or(res.Cursor, *cursor)
			if !tell(nil) {
				return nil
			}
		}
		for _, occ := range res.Events {
			var data Row
			if err := json.Unmarshal(occ.Data, &data); err != nil {
				return fmt.Errorf("%s.%s: event %q: %w", p.name, eventName, occ.EventID, err)
			}
			*cursor = cmp.Or(occ.EventID, res.Cursor, *cursor)
			if !tell(&Event[Row]{ID: occ.EventID, Cursor: *cursor, Data: data}) {
				return nil
			}
		}
		if res.HasMore {
			continue
		}
		if !started {
			started = true
			listener.Go(func() { p.listen(listening, changed) })
		}
		timer := time.NewTimer(cmp.Or(time.Duration(res.NextPollMs)*time.Millisecond, 10*time.Second))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}
