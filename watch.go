package holon

import (
	"context"
	"encoding/json"
	"iter"
	"log/slog"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// changesURI is the resource whose updates say that something in the app may have changed. It can't be read, and no
	// list names it.
	changesURI     = "holon://changes"
	changeInterval = 250 * time.Millisecond

	// failedKey marks a result with isError whose function failed, rather than refused the call.
	failedKey = "sh.holon/failed"

	// rereadInterval bounds how long a watch can be behind when no notice reaches it.
	rereadInterval = time.Minute
)

type notices struct {
	mu   sync.Mutex
	due  bool
	last time.Time
}

// Changed tells everyone who watches one of the app's functions to read it again. The app does so itself whenever a
// function that is not a read ends, so call Changed only for a change made elsewhere, such as in a webhook's handler. It
// does not wait, and calls close together are told as one, at most every 250 ms.
func (a *App) Changed(ctx context.Context) {
	a.changes.mu.Lock()
	defer a.changes.mu.Unlock()
	if a.changes.due {
		return
	}
	a.changes.due = true
	ctx = context.WithoutCancel(ctx)
	time.AfterFunc(time.Until(a.changes.last.Add(changeInterval)), func() {
		a.changes.mu.Lock()
		a.changes.due, a.changes.last = false, time.Now()
		a.changes.mu.Unlock()
		_ = a.server.ResourceUpdated(ctx, &mcp.ResourceUpdatedNotificationParams{URI: changesURI})
	})
}

// Watch calls another app's read, yields its answer, and yields again each time the answer changes. It is for the clients
// that holon types generate, whose Watches has a method for each read.
//
// It calls again when the app says that something in it changed, and at least once a minute. An error is the last thing it
// yields: how the function refused the call, as from a plain call, or ctx.Err() once ctx has ended. When the function
// fails or the app can't be reached, it tries again instead, after growing waits. The calls are made as plain calls are,
// so a watch in a function that answers a request ends with the request.
func Watch[In, Out any](ctx context.Context, caller ToolCaller, call func(context.Context, ToolCaller, In) (Out, error), in In) iter.Seq2[Out, error] {
	return func(yield func(Out, error) bool) {
		p, session, err := peerOf(ctx, caller)
		if err != nil {
			yield(*new(Out), err)
			return
		}
		listening, stop := context.WithCancel(ctx)
		changed := make(chan struct{}, 1)
		var listener sync.WaitGroup
		listener.Go(func() { p.listen(listening, changed) })
		defer listener.Wait()
		defer stop()

		var last *mcp.CallToolResult
		for failures := 0; ; {
			if failures > 0 {
				_ = sleep(ctx, backoff(failures-1))
			} else {
				select {
				case <-ctx.Done():
				case <-changed:
				case <-time.After(rereadInterval):
				}
			}
			if ctx.Err() != nil {
				yield(*new(Out), ctx.Err())
				return
			}
			attempt := withStatus(ctx)
			read := &answer{caller: session}
			out, err := call(attempt, read, in)
			switch {
			case err == nil:
				failures = 0
				if last != nil && reflect.DeepEqual(last.Content, read.result.Content) &&
					reflect.DeepEqual(last.StructuredContent, read.result.StructuredContent) {
					continue
				}
				last = read.result
				if !yield(out, nil) {
					return
				}
			case ctx.Err() != nil:
				yield(*new(Out), ctx.Err())
				return
			case read.failed() || read.result == nil && !final(attempt, err):
				if failures == 0 {
					slog.WarnContext(ctx, "watching "+p.name+" failed and is tried again until it works", "error", err)
				}
				failures++
			default:
				yield(*new(Out), err)
				return
			}
		}
	}
}

// answer is a [ToolCaller] that keeps the result it passes on.
type answer struct {
	caller ToolCaller
	result *mcp.CallToolResult
}

func (a *answer) CallTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	result, err := a.caller.CallTool(ctx, params)
	a.result = result
	return result, err
}

func (a *answer) failed() bool {
	if a.result == nil || !a.result.IsError {
		return false
	}
	failed, _ := a.result.Meta[failedKey].(bool)
	return failed
}

// listen sends to changed when it is time to read again, until ctx ends: when it first listens to the app, or can't, and
// then at each notice and whenever it listens anew. It returns early if the app has no notices to give.
func (p *peer) listen(ctx context.Context, changed chan<- struct{}) {
	tell := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	for first, failures := true, 0; ; first = false {
		attempt := withStatus(ctx)
		heard, err := p.hear(attempt, tell)
		if first && !heard {
			tell()
		}
		if heard {
			failures = 0
		}
		if ctx.Err() != nil || err != nil && final(attempt, err) || err == nil && !heard {
			return
		}
		if sleep(ctx, backoff(failures)) != nil {
			return
		}
		failures++
	}
}

// hear calls tell once the app has agreed to give notices of its changes, and again at each. It reports whether the app
// did, and returns when the notices end.
func (p *peer) hear(ctx context.Context, tell func()) (agreed bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := p.open(ctx, p.endpoint, "subscriptions/listen", "", map[string]any{
		"notifications": mcp.NotificationSubscriptions{ResourceSubscriptions: []string{changesURI}},
	})
	if err != nil {
		return false, err
	}
	defer stream.Close()
	for {
		notice, _, err := stream.next(ctx)
		if err != nil || notice == nil {
			return agreed, err
		}
		switch notice.Method {
		case "notifications/subscriptions/acknowledged":
			var params mcp.SubscriptionsAcknowledgedParams
			if json.Unmarshal(notice.Params, &params) != nil || !slices.Contains(params.Notifications.ResourceSubscriptions, changesURI) {
				return false, nil
			}
			agreed = true
			tell()
		case "notifications/resources/updated":
			tell()
		}
	}
}
