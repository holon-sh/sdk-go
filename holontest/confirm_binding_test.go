package holontest_test

import (
	"context"
	"encoding/json"
	"testing"

	holon "github.com/holon-sh/sdk-go"
	"github.com/holon-sh/sdk-go/fn"
	"github.com/holon-sh/sdk-go/holontest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestConfirmationBindsWhatTheHandlerDoesNotCheck(t *testing.T) {
	type input struct {
		N int64 `json:"n"`
	}
	question := "Purge it?"
	newApp := func() *holon.App {
		return holon.MustNewApp(holon.AppConfig{
			Name: "com.example/purge", Version: "0.1.0", Description: "Purge things",
			Functions: []holon.Function{fn.Destructive("Purge.",
				func(*holon.Confirmed[string], input) (holon.NoOutput, error) { return holon.NoOutput{}, nil },
				func(context.Context, input) (holon.Prompt[string], error) { return holon.Ask(question, ""), nil },
				fn.WithName("purge"))},
		})
	}
	app, ctx := newApp(), t.Context()
	who := holon.Principal{Issuer: "https://issuer.test", Subject: "ada", ClientID: "cli"}
	otherSubject, otherClient := who, who
	otherSubject.Subject, otherClient.ClientID = "eve", "other"
	ada := holontest.New(t, app, holontest.WithPrincipal(who))
	call := func(c *holontest.Client, n, state string) *mcp.CallToolResult {
		t.Helper()
		params := &mcp.CallToolParams{Name: "purge", Arguments: json.RawMessage(`{"n":` + n + `}`), RequestState: state}
		if state != "" {
			params.InputResponses = mcp.InputResponseMap{"confirm": &mcp.ElicitResult{Action: "accept"}}
		}
		res, err := holontest.CallRaw(ctx, c, params)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	state := call(ada, "9007199254740993", "").RequestState
	for _, tc := range []struct {
		name   string
		client *holontest.Client
		n      string
	}{
		{"another subject", ada.WithPrincipal(otherSubject), "9007199254740993"},
		{"another client", ada.WithPrincipal(otherClient), "9007199254740993"},
		{"another argument", ada, "1"},
		{"a neighboring large integer", ada, "9007199254740992"},
		{"another instance", holontest.New(t, newApp(), holontest.WithPrincipal(who)), "9007199254740993"},
	} {
		if !call(tc.client, tc.n, state).NeedsInput() {
			t.Errorf("%s: ran on ada's confirmation", tc.name)
		}
	}
	question = "Purge it and its backups?"
	if !call(ada, "9007199254740993", state).NeedsInput() {
		t.Error("a changed question: ran on the old confirmation")
	}
	question = "Purge it?"
	if res := call(ada, "9007199254740993", state); res.NeedsInput() || res.IsError {
		t.Errorf("ada's own confirmation: %+v", res)
	}
}
