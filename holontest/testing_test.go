package holontest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/fn"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type storedOrder struct {
	ID, Owner, Item string
	TotalCents      int
	PlacedAt        time.Time
	PasswordHash    string // Internal column: never exposed in orderView.
}

type orderStore struct {
	mu      sync.Mutex
	rows    map[string]storedOrder
	lookups atomic.Int64
}

func newOrderStore() *orderStore {
	placed := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	return &orderStore{rows: map[string]storedOrder{
		"ada-1": {ID: "ada-1", Owner: "ada", Item: "a desk lamp", TotalCents: 2500, PlacedAt: placed, PasswordHash: "bcrypt$secret1"},
		"ada-2": {ID: "ada-2", Owner: "ada", Item: "a bookshelf", TotalCents: 8000, PlacedAt: placed, PasswordHash: "bcrypt$secret2"},
		"eve-1": {ID: "eve-1", Owner: "eve", Item: "secret prototype", TotalCents: 990000, PlacedAt: placed, PasswordHash: "bcrypt$secret3"},
	}}
}

func (s *orderStore) get(id string) (storedOrder, bool) {
	s.lookups.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[id]
	return row, ok
}

func (s *orderStore) of(owner string) []orderView {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []orderView{}
	for _, r := range s.rows {
		if r.Owner == owner {
			out = append(out, orderView{ID: r.ID, Item: r.Item, TotalCents: r.TotalCents, PlacedAt: r.PlacedAt})
		}
	}
	return out
}

func (s *orderStore) remove(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, id)
	return nil
}

type (
	greetInput struct {
		Name string `json:"name" minLength:"1" maxLength:"80"`
	}
	greetOutput struct {
		Result string `json:"result"`
	}
	removeInput struct {
		ID string `json:"id"`
	}
	orderView struct {
		ID         string    `json:"id"`
		Item       string    `json:"item"`
		TotalCents int       `json:"totalCents" min:"0"`
		PlacedAt   time.Time `json:"placedAt"`
	}
	mineOutput struct {
		Orders []orderView `json:"orders"`
	}
	createInput struct {
		Item         string          `json:"item" minLength:"1" maxLength:"120"`
		TotalCents   int             `json:"totalCents" min:"1" max:"10000000"`
		Country      string          `json:"country" pattern:"^[A-Z]{2}$"`
		ReceiptEmail string          `json:"receiptEmail,omitempty" format:"email"`
		Tags         []string        `json:"tags,omitempty" minItems:"1" maxItems:"3"`
		DeliverAt    *time.Time      `json:"deliverAt,omitempty"`
		Meta         json.RawMessage `json:"meta,omitempty"`
	}
	createOutput struct {
		Order orderView `json:"order"`
	}
	scheduleInput struct {
		ID   string `json:"id"`
		From string `json:"from" format:"date"`
		To   string `json:"to" format:"date"`
	}
	scheduleOutput struct {
		ID   string `json:"id"`
		From string `json:"from"`
		To   string `json:"to"`
	}
	rangeInput struct {
		Min int `json:"min"`
		Max int `json:"max"`
	}
	removeOutput struct {
		Removed   string `json:"removed"`
		Item      string `json:"item"`
		CallerApp string `json:"callerApp,omitempty"`
		Subject   string `json:"subject,omitempty"`
	}
	healthOutput struct {
		OK        bool     `json:"ok"`
		CallerApp string   `json:"callerApp,omitempty"`
		Subject   string   `json:"subject,omitempty"`
		Scopes    []string `json:"scopes,omitempty"`
	}
)

func (in scheduleInput) Validate() error {
	if in.From > in.To {
		return errors.New("from must be on or before to")
	}
	return nil
}

func (in *rangeInput) Validate() error {
	if in.Min > in.Max {
		return holon.NewToolError("min must not exceed max", holon.WithErrorData(map[string]any{"field": "min"}))
	}
	return nil
}

type ordersFixture struct {
	store          *orderStore
	app            *holon.App
	errLog         *bytes.Buffer
	greet          *fn.Func[greetInput, greetOutput]
	ping           *fn.Func[holon.NoInput, healthOutput]
	mine           *fn.Func[holon.NoInput, mineOutput]
	create         *fn.Func[createInput, createOutput]
	schedule       *fn.Func[scheduleInput, scheduleOutput]
	checkRange     *fn.Func[rangeInput, string]
	touch          *fn.Func[holon.NoInput, holon.NoOutput]
	touchVoid      *fn.Func[holon.NoInput, struct{}]
	confirmWrite   *fn.Func[removeInput, removeOutput]
	remove         *fn.Func[removeInput, removeOutput]
	archive        *fn.Func[removeInput, removeOutput]
	wipeAll        *fn.Func[holon.NoInput, string]
	clearCache     *fn.Func[holon.NoInput, greetOutput]
	forceDelete    *fn.Func[removeInput, removeOutput]
	crashDB        *fn.Func[removeInput, removeOutput]
	panicTool      *fn.Func[holon.NoInput, greetOutput]
	mutateCtxCheck *fn.Func[holon.NoInput, healthOutput]
}

func identityHealth(ctx context.Context) healthOutput {
	rc := holon.Context(ctx)
	out := healthOutput{OK: true}
	if rc.Caller != nil {
		out.CallerApp = rc.Caller.App
	}
	if rc.Principal != nil {
		out.Subject, out.Scopes = rc.Principal.Subject, rc.Principal.Scopes
	}
	return out
}

func newOrdersFixture(t *testing.T, confirmWithin time.Duration) *ordersFixture {
	t.Helper()
	store := newOrderStore()
	errLog := &bytes.Buffer{}
	own := func(ctx context.Context, id string) (storedOrder, error) {
		rc := holon.Context(ctx)
		row, ok := store.get(id)
		if !ok || rc.Principal == nil || row.Owner != rc.Principal.Subject {
			return storedOrder{}, holon.NewToolError(fmt.Sprintf("You have no order %s.", id), holon.WithErrorData(map[string]any{"code": "not_found"}))
		}
		return row, nil
	}
	confirmOrder := func(ctx context.Context, in removeInput) (holon.Prompt[storedOrder], error) {
		order, err := own(ctx, in.ID)
		if err != nil {
			return holon.Prompt[storedOrder]{}, err
		}
		return holon.Ask(fmt.Sprintf("Cancel the order for %s? This cannot be undone.", order.Item), order), nil
	}
	confirmSummary := func(ctx *holon.Confirmed[storedOrder], _ removeInput) (removeOutput, error) {
		o := ctx.Data()
		return removeOutput{Removed: o.ID, Item: o.Item}, nil
	}

	f := &ordersFixture{
		store:  store,
		errLog: errLog,
		greet: fn.Read("Greet someone by name.", func(_ context.Context, in greetInput) (greetOutput, error) {
			return greetOutput{Result: "Hello, " + in.Name + "!"}, nil
		}, fn.WithName("greet"), fn.WithPage(), fn.WithMeta(map[string]any{"x-custom": "hello"})),
		ping: fn.Read0("Report health and identity.", func(ctx context.Context) (healthOutput, error) {
			return identityHealth(ctx), nil
		}, fn.WithName("ping")),
		mine: fn.Read0("List caller orders.", func(ctx context.Context) (mineOutput, error) {
			if rc := holon.Context(ctx); rc.Principal != nil {
				return mineOutput{Orders: store.of(rc.Principal.Subject)}, nil
			}
			return mineOutput{Orders: []orderView{}}, nil
		}, fn.WithName("mine"), fn.WithContent(func(o mineOutput) string {
			return fmt.Sprintf("%d open orders", len(o.Orders))
		})),
		create: fn.Write("Place a new order.", func(ctx holon.WriteContext, in createInput) (createOutput, error) {
			if holon.Context(ctx).Principal == nil {
				return createOutput{}, holon.NewToolError("Sign in to place an order.")
			}
			return createOutput{Order: orderView{ID: "ord-new", Item: in.Item, TotalCents: in.TotalCents, PlacedAt: time.Now().UTC()}}, nil
		}, fn.WithName("create")),
		schedule: fn.Write("Schedule delivery window.", func(ctx holon.WriteContext, in scheduleInput) (scheduleOutput, error) {
			order, err := own(ctx, in.ID)
			if err != nil {
				return scheduleOutput{}, err
			}
			return scheduleOutput{ID: order.ID, From: in.From, To: in.To}, nil
		}, fn.WithName("schedule"), fn.WithIdempotent()),
		checkRange: fn.Read("Validate a numeric range.", func(_ context.Context, in rangeInput) (string, error) {
			return fmt.Sprintf("%d..%d", in.Min, in.Max), nil
		}, fn.WithName("checkRange")),
		touch:     fn.Write0("Heartbeat.", func(_ holon.WriteContext) (holon.NoOutput, error) { return holon.NoOutput{}, nil }, fn.WithName("touch")),
		touchVoid: fn.Write0("Void heartbeat.", func(_ holon.WriteContext) (struct{}, error) { return struct{}{}, nil }, fn.WithName("touchVoid")),
		confirmWrite: fn.WriteConfirmed("Confirmed write.",
			func(ctx *holon.ConfirmedWrite[storedOrder], _ removeInput) (removeOutput, error) {
				return removeOutput{Removed: ctx.Data().ID, Item: ctx.Data().Item}, nil
			}, confirmOrder, fn.WithName("confirmWrite")),
		remove: fn.Destructive("Cancel and remove an order.",
			func(ctx *holon.Confirmed[storedOrder], _ removeInput) (removeOutput, error) {
				o := ctx.Data()
				if err := store.remove(ctx, o.ID); err != nil {
					return removeOutput{}, err
				}
				out := removeOutput{Removed: o.ID, Item: o.Item}
				if c := ctx.Caller(); c != nil {
					out.CallerApp = c.App
				}
				if p := holon.Context(ctx).Principal; p != nil {
					out.Subject = p.Subject
				}
				return out, nil
			}, confirmOrder, fn.WithName("remove"), fn.WithTitle("Cancel order")),
		archive: fn.Destructive("Archive an order.", confirmSummary, confirmOrder, fn.WithName("archive")),
		wipeAll: fn.Destructive0("Wipe all drafts.",
			func(ctx *holon.Confirmed[string]) (string, error) { return "wiped:" + ctx.Data(), nil },
			func(ctx context.Context) (holon.Prompt[string], error) {
				sub := "anon"
				if p := holon.Context(ctx).Principal; p != nil {
					sub = p.Subject
				}
				return holon.Ask("Wipe all drafts for "+sub+"?", sub), nil
			}, fn.WithName("wipeAll")),
		clearCache: fn.Destructive0WithoutConfirm("Clear read cache.", func(_ holon.DestructiveContext) (greetOutput, error) {
			return greetOutput{Result: "cleared"}, nil
		}, fn.WithName("clearCache"), fn.WithIdempotent()),
		forceDelete: fn.DestructiveWithoutConfirm("Force delete.", func(_ holon.DestructiveContext, in removeInput) (removeOutput, error) {
			return removeOutput{Removed: in.ID, Item: "forced"}, nil
		}, fn.WithName("forceDelete")),
		crashDB: fn.Read("Simulate DB failure.", func(_ context.Context, _ removeInput) (removeOutput, error) {
			return removeOutput{}, errors.New("pq: dial tcp 10.0.3.7:5432: connection refused (password=hunter2)")
		}, fn.WithName("crashDB")),
		panicTool: fn.Read0("Simulate panic.", func(_ context.Context) (greetOutput, error) {
			panic("secret_dsn=postgres://root:hunter2@db/prod")
		}, fn.WithName("panicTool")),
		mutateCtxCheck: fn.Read0("Mutate Context copy.", func(ctx context.Context) (healthOutput, error) {
			rc := holon.Context(ctx)
			if rc.Principal != nil {
				rc.Principal.Subject = "mutated"
				if len(rc.Principal.Scopes) > 0 {
					rc.Principal.Scopes[0] = "evil"
				}
			}
			if rc.Caller != nil {
				rc.Caller.App = "mutated-app"
			}
			return identityHealth(ctx), nil
		}, fn.WithName("mutateCtxCheck")),
	}

	app := holon.MustNewApp(holon.AppConfig{
		Name:          "com.example/orders",
		Version:       "0.1.0",
		Description:   "Customer orders service",
		Page:          fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<!doctype html><title>Orders</title>")}},
		ConfirmWithin: confirmWithin,
		Functions: []holon.Function{
			f.greet, f.ping, f.mine, f.create, f.schedule, f.checkRange,
			f.touch, f.touchVoid, f.confirmWrite, f.remove, f.archive,
			f.wipeAll, f.clearCache, f.forceDelete, f.crashDB, f.panicTool, f.mutateCtxCheck,
		},
	})
	app.Stderr = errLog
	f.app = app
	return f
}

func TestAppSDKEndToEnd(t *testing.T) {
	t.Parallel()
	fx := newOrdersFixture(t, 0)
	ctx := t.Context()

	ada := holontest.New(t, fx.app,
		holontest.WithPrincipal(holon.Principal{
			Issuer:   "https://auth.example",
			Subject:  "ada",
			ClientID: "cli",
			Scopes:   []string{"orders:read", "orders:write"},
			Actor:    json.RawMessage(`{"sub":"agent-1"}`),
		}),
		holontest.FromCaller("sess-1", "web-checkout"),
	)
	eve, anon := ada.As("eve"), ada.Anonymous()

	// 1. Listed tool metadata, annotations, and schemas.
	sess, err := ada.RawSession(ctx)
	if err != nil {
		t.Fatalf("RawSession: %v", err)
	}
	defer sess.Close()
	listed, err := sess.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	byName := make(map[string]*mcp.Tool, len(listed.Tools))
	for _, tool := range listed.Tools {
		byName[tool.Name] = tool
	}

	for _, tc := range []struct {
		tool, effect, output string
		confirm, hasSchema   bool
	}{
		{"greet", "read", "object", false, true},
		{"checkRange", "read", "text", false, false},
		{"touch", "write", "void", false, false},
		{"touchVoid", "write", "void", false, false},
		{"remove", "destructive", "object", true, true},
	} {
		tool := byName[tc.tool]
		m, _ := tool.Meta["sh.holon/fn"].(map[string]any)
		if m["effect"] != tc.effect || m["output"] != tc.output || m["confirm"] != tc.confirm {
			t.Errorf("%s sh.holon/fn = %+v", tc.tool, m)
		}
		if (tool.OutputSchema != nil) != tc.hasSchema {
			t.Errorf("%s OutputSchema present=%v, want %v", tc.tool, tool.OutputSchema != nil, tc.hasSchema)
		}
	}
	if byName["greet"].Meta["x-custom"] != "hello" || byName["greet"].Meta["ui"].(map[string]any)["resourceUri"] != "ui://page" || !byName["greet"].Annotations.ReadOnlyHint {
		t.Fatalf("greet metadata/annotations: %+v %+v", byName["greet"].Meta, byName["greet"].Annotations)
	}
	if byName["remove"].Title != "Cancel order" || byName["remove"].Annotations.DestructiveHint == nil || !*byName["remove"].Annotations.DestructiveHint {
		t.Fatalf("remove title/annotations: %q %+v", byName["remove"].Title, byName["remove"].Annotations)
	}
	if !byName["schedule"].Annotations.IdempotentHint || byName["schedule"].Annotations.DestructiveHint == nil || *byName["schedule"].Annotations.DestructiveHint {
		t.Fatalf("schedule annotations: %+v", byName["schedule"].Annotations)
	}
	if b, _ := json.Marshal(byName["clearCache"].InputSchema); !strings.Contains(string(b), `"additionalProperties":false`) || !strings.Contains(string(b), `"properties":{}`) {
		t.Fatalf("clearCache inputSchema = %s", b)
	}
	if b, _ := json.Marshal(byName["create"].InputSchema); !strings.Contains(string(b), `"format":"date-time"`) {
		t.Fatalf("create inputSchema missing date-time: %s", b)
	}

	// 2. Typed calls, caller preservation, identity isolation, WithContent, text/void outputs, and no PasswordHash leak.
	if g, err := holontest.Call(ctx, ada, fx.greet, greetInput{Name: "Ada"}); err != nil || g.Result != "Hello, Ada!" {
		t.Fatalf("greet = (%+v, %v)", g, err)
	}
	for _, tc := range []struct {
		name      string
		client    *holontest.Client
		tool      *fn.Func[holon.NoInput, healthOutput]
		wantSub   string
		wantScope []string
	}{
		{"ada", ada, fx.ping, "ada", []string{"orders:read", "orders:write"}},
		{"eve preserves caller", eve, fx.ping, "eve", nil},
		{"anon preserves caller", anon, fx.ping, "", nil},
		{"mutation isolated", ada, fx.mutateCtxCheck, "ada", []string{"orders:read", "orders:write"}},
	} {
		got, err := holontest.Call0(ctx, tc.client, tc.tool)
		if err != nil || !got.OK || got.Subject != tc.wantSub || got.CallerApp != "web-checkout" || !reflect.DeepEqual(got.Scopes, tc.wantScope) {
			t.Errorf("%s: got=(%+v, %v)", tc.name, got, err)
		}
	}

	rawMine, err := holontest.CallRaw(ctx, ada, &mcp.CallToolParams{Name: "mine", Arguments: map[string]any{}})
	if err != nil || rawMine.IsError {
		t.Fatalf("rawMine = (%+v, %v)", rawMine, err)
	}
	if tc, ok := rawMine.Content[0].(*mcp.TextContent); !ok || tc.Text != "2 open orders" {
		t.Fatalf("WithContent text = %+v", rawMine.Content)
	}
	if wire, _ := json.Marshal(rawMine.StructuredContent); strings.Contains(string(wire), "bcrypt") || strings.Contains(strings.ToLower(string(wire)), "password") {
		t.Fatalf("leaked PasswordHash: %s", wire)
	}

	if rng, err := holontest.Call(ctx, ada, fx.checkRange, rangeInput{Min: 1, Max: 5}); err != nil || rng != "1..5" {
		t.Fatalf("checkRange = (%q, %v)", rng, err)
	}
	if _, err := holontest.Call0(ctx, ada, fx.touch); err != nil {
		t.Fatalf("touch: %v", err)
	}
	if _, err := holontest.Call0(ctx, ada, fx.touchVoid); err != nil {
		t.Fatalf("touchVoid: %v", err)
	}
	if cleared, err := holontest.Call0(ctx, ada, fx.clearCache); err != nil || cleared.Result != "cleared" {
		t.Fatalf("clearCache = (%+v, %v)", cleared, err)
	}
	if forced, err := holontest.Call(ctx, ada, fx.forceDelete, removeInput{ID: "tmp-1"}); err != nil || forced.Removed != "tmp-1" {
		t.Fatalf("forceDelete = (%+v, %v)", forced, err)
	}
	deliverAt := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	if created, err := holontest.Call(ctx, ada, fx.create, createInput{
		Item: "lamp", TotalCents: 2500, Country: "US", ReceiptEmail: "ada@example.com",
		Tags: []string{"gift"}, DeliverAt: &deliverAt, Meta: json.RawMessage(`{"priority":1}`),
	}); err != nil || created.Order.Item != "lamp" {
		t.Fatalf("valid create = (%+v, %v)", created, err)
	}

	// 3. Wire validation: 0-arg extra keys, string coercion, naive date-time, struct tags, and Validators.
	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
	}{
		{"0-arg extra key", "clearCache", map[string]any{"onlyStale": true}},
		{"string coercion", "create", map[string]any{"item": "lamp", "totalCents": "100", "country": "US"}},
		{"naive date-time", "create", map[string]any{"item": "lamp", "totalCents": 100, "country": "US", "deliverAt": "2026-12-01"}},
	} {
		res, err := holontest.CallRaw(ctx, ada, &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
		if err != nil || !res.IsError {
			t.Errorf("%s: expected error result, got (%+v, %v)", tc.name, res, err)
		}
	}
	for _, tc := range []struct {
		name string
		call func() error
		want string
	}{
		{"minLength", func() error { _, err := holontest.Call(ctx, ada, fx.greet, greetInput{Name: ""}); return err }, "Input validation error"},
		{"min", func() error {
			_, err := holontest.Call(ctx, ada, fx.create, createInput{Item: "lamp", TotalCents: 0, Country: "US"})
			return err
		}, "Input validation error"},
		{"pattern", func() error {
			_, err := holontest.Call(ctx, ada, fx.create, createInput{Item: "lamp", TotalCents: 100, Country: "usa"})
			return err
		}, "Input validation error"},
		{"format email", func() error {
			_, err := holontest.Call(ctx, ada, fx.create, createInput{Item: "lamp", TotalCents: 100, Country: "US", ReceiptEmail: "bad"})
			return err
		}, "Input validation error"},
		{"maxItems", func() error {
			_, err := holontest.Call(ctx, ada, fx.create, createInput{Item: "lamp", TotalCents: 100, Country: "US", Tags: []string{"a", "b", "c", "d"}})
			return err
		}, "Input validation error"},
		{"value Validator", func() error {
			_, err := holontest.Call(ctx, ada, fx.schedule, scheduleInput{ID: "ada-1", From: "2026-12-25", To: "2026-12-01"})
			return err
		}, "from must be on or before to"},
		{"pointer Validator ToolError", func() error {
			_, err := holontest.Call(ctx, ada, fx.checkRange, rangeInput{Min: 10, Max: 2})
			return err
		}, "min must not exceed max"},
	} {
		if err := tc.call(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got err=%v, want %q", tc.name, err, tc.want)
		}
	}

	// 4. Error redaction & panic recovery.
	for _, tc := range []struct {
		name   string
		call   func() error
		secret string
		prefix string
	}{
		{"db error", func() error { _, err := holontest.Call(ctx, ada, fx.crashDB, removeInput{ID: "ada-1"}); return err }, "hunter2", "crashDB failed. The app's logs have the cause, under "},
		{"panic", func() error { _, err := holontest.Call0(ctx, ada, fx.panicTool); return err }, "secret_dsn", "panicTool failed. The app's logs have the cause, under "},
	} {
		err := tc.call()
		if err == nil || strings.Contains(err.Error(), tc.secret) || !strings.Contains(err.Error(), tc.prefix) {
			t.Errorf("%s: unexpected error %v", tc.name, err)
		}
		if !strings.Contains(fx.errLog.String(), tc.secret) {
			t.Errorf("%s: expected %q in stderr log", tc.name, tc.secret)
		}
	}
}

func TestConfirmationSecurityAndProtocols(t *testing.T) {
	t.Parallel()
	fx := newOrdersFixture(t, 0)
	ctx := t.Context()

	ada := holontest.New(t, fx.app, holontest.As("ada"), holontest.FromCaller("sess-1", "web-checkout"))
	eve := ada.As("eve")

	// 1. Ownership check runs in confirm BEFORE prompting: Eve never sees Ada's item name.
	_, err := holontest.CallConfirmed(ctx, eve, fx.remove, removeInput{ID: "ada-1"}, "anything")
	if callErr, ok := errors.AsType[*holontest.ToolCallError](err); !ok ||
		!strings.Contains(callErr.Message, "You have no order ada-1.") || strings.Contains(callErr.Message, "desk lamp") {
		t.Fatalf("expected uniform not-found ToolCallError without item leak, got %v", err)
	}
	if _, err := holontest.Call(ctx, ada, fx.remove, removeInput{ID: "ada-1"}); err == nil || !strings.Contains(err.Error(), "confirmation required") {
		t.Fatalf("plain Call on confirmed tool: got %v", err)
	}
	if _, err := holontest.CallConfirmed(ctx, ada, fx.remove, removeInput{ID: "ada-1"}, "wrong prompt"); err == nil || !strings.Contains(err.Error(), `expected "wrong prompt"`) {
		t.Fatalf("wrong prompt: got %v", err)
	}

	// 2. Seal forgery and replay vectors (cross-session, cross-app, cross-actor, issuer, arg, tool, HMAC).
	r1, err := holontest.CallRaw(ctx, ada, &mcp.CallToolParams{Name: "remove", Arguments: map[string]any{"id": "ada-1"}})
	if err != nil || !r1.NeedsInput() || r1.RequestState == "" {
		t.Fatalf("expected round-1 input_required, got (%+v, %v)", r1, err)
	}
	accept := mcp.InputResponseMap{"confirm": &mcp.ElicitResult{Action: "accept"}} // nil Content must work.
	for _, tc := range []struct {
		name   string
		client *holontest.Client
		tool   string
		id     string
		state  string
	}{
		{"cross-session same app", ada.WithCaller("sess-999", "web-checkout"), "remove", "ada-1", r1.RequestState},
		{"cross-app same session", ada.WithCaller("sess-1", "evil-app"), "remove", "ada-1", r1.RequestState},
		{"cross-actor same subject", ada.WithPrincipal(holon.Principal{Issuer: "https://issuer.test", Subject: "ada", ClientID: "holon-testing", Actor: json.RawMessage(`{"sub":"evil-agent"}`)}), "remove", "ada-1", r1.RequestState},
		{"different issuer same subject", ada.WithPrincipal(holon.Principal{Issuer: "https://other.test", Subject: "ada", ClientID: "holon-testing"}), "remove", "ada-1", r1.RequestState},
		{"cross-arg replay", ada, "remove", "ada-2", r1.RequestState},
		{"cross-tool replay", ada, "archive", "ada-1", r1.RequestState},
		{"tampered HMAC seal", ada, "remove", "ada-1", r1.RequestState + "tamper"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := holontest.CallRaw(ctx, tc.client, &mcp.CallToolParams{
				Name: tc.tool, Arguments: map[string]any{"id": tc.id}, RequestState: tc.state, InputResponses: accept,
			})
			if err != nil || !res.NeedsInput() {
				t.Fatalf("%s MUST NOT execute; got (%+v, %v)", tc.name, res, err)
			}
		})
	}

	// 3. Decline does not execute; legitimate MRTR succeeds with 1 lookup per HTTP round (0 inside remove).
	if declined, err := holontest.CallRaw(ctx, ada, &mcp.CallToolParams{
		Name: "remove", Arguments: map[string]any{"id": "ada-1"}, RequestState: r1.RequestState,
		InputResponses: mcp.InputResponseMap{"confirm": &mcp.ElicitResult{Action: "decline"}},
	}); err != nil || !declined.IsError {
		t.Fatalf("declined = (%+v, %v)", declined, err)
	}

	fx.store.lookups.Store(0)
	removed, err := holontest.CallConfirmed(ctx, ada, fx.remove, removeInput{ID: "ada-1"},
		"Cancel the order for a desk lamp? This cannot be undone.")
	if err != nil || removed.Removed != "ada-1" || removed.Item != "a desk lamp" || removed.CallerApp != "web-checkout" || removed.Subject != "ada" {
		t.Fatalf("CallConfirmed remove = (%+v, %v)", removed, err)
	}
	if got := fx.store.lookups.Load(); got != 2 {
		t.Fatalf("lookups = %d, want 2 (1 per HTTP round, 0 inside remove)", got)
	}
	if cw, err := holontest.CallConfirmed(ctx, ada, fx.confirmWrite, removeInput{ID: "ada-2"},
		"Cancel the order for a bookshelf? This cannot be undone."); err != nil || cw.Removed != "ada-2" {
		t.Fatalf("WriteConfirmed = (%+v, %v)", cw, err)
	}
	if wiped, err := holontest.Call0Confirmed(ctx, ada, fx.wipeAll, "Wipe all drafts for ada?"); err != nil || wiped != "wiped:ada" {
		t.Fatalf("Call0Confirmed = (%q, %v)", wiped, err)
	}

	// 4. Stateless _meta["sh.holon/confirm"] rejects cross-session theft and accepts legitimate retry.
	rMeta1, err := holontest.CallRaw(ctx, ada, &mcp.CallToolParams{Name: "archive", Arguments: map[string]any{"id": "ada-2"}})
	if err != nil || !rMeta1.NeedsInput() {
		t.Fatalf("meta round 1: (%+v, %v)", rMeta1, err)
	}
	metaToken, _ := rMeta1.Meta["sh.holon/confirm"].(map[string]any)["token"].(string)
	if metaToken == "" {
		t.Fatalf("missing sh.holon/confirm token: %+v", rMeta1.Meta)
	}
	metaParams := &mcp.CallToolParams{
		Meta: mcp.Meta{"sh.holon/confirm": map[string]any{"token": metaToken, "action": "accept"}},
		Name: "archive", Arguments: map[string]any{"id": "ada-2"},
	}
	if stolen, err := holontest.CallRaw(ctx, ada.WithCaller("sess-999", "web-checkout"), metaParams); err != nil || !stolen.NeedsInput() {
		t.Fatalf("cross-session _meta MUST NOT execute: (%+v, %v)", stolen, err)
	}
	if okRes, err := holontest.CallRaw(ctx, ada, metaParams); err != nil || okRes.IsError || okRes.NeedsInput() {
		t.Fatalf("legitimate _meta failed: (%+v, %v)", okRes, err)
	}

	// 5. Legacy MCP (2025-11-25) live session server-initiated Elicit.
	st, ct := mcp.NewInMemoryTransports()
	ss, err := fx.app.Server().Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	var legacyAsked string
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "legacy", Version: "1"}, &mcp.ClientOptions{
		ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			legacyAsked = req.Params.Message
			return &mcp.ElicitResult{Action: "accept"}, nil
		},
	}).Connect(ctx, ct, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "wipeAll", Arguments: map[string]any{}}); err != nil || res.IsError || legacyAsked != "Wipe all drafts for anon?" {
		t.Fatalf("legacy Elicit: asked=%q res=%+v err=%v", legacyAsked, res, err)
	}
}

func TestConfirmationExpiry(t *testing.T) {
	t.Parallel()
	fx := newOrdersFixture(t, time.Second)
	ctx := t.Context()
	ada := holontest.New(t, fx.app, holontest.As("ada"), holontest.FromCaller("sess-1", "web-checkout"))

	r1, err := holontest.CallRaw(ctx, ada, &mcp.CallToolParams{Name: "archive", Arguments: map[string]any{"id": "ada-1"}})
	if err != nil || !r1.NeedsInput() {
		t.Fatalf("round 1: (%+v, %v)", r1, err)
	}
	time.Sleep(1100 * time.Millisecond)

	expired, err := holontest.CallRaw(ctx, ada, &mcp.CallToolParams{
		Name: "archive", Arguments: map[string]any{"id": "ada-1"}, RequestState: r1.RequestState,
		InputResponses: mcp.InputResponseMap{"confirm": &mcp.ElicitResult{Action: "accept"}},
	})
	if err != nil || !expired.NeedsInput() {
		t.Fatalf("expired seal MUST NOT execute; got (%+v, %v)", expired, err)
	}
}

func TestCallsToOtherApps(t *testing.T) {
	var ran atomic.Int64
	var unlisted atomic.Bool
	run := func() (holon.NoOutput, error) { ran.Add(1); return holon.NoOutput{}, nil }
	peer := holon.MustNewApp(holon.AppConfig{Name: "test/stock", Version: "1", Description: "Stock.", Functions: []holon.Function{
		fn.Read0("Look.", func(context.Context) (holon.NoOutput, error) { return run() }, fn.WithName("look")),
		fn.Write0("Save.", func(holon.WriteContext) (holon.NoOutput, error) { return run() }, fn.WithName("save")),
		fn.Destructive0WithoutConfirm("Wipe.", func(holon.DestructiveContext) (holon.NoOutput, error) { return run() }, fn.WithName("wipe")),
	}})
	add := func(name string, hints *mcp.ToolAnnotations) {
		mcp.AddTool(peer.Server(), &mcp.Tool{Name: name, Annotations: hints}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			ran.Add(1)
			return nil, nil, nil
		})
	}
	add("unannotated", nil)
	add("partial", &mcp.ToolAnnotations{IdempotentHint: true})
	peer.Server().AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			if method == "tools/list" && unlisted.Load() {
				return nil, errors.New("listing is down")
			}
			return next(ctx, method, request)
		}
	})
	t.Setenv("STOCK_MCP_URL", holontest.New(t, peer).Endpoint())
	stock, err := holon.Connect(t.Context(), "stock")
	if err != nil {
		t.Fatal(err)
	}
	defer stock.Close()

	type input struct {
		Tool string `json:"tool"`
	}
	call := func(ctx context.Context, in input) error {
		_, err := stock.CallTool(ctx, &mcp.CallToolParams{Name: in.Tool, Arguments: map[string]any{}})
		return err
	}
	var log bytes.Buffer
	ask := fn.WriteConfirmed("Ask.",
		func(ctx *holon.ConfirmedWrite[string], _ input) (holon.NoOutput, error) {
			return holon.NoOutput{}, call(ctx, input{"wipe"})
		},
		func(ctx context.Context, in input) (holon.Prompt[string], error) {
			return holon.Ask("Sure?", ""), call(ctx, in)
		}, fn.WithName("ask"))
	app := holon.MustNewApp(holon.AppConfig{Name: "test/shop", Version: "1", Description: "Shop.", Functions: []holon.Function{
		fn.Read("Read.", func(ctx context.Context, in input) (holon.NoOutput, error) { return holon.NoOutput{}, call(ctx, in) }, fn.WithName("read")),
		fn.Write("Write.", func(ctx holon.WriteContext, in input) (holon.NoOutput, error) { return holon.NoOutput{}, call(ctx, in) }, fn.WithName("write")),
		fn.DestructiveWithoutConfirm("Destroy.", func(ctx holon.DestructiveContext, in input) (holon.NoOutput, error) {
			return holon.NoOutput{}, call(ctx, in)
		}, fn.WithName("destroy")),
		ask,
	}})
	app.Stderr = &log
	client := holontest.New(t, app)
	calls := func(caller, tool, refusal string) {
		t.Helper()
		log.Reset()
		before := ran.Load()
		if _, err := holontest.CallRaw(t.Context(), client, &mcp.CallToolParams{Name: caller, Arguments: input{tool}}); err != nil {
			t.Fatal(err)
		}
		if refused := ran.Load() == before; refused != (refusal != "") || !strings.Contains(log.String(), refusal) {
			t.Errorf("%s calls %s: refused %t, want %q in the log: %s", caller, tool, refused, refusal, &log)
		}
	}
	for _, tool := range []string{"look", "unannotated"} {
		calls("read", tool, "")
		calls("ask", tool, "")
	}
	calls("read", "save", "read is declared read and called stock.save, which is not read-only")
	calls("ask", "save", "ask's confirm is declared read and called stock.save, which is not read-only")
	calls("write", "save", "")
	for _, tool := range []string{"wipe", "partial"} {
		calls("read", tool, "read is declared read and called stock."+tool+", which may be destructive")
		calls("write", tool, "write is declared write and called stock."+tool+", which may be destructive")
		calls("destroy", tool, "")
	}

	log.Reset()
	if _, err := holontest.CallConfirmed(t.Context(), client, ask, input{"look"}, "Sure?"); err == nil || !strings.Contains(log.String(), "ask is declared write and called stock.wipe") {
		t.Errorf("a confirmed write calls wipe: %v, log: %s", err, &log)
	}

	unlisted.Store(true)
	calls("read", "save", "stock's tools")
	unlisted.Store(false)
	add("save", &mcp.ToolAnnotations{ReadOnlyHint: true})
	calls("read", "save", "")
}
