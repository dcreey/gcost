// Command killswitch is gcost's billing kill switch: a small Cloud Run service that receives
// Cloud Billing budget notifications (Pub/Sub push) and unlinks billing from a project whose
// budget is used up, following Google's documented pattern:
// https://docs.cloud.google.com/billing/docs/how-to/disable-billing-with-notifications
//
// It is a backstop, not a cap: budget data lags real spend by hours, and spend past the limit is
// still billed. See README.md; setup.sh (OpenTofu, plan first) deploys it.
//
// Configuration (environment, set by setup.sh):
//
//	KILL_MODE       dry-run (default: logs what it would unlink) or armed (unlinks)
//	PROJECTS        the projects it may switch off, comma-separated
//	GUARD_PROJECT   the project it runs in; never switched off
//	BUDGET_PREFIX   budget display names: "PREFIX: PROJECT" per project, "PREFIX total" for the
//	                billing account (default gcost-killswitch)
//
// The service is deployed with --no-allow-unauthenticated; Pub/Sub pushes with an OIDC token
// from an invoker service account, and Cloud Run checks it before a request reaches this code.
package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // budget months are in the billing account's time zone (Pacific)
)

func main() {
	h, err := FromEnv()
	if err != nil {
		log.Fatal(err)
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	h.log("INFO", "started", map[string]any{"mode": h.Mode, "projects": h.Projects, "guard": h.Guard})
	srv := &http.Server{Addr: ":" + port, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

// Handler handles budget notifications.
type Handler struct {
	Mode     string   // dry-run or armed
	Projects []string // projects it may unlink
	Guard    string   // never unlinked
	Prefix   string   // budget display-name prefix
	Billing  string   // Cloud Billing API base URL
	Metadata string   // metadata server base URL
	HTTP     *http.Client
	Now      func() time.Time
	Out      io.Writer    // structured logs (stdout: Cloud Logging reads JSON lines)
	Err      io.Writer    // alerts for Error Reporting (stderr)
	Checks   *CheckConfig // the scheduled usage check (/check)

	mu      sync.Mutex
	token   string
	expires time.Time
	alerted map[string]time.Time // project|reason -> last alert
	// reported: the last cost each budget notification gave this month, by project ("total" for
	// the total budget). In memory only, so a new instance starts empty: for tracking how close
	// the check's estimate comes, never for deciding anything.
	reported map[string]reported
}

type reported struct {
	Cost float64   `json:"cost"`
	At   time.Time `json:"at"`
}

func (h *Handler) budgetReported(name string) (reported, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.reported[name]
	if ok && !h.currentMonth(r.At.Format(time.RFC3339)) {
		return r, false
	}
	return r, ok
}

const (
	billingAPI  = "https://cloudbilling.googleapis.com"
	metadataURL = "http://metadata.google.internal"
)

// FromEnv builds a Handler from the environment.
func FromEnv() (*Handler, error) {
	h := &Handler{
		Mode:     os.Getenv("KILL_MODE"),
		Guard:    strings.TrimSpace(os.Getenv("GUARD_PROJECT")),
		Prefix:   os.Getenv("BUDGET_PREFIX"),
		Billing:  billingAPI,
		Metadata: metadataURL,
		HTTP:     &http.Client{Timeout: 20 * time.Second},
		Now:      time.Now,
		Out:      os.Stdout,
		Err:      os.Stderr,
	}
	if h.Mode == "" {
		h.Mode = "dry-run"
	}
	if h.Mode != "dry-run" && h.Mode != "armed" {
		return nil, fmt.Errorf("KILL_MODE must be dry-run or armed, not %q", h.Mode)
	}
	if h.Prefix == "" {
		h.Prefix = "gcost-killswitch"
	}
	for _, p := range strings.Split(os.Getenv("PROJECTS"), ",") {
		if p = strings.TrimSpace(p); p != "" {
			h.Projects = append(h.Projects, p)
		}
	}
	if h.Guard == "" {
		return nil, errors.New("GUARD_PROJECT is required")
	}
	c, err := checkFromEnv(h.Projects)
	if err != nil {
		return nil, err
	}
	h.Checks = c
	return h, nil
}

// pushRequest is a Pub/Sub push body.
type pushRequest struct {
	Message struct {
		Data       string            `json:"data"`
		Attributes map[string]string `json:"attributes"`
		MessageID  string            `json:"messageId"`
	} `json:"message"`
	Subscription string `json:"subscription"`
}

// Notification is a budget notification (schema 1.0):
// https://docs.cloud.google.com/billing/docs/how-to/budgets-programmatic-notifications
type Notification struct {
	BudgetDisplayName      string   `json:"budgetDisplayName"`
	AlertThresholdExceeded *float64 `json:"alertThresholdExceeded"`
	CostAmount             float64  `json:"costAmount"`
	CostIntervalStart      string   `json:"costIntervalStart"`
	BudgetAmount           float64  `json:"budgetAmount"`
	BudgetAmountType       string   `json:"budgetAmountType"`
	CurrencyCode           string   `json:"currencyCode"`
}

// errTransient is an API failure worth a retry (429, 5xx, network).
var errTransient = errors.New("transient")

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST a Pub/Sub push message", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path == "/check" {
		if h.Check() != nil {
			http.Error(w, "transient Cloud Billing API error", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var push pushRequest
	if err == nil {
		err = json.Unmarshal(body, &push)
	}
	var n Notification
	if err == nil {
		var data []byte
		if data, err = base64.StdEncoding.DecodeString(push.Message.Data); err == nil {
			err = json.Unmarshal(data, &n)
		}
	}
	if err == nil && n.BudgetDisplayName == "" {
		err = errors.New("no budgetDisplayName")
	}
	if err != nil {
		// A retry can't fix a malformed message: acknowledge it.
		h.log("WARNING", "malformed message, ignored", map[string]any{"error": err.Error(), "messageId": push.Message.MessageID})
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if h.Handle(n, push.Message.Attributes) != nil {
		http.Error(w, "transient Cloud Billing API error; Pub/Sub will retry", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Handle acts on one notification. It returns errTransient when a retry might succeed.
func (h *Handler) Handle(n Notification, attrs map[string]string) error {
	f := map[string]any{"budget": n.BudgetDisplayName, "budgetId": attrs["budgetId"], "cost": n.CostAmount,
		"budgetAmount": n.BudgetAmount, "currency": n.CurrencyCode, "interval": n.CostIntervalStart, "mode": h.Mode}
	if ps, ok := h.targets(n.BudgetDisplayName); ok && h.currentMonth(n.CostIntervalStart) {
		name := "total"
		if n.BudgetDisplayName != h.Prefix+" total" && len(ps) == 1 {
			name = ps[0]
		}
		h.mu.Lock()
		if h.reported == nil {
			h.reported = map[string]reported{}
		}
		h.reported[name] = reported{Cost: n.CostAmount, At: h.Now()}
		h.mu.Unlock()
	}
	if n.CostAmount < n.BudgetAmount || n.BudgetAmount <= 0 {
		h.log("INFO", "below budget, nothing to do", f)
		return nil
	}
	if !h.currentMonth(n.CostIntervalStart) {
		h.log("WARNING", "notification for another month, ignored", f)
		return nil
	}
	targets, ok := h.targets(n.BudgetDisplayName)
	if !ok {
		h.log("WARNING", "budget isn't one of the kill switch's, ignored", f)
		return nil
	}
	var transient bool
	for _, p := range targets {
		pf := map[string]any{"project": p}
		for k, v := range f {
			pf[k] = v
		}
		err := h.unlink(p, ReasonBudget, fmt.Sprintf("budget %q at %s%.2f of %.2f", n.BudgetDisplayName, money(n.CurrencyCode), n.CostAmount, n.BudgetAmount), pf)
		if errors.Is(err, errTransient) {
			transient = true
		}
	}
	if transient {
		return errTransient
	}
	return nil
}

// currentMonth reports whether an interval start is in this month, in Pacific time (budgets run
// by calendar month in the billing account's time zone).
func (h *Handler) currentMonth(start string) bool {
	t, err := time.Parse(time.RFC3339, start)
	if err != nil {
		return false
	}
	pt, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		pt = time.UTC
	}
	a, b := t.In(pt), h.Now().In(pt)
	return a.Year() == b.Year() && a.Month() == b.Month()
}

// targets maps a budget to the projects it switches off: "PREFIX total" is every listed project
// but the guard; "PREFIX: P" is P, if listed and not the guard.
func (h *Handler) targets(name string) ([]string, bool) {
	listed := map[string]bool{}
	for _, p := range h.Projects {
		if p != h.Guard {
			listed[p] = true
		}
	}
	if name == h.Prefix+" total" {
		var out []string
		for _, p := range h.Projects {
			if listed[p] {
				out = append(out, p)
			}
		}
		return out, true
	}
	if p, ok := strings.CutPrefix(name, h.Prefix+": "); ok && listed[p] {
		return []string{p}, true
	}
	return nil, false
}

type billingInfo struct {
	BillingAccountName string `json:"billingAccountName"`
	BillingEnabled     bool   `json:"billingEnabled"`
}

// unlink switches billing off for one project, unless it's off already or the mode is dry-run.
// why says what crossed the line, for the alert. Alerts (Error Reporting) go out when it would
// switch off (dry-run), switches off (armed), or fails to switch off when armed; failing to read
// the project's billing in dry-run stays a warning.
func (h *Handler) unlink(project, reason, why string, f map[string]any) error {
	if project == h.Guard {
		return nil // never: targets() already leaves it out
	}
	var info billingInfo
	if err := h.call("GET", project, nil, &info); err != nil {
		f["error"] = err.Error()
		h.log("WARNING", "couldn't read the project's billing", f)
		if h.Mode == "armed" {
			h.alert(project, ReasonUnlinkFailed, fmt.Sprintf("couldn't switch off %s: %s (%s)", project, err, why), f)
		}
		return err
	}
	if !info.BillingEnabled {
		h.log("INFO", "billing already off, skipped", f)
		return nil
	}
	f["billingAccount"] = info.BillingAccountName
	if h.Mode != "armed" {
		h.log("WARNING", "dry run: would unlink billing", f)
		h.alert(project, reason, fmt.Sprintf("would switch off %s: %s", project, why), f)
		return nil
	}
	if err := h.call("PUT", project, billingInfo{BillingAccountName: ""}, nil); err != nil {
		f["error"] = err.Error()
		h.log("WARNING", "couldn't unlink billing", f)
		h.alert(project, ReasonUnlinkFailed, fmt.Sprintf("couldn't switch off %s: %s (%s)", project, err, why), f)
		return err
	}
	h.log("CRITICAL", "billing unlinked", f)
	h.alert(project, reason, fmt.Sprintf("switched off %s: %s", project, why), f)
	return nil
}

func money(currency string) string {
	if currency == "" || currency == "USD" {
		return "$"
	}
	return currency + " "
}

// call does GET or PUT /v1/projects/{id}/billingInfo.
func (h *Handler) call(method, project string, in, out any) error {
	tok, err := h.accessToken()
	if err != nil {
		return err
	}
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, h.Billing+"/v1/projects/"+url.PathEscape(project)+"/billingInfo", body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", errTransient, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	switch {
	case resp.StatusCode == 429 || resp.StatusCode >= 500:
		return fmt.Errorf("%w: HTTP %d: %s", errTransient, resp.StatusCode, firstLine(b))
	case resp.StatusCode >= 300:
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, firstLine(b))
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// accessToken gets the service account's token from the metadata server, reused until shortly
// before it expires.
func (h *Handler) accessToken() (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.token != "" && h.Now().Before(h.expires) {
		return h.token, nil
	}
	req, _ := http.NewRequest("GET", h.Metadata+"/computeMetadata/v1/instance/service-accounts/default/token", nil)
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := h.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: metadata server: %v", errTransient, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("%w: metadata server: HTTP %d", errTransient, resp.StatusCode)
	}
	var t struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil || t.AccessToken == "" {
		return "", fmt.Errorf("%w: metadata server: no token", errTransient)
	}
	h.token, h.expires = t.AccessToken, h.Now().Add(time.Duration(t.ExpiresIn)*time.Second-time.Minute)
	return h.token, nil
}

// log writes one structured log line (Cloud Logging reads severity and message from JSON).
func (h *Handler) log(severity, msg string, f map[string]any) {
	e := map[string]any{"severity": severity, "message": "killswitch: " + msg}
	for k, v := range f {
		e[k] = v
	}
	b, _ := json.Marshal(e)
	h.mu.Lock()
	fmt.Fprintln(h.Out, string(b))
	h.mu.Unlock()
}

func firstLine(b []byte) string {
	s, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
