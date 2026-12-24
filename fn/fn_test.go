package fn_test

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/fn"
)

type sampleIn struct {
	Value string `json:"value"`
}

type sampleOut struct {
	Value string `json:"value"`
}

func ClearCache(_ context.Context) (sampleOut, error)              { return sampleOut{}, nil }
func FuncMetrics(_ context.Context) (sampleOut, error)             { return sampleOut{}, nil }
func HTTPStatus(_ context.Context) (sampleOut, error)              { return sampleOut{}, nil }
func ID(_ context.Context) (sampleOut, error)                      { return sampleOut{}, nil }
func fetchGeneric[T any](_ context.Context, _ sampleIn) (T, error) { var z T; return z, nil }

type genericRepo[T any] struct{}

func (*genericRepo[T]) DeleteItem(_ holon.WriteContext, _ sampleIn) (sampleOut, error) {
	return sampleOut{}, nil
}

func noopRead[In any](opts ...fn.ReadOption) holon.Function {
	return fn.Read("T.", func(_ context.Context, _ In) (sampleOut, error) { return sampleOut{}, nil },
		append([]fn.ReadOption{fn.WithName("f")}, opts...)...)
}

func TestSymbolNameDerivation(t *testing.T) {
	repo := &genericRepo[string]{}
	for _, tc := range []struct {
		got, want string
	}{
		{fn.Read0("Clear cache.", ClearCache).Name(), "clearCache"},
		{fn.Read0("Metrics.", FuncMetrics).Name(), "funcMetrics"},
		{fn.Read0("Status.", HTTPStatus).Name(), "httpStatus"},
		{fn.Read0("ID.", ID).Name(), "id"},
		{fn.Read("Fetch.", fetchGeneric[sampleOut]).Name(), "fetchGeneric"},
		{fn.Write("Delete.", repo.DeleteItem).Name(), "deleteItem"},
		{fn.Read0("Anon.", func(_ context.Context) (sampleOut, error) { return sampleOut{}, nil }).Name(), ""},
		{fn.Read0("Explicit.", ClearCache, fn.WithName("customName")).Name(), "customName"},
	} {
		if tc.got != tc.want {
			t.Errorf("derived name = %q, want %q", tc.got, tc.want)
		}
	}
}

func TestEffectScopedOptionInterfaces(t *testing.T) {
	if _, ok := any(fn.WithIdempotent()).(fn.ReadOption); ok {
		t.Fatal("WithIdempotent must not implement ReadOption")
	}
	if _, ok := any(fn.WithIdempotent()).(fn.WriteOption); !ok {
		t.Fatal("WithIdempotent must implement WriteOption")
	}
	if _, ok := any(fn.WithIdempotent()).(fn.DestructiveOption); !ok {
		t.Fatal("WithIdempotent must implement DestructiveOption")
	}
}

func TestSchemaAndOptionRejectionAtStartup(t *testing.T) {
	type (
		misspelledMin struct {
			N int `json:"n" minimum:"1"`
		}
		misspelledMaxLen struct {
			S string `json:"s" maxlength:"10"`
		}
		misspelledRegex struct {
			S string `json:"s" regex:"^[a-z]+$"`
		}
		badMinMax struct {
			N int `json:"n" min:"10" max:"5"`
		}
		badMinMaxLen struct {
			S string `json:"s" minLength:"10" maxLength:"2"`
		}
		badMinMaxItems struct {
			Items []string `json:"items" minItems:"5" maxItems:"2"`
		}
		belowUintMin struct {
			N uint `json:"n" min:"-1"`
		}
		aboveUint8Max struct {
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
		untypedAny struct {
			X any `json:"x"`
		}
		untypedMap struct {
			M map[string]any `json:"m"`
		}
		untypedSlice struct {
			L []any `json:"l"`
		}
		nestedBad struct {
			Items []badPattern `json:"items"`
		}
		mapNestedBad struct {
			ByKey map[string]badFormat `json:"byKey"`
		}
		emptyNamed struct{ unexported string }
	)

	for _, tc := range []struct {
		name string
		f    holon.Function
		want string
	}{
		{"misspelled minimum", noopRead[misspelledMin](), `unknown constraint tag "minimum"`},
		{"misspelled maxlength", noopRead[misspelledMaxLen](), `unknown constraint tag "maxlength"`},
		{"misspelled regex", noopRead[misspelledRegex](), `unknown constraint tag "regex"`},
		{"min > max", noopRead[badMinMax](), "contradictory bounds"},
		{"minLength > maxLength", noopRead[badMinMaxLen](), "contradictory bounds"},
		{"minItems > maxItems", noopRead[badMinMaxItems](), "contradictory bounds"},
		{"min below uint min", noopRead[belowUintMin](), "below type minimum"},
		{"max above uint8 max", noopRead[aboveUint8Max](), "exceeds type maximum"},
		{"invalid pattern", noopRead[badPattern](), "invalid `pattern`"},
		{"unsupported format", noopRead[badFormat](), "unsupported `format`"},
		{"min on string", noopRead[minOnString](), "applies only to numbers"},
		{"untyped any", noopRead[untypedAny](), "untyped interface"},
		{"untyped map", noopRead[untypedMap](), "untyped interface"},
		{"untyped slice", noopRead[untypedSlice](), "untyped interface"},
		{"nested slice struct tag", noopRead[nestedBad](), "invalid `pattern`"},
		{"nested map struct tag", noopRead[mapNestedBad](), "unsupported `format`"},
		{"empty named struct input", noopRead[emptyNamed](), "no exported JSON fields"},
		{"non-struct int output", fn.Read0("T.", func(_ context.Context) (int, error) { return 1, nil }, fn.WithName("f")), "concrete struct"},
		{"WithContent type mismatch", noopRead[sampleIn](fn.WithContent(func(_ string) string { return "" })), "WithContent expects"},
		{"WithContent nil formatter", noopRead[sampleIn](fn.WithContent[sampleOut](nil)), "non-nil formatter"},
		{"WithMeta reserved sh.holon/fn", noopRead[sampleIn](fn.WithMeta(map[string]any{"sh.holon/fn": "forged"})), "reserved key"},
		{"invalid page visibility", noopRead[sampleIn](fn.WithPageVisibility("invalid")), "invalid page visibility"},
		{"nil handler", fn.Read[sampleIn, sampleOut]("T.", nil, fn.WithName("f")), "non-nil handler"},
		{"nil confirm", fn.Destructive[sampleIn, string, sampleOut]("T.", func(_ *holon.Confirmed[string], _ sampleIn) (sampleOut, error) { return sampleOut{}, nil }, nil, fn.WithName("f")), "non-nil handler and confirm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := holon.NewApp(holon.AppConfig{
				Name:        "com.example/bad",
				Version:     "0.1.0",
				Description: "Invalid schema test",
				Page:        fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<html/>")}},
				Functions:   []holon.Function{tc.f},
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want substring %q", err, tc.want)
			}
		})
	}
}
