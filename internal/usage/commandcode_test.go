package usage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type seenRequest struct {
	url    string
	auth   string
	accept string
}

// route is one canned response; unknown paths answer 404.
type route struct {
	status int
	body   string
}

func serve(t *testing.T, routes map[string]route) (*httptest.Server, *[]seenRequest) {
	t.Helper()
	var seen []seenRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, seenRequest{r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("Accept")})
		rt, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if rt.status != 0 {
			w.WriteHeader(rt.status)
		}
		_, _ = w.Write([]byte(rt.body))
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

const whoamiOrg = `{"success":true,"data":{"user":{"id":"user_1"},"org":{"id":"org_1","login":"acme"}}}`

func windowed(fiveHour, weekly string) map[string]route {
	return map[string]route{
		"/alpha/whoami": {body: whoamiOrg},
		"/alpha/billing/credits": {body: `{"credits":{"monthlyCredits":12.5,"planId":"individual-pro-v1"},"windowLimits":{` +
			`"fiveHour":` + fiveHour + `,"weekly":` + weekly + `}}`},
	}
}

func TestFetchMapsWindowedPlan(t *testing.T) {
	srv, seen := serve(t, windowed(
		`{"used":4,"cap":10,"resetAt":1800000000000}`,
		`{"used":3,"cap":100,"resetAt":1800500000}`))
	r, err := Fetch(context.Background(), srv.Client(), "commandcode", srv.URL+"/provider/v1", "user_test")
	if err != nil || r == nil {
		t.Fatalf("Fetch = %v, %v", r, err)
	}
	wantURLs := []string{"/alpha/whoami", "/alpha/billing/credits?orgId=org_1"}
	if len(*seen) != 2 || (*seen)[0].url != wantURLs[0] || (*seen)[1].url != wantURLs[1] {
		t.Fatalf("requests = %+v, want %v", *seen, wantURLs)
	}
	for _, s := range *seen {
		if s.auth != "Bearer user_test" || s.accept != "application/json" {
			t.Fatalf("headers = %+v", s)
		}
	}
	if r.Provider != "commandcode" || r.PlanType != "individual-pro-v1" || len(r.Limits) != 2 {
		t.Fatalf("report = %+v", r)
	}
	five, week := r.Limits[0], r.Limits[1]
	if five.ID != "5h" || !five.HasFraction || five.UsedFraction != 0.4 || !five.ResetsAt.Equal(time.UnixMilli(1800000000000)) {
		t.Fatalf("5h = %+v", five)
	}
	if week.ID != "7d" || !week.HasFraction || week.UsedFraction != 0.03 || !week.ResetsAt.Equal(time.Unix(1800500000, 0)) {
		t.Fatalf("7d = %+v", week)
	}
}

func TestFetchResetAsNumericStringAndSeconds(t *testing.T) {
	srv, _ := serve(t, windowed(`{"used":1,"cap":10,"resetAt":"1790000000"}`, `{"used":1,"cap":10}`))
	r, err := Fetch(context.Background(), srv.Client(), "commandcode", srv.URL, "k")
	if err != nil || r == nil {
		t.Fatalf("Fetch = %v, %v", r, err)
	}
	if !r.Limits[0].ResetsAt.Equal(time.Unix(1790000000, 0)) {
		t.Fatalf("reset = %v", r.Limits[0].ResetsAt)
	}
	if !r.Limits[1].ResetsAt.IsZero() {
		t.Fatalf("missing reset should stay zero, got %v", r.Limits[1].ResetsAt)
	}
}

func TestFetchWindowWithoutCapHasNoFraction(t *testing.T) {
	srv, _ := serve(t, windowed(`{"used":1}`, `{"used":1,"cap":0}`))
	r, err := Fetch(context.Background(), srv.Client(), "commandcode", srv.URL, "k")
	if err != nil || r == nil || len(r.Limits) != 2 {
		t.Fatalf("Fetch = %+v, %v", r, err)
	}
	for _, l := range r.Limits {
		if l.HasFraction || l.UsedFraction != 0 {
			t.Fatalf("limit = %+v, want no fraction", l)
		}
	}
}

func TestFetchSkipsWindowWithoutUsed(t *testing.T) {
	srv, _ := serve(t, windowed(`{"cap":10}`, `{"used":2,"cap":4}`))
	r, err := Fetch(context.Background(), srv.Client(), "commandcode", srv.URL, "k")
	if err != nil || r == nil || len(r.Limits) != 1 || r.Limits[0].ID != "7d" {
		t.Fatalf("Fetch = %+v, %v", r, err)
	}
}

func TestFetchPayAsYouGoHasNoWindowsAndNoOrg(t *testing.T) {
	srv, seen := serve(t, map[string]route{
		"/alpha/whoami":          {body: `{"user":{"id":"user_2"}}`},
		"/alpha/billing/credits": {body: `{"credits":{"purchasedCredits":5}}`},
	})
	r, err := Fetch(context.Background(), srv.Client(), "commandcode", srv.URL, "k")
	if err != nil || r == nil {
		t.Fatalf("Fetch = %v, %v", r, err)
	}
	if len(r.Limits) != 0 || r.PlanType != "" {
		t.Fatalf("report = %+v", r)
	}
	if (*seen)[1].url != "/alpha/billing/credits" {
		t.Fatalf("credits url = %q, want no orgId", (*seen)[1].url)
	}
}

func TestFetchUnauthorized(t *testing.T) {
	srv, _ := serve(t, map[string]route{"/alpha/whoami": {status: 401, body: `{"success":false}`}})
	r, err := Fetch(context.Background(), srv.Client(), "commandcode", srv.URL, "k")
	if r != nil || !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Fetch = %v, %v, want ErrUnauthorized", r, err)
	}
}

func TestFetchUnauthorizedOnCredits(t *testing.T) {
	srv, _ := serve(t, map[string]route{
		"/alpha/whoami":          {body: whoamiOrg},
		"/alpha/billing/credits": {status: 401, body: `{}`},
	})
	if _, err := Fetch(context.Background(), srv.Client(), "commandcode", srv.URL, "k"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err = %v, want ErrUnauthorized", err)
	}
}

func TestFetchNoReportIsAPlainError(t *testing.T) {
	ok := map[string]route{
		"/alpha/whoami":          {body: whoamiOrg},
		"/alpha/billing/credits": {body: `{"credits":{"monthlyCredits":1}}`},
	}
	with := func(path string, rt route) map[string]route {
		m := map[string]route{}
		for k, v := range ok {
			m[k] = v
		}
		m[path] = rt
		return m
	}
	cases := map[string]map[string]route{
		"403":              with("/alpha/billing/credits", route{status: 403, body: `{"success":false}`}),
		"500":              with("/alpha/billing/credits", route{status: 500, body: `{}`}),
		"whoami 403":       with("/alpha/whoami", route{status: 403, body: `{}`}),
		"missing user id":  with("/alpha/whoami", route{body: `{"user":{}}`}),
		"empty credits":    with("/alpha/billing/credits", route{body: `{"credits":{}}`}),
		"no credits":       with("/alpha/billing/credits", route{body: `{}`}),
		"array body":       with("/alpha/billing/credits", route{body: `[1]`}),
		"invalid json":     with("/alpha/billing/credits", route{body: `nope`}),
		"non-numeric only": with("/alpha/billing/credits", route{body: `{"credits":{"monthlyCredits":"1"}}`}),
	}
	for name, routes := range cases {
		t.Run(name, func(t *testing.T) {
			srv, _ := serve(t, routes)
			r, err := Fetch(context.Background(), srv.Client(), "commandcode", srv.URL, "k")
			if r != nil || err == nil || errors.Is(err, ErrUnauthorized) {
				t.Fatalf("Fetch = %v, %v, want plain error", r, err)
			}
		})
	}
}

func TestFetchSendsToConfiguredOrigin(t *testing.T) {
	srv, seen := serve(t, windowed(`{"used":1,"cap":2}`, `{"used":1,"cap":2}`))
	if _, err := Fetch(context.Background(), srv.Client(), "commandcode", srv.URL+"/provider/v1", "k"); err != nil {
		t.Fatal(err)
	}
	if len(*seen) != 2 || !strings.HasPrefix((*seen)[0].url, "/alpha/whoami") {
		t.Fatalf("requests = %+v", *seen)
	}
}

func TestResolveOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"":                                  defaultOrigin,
		"   ":                               defaultOrigin,
		"::bad":                             defaultOrigin,
		"no-scheme/provider":                defaultOrigin,
		"https://proxy.example/provider/v1": "https://proxy.example",
		" http://127.0.0.1:9/provider ":     "http://127.0.0.1:9",
	} {
		if got := resolveOrigin(in); got != want {
			t.Errorf("resolveOrigin(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSupportsAndUnknownProvider(t *testing.T) {
	if !Supports("commandcode") || Supports("openai") {
		t.Fatal("Supports mismatch")
	}
	if r, err := Fetch(context.Background(), http.DefaultClient, "openai", "", "k"); r != nil || err == nil {
		t.Fatalf("Fetch unknown = %v, %v", r, err)
	}
}

func TestFetchRefusesOversizedBody(t *testing.T) {
	srv, _ := serve(t, map[string]route{
		"/alpha/whoami": {body: `{"user":{"id":"u"},"pad":"` + strings.Repeat("x", maxBodyBytes) + `"}`},
	})
	_, err := Fetch(context.Background(), srv.Client(), "commandcode", srv.URL, "k")
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v, want a too-large error", err)
	}
}
