package holon_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type (
	row struct {
		ID int64 `json:"id"`
	}
	placed struct {
		Store string `json:"store"`
	}
	after struct {
		Store string       `json:"store,omitempty"`
		Since holon.Cursor `json:"since,omitempty"`
	}
)

// shop is an app with rows that a write adds and a read lists.
type shop struct {
	*holon.App
	rows  atomic.Pointer[[]row]
	reads atomic.Int32
	fail  atomic.Pointer[error] // what the next read returns
	place holon.Func[placed, holon.NoOutput]
}

func newShop() *shop {
	s := &shop{App: holon.MustNewApp(holon.AppConfig{Name: "com.example/shop", Version: "1", Description: "Takes orders"})}
	s.rows.Store(&[]row{})
	s.Fn.Read("List the orders.", func(context.Context, holon.NoInput) ([]row, error) {
		s.reads.Add(1)
		if fail := s.fail.Swap(nil); fail != nil {
			return nil, *fail
		}
		return *s.rows.Load(), nil
	}, holon.WithName("list"))
	s.Fn.Read("Orders placed in a store, oldest first.", func(_ context.Context, in after) ([]row, error) {
		since, _ := strconv.ParseInt(string(in.Since), 10, 64)
		return slices.DeleteFunc(slices.Clone(*s.rows.Load()), func(r row) bool { return r.ID <= since }), nil
	}, holon.WithName("placed"), holon.WithNow(func(_ context.Context, in after) (holon.Cursor, error) {
		rows := *s.rows.Load()
		switch {
		case in.Store == "secret":
			return "", &holon.ToolError{Message: "You can't see this store."}
		case in.Store == "broken":
			return "", errors.New("the database is away")
		case len(rows) == 0:
			return "", nil
		}
		return holon.Cursor(strconv.FormatInt(rows[len(rows)-1].ID, 10)), nil
	}))
	s.place = s.Fn.Write("Place an order.", func(_ holon.WriteContext, in placed) (holon.NoOutput, error) {
		if in.Store == "closed" {
			return holon.NoOutput{}, errors.New("closed")
		}
		s.add()
		return holon.NoOutput{}, nil
	}, holon.WithName("place"))
	return s
}

func (s *shop) add() {
	s.rows.Store(new(append(slices.Clone(*s.rows.Load()), row{int64(len(*s.rows.Load()) + 1)})))
}

// inMemory has handler answer a session's requests without a network, so that they can be timed in a synctest bubble.
func inMemory(t *testing.T, handler http.Handler) *mcp.ClientSession {
	t.Helper()
	next := httptest.NewTestServer(t, handler).Client().Transport
	return open(t, "shop", holon.WithTransport(func(http.RoundTripper) http.RoundTripper { return next }))
}

type answered struct {
	rows int
	err  error
	at   time.Duration
}

// watchList watches the list until the test ends or stop is called.
func watchList(ctx context.Context, session holon.ToolCaller) <-chan answered {
	answers, start := make(chan answered, 100), time.Now()
	go func() {
		defer close(answers)
		for out, err := range holon.Watch(ctx, session, call[holon.NoInput, struct{ Result []row }]("list"), holon.NoInput{}) {
			answers <- answered{len(out.Result), err, time.Since(start)}
		}
	}()
	return answers
}

func TestWatch(t *testing.T) {
	t.Setenv("SHOP_MCP_URL", "http://shop.test/mcp")
	synctest.Test(t, func(t *testing.T) {
		app := newShop()
		client := holontest.New(t, app.App)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		answers := watchList(ctx, inMemory(t, app.Handler(true)))
		next := func(rows int, within time.Duration) {
			t.Helper()
			asked := time.Now()
			if got := <-answers; got.err != nil || got.rows != rows || time.Since(asked) > within {
				t.Fatalf("answer of %d rows, %v, after %v; want %d within %v", got.rows, got.err, time.Since(asked), rows, within)
			}
		}
		next(0, 0)
		if _, err := holontest.Call(t.Context(), client, app.place, placed{"sf"}); err != nil {
			t.Fatal(err)
		}
		next(1, 0)
		app.reads.Store(0)
		for range 20 {
			if _, err := holontest.Call(t.Context(), client, app.place, placed{"sf"}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(time.Second)
		if reads := app.reads.Load(); reads != 2 && reads != 3 {
			t.Errorf("%d reads for 20 writes in 400 ms", reads)
		}
		last := answered{}
		for len(answers) > 0 {
			last = <-answers
		}
		if last.rows != 21 {
			t.Errorf("last answer has %d rows, want 21", last.rows)
		}

		app.reads.Store(0)
		if _, err := holontest.Call(t.Context(), client, app.place, placed{"closed"}); err == nil {
			t.Error("the write did not fail")
		}
		time.Sleep(time.Second)
		if app.reads.Load() != 1 || len(answers) != 0 {
			t.Errorf("a failed write led to %d reads and %d answers, want 1 and 0", app.reads.Load(), len(answers))
		}
		app.add()
		app.Changed(t.Context())
		next(22, 0)
		app.add()
		next(23, time.Minute)

		app.fail.Store(new(errors.New("the database is away")))
		app.add()
		app.Changed(t.Context())
		next(24, time.Second)

		app.fail.Store(new(error(&holon.ToolError{Message: "You left the team."})))
		app.Changed(t.Context())
		if got := <-answers; got.err == nil || got.err.Error() != "list: You left the team." {
			t.Errorf("refused read: %+v", got)
		}
		if got, more := <-answers; more {
			t.Errorf("answer after a refusal: %+v", got)
		}
	})
}

func TestWatchEnds(t *testing.T) {
	t.Setenv("SHOP_MCP_URL", "http://shop.test/mcp")
	synctest.Test(t, func(t *testing.T) {
		app := newShop()
		session := inMemory(t, app.Handler(true))
		ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
		defer stop()
		answers := watchList(ctx, session)
		<-answers
		if got := <-answers; !errors.Is(got.err, context.DeadlineExceeded) || got.at != 10*time.Second {
			t.Errorf("end of the context: %+v", got)
		}
		for range holon.Watch(t.Context(), session, call[holon.NoInput, struct{ Result []row }]("list"), holon.NoInput{}) {
			break
		}
		synctest.Wait()
		closed := inMemory(t, app.Handler(true))
		answers = watchList(t.Context(), closed)
		<-answers
		closed.Close()
		app.add()
		app.Changed(t.Context())
		if got := <-answers; !errors.Is(got.err, mcp.ErrConnectionClosed) {
			t.Errorf("watch over a closed session: %+v", got)
		}
		app.reads.Store(0)
		app.Changed(t.Context())
		time.Sleep(2 * time.Minute)
		if reads := app.reads.Load(); reads != 0 {
			t.Errorf("%d reads after the loop broke", reads)
		}
	})
}

func TestWatchOutlastsTheApp(t *testing.T) {
	app := newShop()
	handler := app.Handler(true)
	var down, deaf, cut atomic.Bool
	served := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listen := r.Header.Get("Mcp-Method") == "subscriptions/listen"
		if down.Load() {
			http.Error(w, "restarting", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Mcp-Method") == "tools/call" && cut.CompareAndSwap(true, false) {
			panic(http.ErrAbortHandler)
		}
		if listen && deaf.Load() {
			http.Error(w, "unknown method", http.StatusNotFound)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer served.Close()
	t.Setenv("SHOP_MCP_URL", served.URL+"/mcp")
	session := open(t, "shop")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	answers := watchList(ctx, session)
	receive(t, answers)
	down.Store(true)
	served.CloseClientConnections()
	app.add()
	time.Sleep(100 * time.Millisecond)
	down.Store(false)
	if got := receive(t, answers); got.err != nil || got.rows != 1 {
		t.Errorf("after the app was away: %+v", got)
	}
	cut.Store(true)
	app.add()
	app.Changed(t.Context())
	if got := receive(t, answers); got.err != nil || got.rows != 2 {
		t.Errorf("after a connection was cut: %+v", got)
	}
	deaf.Store(true)
	if got := receive(t, watchList(ctx, session)); got.err != nil || got.rows != 2 {
		t.Errorf("app without notices: %+v", got)
	}
}

func TestChangesResource(t *testing.T) {
	session := connect(t, holontest.New(t, newShop().App))
	found, err := session.Discover(t.Context(), nil)
	if err != nil || found.Capabilities.Resources == nil || !found.Capabilities.Resources.Subscribe {
		t.Errorf("capabilities: %+v, %v", found, err)
	}
	if listed, err := session.ListResources(t.Context(), nil); err != nil || len(listed.Resources) != 0 {
		t.Errorf("resources: %+v, %v", listed, err)
	}
	if _, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "holon://changes"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("holon://changes was read: %v", err)
	}
}

func TestWatchNilResult(t *testing.T) {
	t.Setenv("SHOP_MCP_URL", "http://shop.test/mcp")
	app := newShop()
	session := inMemory(t, app.Handler(true))
	calls := 0
	var got []int
	for out, err := range holon.Watch(t.Context(), session, func(ctx context.Context, c holon.ToolCaller, _ holon.NoInput) (int, error) {
		calls++
		if calls == 1 {
			if _, err := c.CallTool(ctx, &mcp.CallToolParams{Name: "list"}); err != nil {
				return 0, err
			}
		}
		return calls, nil
	}, holon.NoInput{}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, out)
		if out == 1 {
			app.Changed(t.Context())
			continue
		}
		break
	}
	if !slices.Equal(got, []int{1, 2}) {
		t.Errorf("nil-result watch yielded %v, want [1 2]", got)
	}
}
