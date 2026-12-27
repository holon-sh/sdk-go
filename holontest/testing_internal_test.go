package holontest

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/holon-sh/protocol/runtimecontract"
	holon "github.com/holon-sh/sdk-go"
)

func TestTransportExchangesSubjectHeader(t *testing.T) {
	var gotToken, gotSubject, gotActor, gotCaller string
	backend := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("Txn-Token")
		gotSubject = r.Header.Get(runtimecontract.SubjectHeader)
		gotActor = r.Header.Get(runtimecontract.ActorHeader)
		gotCaller = r.Header.Get(runtimecontract.CallerHeader)
		w.WriteHeader(http.StatusOK)
	}))

	client := &Client{t: t, app: backend.Client().Transport, caller: holon.Caller{Session: "production", App: "shop"}}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://app.test/mcp", nil)
	req.Header.Set(runtimecontract.SubjectHeader, "ada")
	req.Header.Set(runtimecontract.ActorHeader, "shop")
	resp, err := (*transport)(client).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if gotSubject != "" || gotActor != "" || gotCaller != "production/shop" {
		t.Fatalf("headers: subject=%q actor=%q caller=%q", gotSubject, gotActor, gotCaller)
	}
	parts := strings.Split(gotToken, ".")
	if len(parts) != 3 {
		t.Fatalf("Txn-Token = %q, want 3 JWT parts", gotToken)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		SubID struct {
			Issuer  string `json:"iss"`
			Subject string `json:"sub"`
		} `json:"sub_id"`
		Act struct {
			Sub string `json:"sub"`
		} `json:"act"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	if claims.SubID.Issuer != "https://issuer.test" || claims.SubID.Subject != "ada" || claims.Act.Sub != "shop" {
		t.Errorf("claims = %+v", claims)
	}

	// Explicit client principal takes precedence over incoming X-Holon-Subject.
	pinned := client.With(As("grace"))
	req2, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://app.test/mcp", nil)
	req2.Header.Set(runtimecontract.SubjectHeader, "ada")
	resp2, err := (*transport)(pinned).RoundTrip(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	payload2, _ := base64.RawURLEncoding.DecodeString(strings.Split(gotToken, ".")[1])
	if !strings.Contains(string(payload2), `"sub":"grace"`) {
		t.Errorf("pinned principal was overridden: %s", payload2)
	}
}
