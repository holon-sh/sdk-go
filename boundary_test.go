package holon_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"uuid"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type failingMarshaler struct{ secret string }

func (f failingMarshaler) MarshalJSON() ([]byte, error) {
	return nil, errors.New("marshal boom: " + f.secret)
}

type panickingMarshaler struct{ secret string }

func (p panickingMarshaler) MarshalJSON() ([]byte, error) {
	panic("marshal panic: " + p.secret)
}

type rawBytesMarshaler struct{ raw []byte }

func (r rawBytesMarshaler) MarshalJSON() ([]byte, error) { return r.raw, nil }

func cancelRequests(app *holon.App, when func(method string) bool) {
	app.Server().AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if when(method) {
				cctx, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cctx
			}
			return next(ctx, method, req)
		}
	})
}

func assertCrash(t *testing.T, err error, logs *logRecorder, tool string, forbidden ...string) map[string]string {
	t.Helper()
	if _, isCall := errors.AsType[*holon.CallError](err); isCall {
		t.Fatalf("got CallError %#v, want redacted -32603 crash", err)
	}
	rpcErr, ok := errors.AsType[*jsonrpc.Error](err)
	if !ok || rpcErr.Code != jsonrpc.CodeInternalError {
		t.Fatalf("got %T %v, want -32603 jsonrpc.Error", err, err)
	}
	for _, s := range forbidden {
		if strings.Contains(rpcErr.Message, s) {
			t.Errorf("crash message %q leaked %q", rpcErr.Message, s)
		}
	}
	got := logs.drain()
	if len(got) != 1 || got[0].level != slog.LevelError || got[0].msg != tool+" failed" {
		t.Fatalf("logs = %+v, want single ERROR %s failed", got, tool)
	}
	ref := got[0].attrs["reference"]
	wantMsg := tool + " failed. The app's logs have the cause, under " + ref + "."
	if _, parseErr := uuid.Parse(ref); parseErr != nil || rpcErr.Message != wantMsg {
		t.Errorf("message %q does not match logged UUID %q", rpcErr.Message, ref)
	}
	return got[0].attrs
}

func TestFnErrorDataHandling(t *testing.T) {
	type dataBox struct {
		Code string `json:"code"`
	}
	var nextData any
	app := orders("")
	fail := app.Fn.Read("fail", "Fail with data.", func(context.Context, struct{}) (string, error) {
		return "", &holon.FnError{Message: "Refused.", Data: nextData}
	})
	client := holontest.New(t, app)
	logs := recordLogs(t)

	t.Run("refuses with omitted or object data", func(t *testing.T) {
		var nilPtr *dataBox
		var nilMap map[string]any
		var nilSlice []string
		var nilRaw json.RawMessage
		for name, tc := range map[string]struct {
			data any
			want any
		}{
			"nil":           {nil, nil},
			"nil pointer":   {nilPtr, nil},
			"nil map":       {nilMap, nil},
			"nil slice":     {nilSlice, nil},
			"nil raw":       {nilRaw, nil},
			"raw json null": {json.RawMessage("null"), nil},
			"empty map":     {map[string]any{}, map[string]any{}},
			"struct":        {dataBox{Code: "missing"}, map[string]any{"code": "missing"}},
			"padded raw":    {json.RawMessage(`  {"a": "b"}  `), map[string]any{"a": "b"}},
			"map with keys": {map[string]any{"field": "item", "count": 2}, map[string]any{"field": "item", "count": json.Number("2")}},
		} {
			t.Run(name, func(t *testing.T) {
				nextData = tc.data
				logs.drain()
				_, err := holontest.Call(t.Context(), client, fail, struct{}{})
				ce, ok := errors.AsType[*holon.CallError](err)
				if !ok || ce.Message != "Refused." || !reflect.DeepEqual(ce.Data, tc.want) {
					t.Fatalf("got %#v, want CallError{Message: Refused., Data: %#v}", err, tc.want)
				}
				got := logs.drain()
				if len(got) != 1 || got[0].level != slog.LevelWarn || got[0].msg != "fail refused" {
					t.Errorf("logs = %+v, want single WARN fail refused", got)
				}
			})
		}
	})

	t.Run("reclassifies non-object and unmarshalable data as redacted crash", func(t *testing.T) {
		const secret = "leak-secret-42"
		for name, tc := range map[string]struct {
			data          any
			expectInCause string
		}{
			"slice":                        {[]int{1, 2}, ""},
			"string":                       {"nope", ""},
			"number":                       {42, ""},
			"bool":                         {true, ""},
			"raw array":                    {json.RawMessage(`[1,2]`), ""},
			"Inf in map":                   {map[string]any{"x": math.Inf(1)}, ""},
			"invalid raw json":             {json.RawMessage(`{broken`), ""},
			"invalid UTF-8 string":         {map[string]any{"bad": "\xff\xfe"}, ""},
			"raw lone surrogate":           {json.RawMessage(`{"bad":"\ud800"}`), ""},
			"raw invalid UTF-8":            {json.RawMessage("{\"bad\":\"\xff\"}"), ""},
			"raw duplicate keys":           {json.RawMessage(`{"a":1,"a":2}`), ""},
			"MarshalJSON lone surrogate":   {rawBytesMarshaler{[]byte(`{"bad":"\ud800"}`)}, ""},
			"MarshalJSON raw invalid UTF8": {rawBytesMarshaler{[]byte("{\"bad\":\"\xff\"}")}, ""},
			"MarshalJSON duplicate keys":   {rawBytesMarshaler{[]byte(`{"a":1,"a":2}`)}, ""},
			"MarshalJSON error":            {failingMarshaler{secret: secret}, secret},
			"MarshalJSON panic":            {panickingMarshaler{secret: secret}, secret},
		} {
			t.Run(name, func(t *testing.T) {
				nextData = tc.data
				logs.drain()
				_, err := holontest.Call(t.Context(), client, fail, struct{}{})
				attrs := assertCrash(t, err, logs, "fail", secret, "MarshalJSON")
				if tc.expectInCause != "" && !strings.Contains(attrs["cause"], tc.expectInCause) {
					t.Errorf("log cause = %q, want %q", attrs["cause"], tc.expectInCause)
				}
			})
		}
	})
}

func TestNewCallError(t *testing.T) {
	t.Run("joins text blocks and never parses Text as JSON", func(t *testing.T) {
		res := &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{
				&mcp.TextContent{Text: ""},
				&mcp.TextContent{Text: `{"json":"in text"}`},
				&mcp.ImageContent{Data: []byte("x"), MIMEType: "image/png"},
				&mcp.TextContent{Text: "second line"},
			},
		}
		ce := holon.NewCallError("shop", "order", res)
		if ce.App != "shop" || ce.Tool != "order" || ce.Text != "{\"json\":\"in text\"}\nsecond line" || ce.Message != ce.Text || ce.Data != nil || ce.Result != res {
			t.Errorf("NewCallError = %+v", ce)
		}
		if ce.Unwrap() != nil {
			t.Errorf("non-cancelled Unwrap = %v, want nil", ce.Unwrap())
		}
		if _, isFn := errors.AsType[*holon.FnError](ce); isFn {
			t.Errorf("CallError must not unwrap to FnError")
		}
	})

	t.Run("builds input-required message from ElicitParams", func(t *testing.T) {
		var needsInput mcp.CallToolResult
		raw, _ := json.Marshal(map[string]any{
			"resultType": "input_required",
			"inputRequests": map[string]any{
				"b": map[string]any{"method": "elicitation/create", "params": map[string]any{"mode": "url", "message": "Sign in", "url": "https://shop.test/auth"}},
				"a": map[string]any{"method": "elicitation/create", "params": map[string]any{"mode": "form", "message": "Pick drive"}},
			},
		})
		if err := json.Unmarshal(raw, &needsInput); err != nil {
			t.Fatal(err)
		}
		ce := holon.NewCallError("shop", "export", &needsInput)
		want := "shop.export: additional input required: Pick drive; Sign in (https://shop.test/auth)"
		if ce.Message != want || ce.Text != "" {
			t.Errorf("Message = %q, Text = %q; want %q", ce.Message, ce.Text, want)
		}
	})

	t.Run("falls back to tool failed when text is blank", func(t *testing.T) {
		res := &mcp.CallToolResult{
			IsError:           true,
			Content:           []mcp.Content{&mcp.TextContent{Text: "   "}},
			StructuredContent: map[string]any{"code": "empty"},
		}
		ce := holon.NewCallError("shop", "export", res)
		if ce.Message != "shop.export: tool failed" || !reflect.DeepEqual(ce.Data, map[string]any{"code": "empty"}) {
			t.Errorf("NewCallError = %+v", ce)
		}
		for _, tc := range []struct {
			app, tool, want string
		}{
			{"shop", "export", "shop.export: tool failed"},
			{"", "export", "export: tool failed"},
			{"shop", "", "shop: tool failed"},
			{"", "", "tool failed"},
		} {
			if got := holon.NewCallError(tc.app, tc.tool, nil).Message; got != tc.want {
				t.Errorf("NewCallError(%q, %q, nil).Message = %q, want %q", tc.app, tc.tool, got, tc.want)
			}
		}
	})

	t.Run("cancelled unwraps to ErrTaskCancelled only", func(t *testing.T) {
		ce := &holon.CallError{App: "shop", Tool: "export", Message: "shop.export: the task was cancelled", Cancelled: true}
		if !errors.Is(ce, holon.ErrTaskCancelled) {
			t.Errorf("cancelled CallError did not match ErrTaskCancelled")
		}
		if _, isFn := errors.AsType[*holon.FnError](ce); isFn {
			t.Errorf("cancelled CallError must not unwrap to FnError")
		}
	})
}

func TestCallErrorRelay(t *testing.T) {
	peerA := orders("")
	peerA.Fn.Read("check_stock", "Check stock.", func(_ context.Context, in struct {
		Item string `json:"item"`
	}) (string, error) {
		return "", &holon.FnError{
			Message: "Out of stock.",
			Data:    map[string]any{"sku": in.Item, "qty": 0},
		}
	})
	mcp.AddTool(peerA.Server(), &mcp.Tool{Name: "weird_peer"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			IsError:           true,
			Content:           []mcp.Content{&mcp.TextContent{Text: "Third-party refusal."}},
			StructuredContent: []any{1, 2, 3},
		}, nil, nil
	})
	peerA.Event("orders", "Order events.",
		func(context.Context, storeFilter, string) ([]row, error) { return nil, nil },
		func(context.Context, storeFilter) (string, error) {
			return "", &holon.FnError{Message: "Store closed.", Data: map[string]any{"store": "sf"}}
		},
	)
	srvA := httptest.NewServer(peerA.Handler(true))
	defer srvA.Close()
	t.Setenv("INVENTORY_MCP_URL", srvA.URL+"/mcp")
	inv := open(t, "inventory")

	cancelledPeer := caller(t, nil, func(w http.ResponseWriter, _ *http.Request, asked message) bool {
		respond(w, message{ID: asked.ID, Result: object{"taskId": "1", "status": "cancelled"}})
		return true
	})

	callInv := func(ctx context.Context, tool string, args any) error {
		res, err := inv.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			return err
		}
		if res.IsError {
			return holon.NewCallError("inventory", tool, res)
		}
		return nil
	}

	const secret = "internal-relay-secret"
	peerB := orders("")
	relay := peerB.Fn.Read("buy", "Buy an item.", func(ctx context.Context, _ struct{}) (string, error) {
		if err := callInv(ctx, "check_stock", map[string]any{"item": "tea"}); err != nil {
			return "", fmt.Errorf("wrap %s: %w", secret, err)
		}
		return "ok", nil
	})
	relayWeird := peerB.Fn.Read("buy_weird", "Call weird peer.", func(ctx context.Context, _ struct{}) (string, error) {
		return "", callInv(ctx, "weird_peer", map[string]any{})
	})
	var badCallData any
	relayBadData := peerB.Fn.Read("buy_bad_data", "Relay CallError with invalid JSON data.", func(context.Context, struct{}) (string, error) {
		return "", &holon.CallError{App: "inventory", Tool: "check_stock", Message: "Bad peer data.", Data: badCallData}
	})
	relayCancelled := peerB.Fn.Read("run_export", "Run export.", func(ctx context.Context, _ struct{}) (exported, error) {
		return remote[exported](cancelledPeer, "export").Task("1").Result(ctx)
	})
	relayEventNow := peerB.Fn.Read("check_now", "Check event cursor.", func(ctx context.Context, _ struct{}) (string, error) {
		return remote[row](inv, "orders").Now(ctx, storeFilter{})
	})
	override := peerB.Fn.Read("buy_override", "Override peer refusal.", func(ctx context.Context, _ struct{}) (string, error) {
		err := callInv(ctx, "check_stock", map[string]any{"item": "tea"})
		return "", &holon.FnError{
			Message: "Try again later.",
			Data:    map[string]any{"retry": true},
			Cause:   err,
		}
	})

	clientB := holontest.New(t, peerB)
	logs := recordLogs(t)

	_, err := holontest.Call(t.Context(), clientB, relay, struct{}{})
	ce, ok := errors.AsType[*holon.CallError](err)
	wantData := map[string]any{"sku": "tea", "qty": json.Number("0")}
	if !ok || ce.Message != "Out of stock." || !reflect.DeepEqual(ce.Data, wantData) {
		t.Fatalf("relayed error = %#v, want CallError with Out of stock. and %#v", err, wantData)
	}
	if strings.Contains(ce.Message, secret) {
		t.Errorf("relayed error leaked outer wrap: %q", ce.Message)
	}
	gotLogs := logs.drain()
	if len(gotLogs) < 1 {
		t.Fatalf("expected logs, got none")
	}
	last := gotLogs[len(gotLogs)-1]
	if last.level != slog.LevelWarn || last.msg != "buy refused" || last.attrs["message"] != "Out of stock." ||
		last.attrs["peer_app"] != "inventory" || last.attrs["peer_tool"] != "check_stock" {
		t.Errorf("relay log = %+v", last)
	}

	// Non-object structuredContent from a third-party peer drops Data rather than crashing.
	logs.drain()
	_, err = holontest.Call(t.Context(), clientB, relayWeird, struct{}{})
	ce, ok = errors.AsType[*holon.CallError](err)
	if !ok || ce.Message != "Third-party refusal." || ce.Data != nil {
		t.Fatalf("weird peer relay = %#v, want CallError with nil Data", err)
	}

	// Strict RFC 8259 violations in CallError.Data drop Data cleanly rather than emitting broken JSON.
	for name, bad := range map[string]any{
		"lone surrogate": json.RawMessage(`{"bad":"\ud800"}`),
		"invalid UTF-8":  json.RawMessage("{\"bad\":\"\xff\"}"),
		"duplicate keys": json.RawMessage(`{"a":1,"a":2}`),
	} {
		t.Run("CallError drops "+name, func(t *testing.T) {
			badCallData = bad
			logs.drain()
			_, err := holontest.Call(t.Context(), clientB, relayBadData, struct{}{})
			ce, ok := errors.AsType[*holon.CallError](err)
			if !ok || ce.Message != "Bad peer data." || ce.Data != nil {
				t.Fatalf("bad CallError relay = %#v, want CallError with nil Data", err)
			}
		})
	}

	// Cancelled remote task relays cleanly as isError: true refusal with peer metadata.
	logs.drain()
	_, err = holontest.Call(t.Context(), clientB, relayCancelled, struct{}{})
	ce, ok = errors.AsType[*holon.CallError](err)
	if !ok || ce.Message != "shop.export: the task was cancelled" {
		t.Fatalf("relayed cancelled task = %#v, want CallError refusal", err)
	}
	gotLogs = logs.drain()
	if len(gotLogs) != 1 || gotLogs[0].level != slog.LevelWarn || gotLogs[0].msg != "run_export refused" ||
		gotLogs[0].attrs["peer_app"] != "shop" || gotLogs[0].attrs["peer_tool"] != "export" {
		t.Errorf("cancelled relay log = %+v", gotLogs)
	}

	// Peer event refusal carries the fn-error problem marker so outer functions relay it instead of crashing.
	logs.drain()
	_, err = holontest.Call(t.Context(), clientB, relayEventNow, struct{}{})
	ce, ok = errors.AsType[*holon.CallError](err)
	if !ok || ce.Message != "Store closed." || !reflect.DeepEqual(ce.Data, map[string]any{"store": "sf"}) {
		t.Fatalf("relayed event Now() refusal = %#v, want CallError with Store closed. and {store: sf}", err)
	}

	// Author's FnError wrapping a CallError as Cause wins over CallError relay.
	logs.drain()
	_, err = holontest.Call(t.Context(), clientB, override, struct{}{})
	ce, ok = errors.AsType[*holon.CallError](err)
	if !ok || ce.Message != "Try again later." || !reflect.DeepEqual(ce.Data, map[string]any{"retry": true}) {
		t.Fatalf("override = %#v", err)
	}
	gotLogs = logs.drain()
	last = gotLogs[len(gotLogs)-1]
	if last.level != slog.LevelWarn || last.msg != "buy_override refused" || !strings.Contains(last.attrs["cause"], "Out of stock.") {
		t.Errorf("override log = %+v", last)
	}
}

func TestGatewayProblemErrors(t *testing.T) {
	var returned error
	app := orders("")
	fn := app.Fn.Read("act", "Act.", func(context.Context, struct{}) (string, error) { return "", returned })
	client := holontest.New(t, app)
	logs := recordLogs(t)

	for name, tc := range map[string]struct {
		err      error
		wantMsg  string
		wantData any
		crash    bool
	}{
		"problem object preserved": {
			err:      fmt.Errorf("outer secret: %w", &jsonrpc.Error{Code: -32000, Message: "Need approval.", Data: json.RawMessage(`{"type":"https://holonlabs.ai/problems/delegation-required","app":"reports"}`)}),
			wantMsg:  "Need approval.",
			wantData: map[string]any{"type": "https://holonlabs.ai/problems/delegation-required", "app": "reports"},
		},
		"fn-error problem unwraps structuredContent": {
			err:      &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Bad field.", Data: json.RawMessage(`{"type":"https://holonlabs.ai/problems/fn-error","structuredContent":{"field":"sku"}}`)},
			wantMsg:  "Bad field.",
			wantData: map[string]any{"field": "sku"},
		},
		"fn-error problem without structuredContent has nil Data": {
			err:      &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "No data.", Data: json.RawMessage(`{"type":"https://holonlabs.ai/problems/fn-error"}`)},
			wantMsg:  "No data.",
			wantData: nil,
		},
		"fn-error problem with non-object structuredContent drops Data": {
			err:      &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Array data.", Data: json.RawMessage(`{"type":"https://holonlabs.ai/problems/fn-error","structuredContent":[1,2]}`)},
			wantMsg:  "Array data.",
			wantData: nil,
		},
		"uppercase TYPE is redacted": {
			err:   &jsonrpc.Error{Code: -32000, Message: "secret", Data: json.RawMessage(`{"TYPE":"https://holonlabs.ai/problems/delegation-required"}`)},
			crash: true,
		},
		"non-object Data is redacted": {
			err:   &jsonrpc.Error{Code: -32000, Message: "secret", Data: json.RawMessage(`"https://holonlabs.ai/problems/delegation-required"`)},
			crash: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			returned = tc.err
			logs.drain()
			_, err := holontest.Call(t.Context(), client, fn, struct{}{})
			if tc.crash {
				assertCrash(t, err, logs, "act", "secret")
				return
			}
			got := logs.drain()
			ce, ok := errors.AsType[*holon.CallError](err)
			if !ok || ce.Message != tc.wantMsg || !reflect.DeepEqual(ce.Data, tc.wantData) {
				t.Errorf("got %#v, want CallError{Message:%q, Data:%#v}", err, tc.wantMsg, tc.wantData)
			}
			if len(got) != 1 || got[0].level != slog.LevelWarn || got[0].msg != "act refused" {
				t.Errorf("logs = %+v", got)
			}
		})
	}
}

func TestCancelledContextNeverSwallowsCrashOrPanic(t *testing.T) {
	const secret = "panic-under-cancel-secret"
	app := orders("")
	cancelRequests(app, func(method string) bool { return method == "tools/call" })
	panics := app.Fn.Read("panics", "Panics.", func(context.Context, struct{}) (string, error) { panic(secret) })
	crashes := app.Fn.Read("crashes", "Crashes.", func(context.Context, struct{}) (string, error) { return "", errors.New(secret) })
	typedNilFnErr := app.Fn.Read("typed_nil", "Typed nil FnError.", func(context.Context, struct{}) (string, error) {
		var fe *holon.FnError
		return "", fe
	})
	refuses := app.Fn.Read("refuses", "Refuses with cancel cause.", func(ctx context.Context, _ struct{}) (string, error) {
		return "", &holon.FnError{Message: "Query timed out.", Data: map[string]any{"retry": true}, Cause: ctx.Err()}
	})
	aborts := app.Fn.Read("aborts", "Aborts.", func(ctx context.Context, _ struct{}) (string, error) { return "", ctx.Err() })
	client := holontest.New(t, app)
	logs := recordLogs(t)

	for name, fn := range map[string]*holon.ReadFn[struct{}, string]{"panic": panics, "unexpected error": crashes} {
		t.Run(name, func(t *testing.T) {
			logs.drain()
			_, err := holontest.Call(t.Context(), client, fn, struct{}{})
			attrs := assertCrash(t, err, logs, fn.Name(), secret, "cancelled")
			if !strings.Contains(attrs["cause"], secret) {
				t.Fatalf("cause = %q, want %q", attrs["cause"], secret)
			}
		})
	}

	t.Run("typed-nil FnError redacts without nil-deref panic", func(t *testing.T) {
		logs.drain()
		_, err := holontest.Call(t.Context(), client, typedNilFnErr, struct{}{})
		attrs := assertCrash(t, err, logs, "typed_nil")
		if strings.Contains(attrs["cause"], "panic:") {
			t.Fatalf("cause = %q, want no panic", attrs["cause"])
		}
	})

	t.Run("FnError wrapping context cancellation stays refusal", func(t *testing.T) {
		logs.drain()
		_, err := holontest.Call(t.Context(), client, refuses, struct{}{})
		ce, ok := errors.AsType[*holon.CallError](err)
		if !ok || ce.Message != "Query timed out." || !reflect.DeepEqual(ce.Data, map[string]any{"retry": true}) {
			t.Fatalf("got %#v, want CallError{Message: Query timed out., Data: {retry: true}}", err)
		}
		got := logs.drain()
		if len(got) != 1 || got[0].level != slog.LevelWarn || got[0].msg != "refuses refused" || got[0].attrs["cause"] != context.Canceled.Error() {
			t.Errorf("logs = %+v, want single WARN refuses refused with context canceled cause", got)
		}
	})

	t.Run("causal cancellation produces cancelled result without logging", func(t *testing.T) {
		logs.drain()
		_, err := holontest.Call(t.Context(), client, aborts, struct{}{})
		ce, ok := errors.AsType[*holon.CallError](err)
		if !ok || ce.Message != "aborts was cancelled." {
			t.Fatalf("got %#v, want CallError{Message: aborts was cancelled.}", err)
		}
		if got := logs.drain(); len(got) != 0 {
			t.Errorf("abort logged %+v, want none", got)
		}
	})
}

func TestLiveContextDependencyTimeoutStaysRetryableCrash(t *testing.T) {
	t.Setenv("SHOP_MCP_URL", "http://shop.test/mcp")
	synctest.Test(t, func(t *testing.T) {
		logs := recordLogs(t)
		var calls atomic.Int32
		app := orders("")
		depTimeout := app.Fn.Read("dep_timeout", "Times out on dependency.", func(context.Context, struct{}) (row, error) {
			if calls.Add(1) == 1 {
				return row{}, fmt.Errorf("db query: %w", context.DeadlineExceeded)
			}
			return row{ID: 42}, nil
		})
		client := holontest.New(t, app)
		_, err := holontest.Call(t.Context(), client, depTimeout, struct{}{})
		attrs := assertCrash(t, err, logs, "dep_timeout", "cancelled")
		if !strings.Contains(attrs["cause"], context.DeadlineExceeded.Error()) {
			t.Fatalf("cause = %q, want deadline exceeded", attrs["cause"])
		}

		// A watch retries past a transient live-context dependency timeout instead of terminating.
		calls.Store(0)
		session := inMemory(t, app.Handler(true))
		var value row
		for v, werr := range remote[row](session, "dep_timeout").Watch(t.Context(), struct{}{}) {
			if werr != nil {
				t.Fatalf("Watch terminated on live-context dependency timeout: %v", werr)
			}
			value = v
			break
		}
		if value.ID != 42 || calls.Load() != 2 {
			t.Fatalf("watch got %+v after %d calls, want ID=42 after 2", value, calls.Load())
		}
	})
}

func TestEventsPollAbortRetries(t *testing.T) {
	t.Setenv("SHOP_MCP_URL", "http://shop.test/mcp")
	synctest.Test(t, func(t *testing.T) {
		logs := recordLogs(t)
		var attempts atomic.Int32
		app := orders("")
		cancelRequests(app, func(method string) bool { return method == "events/poll" && attempts.Load() == 1 })
		app.Event("orders", "Order events.",
			func(ctx context.Context, _ storeFilter, _ string) ([]row, error) {
				switch attempts.Add(1) {
				case 1:
					return nil, fmt.Errorf("db timeout: %w", context.DeadlineExceeded)
				case 2:
					return nil, ctx.Err()
				default:
					return []row{{ID: 1}}, nil
				}
			},
			func(context.Context, storeFilter) (string, error) { return "", nil },
		)
		session := inMemory(t, app.Handler(true))
		var got []holon.Event[row]
		for ev, err := range remote[row](session, "orders").Subscribe(t.Context(), storeFilter{}, "start") {
			if err != nil {
				t.Fatalf("Subscribe terminated instead of retrying: %v", err)
			}
			got = append(got, ev)
			break
		}
		if len(got) != 1 || got[0].ID != "1" || attempts.Load() != 3 {
			t.Errorf("got %+v after %d attempts", got, attempts.Load())
		}
		// Only the live-context dependency timeout (attempt 1) logs an ERROR; the cancelled request (attempt 2) logs nothing.
		if logged := logs.drain(); len(logged) != 1 || logged[0].level != slog.LevelError {
			t.Errorf("logs = %+v, want 1 ERROR for live-context timeout and 0 for cancelled poll", logged)
		}
	})
}

func TestTaskBoundaryErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var resultErr, updateErr, cancelErr atomic.Pointer[error]
		var panicResult, getAbortOnce, resultAbortOnce, cancelNext atomic.Bool
		var savedJob atomic.Pointer[exporting]

		app := orders("")
		cancelRequests(app, func(method string) bool {
			if method == "tasks/get" {
				return getAbortOnce.Load() || resultAbortOnce.Load()
			}
			return (method == "tasks/update" || method == "tasks/cancel") && cancelNext.Swap(false)
		})

		start := app.Fn.Write("export", "Export.", func(ctx context.Context, in shopIn) (exporting, error) {
			id, err := holon.NewTaskID(ctx)
			j := exporting{ExportID: id, Store: in.Store, State: holon.TaskState{Status: holon.TaskCompleted}}
			savedJob.Store(&j)
			return j, err
		})
		get := app.Fn.Read("get_export", "Get.", func(ctx context.Context, in exportRef) (*exporting, error) {
			if getAbortOnce.CompareAndSwap(true, false) {
				return nil, ctx.Err()
			}
			j := savedJob.Load()
			if j == nil || j.ExportID != in.ExportID {
				return nil, nil
			}
			cp := *j
			return &cp, nil
		})
		loadErr := func(p *atomic.Pointer[error]) error {
			if ep := p.Load(); ep != nil {
				return *ep
			}
			return nil
		}
		app.Task(start, get).
			Result("find_export", "Result.", func(ctx context.Context, j exporting) (exported, error) {
				if resultAbortOnce.CompareAndSwap(true, false) {
					return exported{}, ctx.Err()
				}
				if panicResult.Swap(false) {
					panic("result-boom-secret")
				}
				if err := loadErr(&resultErr); err != nil {
					return exported{}, err
				}
				return exported{URL: "/" + j.Store}, nil
			}).
			Update("pick_drive", "Pick drive.", func(context.Context, exporting, drive) error {
				return loadErr(&updateErr)
			}).
			Cancel("stop_export", "Stop.", func(context.Context, exporting) error {
				return loadErr(&cancelErr)
			})

		alice := holontest.New(t, app, holontest.As("alice"))
		logs := recordLogs(t)
		begun, err := holontest.Start(t.Context(), alice, start, shopIn{"sf"})
		if err != nil {
			t.Fatal(err)
		}
		task := holontest.Task[exported](alice, begun.ID())

		// 1. Unexpected error and panic in TaskFn.Result each log ONCE with matching UUID.
		logs.drain()
		crashErr := errors.New("disk-io-secret")
		resultErr.Store(&crashErr)
		_, err = task.Status(t.Context())
		if attrs := assertCrash(t, err, logs, "find_export", "disk-io-secret"); attrs["cause"] != "disk-io-secret" {
			t.Errorf("cause = %q, want disk-io-secret", attrs["cause"])
		}

		logs.drain()
		resultErr.Store(nil)
		panicResult.Store(true)
		_, err = task.Status(t.Context())
		if attrs := assertCrash(t, err, logs, "find_export", "result-boom-secret"); !strings.Contains(attrs["cause"], "result-boom-secret") {
			t.Errorf("cause = %q, want result-boom-secret", attrs["cause"])
		}

		// 2. FnError with object Data in TaskFn.Result preserves Data as CallError and emits one WARN log.
		logs.drain()
		refusalErr := error(&holon.FnError{Message: "Drive vanished.", Data: map[string]any{"drive": "d1"}})
		resultErr.Store(&refusalErr)
		_, err = task.Result(t.Context())
		ce, ok := errors.AsType[*holon.CallError](err)
		if !ok || ce.Message != "Drive vanished." || !reflect.DeepEqual(ce.Data, map[string]any{"drive": "d1"}) {
			t.Fatalf("Result refusal = %#v, want CallError with Data", err)
		}
		if got := logs.drain(); len(got) != 1 || got[0].level != slog.LevelWarn || got[0].msg != "find_export refused" {
			t.Errorf("Result refusal logs = %+v, want single WARN find_export refused", got)
		}

		// 3. Causal abort on tasks/get returns -32603 "<label> was cancelled." with 0 logs, so Task.Result retries and succeeds.
		resultErr.Store(nil)
		logs.drain()
		getAbortOnce.Store(true)
		_, err = task.Status(t.Context())
		if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); !ok || rpcErr.Code != jsonrpc.CodeInternalError || rpcErr.Message != "export's task was cancelled." || len(logs.drain()) != 0 {
			t.Fatalf("aborted get status = %T %v, want -32603 export's task was cancelled. with 0 logs", err, err)
		}
		getAbortOnce.Store(true)
		resultAbortOnce.Store(true)
		out, err := task.Result(t.Context())
		if err != nil || out.URL != "/sf" || getAbortOnce.Load() || resultAbortOnce.Load() || len(logs.drain()) != 0 {
			t.Fatalf("Task.Result across aborts = %+v, %v (flags get=%v result=%v)", out, err, getAbortOnce.Load(), resultAbortOnce.Load())
		}

		// Switch job to input_required to exercise tasks/update and tasks/cancel boundary paths.
		waiting := *savedJob.Load()
		waiting.State = holon.NewTaskQuestion(t.Context(), "Which drive?")
		savedJob.Store(&waiting)
		st, err := task.Status(t.Context())
		if err != nil || len(st.InputRequests) != 1 {
			t.Fatalf("status = %+v, %v", st, err)
		}
		var key string
		for k := range st.InputRequests {
			key = k
		}
		driveAnswer := mcp.InputResponseMap{key: &mcp.ElicitResult{Action: "accept", Content: map[string]any{"drive": "C"}}}

		// 4. tasks/update refusal with Data and tasks/cancel refusal without Data decode to *CallError.
		logs.drain()
		locked := error(&holon.FnError{Message: "Drive locked.", Data: map[string]any{"reason": "locked"}})
		updateErr.Store(&locked)
		err = alice.Tasks().Update(t.Context(), begun.ID(), driveAnswer)
		ce, ok = errors.AsType[*holon.CallError](err)
		if !ok || ce.App != "app" || ce.Tool != "export" || ce.Message != "Drive locked." || ce.Text != "Drive locked." ||
			!reflect.DeepEqual(ce.Data, map[string]any{"reason": "locked"}) || ce.Result == nil || !ce.Result.IsError {
			t.Fatalf("tasks/update refusal = %#v", err)
		}

		logs.drain()
		shipping := error(&holon.FnError{Message: "Already shipping."})
		cancelErr.Store(&shipping)
		err = task.Cancel(t.Context())
		ce, ok = errors.AsType[*holon.CallError](err)
		if !ok || ce.App != "app" || ce.Tool != "export" || ce.Message != "Already shipping." || ce.Text != "Already shipping." ||
			ce.Data != nil || ce.Result == nil || !ce.Result.IsError {
			t.Fatalf("tasks/cancel refusal = %#v", err)
		}

		// 5. Causal abort on tasks/update and tasks/cancel returns -32603 "<tool> was cancelled." with 0 logs;
		// live-context dependency timeout in Update stays a logged -32603 crash.
		logs.drain()
		canceledErr := error(context.Canceled)
		updateErr.Store(&canceledErr)
		cancelErr.Store(&canceledErr)
		cancelNext.Store(true)
		err = alice.Tasks().Update(t.Context(), begun.ID(), driveAnswer)
		if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); !ok || rpcErr.Code != jsonrpc.CodeInternalError || rpcErr.Message != "pick_drive was cancelled." {
			t.Fatalf("aborted tasks/update = %T %v, want -32603 pick_drive was cancelled.", err, err)
		}
		cancelNext.Store(true)
		err = task.Cancel(t.Context())
		if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); !ok || rpcErr.Code != jsonrpc.CodeInternalError || rpcErr.Message != "stop_export was cancelled." {
			t.Fatalf("aborted tasks/cancel = %T %v, want -32603 stop_export was cancelled.", err, err)
		}
		if logged := logs.drain(); len(logged) != 0 {
			t.Errorf("aborted update/cancel logged %+v, want none", logged)
		}
		deadlineErr := error(context.DeadlineExceeded)
		updateErr.Store(&deadlineErr)
		err = alice.Tasks().Update(t.Context(), begun.ID(), driveAnswer)
		assertCrash(t, err, logs, "pick_drive")

		// 6. Unknown task ID stays *jsonrpc.Error (never *CallError).
		err = alice.Tasks().Cancel(t.Context(), "export:unknown")
		if _, isCall := errors.AsType[*holon.CallError](err); isCall {
			t.Fatalf("unknown task cancel produced CallError %#v, want jsonrpc.Error", err)
		}
		if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); !ok || rpcErr.Code != jsonrpc.CodeInvalidParams || rpcErr.Message != "Task not found" {
			t.Fatalf("unknown task cancel = %T %v, want -32602 Task not found", err, err)
		}
	})
}

func TestTaskRefusalToolName(t *testing.T) {
	refusalErr := &rpcError{
		Code:    int(jsonrpc.CodeInvalidParams),
		Message: "Task locked.",
		Data:    object{"type": "https://holonlabs.ai/problems/fn-error", "structuredContent": object{"reason": "locked"}},
	}
	refusingPeer := caller(t, nil, func(w http.ResponseWriter, _ *http.Request, asked message) bool {
		respond(w, message{ID: asked.ID, Error: refusalErr})
		return true
	})
	elicitingPeer := caller(t, nil, func(w http.ResponseWriter, _ *http.Request, asked message) bool {
		if asked.Method == "tasks/get" {
			respond(w, message{
				ID: asked.ID,
				Result: object{
					"taskId": asked.Params["taskId"],
					"status": "input_required",
					"inputRequests": object{
						"confirm": object{"method": "elicitation/create", "params": object{"mode": "form", "message": "Confirm?"}},
					},
				},
			})
			return true
		}
		respond(w, message{ID: asked.ID, Error: refusalErr})
		return true
	}, holon.WithElicitation(func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{}}, nil
	}))

	assertToolRefusal := func(t *testing.T, err error, wantTool string) {
		t.Helper()
		ce, ok := errors.AsType[*holon.CallError](err)
		if !ok || ce.App != "shop" || ce.Tool != wantTool || ce.Message != "Task locked." ||
			!reflect.DeepEqual(ce.Data, map[string]any{"reason": "locked"}) {
			t.Errorf("got %#v, want CallError{App: shop, Tool: %q, Message: Task locked., Data: {reason: locked}}", err, wantTool)
		}
	}

	// Typed Task handle preserves its explicit tool name even on opaque or colon-bearing opaque IDs.
	for _, id := range []string{"1", "urn:task:123"} {
		t.Run("typed Task "+id, func(t *testing.T) {
			handle := remote[exported](refusingPeer, "export").Task(id)
			for label, op := range map[string]func() error{
				"Status": func() error { _, err := handle.Status(t.Context()); return err },
				"Result": func() error { _, err := handle.Result(t.Context()); return err },
				"Cancel": func() error { return handle.Cancel(t.Context()) },
				"Result update": func() error {
					_, err := remote[exported](elicitingPeer, "export").Task(id).Result(t.Context())
					return err
				},
			} {
				t.Run(label, func(t *testing.T) { assertToolRefusal(t, op(), "export") })
			}
		})
	}

	// Untyped MCPTasks extracts the Holon task tool prefix when present, otherwise falls back to the RPC method.
	tasks := holon.MCPTasks{Caller: refusingPeer}
	for _, tc := range []struct {
		name     string
		id       string
		wantTool map[string]string
	}{
		{
			name:     "opaque ID falls back to method",
			id:       "opaque-1",
			wantTool: map[string]string{"tasks/get": "tasks/get", "tasks/update": "tasks/update", "tasks/cancel": "tasks/cancel"},
		},
		{
			name:     "leading-colon ID falls back to method",
			id:       ":123",
			wantTool: map[string]string{"tasks/get": "tasks/get", "tasks/update": "tasks/update", "tasks/cancel": "tasks/cancel"},
		},
		{
			name:     "prefixed ID uses task tool prefix",
			id:       "export:123:abc",
			wantTool: map[string]string{"tasks/get": "export", "tasks/update": "export", "tasks/cancel": "export"},
		},
	} {
		t.Run("MCPTasks "+tc.name, func(t *testing.T) {
			for method, op := range map[string]func() error{
				"tasks/get":    func() error { _, err := tasks.Get(t.Context(), tc.id); return err },
				"tasks/update": func() error { return tasks.Update(t.Context(), tc.id, mcp.InputResponseMap{}) },
				"tasks/cancel": func() error { return tasks.Cancel(t.Context(), tc.id) },
			} {
				t.Run(method, func(t *testing.T) { assertToolRefusal(t, op(), tc.wantTool[method]) })
			}
		})
	}
}
