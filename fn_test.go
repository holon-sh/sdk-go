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
	type (
		exactMax struct {
			N int64 `json:"n" min:"-9007199254740992" max:"9007199254740992"`
		}
		floatLarge struct {
			F float64 `json:"f" min:"-1e20" max:"1e20"`
		}
		aboveExact struct {
			N int64 `json:"n" max:"9007199254740993"`
		}
		belowExact struct {
			N int64 `json:"n" min:"-9007199254740993"`
		}
		evenAboveExact struct {
			N int64 `json:"n" max:"9007199254740994"`
		}
	)
	reading[exactMax]()(orders("web").Fn)
	reading[floatLarge]()(orders("web").Fn)
	for name, declare := range map[string]func(holon.Fn){
		"2^53+1":    reading[aboveExact](),
		"-(2^53+1)": reading[belowExact](),
		"2^53+2":    reading[evenAboveExact](),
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
		misspelled struct {
			N int `json:"n" minimum:"1"`
		}
		crossed struct {
			N int `json:"n" min:"10" max:"5"`
		}
		crossedLength struct {
			S string `json:"s" minLength:"10" maxLength:"2"`
		}
		belowType struct {
			N uint `json:"n" min:"-1"`
		}
		aboveType struct {
			N uint8 `json:"n" max:"300"`
		}
		badPattern struct {
			S string `json:"s" pattern:"["`
		}
		badFormat struct {
			S string `json:"s" format:"emial"`
		}
		minOnString struct {
			S string `json:"s" min:"1"`
		}
		untyped struct {
			X any `json:"x"`
		}
		ownJSON struct {
			N *big.Int `json:"n"`
		}
		stringTag struct {
			N int64 `json:"n,string"`
		}
		intMapKey struct {
			M map[int]string `json:"m"`
		}
		timeMapKey struct {
			M map[time.Time]string `json:"m"`
		}
		inSlice struct {
			Items []*badPattern `json:"items"`
		}
		inMap struct {
			ByKey map[string]badFormat `json:"byKey"`
		}
		embedded struct {
			badPattern
			Value int `json:"value"`
		}
		unexported struct{ _ string }
		unsized    struct {
			Report files.File `json:"report"`
		}
		sized struct {
			Photo files.File `json:"photo" maxSize:"5"`
		}
		uncounted struct {
			Photos []sized `json:"photos"`
		}
		uncountable struct {
			ByName map[string]sized `json:"byName"`
		}
		oversized struct {
			Photos []files.File `json:"photos" maxSize:"9007199254740991" maxItems:"2"`
		}
		sizedText struct {
			Name string `json:"name" maxSize:"5"`
		}
		badAccept struct {
			Report files.File `json:"report" accept:"image/*,*/*"`
		}
		badMaxSize struct {
			Report files.File `json:"report" maxSize:"5MB"`
		}
		textPlace struct {
			Since string `json:"since,omitempty"`
		}
		required struct {
			Since holon.Cursor `json:"since"`
		}
		twoLists struct {
			Rows []row    `json:"rows"`
			Tags []string `json:"tags"`
		}
		maybeID struct {
			ID string `json:"id,omitempty"`
		}
		realID struct {
			ID float64 `json:"id"`
		}
	)
	for _, tc := range []struct {
		declare func(holon.Fn)
		want    string
	}{
		{reading[misspelled](), `unknown constraint tag "minimum"`},
		{reading[crossed](), "contradictory bounds"},
		{reading[crossedLength](), "contradictory bounds"},
		{reading[belowType](), "below type minimum"},
		{reading[aboveType](), "exceeds type maximum"},
		{reading[minOnString](), "applies only to numbers"},
		{reading[untyped](), "untyped interface"},
		{reading[ownJSON](), "writes its own JSON"},
		{reading[stringTag](), `json ",string" tag`},
		{reading[intMapKey](), "unsupported map key type"},
		{reading[timeMapKey](), "use string keys"},
		{reading[inSlice](), "items[].s invalid `pattern`"},
		{reading[inMap](), "byKey[*].s unsupported `format`"},
		{reading[embedded](), "invalid `pattern`"},
		{reading[unexported](), "no exported JSON fields"},
		{reading[unsized](), "report is a file with no largest size"},
		{reading[uncounted](), "photos holds files and has no largest length"},
		{reading[uncountable](), "byName is a map of files"},
		{reading[oversized](), "more than 9007199254740992 bytes of files"},
		{reading[sizedText](), "only to a file or a slice of files"},
		{reading[badAccept](), "invalid `accept`"},
		{reading[badMaxSize](), "invalid `maxSize`"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, holon.NoInput) (struct{ Report files.File }, error) { panic("") }, holon.WithName("f"))
		}, "whole result"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, int) (sample, error) { return sample{}, nil }, holon.WithName("f"))
		}, "concrete struct"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, time.Time) (sample, error) { return sample{}, nil }, holon.WithName("f"))
		}, "concrete struct"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, holon.NoInput) (unexported, error) { return unexported{}, nil }, holon.WithName("f"))
		}, "no exported JSON fields"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, holon.NoInput) (*unexported, error) { return nil, nil }, holon.WithName("f"))
		}, "no exported JSON fields"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, holon.NoInput) (any, error) { return nil, nil }, holon.WithName("f"))
		}, "untyped interface"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, holon.NoInput) ([]any, error) { return nil, nil }, holon.WithName("f"))
		}, "untyped interface"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, holon.NoInput) (*big.Int, error) { return nil, nil }, holon.WithName("f"))
		}, "writes its own JSON"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, holon.NoInput) (map[int]string, error) { return nil, nil }, holon.WithName("f"))
		}, "unsupported map key type"},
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
		{reading[sample](holon.WithName("tools")), "reserved"},
		{reading[sample](holon.WithName("get sample")), "invalid function name"},
		{reading[sample](holon.WithContent(func(string) string { return "" })), "WithContent expects"},
		{reading[sample](holon.WithMeta(map[string]any{"sh.holon/fn": "forged"})), `reserved key "sh.holon/fn"`},
		{func(holon.Fn) { reading[sample](holon.WithPage())(orders("").Fn) }, "AppConfig.Page and PageDir are unset"},
		{reading[sample](holon.WithPage("user")), "invalid page visibility"},
		{reading[after](holon.WithNow[after](nil)), "nil function"},
		{reading[after](holon.WithNow(func(context.Context, sample) (holon.Cursor, error) { return "", nil })), "WithNow expects"},
		{sourcing[after, []row](holon.WithTask()), "both WithNow and WithTask"},
		{sourcing[sample, []row](), "Since holon.Cursor"},
		{sourcing[holon.NoInput, []row](), "Since holon.Cursor"},
		{sourcing[textPlace, []row](), "Since holon.Cursor"},
		{sourcing[required, []row](), "Since holon.Cursor"},
		{sourcing[after, string](), "this one holds 0"},
		{sourcing[after, sample](), "this one holds 0"},
		{sourcing[after, twoLists](), "this one holds 2"},
		{sourcing[after, struct{ Rows *[]row }](), "this one holds 0"},
		{sourcing[after, []string](), "rows that each have an id"},
		{sourcing[after, []sample](), "rows that each have an id"},
		{sourcing[after, []maybeID](), "rows that each have an id"},
		{sourcing[after, []realID](), "rows that each have an id"},
		{reading[sample](holon.WithPage(), holon.WithMeta(map[string]any{"ui": ""})), `reserved key "ui"`},
	} {
		t.Run(tc.want, func(t *testing.T) { rejects(t, tc.declare, tc.want) })
	}
}

func TestInvalidEnumTags(t *testing.T) {
	type (
		empty struct {
			S string `json:"s" enum:""`
		}
		emptyItem struct {
			S string `json:"s" enum:"a,,b"`
		}
		dupString struct {
			S string `json:"s" enum:"open,closed,open"`
		}
		dupInt struct {
			N int `json:"n" enum:"1,01"`
		}
		badInt struct {
			N int `json:"n" enum:"1,two"`
		}
		overflowUint8 struct {
			N uint8 `json:"n" enum:"0,256"`
		}
		underflowInt8 struct {
			N int8 `json:"n" enum:"-129,0"`
		}
		onFloat struct {
			F float64 `json:"f" enum:"1,2"`
		}
		onBytes struct {
			B []byte `json:"b" enum:"a,b"`
		}
	)
	for _, tc := range []struct {
		name    string
		declare func(holon.Fn)
		want    string
	}{
		{"empty", reading[empty](), "empty `enum`"},
		{"empty item", reading[emptyItem](), "empty value in `enum`"},
		{"duplicate string", reading[dupString](), "duplicate `enum` value"},
		{"duplicate int", reading[dupInt](), "duplicate `enum` value"},
		{"invalid int", reading[badInt](), "invalid `enum` value"},
		{"uint8 overflow", reading[overflowUint8](), "invalid `enum` value"},
		{"int8 underflow", reading[underflowInt8](), "invalid `enum` value"},
		{"float field", reading[onFloat](), "applies only to strings and integers"},
		{"bytes field", reading[onBytes](), "applies only to strings and integers"},
	} {
		t.Run(tc.name, func(t *testing.T) { rejects(t, tc.declare, tc.want) })
	}
}

func TestUnsupportedConstraintTags(t *testing.T) {
	type (
		thirdParty struct {
			ID   string `json:"id" db:"id" sql:"not null" yaml:"id" jsonschema:"The default minimum value."`
			Code string `json:"code" pattern:"^\"default\"$" enum:"\"default\""`
		}
		exclusiveMin struct {
			N int `json:"n" exclusiveMinimum:"0"`
		}
		exclusiveMax struct {
			N int `json:"n" exclusiveMaximum:"10"`
		}
		multipleOf struct {
			N int `json:"n" multipleOf:"2"`
		}
		uniqueItems struct {
			Items []string `json:"items" uniqueItems:"true"`
		}
		minProps struct {
			M map[string]int `json:"m" minProperties:"1"`
		}
		maxProps struct {
			M map[string]int `json:"m" maxProperties:"5"`
		}
		withDefault struct {
			S string `json:"s" default:"open"`
		}
		withConst struct {
			S string `json:"s" const:"v1"`
		}
		wrongCaseMin struct {
			N int `json:"n" Min:"1"`
		}
		wrongCaseDefault struct {
			S string `json:"s" Default:"open"`
		}
	)
	reading[thirdParty]()(orders("web").Fn)
	for _, tc := range []struct {
		declare func(holon.Fn)
		want    string
	}{
		{reading[exclusiveMin](), `unknown constraint tag "exclusiveMinimum"`},
		{reading[exclusiveMax](), `unknown constraint tag "exclusiveMaximum"`},
		{reading[multipleOf](), `unknown constraint tag "multipleOf"`},
		{reading[uniqueItems](), `unknown constraint tag "uniqueItems"`},
		{reading[minProps](), `unknown constraint tag "minProperties"`},
		{reading[maxProps](), `unknown constraint tag "maxProperties"`},
		{reading[withDefault](), `unknown constraint tag "default"`},
		{reading[withConst](), `unknown constraint tag "const"`},
		{reading[wrongCaseMin](), `unknown constraint tag "Min"`},
		{reading[wrongCaseDefault](), `unknown constraint tag "Default"`},
	} {
		t.Run(tc.want, func(t *testing.T) { rejects(t, tc.declare, tc.want) })
	}
}
