package holon

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"uuid"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/trace"
)

const (
	problemTypePrefix  = "https://holonlabs.ai/problems/"
	fnErrorProblemType = problemTypePrefix + "fn-error"
	eventRefusedCode   = -32024
)

var emptyJSONObject = json.RawMessage("{}")

// FnError is an error a function returns to refuse a call, carrying a message and optional JSON object Data for callers.
// Relayed [CallError] values and Holon problem errors are also surfaced; all other errors and panics are redacted behind
// a logged reference, the call's trace ID or a generated UUID.
type FnError struct {
	// Message tells callers what went wrong.
	Message string
	// Data is optional structured data returned to callers with the message.
	// It must marshal to a JSON object; nil or a typed nil that marshals to JSON null is omitted,
	// and any non-object or marshal failure is reclassified as a redacted internal error.
	Data any
	// Cause is written to the app's logs and never returned to callers.
	Cause error
}

func (e *FnError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *FnError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// CallError is a failure returned when calling a tool or task on another app or through [holontest].
// It is disjoint from [FnError] and never unwraps to one.
type CallError struct {
	// App is the name of the app that returned the error.
	App string
	// Tool is the name of the tool or task that returned the error.
	Tool string
	// Message is the caller-facing summary returned by Error: Text when non-blank, an input-required
	// summary when the result needs input, or a fallback "<app>.<tool>: tool failed".
	Message string
	// Text is the joined text content from Result, if any.
	Text string
	// Data is Result.StructuredContent as received, or nil if absent.
	Data any
	// Cancelled reports whether the error came from a remote task whose wire status was "cancelled".
	// When true, Unwrap returns [ErrTaskCancelled].
	Cancelled bool
	// Result is the underlying tool result, or nil when none was returned (such as a cancelled task).
	Result *mcp.CallToolResult
}

// NewCallError builds a [CallError] from a tool result returned by calling app's tool.
func NewCallError(app, tool string, result *mcp.CallToolResult) *CallError {
	ce := &CallError{App: app, Tool: tool, Result: result}
	if result != nil {
		ce.Text = joinedText(result.Content)
		ce.Data = result.StructuredContent
	}
	switch {
	case strings.TrimSpace(ce.Text) != "":
		ce.Message = ce.Text
	case result != nil && result.NeedsInput():
		ce.Message = inputRequiredMessage(app, tool, result.InputRequests)
	default:
		ce.Message = callPrefix(app, tool) + "tool failed"
	}
	return ce
}

func (e *CallError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *CallError) Unwrap() error {
	if e == nil || !e.Cancelled {
		return nil
	}
	return ErrTaskCancelled
}

type outcomeKind int

const (
	outcomeRefusal outcomeKind = iota
	outcomeAborted
	outcomeCrash
)

type outcome struct {
	kind    outcomeKind
	message string
	data    json.RawMessage
	err     *jsonrpc.Error
}

// executeBoundary runs fn with panic recovery and classifies any error or panic once.
// On success it returns (out, nil); on error or panic it returns (zero, failed).
func executeBoundary[T any](ctx context.Context, tool string, fn func() (T, error)) (out T, failed *outcome) {
	defer func() {
		if r := recover(); r != nil {
			var zero T
			out, failed = zero, crash(ctx, tool, fmt.Errorf("panic: %v\n%s", r, debug.Stack()))
		}
	}()
	res, err := fn()
	if err != nil {
		var zero T
		return zero, classify(ctx, tool, err)
	}
	return res, nil
}

// classify maps an error from a function, event source, or task handler onto one of three boundary outcomes
// (refusal, abort, or redacted crash) and emits the single authoritative log record for it.
func classify(ctx context.Context, tool string, err error) *outcome {
	refuse := func(message string, data json.RawMessage, extra ...slog.Attr) *outcome {
		var buf [4]slog.Attr
		attrs := append(buf[:0], slog.String("message", message))
		if traceID := trace.SpanContextFromContext(ctx).TraceID(); traceID.IsValid() {
			attrs = append(attrs, slog.String("trace_id", traceID.String()))
		}
		attrs = append(attrs, extra...)
		slog.LogAttrs(ctx, slog.LevelWarn, tool+" refused", attrs...)
		return &outcome{kind: outcomeRefusal, message: message, data: data}
	}

	if fe, _ := errors.AsType[*FnError](err); fe != nil {
		data, dataErr := marshalObjectData(fe.Data)
		if dataErr != nil {
			return crash(ctx, tool, errors.Join(dataErr, fe, fe.Cause))
		}
		if fe.Cause != nil {
			return refuse(fe.Message, data, slog.String("cause", fmt.Sprintf("%.4096v", fe.Cause)))
		}
		return refuse(fe.Message, data)
	}

	if ce, _ := errors.AsType[*CallError](err); ce != nil {
		data, _ := marshalObjectData(ce.Data)
		var buf [2]slog.Attr
		extra := buf[:0]
		if ce.App != "" {
			extra = append(extra, slog.String("peer_app", ce.App))
		}
		if ce.Tool != "" {
			extra = append(extra, slog.String("peer_tool", ce.Tool))
		}
		return refuse(ce.Message, data, extra...)
	}

	if asks, _ := errors.AsType[*jsonrpc.Error](err); asks != nil {
		if _, data, ok := parseProblem(asks.Data); ok {
			return refuse(asks.Message, data, slog.String("cause", fmt.Sprintf("%.4096v", err)))
		}
	}

	if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
		msg := tool + " was cancelled."
		return &outcome{
			kind:    outcomeAborted,
			message: msg,
			err:     &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: msg},
		}
	}

	return crash(ctx, tool, err)
}

func crash(ctx context.Context, tool string, err error) *outcome {
	var ref string
	if traceID := trace.SpanContextFromContext(ctx).TraceID(); traceID.IsValid() {
		ref = traceID.String()
	} else {
		ref = uuid.New().String()
	}
	slog.LogAttrs(ctx, slog.LevelError, tool+" failed",
		slog.String("reference", ref),
		slog.String("cause", fmt.Sprintf("%.4096v", err)),
	)
	return &outcome{
		kind: outcomeCrash,
		err: &jsonrpc.Error{
			Code:    jsonrpc.CodeInternalError,
			Message: fmt.Sprintf("%s failed. The app's logs have the cause, under %s.", tool, ref),
		},
	}
}

func (o *outcome) toolResult() (*mcp.CallToolResult, error) {
	if o.kind == outcomeCrash {
		return nil, o.err
	}
	res := &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: o.message}},
	}
	if o.data != nil {
		res.StructuredContent = o.data
	}
	return res, nil
}

func (o *outcome) eventError() *jsonrpc.Error {
	if o.kind == outcomeRefusal {
		return &jsonrpc.Error{Code: eventRefusedCode, Message: o.message}
	}
	return o.err
}

func (o *outcome) taskError() *jsonrpc.Error {
	if o.kind == outcomeRefusal {
		encoded, _ := json.Marshal(problemEnvelope{
			Type:              fnErrorProblemType,
			StructuredContent: o.data,
		})
		return &jsonrpc.Error{
			Code:    jsonrpc.CodeInvalidParams,
			Message: o.message,
			Data:    encoded,
		}
	}
	return o.err
}

// marshalObjectData encodes v to JSON and requires the result to be null (omitted as nil) or a JSON object.
func marshalObjectData(v any) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	encoded, err := jsonv2.Marshal(v, json.DefaultOptionsV1())
	if err != nil {
		return nil, fmt.Errorf("FnError.Data: %w", err)
	}
	switch kind := jsontext.Value(encoded).Kind(); kind {
	case jsontext.KindNull:
		return nil, nil
	case jsontext.KindBeginObject:
		return json.RawMessage(encoded), nil
	default:
		return nil, fmt.Errorf("FnError.Data must marshal to a JSON object, got %s", kind)
	}
}

type problemEnvelope struct {
	Type              string          `json:"type"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
}

// parseProblem parses a Holon RFC 9457 problem JSON object. For fn-error problems it unwraps structuredContent when it
// is a JSON object (and returns nil data otherwise); for all other Holon problems it returns the problem object itself.
func parseProblem(raw json.RawMessage) (problemType string, data json.RawMessage, ok bool) {
	if jsontext.Value(raw).Kind() != jsontext.KindBeginObject {
		return "", nil, false
	}
	var env problemEnvelope
	if jsonv2.Unmarshal(raw, &env) != nil || !strings.HasPrefix(env.Type, problemTypePrefix) {
		return "", nil, false
	}
	if env.Type == fnErrorProblemType {
		if jsontext.Value(env.StructuredContent).Kind() == jsontext.KindBeginObject {
			return env.Type, env.StructuredContent, true
		}
		return env.Type, nil, true
	}
	return env.Type, bytes.TrimSpace(raw), true
}

// decodeTaskRefusal converts a JSON-RPC InvalidParams error carrying a Holon fn-error problem object
// (from tasks/get, tasks/update, or tasks/cancel) into a [CallError]. It returns nil for any other error.
func decodeTaskRefusal(app, tool string, err error) *CallError {
	jerr, _ := errors.AsType[*jsonrpc.Error](err)
	if jerr == nil || jerr.Code != jsonrpc.CodeInvalidParams {
		return nil
	}
	problemType, rawData, ok := parseProblem(jerr.Data)
	if !ok || problemType != fnErrorProblemType {
		return nil
	}
	var data any
	if rawData != nil {
		dec := json.NewDecoder(bytes.NewReader(rawData))
		dec.UseNumber()
		_ = dec.Decode(&data)
	}
	return NewCallError(app, tool, &mcp.CallToolResult{
		IsError:           true,
		Content:           []mcp.Content{&mcp.TextContent{Text: jerr.Message}},
		StructuredContent: data,
	})
}

func normalizeArgs(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return emptyJSONObject
	}
	return raw
}

func joinedText(content []mcp.Content) string {
	var parts []string
	for _, c := range content {
		if tc, ok := c.(*mcp.TextContent); ok && tc != nil && tc.Text != "" {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func callPrefix(app, tool string) string {
	if app != "" && tool != "" {
		return app + "." + tool + ": "
	}
	if name := cmp.Or(tool, app); name != "" {
		return name + ": "
	}
	return ""
}

func inputRequiredMessage(app, tool string, requests mcp.InputRequestMap) string {
	var prompts []string
	for _, key := range slices.Sorted(maps.Keys(requests)) {
		ep, ok := requests[key].(*mcp.ElicitParams)
		if !ok || ep == nil {
			continue
		}
		prompt := strings.TrimSpace(ep.Message)
		if u := strings.TrimSpace(ep.URL); u != "" {
			if prompt != "" {
				prompt += " (" + u + ")"
			} else {
				prompt = u
			}
		}
		if prompt != "" {
			prompts = append(prompts, prompt)
		}
	}
	msg := callPrefix(app, tool) + "additional input required"
	if len(prompts) > 0 {
		msg += ": " + strings.Join(prompts, "; ")
	}
	return msg
}
