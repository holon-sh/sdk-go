package holon_test

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	holon "github.com/holon-sh/sdk-go"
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

func reading[In any](opts ...holon.FnOption) func(holon.Fn) {
	return func(fn holon.Fn) {
		fn.Read("T.", func(context.Context, In) (sample, error) { return sample{}, nil }, append([]holon.FnOption{holon.WithName("f")}, opts...)...)
	}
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
		ownNumber struct {
			N json.Number `json:"n"`
		}
		ownReader struct {
			V struct{ json.Unmarshaler } `json:"v"`
		}
		ownWriterV2 struct {
			V struct{ json.Number } `json:"v"`
		}
		quoted struct {
			N int64 `json:"n,string"`
		}
		rawLength struct {
			V json.RawMessage `json:"v" minLength:"2"`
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
		unexported struct{ value string }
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
		{reading[ownNumber](), "writes its own JSON"},
		{reading[ownReader](), "reads or writes its own JSON"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, sample) (ownWriterV2, error) { return ownWriterV2{}, nil }, holon.WithName("f"))
		}, "output.v: struct { json.Number } reads or writes its own JSON"},
		{reading[quoted](), "`string` JSON option"},
		{reading[rawLength](), "applies only to strings"},
		{reading[inSlice](), "items[].s invalid `pattern`"},
		{reading[inMap](), "byKey[*].s unsupported `format`"},
		{reading[embedded](), "invalid `pattern`"},
		{reading[unexported](), "no exported JSON fields"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, sample) (int, error) { return 1, nil }, holon.WithName("f"))
		}, "concrete struct"},
		{func(fn holon.Fn) { fn.Read(" ", ID) }, "non-empty description"},
		{func(fn holon.Fn) { fn.Read("T.", ID); fn.Read("T.", ID) }, "duplicate"},
		{func(fn holon.Fn) {
			fn.Read("T.", func(context.Context, sample) (sample, error) { return sample{}, nil })
		}, "requires holon.WithName"},
		{func(fn holon.Fn) { fn.Read[sample, sample]("T.", nil, holon.WithName("f")) }, "nil function"},
		{func(fn holon.Fn) {
			fn.WriteConfirmed("T.", func(*holon.Confirmed[string], sample) (sample, error) { return sample{}, nil }, nil, holon.WithName("f"))
		}, "given a nil function"},
		{reading[sample](holon.WithName("then")), "reserved"},
		{reading[sample](holon.WithName("get sample")), "invalid function name"},
		{reading[sample](holon.WithContent(func(string) string { return "" })), "WithContent expects"},
		{reading[sample](holon.WithMeta(map[string]any{"sh.holon/fn": "forged"})), `reserved key "sh.holon/fn"`},
		{func(holon.Fn) { reading[sample](holon.WithPage())(orders("").Fn) }, "AppConfig.Page and PageDir are unset"},
		{reading[sample](holon.WithPage("user")), "invalid page visibility"},
		{reading[sample](holon.WithPage(), holon.WithMeta(map[string]any{"ui": ""})), `reserved key "ui"`},
	} {
		t.Run(tc.want, func(t *testing.T) {
			defer func() {
				if err, _ := recover().(error); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("error = %v, want %q", err, tc.want)
				}
			}()
			tc.declare(orders("web").Fn)
		})
	}
}
