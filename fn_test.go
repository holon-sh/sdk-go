package holon_test

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/files"
)

type sample struct {
	Value string `json:"value"`
}

func orders(pageDir string) *holon.App {
	return holon.NewApp(holon.AppConfig{Name: "com.example/orders", Version: "0.1.0", Description: "Orders", PageDir: pageDir})
}

type (
	jobRef struct{ JobID holon.TaskID }
	job    struct {
		JobID holon.TaskID
		State holon.TaskState
	}
)

func start(context.Context, sample) (job, error) { return job{}, nil }

func tasking(declare func(*holon.TaskFn[job])) func(*holon.App) {
	return func(app *holon.App) {
		declare(app.Task(app.Fn.Write("f", "T.", start), app.Fn.Read("get", "T.", func(context.Context, jobRef) (*job, error) { return nil, nil })))
	}
}

func answering[Answer any]() func(*holon.App) {
	return tasking(func(t *holon.TaskFn[job]) {
		t.Update("answer", "T.", func(context.Context, job, Answer) error { return nil })
	})
}

func reading[In any]() func(*holon.App) {
	return func(app *holon.App) {
		app.Fn.Read("f", "T.", func(context.Context, In) (sample, error) { return sample{}, nil })
	}
}

// sourcing declares an event source of rows for an input.
func sourcing[In, Row any]() func(*holon.App) {
	return func(app *holon.App) {
		app.Event("ev", "T.",
			func(context.Context, In, string) ([]Row, error) { return nil, nil },
			func(context.Context, In) (string, error) { return "", nil },
		)
	}
}

func TestValidTags(t *testing.T) {
	app := orders("web")
	reading[struct {
		N    int64   `json:"n" min:"-9007199254740992" max:"9007199254740992"`
		F    float64 `json:"f" min:"-1e20" max:"1e20"`
		ID   string  `json:"id" db:"id" sql:"not null" yaml:"id" jsonschema:"The default minimum value."`
		Code string  `json:"code" pattern:"^\"default\"$" enum:"\"default\""`
	}]()(app)
	if err := app.Err(); err != nil {
		t.Error(err)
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
			app.Task(app.Fn.Read("f", "T.", start), app.Fn.Read("get", "T.", func(context.Context, sample) (*job, error) { return nil, nil }))
		}, "get takes a struct whose one field is a TaskID"},
		{tasking(func(t *holon.TaskFn[job]) { t.Cancel("stop", "T.", nil) }), "nil function"},
		{tasking(func(t *holon.TaskFn[job]) { t.Update[struct{ Yes bool }]("answer", "T.", nil) }), "nil function"},
		{tasking(func(t *holon.TaskFn[job]) {
			stop := func(context.Context, job) error { return nil }
			t.Cancel("stop", "T.", stop).Cancel("stop_too", "T.", stop)
		}), "the task has a Cancel, stop"},
		{answering[struct{ Size string }](), "holds neither a bool nor a pointer"},
		{answering[struct{ Yes, No bool }](), "is not a struct with one field"},
		{answering[struct{ *sample }](), "is not a struct with one field"},
		{answering[struct{ Question *string }](), "needs another name than Question"},
		{func(app *holon.App) {
			type survey struct {
				Question holon.TaskID
				State    holon.TaskState
			}
			app.Task(app.Fn.Write("f", "T.", func(context.Context, sample) (survey, error) { return survey{}, nil }),
				app.Fn.Read("get", "T.", func(context.Context, struct{ Question holon.TaskID }) (*survey, error) { return nil, nil })).
				Update("answer", "T.", func(context.Context, survey, struct{ Yes bool }) error { return nil })
		}, "ID needs another name than Question"},
		{answering[struct{ Sizes *[]string }](), "asks for Sizes, which a form can't"},
		{answering[struct {
			Code *string `pattern:"[A-Z]+"`
		}](), "asks for Code, which a form can't"},
		{func(app *holon.App) { app.Event("bad name", "T.", noopPoll, noopNow) }, "invalid event name"},
		{func(app *holon.App) { app.Event[sample, row]("ev", "T.", nil, noopNow) }, "nil function"},
		{func(app *holon.App) { app.Event[sample, row]("ev", "T.", noopPoll, nil) }, "nil function"},
		{sourcing[sized, row](), "event input cannot contain files"},
		{sourcing[sample, sample](), "rows that each have an id"},
		{sourcing[sample, struct {
			ID string `json:"id,omitempty"`
		}](), "rows that each have an id"},
		{sourcing[sample, struct {
			ID float64 `json:"id"`
		}](), "rows that each have an id"},
		{reading[struct {
			N int64 `json:"n" max:"9007199254740993"`
		}](), "exceeds exact integer range"},
		{reading[struct {
			N int64 `json:"n" min:"-9007199254740993"`
		}](), "exceeds exact integer range"},
		{reading[struct {
			N int64 `json:"n" max:"9007199254740994"`
		}](), "exceeds exact integer range"},
		{reading[struct {
			S string `json:"s" enum:""`
		}](), "empty `enum`"},
		{reading[struct {
			S string `json:"s" enum:"a,,b"`
		}](), "empty value in `enum`"},
		{reading[struct {
			N int `json:"n" enum:"1,01"`
		}](), "duplicate `enum` value"},
		{reading[struct {
			N uint8 `json:"n" enum:"0,256"`
		}](), "invalid `enum` value"},
		{reading[struct {
			N int8 `json:"n" enum:"-129,0"`
		}](), "invalid `enum` value"},
		{reading[struct {
			F float64 `json:"f" enum:"1,2"`
		}](), "applies only to strings and integers"},
		{reading[struct {
			B []byte `json:"b" enum:"a,b"`
		}](), "applies only to strings and integers"},
		{reading[struct {
			N int `json:"n" exclusiveMinimum:"0"`
		}](), `unknown constraint tag "exclusiveMinimum"`},
		{reading[struct {
			N int `json:"n" Min:"1"`
		}](), `unknown constraint tag "Min"`},
	} {
		t.Run(tc.want, func(t *testing.T) {
			app := orders("web")
			tc.declare(app)
			if err := app.Err(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Err() = %v, want %q", err, tc.want)
			}
		})
	}

	// Page() without Page or PageDir records an error.
	noPage := orders("")
	noPage.Fn.Read("f", "T.", health).Page()
	if err := noPage.Err(); err == nil || !strings.Contains(err.Error(), "AppConfig.Page and PageDir are unset") {
		t.Errorf("Page without frontend: Err() = %v", err)
	}
}
