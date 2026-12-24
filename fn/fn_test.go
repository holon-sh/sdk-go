package fn_test

import (
	"context"
	"strings"
	"testing"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/fn"
)

type sample struct {
	Value string `json:"value"`
}

func Refresh(context.Context) (sample, error)    { return sample{}, nil }
func HTTPStatus(context.Context) (sample, error) { return sample{}, nil }
func ID(context.Context) (sample, error)         { return sample{}, nil }

func fetchGeneric[T any](context.Context) (T, error) { return *new(T), nil }

type store[T any] struct{}

func (*store[T]) DeleteItem(context.Context) (sample, error) { return sample{}, nil }

func TestInferredNames(t *testing.T) {
	for want, function := range map[string]holon.Function{
		"refresh":      fn.Read0("T.", Refresh),
		"httpStatus":   fn.Read0("T.", HTTPStatus),
		"id":           fn.Read0("T.", ID),
		"fetchGeneric": fn.Read0("T.", fetchGeneric[sample]),
		"deleteItem":   fn.Read0("T.", (&store[string]{}).DeleteItem),
	} {
		if got := function.Name(); got != want {
			t.Errorf("name = %q, want %q", got, want)
		}
	}
}

func TestReadIsNotIdempotent(t *testing.T) {
	if _, ok := any(fn.WithIdempotent()).(fn.ReadOption); ok {
		t.Error("WithIdempotent can be passed to Read")
	}
}

func read[In any](opts ...fn.ReadOption) holon.Function {
	return fn.Read("T.", func(context.Context, In) (sample, error) { return sample{}, nil }, append(opts, fn.WithName("f"))...)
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
		function holon.Function
		want     string
	}{
		{read[misspelled](), `unknown constraint tag "minimum"`},
		{read[crossed](), "contradictory bounds"},
		{read[crossedLength](), "contradictory bounds"},
		{read[belowType](), "below type minimum"},
		{read[aboveType](), "exceeds type maximum"},
		{read[minOnString](), "applies only to numbers"},
		{read[untyped](), "untyped interface"},
		{read[inSlice](), "items[].s invalid `pattern`"},
		{read[inMap](), "byKey[*].s unsupported `format`"},
		{read[embedded](), "invalid `pattern`"},
		{read[unexported](), "no exported JSON fields"},
		{fn.Read0("T.", func(context.Context) (int, error) { return 1, nil }, fn.WithName("f")), "concrete struct"},
		{fn.Read0(" ", Refresh), "non-empty description"},
		{read[sample](fn.WithContent(func(string) string { return "" })), "WithContent expects"},
		{read[sample](fn.WithMeta(map[string]any{"sh.holon/fn": "forged"})), `reserved key "sh.holon/fn"`},
		{read[sample](fn.WithPage("user")), "invalid page visibility"},
		{read[sample](fn.WithPage()), "AppConfig.Page and PageDir are unset"},
		{fn.Read[sample, sample]("T.", nil, fn.WithName("f")), "non-nil handler"},
		{fn.Destructive("T.", func(*holon.Confirmed[string], sample) (sample, error) { return sample{}, nil }, nil, fn.WithName("f")), "non-nil handler and confirm"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			_, err := holon.NewApp(holon.AppConfig{Name: "com.example/bad", Version: "0.1.0", Description: "Bad", Functions: []holon.Function{tc.function}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("NewApp error = %v", err)
			}
		})
	}
}
