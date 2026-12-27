package holon_test

import (
	"context"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/files"
	"github.com/holon-sh/sdk-go/holontest"
)

type sample struct {
	Value string `json:"value"`
}

func orders(pageDir string) *holon.App {
	return holon.NewApp(holon.AppConfig{Name: "com.example/orders", Version: "0.1.0", Description: "Orders", PageDir: pageDir})
}

func reading[In any]() func(*holon.App) {
	return func(app *holon.App) {
		app.Fn.Read("f", "T.", func(context.Context, In) (sample, error) { return sample{}, nil })
	}
}

func TestIntegerBoundPrecision(t *testing.T) {
	for _, declare := range []func(*holon.App){
		reading[struct {
			N int64 `json:"n" min:"-9007199254740992" max:"9007199254740992"`
		}](),
		reading[struct {
			F float64 `json:"f" min:"-1e20" max:"1e20"`
		}](),
	} {
		app := orders("web")
		declare(app)
		if err := app.Err(); err != nil {
			t.Errorf("valid bound failed: %v", err)
		}
	}
	for name, declare := range map[string]func(*holon.App){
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

func TestMarks(t *testing.T) {
	app := newReports()
	app.Event("placed", "Orders placed.",
		func(context.Context, shopIn, string) ([]row, error) { return nil, nil },
		func(context.Context, shopIn) (string, error) { return "", nil },
	)
	listed, err := connect(t, holontest.New(t, app.App)).ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, tool := range listed.Tools {
		got[tool.Name] = tool.Meta["sh.holon/fn"]
	}
	want := map[string]any{
		"export": map[string]any{"effect": "write", "output": "object", "confirm": false, "task": true},
		"wipe":   map[string]any{"effect": "destructive", "output": "object", "confirm": true, "task": true},
		"audit":  map[string]any{"effect": "read", "output": "object", "confirm": false, "task": true},
		"hello":  map[string]any{"effect": "read", "output": "object", "confirm": false},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("marks = %v, want %v", got, want)
	}
}

func rejects(t *testing.T, declare func(*holon.App), want string) {
	t.Helper()
	app := orders("web")
	declare(app)
	if err := app.Err(); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Err() = %v, want %q", err, want)
	}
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
		emptyNamed struct{}
		sized      struct {
			Photo files.File `json:"photo" maxSize:"5"`
		}
	)
	noopPoll := func(context.Context, sample, string) ([]row, error) { return nil, nil }
	noopNow := func(context.Context, sample) (string, error) { return "", nil }
	for _, tc := range []struct {
		declare func(*holon.App)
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
		{reading[emptyNamed](), "no exported JSON fields"},
		{reading[struct{ _ string }](), "no exported JSON fields"},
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
		{func(app *holon.App) {
			app.Fn.Read("f", "T.", func(context.Context, struct{}) (struct{ Report files.File }, error) { panic("") })
		}, "whole result"},
		{reading[map[string]string](), "concrete struct"},
		{reading[time.Time](), "concrete struct"},
		{func(app *holon.App) {
			app.Fn.Read("f", "T.", func(context.Context, struct{}) (*unexported, error) { return nil, nil })
		}, "no exported JSON fields"},
		{func(app *holon.App) { app.Fn.Read("f", " ", health) }, "non-empty description"},
		{func(app *holon.App) { app.Fn.Read("f", "T.", health); app.Fn.Read("f", "T.", health) }, "duplicate"},
		{func(app *holon.App) {
			app.Fn.Read("f", "T.", health)
			app.Event("f", "T.", noopPoll, noopNow)
		}, "duplicate"},
		{func(app *holon.App) { app.Fn.Read[sample, sample]("f", "T.", nil) }, "nil function"},
		{func(app *holon.App) { app.Fn.Write("f", "T.", holon.Void[sample](nil)) }, "nil function"},
		{func(app *holon.App) {
			app.Fn.Write("f", "T.", func(context.Context, sample) (sample, error) { return sample{}, nil }).Confirm(nil)
		}, "Confirm was given a nil function"},
		{func(app *holon.App) {
			app.Fn.Read("then", "T.", func(context.Context, sample) (sample, error) { return sample{}, nil })
		}, "reserved"},
		{func(app *holon.App) {
			app.Fn.Read("get sample", "T.", func(context.Context, sample) (sample, error) { return sample{}, nil })
		}, "invalid function name"},
		{func(app *holon.App) {
			app.Fn.Read("f", "T.", func(context.Context, sample) (sample, error) { return sample{}, nil }).PageVisibility("user")
		}, "invalid page visibility"},
		{func(app *holon.App) {
			app.Task.Read[sample, sample]("f", "T.", func(context.Context, sample) (string, error) { return "", nil }, nil)
		}, "nil status function"},
		{func(app *holon.App) {
			app.Task.Write("f", "T.",
				func(context.Context, sample) (string, error) { return "", nil },
				func(context.Context, string) (*holon.TaskState[sample], error) { return nil, nil },
			).Cancel(nil)
		}, "Cancel was given a nil function"},
		{func(app *holon.App) { app.Event("then", "T.", noopPoll, noopNow) }, "reserved"},
		{func(app *holon.App) { app.Event("bad name", "T.", noopPoll, noopNow) }, "invalid event name"},
		{func(app *holon.App) { app.Event("ev", " ", noopPoll, noopNow) }, "non-empty description"},
		{func(app *holon.App) { app.Event[sample, row]("ev", "T.", nil, noopNow) }, "nil function"},
		{func(app *holon.App) { app.Event[sample, row]("ev", "T.", noopPoll, nil) }, "nil function"},
		{func(app *holon.App) {
			app.Event("ev", "T.",
				func(context.Context, sized, string) ([]row, error) { return nil, nil },
				func(context.Context, sized) (string, error) { return "", nil },
			)
		}, "event input cannot contain files"},
		{func(app *holon.App) {
			app.Event("ev", "T.",
				func(context.Context, sample, string) ([]sample, error) { return nil, nil },
				noopNow,
			)
		}, "rows that each have an id"},
		{func(app *holon.App) {
			app.Event("ev", "T.",
				func(context.Context, sample, string) ([]struct {
					ID string `json:"id,omitempty"`
				}, error) {
					return nil, nil
				},
				noopNow,
			)
		}, "rows that each have an id"},
		{func(app *holon.App) {
			app.Event("ev", "T.",
				func(context.Context, sample, string) ([]struct {
					ID float64 `json:"id"`
				}, error) {
					return nil, nil
				},
				noopNow,
			)
		}, "rows that each have an id"},
	} {
		t.Run(tc.want, func(t *testing.T) { rejects(t, tc.declare, tc.want) })
	}

	// Page() without Page or PageDir records an error.
	noPage := orders("")
	noPage.Fn.Read("f", "T.", health).Page()
	if err := noPage.Err(); err == nil || !strings.Contains(err.Error(), "AppConfig.Page and PageDir are unset") {
		t.Errorf("Page without frontend: Err() = %v", err)
	}
}

func TestInvalidEnumTags(t *testing.T) {
	for _, tc := range []struct {
		name    string
		declare func(*holon.App)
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
	app := orders("web")
	reading[thirdParty]()(app)
	if err := app.Err(); err != nil {
		t.Fatalf("third-party tags rejected: %v", err)
	}
	for _, tc := range []struct {
		declare func(*holon.App)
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
