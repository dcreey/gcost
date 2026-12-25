package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// tripwire: any request that tries to leave the machine fails the run. Go's proxy settings skip
// loopback addresses, so the fakes on 127.0.0.1 are reached directly and nothing else is.
var tripped []string

func TestMain(m *testing.M) {
	var mu sync.Mutex
	trip := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tripped = append(tripped, r.Method+" "+r.Host+r.URL.String())
		mu.Unlock()
		http.Error(w, "killswitch tests: no request may leave the machine", http.StatusBadGateway)
	}))
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy"} {
		os.Setenv(k, trip.URL)
	}
	os.Setenv("NO_PROXY", "")
	os.Setenv("no_proxy", "")
	code := m.Run()
	trip.Close()
	if len(tripped) > 0 {
		fmt.Fprintf(os.Stderr, "requests that tried to leave the machine: %v\n", tripped)
		code = 1
	}
	os.Exit(code)
}

// fakeGoogle is the Cloud Billing API and the metadata server.
type fakeGoogle struct {
	mu      sync.Mutex
	enabled map[string]bool
	status  map[string]int // project -> status to answer with
	calls   []string
	tokens  int
}

func (g *fakeGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.URL.Path == "/computeMetadata/v1/instance/service-accounts/default/token" {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "no flavor", 403)
			return
		}
		g.tokens++
		fmt.Fprint(w, `{"access_token":"fake-token","expires_in":3599,"token_type":"Bearer"}`)
		return
	}
	if r.Header.Get("Authorization") != "Bearer fake-token" {
		http.Error(w, "no token", 401)
		return
	}
	p := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/projects/"), "/billingInfo")
	g.calls = append(g.calls, r.Method+" "+p)
	if s := g.status[p]; s != 0 {
		http.Error(w, `{"error":{"code":`+fmt.Sprint(s)+`}}`, s)
		return
	}
	switch r.Method {
	case "GET":
		acct := ""
		if g.enabled[p] {
			acct = "billingAccounts/TEST-ACCOUNT"
		}
		json.NewEncoder(w).Encode(map[string]any{"name": "projects/" + p + "/billingInfo", "projectId": p, "billingAccountName": acct, "billingEnabled": g.enabled[p]})
	case "PUT":
		var in billingInfo
		b, _ := io.ReadAll(r.Body)
		if json.Unmarshal(b, &in) != nil || in.BillingAccountName != "" || !strings.Contains(string(b), `"billingAccountName":""`) {
			http.Error(w, "bad body "+string(b), 400)
			return
		}
		g.enabled[p] = false
		fmt.Fprintf(w, `{"projectId":%q,"billingEnabled":false}`, p)
	}
}

var now = time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)

func setup(t *testing.T, mode string) (*Handler, *fakeGoogle, *bytes.Buffer) {
	t.Helper()
	g := &fakeGoogle{enabled: map[string]bool{"p1": true, "p2": true, "p3": true, "guard": true}, status: map[string]int{}}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	var logs bytes.Buffer
	h := &Handler{Mode: mode, Projects: []string{"p1", "p2", "p3", "guard"}, Guard: "guard", Prefix: "gcost-killswitch",
		Billing: srv.URL, Metadata: srv.URL, HTTP: &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}},
		Now: func() time.Time { return now }, Out: &logs, Err: &logs}
	return h, g, &logs
}

func push(t *testing.T, h *Handler, n any) int {
	t.Helper()
	data, _ := json.Marshal(n)
	body, _ := json.Marshal(map[string]any{"message": map[string]any{"data": base64.StdEncoding.EncodeToString(data),
		"attributes": map[string]string{"billingAccountId": "TEST-ACCOUNT", "budgetId": "b-1", "schemaVersion": "1.0"}, "messageId": "1"},
		"subscription": "projects/guard/subscriptions/killswitch"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/", bytes.NewReader(body)))
	return rec.Code
}

func note(name string, cost, budget float64) Notification {
	return Notification{BudgetDisplayName: name, CostAmount: cost, BudgetAmount: budget, CostIntervalStart: "2026-12-01T08:00:00Z", BudgetAmountType: "SPECIFIED_AMOUNT", CurrencyCode: "USD"}
}

func TestBelowBudgetDoesNothing(t *testing.T) {
	h, g, logs := setup(t, "armed")
	if c := push(t, h, note("gcost-killswitch: p1", 9.99, 10)); c != 204 {
		t.Fatal(c)
	}
	if len(g.calls) != 0 || g.tokens != 0 || !strings.Contains(logs.String(), "below budget") {
		t.Fatalf("calls %v, logs %s", g.calls, logs)
	}
}

func TestAtBudgetUnlinks(t *testing.T) {
	h, g, logs := setup(t, "armed")
	if c := push(t, h, note("gcost-killswitch: p1", 10, 10)); c != 204 {
		t.Fatal(c)
	}
	if fmt.Sprint(g.calls) != "[GET p1 PUT p1]" || g.enabled["p1"] || !g.enabled["p2"] {
		t.Fatalf("calls %v enabled %v", g.calls, g.enabled)
	}
	if !strings.Contains(logs.String(), `"severity":"CRITICAL"`) || !strings.Contains(logs.String(), `"project":"p1"`) {
		t.Fatalf("logs: %s", logs)
	}
	// A duplicate delivery (Pub/Sub is at-least-once) finds it off and skips it.
	g.calls = nil
	push(t, h, note("gcost-killswitch: p1", 12, 10))
	if fmt.Sprint(g.calls) != "[GET p1]" || !strings.Contains(logs.String(), "already off") {
		t.Fatalf("duplicate: %v", g.calls)
	}
	if g.tokens != 1 {
		t.Errorf("token fetched %d times; it should be reused", g.tokens)
	}
}

func TestTotalBudgetUnlinksAllButTheGuard(t *testing.T) {
	h, g, _ := setup(t, "armed")
	g.enabled["p2"] = false // already off
	if c := push(t, h, note("gcost-killswitch total", 30, 25)); c != 204 {
		t.Fatal(c)
	}
	if fmt.Sprint(g.calls) != "[GET p1 PUT p1 GET p2 GET p3 PUT p3]" || !g.enabled["guard"] {
		t.Fatalf("calls %v enabled %v", g.calls, g.enabled)
	}
}

func TestGuardBudgetAndUnknownBudgetsAreIgnored(t *testing.T) {
	h, g, logs := setup(t, "armed")
	for _, name := range []string{"gcost-killswitch: guard", "gcost-killswitch: stranger", "Somebody else's budget"} {
		push(t, h, note(name, 100, 1))
	}
	if len(g.calls) != 0 || strings.Count(logs.String(), "isn't one of the kill switch's") != 3 {
		t.Fatalf("calls %v logs %s", g.calls, logs)
	}
}

func TestOldIntervalIgnored(t *testing.T) {
	h, g, logs := setup(t, "armed")
	n := note("gcost-killswitch: p1", 50, 10)
	n.CostIntervalStart = "2026-11-01T07:00:00Z"
	push(t, h, n)
	if len(g.calls) != 0 || !strings.Contains(logs.String(), "another month") {
		t.Fatalf("calls %v", g.calls)
	}
	// The month is Pacific: 2027-01-01T03:00Z is still December 31 in California.
	h.Now = func() time.Time { return time.Date(2027, 1, 1, 3, 0, 0, 0, time.UTC) }
	n.CostIntervalStart = "2026-12-01T08:00:00Z"
	push(t, h, n)
	if fmt.Sprint(g.calls) != "[GET p1 PUT p1]" {
		t.Fatalf("Pacific month: %v", g.calls)
	}
}

func TestDryRunUnlinksNothing(t *testing.T) {
	h, g, logs := setup(t, "dry-run")
	push(t, h, note("gcost-killswitch total", 30, 25))
	for _, c := range g.calls {
		if strings.HasPrefix(c, "PUT") {
			t.Fatalf("dry run changed billing: %v", g.calls)
		}
	}
	if strings.Count(logs.String(), "would unlink") != 3 {
		t.Fatalf("logs: %s", logs)
	}
}

func TestPermissionDeniedIsLoggedAndAcknowledged(t *testing.T) {
	h, g, logs := setup(t, "armed")
	g.status["p1"] = 403
	if c := push(t, h, note("gcost-killswitch total", 30, 25)); c != 204 {
		t.Fatalf("a 403 can't be fixed by a retry; want 204, got %d", c)
	}
	if g.enabled["p2"] || g.enabled["p3"] || !strings.Contains(logs.String(), "HTTP 403") {
		t.Fatalf("the other projects must still be unlinked: %v %s", g.enabled, logs)
	}
}

func TestTransientErrorAsksForARetry(t *testing.T) {
	h, g, _ := setup(t, "armed")
	g.status["p2"] = 503
	if c := push(t, h, note("gcost-killswitch total", 30, 25)); c != 503 {
		t.Fatalf("want 503 so Pub/Sub retries, got %d", c)
	}
	if g.enabled["p1"] || g.enabled["p3"] {
		t.Fatalf("the others must be unlinked before retrying: %v", g.enabled)
	}
	delete(g.status, "p2")
	if c := push(t, h, note("gcost-killswitch total", 30, 25)); c != 204 || g.enabled["p2"] {
		t.Fatalf("retry: %d %v", c, g.enabled)
	}
}

func TestMalformedMessagesAreAcknowledged(t *testing.T) {
	h, g, logs := setup(t, "armed")
	for _, body := range []string{"not json", `{"message":{"data":"%%%"}}`, `{"message":{"data":"` + base64.StdEncoding.EncodeToString([]byte("{}")) + `"}}`} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/", strings.NewReader(body)))
		if rec.Code != 204 {
			t.Errorf("%q: %d", body, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 405 || len(g.calls) != 0 || strings.Count(logs.String(), "malformed") != 3 {
		t.Fatalf("%d %v %s", rec.Code, g.calls, logs)
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("KILL_MODE", "")
	t.Setenv("GUARD_PROJECT", "guard")
	t.Setenv("PROJECTS", " p1, p2 ,,")
	h, err := FromEnv()
	if err != nil || h.Mode != "dry-run" || fmt.Sprint(h.Projects) != "[p1 p2]" || h.Billing != billingAPI {
		t.Fatalf("%+v %v", h, err)
	}
	t.Setenv("KILL_MODE", "yes")
	if _, err := FromEnv(); err == nil {
		t.Fatal("KILL_MODE=yes accepted")
	}
	t.Setenv("KILL_MODE", "armed")
	t.Setenv("GUARD_PROJECT", "")
	if _, err := FromEnv(); err == nil {
		t.Fatal("no guard accepted")
	}
}
