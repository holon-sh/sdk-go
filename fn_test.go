package holon_test

import (
	"context"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/ext/files"
	"github.com/holon-sh/sdk-go/holontest"
)

type sample struct {
	Value string `json:"value"`
}

func HTTPStatus(context.Context, holon.NoInput) (sample, error) { return sample{}, nil }
func ID(context.Context, holon.NoInput) (sample, error)         { return sample{}, nil }

func fetchGeneric[T any](context.Context, holon.NoInput) (T, error) { return *new(T), nil }

type store[T any] struct{}

func (*store[T]) DeleteItem(context.Context, holon.NoInput) (sample, error) { return sample{}, nil }

func orders(pageDir string) *holon.App {
	return holon.MustNewApp(holon.AppConfig{Name: "com.example/orders", Version: "0.1.0", Description: "Orders", PageDir: pageDir})
}

func TestInferredNames(t *testing.T) {
	app := orders("")
	for want, function := range map[string]func(context.Context, holon.NoInput) (sample, error){
		"httpStatus":   HTTPStatus,
		"id":           ID,
		"fetchGeneric": fetchGeneric[sample],
		"deleteItem":   (&store[string]{}).DeleteItem,
	} {
		if got := app.Fn.Read("T.", function).Name(); got != want {
			t.Errorf("name = %q, want %q", got, want)
		}
	}
}

func TestReadIsNotIdempotent(t *testing.T) {
	if _, ok := any(holon.WithIdempotent()).(holon.FnOption); ok {
		t.Error("WithIdempotent can be passed to Read")
	}
}

func TestIntegerBoundPrecision(t *testing.T) {
	reading[struct {
		N int64 `json:"n" min:"-9007199254740992" max:"9007199254740992"`
	}]()(orders("web").Fn)
	reading[struct {
		F float64 `json:"f" min:"-1e20" max:"1e20"`
	}]()(orders("web").Fn)
	for name, declare := range map[string]func(holon.Fn){
		"2^53+1": reading[struct {
			N int64 `json:"n" max:"9007199254740993"`
		}](),
		"-(2^53+1)": reading[struct {
			N int64 `json:"n" min:"-9007199254740993"`
		}](),
		"2^53+2": reading[struct {
			N int64 `json:"n" max:"9007199254740994"`
		}](),
	} {
		t.Run(name, func(t *testing.T) { rejects(t, declare, "exceeds exact integer range") })
	}
}

func reading[In any](opts ...holon.ReadOption) func(holon.Fn) {
	return func(fn holon.Fn) {
		fn.Read("T.", func(context.Context, In) (sample, error) { return sample{}, nil }, append([]holon.ReadOption{holon.WithName("f")}, opts...)...)
	}
}

func sourcing[In, Out any](opts ...holon.ReadOption) func(holon.Fn) {
	now := func(context.Context, In) (holon.Cursor, error) { return "", nil }
	return func(fn holon.Fn) {
		fn.Read("T.", func(context.Context, In) (Out, error) { return *new(Out), nil }, append(opts, holon.WithName("f"), holon.WithNow(now))...)
	}
}

func TestMarks(t *testing.T) {
	type orders struct {
		Orders []*row `json:"orders"`
		Total  int    `json:"total"`
	}
	app := newReports()
	sourcing[after, orders]()(app.Fn)
	listed, err := connect(t, holontest.New(t, app.App)).ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, tool := range listed.Tools {
		got[tool.Name] = tool.Meta["sh.holon/fn"]
	}
	want := map[string]any{
		"export": map[string]any{"effect": "destructive", "output": "object", "confirm": false, "task": true},
		"wipe":   map[string]any{"effect": "destructive", "output": "object", "confirm": true, "task": true},
		"audit":  map[string]any{"effect": "read", "output": "object", "confirm": false, "task": true},
		"hello":  map[string]any{"effect": "read", "output": "object", "confirm": false},
		"f":      map[string]any{"effect": "read", "output": "object", "confirm": false, "now": true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("marks = %v, want %v", got, want)
	}
}

func rejects(t *testing.T, declare func(holon.Fn), want string) {
	t.Helper()
	defer func() {
		if err, _ := recover().(error); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %q", err, want)
		}
	}()
	declare(orders("web").Fn)
}

func TestInvalidFunctions(t *testing.T) {
	type (
		badPattern struct {
			S string `json:"s" pattern:"["`
		}
		badFormat struct {
			S string `json:"s" format:"emial"`
		}
		unexported struct{ _ string }
		sized      struct {
			Photo files.File `json:"photo" maxSize:"5"`
		}
	)
	for _, tc := range []struct {
		declare func(holon.Fn)
		want    string
	}{
		{reading[struct {
			N int `json:"n" min:"10" max:"5"`
		}](), "contradictory bounds"},
		{reading[struct {
			S string `json:"s" minLength:"10" maxLength:"2"`
		}](), "contradictory bounds"},
		{reading[struct {
			N uint `json:"n" min:"-1"`
		}](), "below type minimum"},
		{reading[struct {
			N uint8 `json:"n" max:"300"`
		}](), "exceeds type maximum"},
		{reading[struct {
			S string `json:"s" min:"1"`
		}](), "applies only to numbers"},
		{reading[struct{ X any }](), "untyped interface"},
		{reading[struct{ N *big.Int }](), "writes its own JSON"},
		{reading[struct {
			N int64 `json:"n,string"`
		}](), `json ",string" tag`},
		{reading[struct{ M map[int]string }](), "unsupported map key type"},
		{reading[struct{ M map[time.Time]string }](), "use string keys"},
		{reading[struct {
			Items []*badPattern `json:"items"`
		}](), "items[].s invalid `pattern`"},
		{reading[struct {
			ByKey map[string]badFormat `json:"byKey"`
		}](), "byKey[*].s unsupported `format`"},
		{reading[struct {
			badPattern
			Value int `json:"value"`
		}](), "invalid `pattern`"},
		{reading[unexported](), "no exported JSON fields"},
		{reading[struct {
			Report files.File `json:"report"`
		}](), "report is a file with no largest size"},
		{reading[struct {
			Photos []sized `json:"photos"`
		}](), "photos holds files and has no largest length"},
		{reading[struct {
			ByName map[string]sized `json:"byName"`
		}](), "byName is a map of files"},
		{reading[struct {
			Photos []files.File `json:"photos" maxSize:"9007199254740991" maxItems:"2"`
		}](), "more than 9007199254740992 bytes of files"},
		{reading[struct {
			Name string `json:"name" maxSize:"5"`
		}](), "only to a file or a slice of files"},
		{reading[struct {
			Report files.File `json:"report" accept:"image/*,*/*"`
		}](), "invalid `accept`"},
		{reading[struct {
			Report files.File `json:"report" maxSize:"5MB"`
		}](), "invalid `maxSize`"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, holon.NoInput) (struct{ Report files.File }, error) { panic("") }, holon.WithName("f"))
		}, "whole result"},
		{reading[map[string]string](), "concrete struct"},
		{reading[time.Time](), "concrete struct"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, holon.NoInput) (*unexported, error) { return nil, nil }, holon.WithName("f"))
		}, "no exported JSON fields"},
		{func(fn holon.Fn) { fn.Read(" ", ID) }, "non-empty description"},
		{func(fn holon.Fn) { fn.Read("T.", ID); fn.Read("T.", ID) }, "duplicate"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, sample) (sample, error) { return sample{}, nil })
		}, "requires holon.WithName"},
		{func(fn holon.Fn) { fn.Read[sample, sample]("T.", nil, holon.WithName("f")) }, "nil function"},
		{func(fn holon.Fn) {
			fn.WriteConfirmed("T.", func(holon.WriteContext, sample) (sample, error) { return sample{}, nil }, nil, holon.WithName("f"))
		}, "given a nil function"},
		{reading[sample](holon.WithName("then")), "reserved"},
		{reading[sample](holon.WithName("get sample")), "invalid function name"},
		{reading[sample](holon.WithContent(func(string) string { return "" })), "WithContent expects"},
		{reading[sample](holon.WithMeta(map[string]any{"sh.holon/fn": "forged"})), `reserved key "sh.holon/fn"`},
		{func(holon.Fn) { reading[sample](holon.WithPage())(orders("").Fn) }, "AppConfig.Page and PageDir are unset"},
		{reading[sample](holon.WithPage("user")), "invalid page visibility"},
		{reading[after](holon.WithNow[after](nil)), "nil function"},
		{reading[after](holon.WithNow(func(context.Context, sample) (holon.Cursor, error) { return "", nil })), "WithNow expects"},
		{func(fn holon.Fn) {
			fn.Write("T.", func(holon.WriteContext, sample) (sample, error) { return sample{}, nil }, holon.WithName("f"), holon.WithTask[sample](nil, nil))
		}, "returns the id of the task"},
		{reading[string](holon.WithTask[sample](nil, nil), holon.WithNow[string](nil)), "rows at once and not the id of a task"},
		{sourcing[sample, []row](), "Since holon.Cursor"},
		{sourcing[holon.NoInput, []row](), "Since holon.Cursor"},
		{sourcing[struct {
			Since string `json:"since,omitempty"`
		}, []row](), "Since holon.Cursor"},
		{sourcing[struct {
			Since holon.Cursor `json:"since"`
		}, []row](), "Since holon.Cursor"},
		{sourcing[after, string](), "this one holds 0"},
		{sourcing[after, struct {
			Rows []row    `json:"rows"`
			Tags []string `json:"tags"`
		}](), "this one holds 2"},
		{sourcing[after, struct{ Rows *[]row }](), "this one holds 0"},
		{sourcing[after, []sample](), "rows that each have an id"},
		{sourcing[after, []struct {
			ID string `json:"id,omitempty"`
		}](), "rows that each have an id"},
		{sourcing[after, []struct {
			ID float64 `json:"id"`
		}](), "rows that each have an id"},
		{reading[sample](holon.WithPage(), holon.WithMeta(map[string]any{"ui": ""})), `reserved key "ui"`},
	} {
		t.Run(tc.want, func(t *testing.T) { rejects(t, tc.declare, tc.want) })
	}
}

func TestInvalidEnumTags(t *testing.T) {
	for _, tc := range []struct {
		name    string
		declare func(holon.Fn)
		want    string
	}{
		{"empty", reading[struct {
			S string `json:"s" enum:""`
		}](), "empty `enum`"},
		{"empty item", reading[struct {
			S string `json:"s" enum:"a,,b"`
		}](), "empty value in `enum`"},
		{"duplicate int", reading[struct {
			N int `json:"n" enum:"1,01"`
		}](), "duplicate `enum` value"},
		{"uint8 overflow", reading[struct {
			N uint8 `json:"n" enum:"0,256"`
		}](), "invalid `enum` value"},
		{"int8 underflow", reading[struct {
			N int8 `json:"n" enum:"-129,0"`
		}](), "invalid `enum` value"},
		{"float field", reading[struct {
			F float64 `json:"f" enum:"1,2"`
		}](), "applies only to strings and integers"},
		{"bytes field", reading[struct {
			B []byte `json:"b" enum:"a,b"`
		}](), "applies only to strings and integers"},
	} {
		t.Run(tc.name, func(t *testing.T) { rejects(t, tc.declare, tc.want) })
	}
}

func TestUnsupportedConstraintTags(t *testing.T) {
	type thirdParty struct {
		ID   string `json:"id" db:"id" sql:"not null" yaml:"id" jsonschema:"The default minimum value."`
		Code string `json:"code" pattern:"^\"default\"$" enum:"\"default\""`
	}
	reading[thirdParty]()(orders("web").Fn)
	for _, tc := range []struct {
		declare func(holon.Fn)
		want    string
	}{
		{reading[struct {
			N int `json:"n" exclusiveMinimum:"0"`
		}](), `unknown constraint tag "exclusiveMinimum"`},
		{reading[struct {
			N int `json:"n" Min:"1"`
		}](), `unknown constraint tag "Min"`},
		{reading[struct {
			S string `json:"s" Default:"open"`
		}](), `unknown constraint tag "Default"`},
	} {
		t.Run(tc.want, func(t *testing.T) { rejects(t, tc.declare, tc.want) })
	}
}
