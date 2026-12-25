package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// alerts are the Error Reporting entries written so far.
func alerts(t *testing.T, buf string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf), "\n") {
		if !strings.Contains(l, reportedErrorEvent) {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err, l)
		}
		out = append(out, m)
	}
	return out
}

func group(a map[string]any) string {
	return a["context"].(map[string]any)["reportLocation"].(map[string]any)["functionName"].(string)
}

// The entry has what Error Reporting documents for an event without a stack trace: @type
// ReportedErrorEvent, message, serviceContext.service, context.reportLocation (filePath,
// lineNumber, functionName), at severity ERROR.
func TestAlertFormat(t *testing.T) {
	t.Setenv("K_REVISION", "killswitch-00007-abc")
	h, _, _ := setup(t, "dry-run")
	var errs bytes.Buffer
	h.Err = &errs
	push(t, h, note("gcost-killswitch: p1", 10.5, 10))
	as := alerts(t, errs.String())
	if len(as) != 1 {
		t.Fatalf("%d alerts: %s", len(as), errs.String())
	}
	a := as[0]
	sc := a["serviceContext"].(map[string]any)
	loc := a["context"].(map[string]any)["reportLocation"].(map[string]any)
	if a["severity"] != "ERROR" || a["@type"] != reportedErrorEvent || sc["service"] != "killswitch" || sc["version"] != "killswitch-00007-abc" ||
		loc["filePath"] == "" || loc["lineNumber"] != 1.0 || loc["functionName"] != "killswitch.budget.p1" {
		t.Fatalf("%v", a)
	}
	if a["message"] != `would switch off p1: budget "gcost-killswitch: p1" at $10.50 of 10.00` {
		t.Fatalf("message %q", a["message"])
	}
}

func TestOneGroupPerProjectAndReason(t *testing.T) {
	h, g, mon, logs := setupCheck(t, "dry-run", checkAt.Add(20*time.Minute))
	burst := map[string][]series{"storage.googleapis.com/api/request_count": {{"WriteObject", 200_000}}}
	mon.values["p1"], mon.values["p2"] = burst, burst
	h.Check()
	push(t, h, note("gcost-killswitch total", 30, 25))
	_ = g
	seen := map[string]string{}
	for _, a := range alerts(t, logs.String()) {
		seen[group(a)] = a["message"].(string)
	}
	for _, want := range []string{"killswitch.usage.p1", "killswitch.usage.p2", "killswitch.budget.p1", "killswitch.budget.p2", "killswitch.budget.p3"} {
		if seen[want] == "" {
			t.Errorf("no alert in group %s: %v", want, seen)
		}
	}
	if len(seen) != 5 {
		t.Errorf("groups: %v", seen)
	}
	if m := seen["killswitch.usage.p1"]; !strings.HasPrefix(m, "would switch off p1: $") || !strings.Contains(m, "in the last hour (storage requests $") {
		t.Errorf("usage message %q", m)
	}
}

func TestNoRepeatWithinTheHour(t *testing.T) {
	at := checkAt.Add(20 * time.Minute)
	h, _, mon, logs := setupCheck(t, "dry-run", at)
	mon.values["p1"] = map[string][]series{"storage.googleapis.com/api/request_count": {{"WriteObject", 200_000}}}
	for i := 0; i < 4; i++ { // an hour of 15-minute checks, still over
		h.Now = func() time.Time { return at.Add(time.Duration(i) * 15 * time.Minute) }
		h.Check()
	}
	if n := len(alerts(t, logs.String())); n != 1 {
		t.Fatalf("%d alerts in an hour, want 1", n)
	}
	h.Now = func() time.Time { return at.Add(61 * time.Minute) }
	h.Check()
	if n := len(alerts(t, logs.String())); n != 2 {
		t.Fatalf("%d alerts after the hour, want 2", n)
	}
}

func TestArmedAlerts(t *testing.T) {
	h, g, logs := setup(t, "armed")
	g.status["p2"] = 403
	push(t, h, note("gcost-killswitch total", 30, 25))
	seen := map[string]string{}
	for _, a := range alerts(t, logs.String()) {
		seen[group(a)] = a["message"].(string)
	}
	if !strings.HasPrefix(seen["killswitch.budget.p1"], "switched off p1:") || !strings.HasPrefix(seen["killswitch.unlink-failed.p2"], "couldn't switch off p2: HTTP 403") {
		t.Fatalf("%v", seen)
	}
}

// Ordinary failures are warnings, not Error Reporting events: no page for a Monitoring outage,
// a 403 in dry-run, or a malformed message.
func TestWarningsStayWarnings(t *testing.T) {
	h, g, mon, logs := setupCheck(t, "dry-run", checkAt)
	mon.fail = true
	g.status["p1"] = 403
	h.Check()
	push(t, h, note("gcost-killswitch: p1", 20, 10))
	push(t, h, "garbage")
	if as := alerts(t, logs.String()); len(as) != 0 {
		t.Fatalf("alerts: %v", as)
	}
	if strings.Contains(logs.String(), `"severity":"ERROR"`) {
		t.Fatalf("an ordinary failure logged at ERROR:\n%s", logs)
	}
	for _, w := range []string{"Monitoring queries failed", "couldn't read the project's billing", "malformed message"} {
		found := false
		for _, l := range strings.Split(logs.String(), "\n") {
			found = found || strings.Contains(l, w) && strings.Contains(l, `"severity":"WARNING"`)
		}
		if !found {
			t.Errorf("no warning %q:\n%s", w, logs)
		}
	}
}
