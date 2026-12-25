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
		loc["filePath"] == "" || loc["lineNumber"] != 1.0 || loc["functionName"] != "killswitch.budget.p1.2026-12" {
		t.Fatalf("%v", a)
	}
	if a["message"] != `would switch off p1: budget "gcost-killswitch: p1" at $10.50 of 10.00` {
		t.Fatalf("message %q", a["message"])
	}
}

// One group per reason, project and month: the check's 100% (per project and total), its
// percentage alerts, and the budget handler's, each apart.
func TestOneGroupPerReasonProjectAndMonth(t *testing.T) {
	h, _, mon, logs := setupCheck(t, "dry-run", checkAt)
	h.Checks.Percents = []float64{50, 90}
	mon.values["p1"] = perHour(12)  // $12 this month: over its $10 budget
	mon.values["p2"] = perHour(9.5) // 95%: both percentage alerts
	mon.values["p3"] = perHour(6)   // 60%; total $27.50 > $25
	h.Check()
	push(t, h, note("gcost-killswitch: p3", 10.5, 10))
	seen := map[string]string{}
	for _, a := range alerts(t, logs.String()) {
		seen[strings.TrimSuffix(group(a), ".2026-12")] = a["message"].(string)
		if !strings.HasSuffix(group(a), ".2026-12") {
			t.Errorf("no month in %s", group(a))
		}
	}
	want := map[string]string{
		"killswitch.usage.p1":       "would switch off p1: budget alert for p1: 120% of its $10.00 budget ($12.00 this month: Cloud Run requests $12.00)",
		"killswitch.at-50pct.p2":    "budget alert for p2: 95% of its $10.00 budget ($9.50 this month: Cloud Run requests $9.50)",
		"killswitch.at-90pct.p2":    "budget alert for p2: 95% of its $10.00 budget ($9.50 this month: Cloud Run requests $9.50)",
		"killswitch.at-50pct.p3":    "budget alert for p3: 60% of its $10.00 budget ($6.00 this month: Cloud Run requests $6.00)",
		"killswitch.usage-total.p1": "would switch off p1: budget alert for the total: 110% of the $25.00 total budget ($27.50 this month: p1 $12.00, p2 $9.50, p3 $6.00)",
		"killswitch.usage-total.p2": "would switch off p2: budget alert for the total: 110% of the $25.00 total budget ($27.50 this month: p1 $12.00, p2 $9.50, p3 $6.00)",
		"killswitch.usage-total.p3": "would switch off p3: budget alert for the total: 110% of the $25.00 total budget ($27.50 this month: p1 $12.00, p2 $9.50, p3 $6.00)",
		"killswitch.budget.p3":      `would switch off p3: budget "gcost-killswitch: p3" at $10.50 of 10.00`,
	}
	for g, m := range want {
		if seen[g] != m {
			t.Errorf("%s:\n got %q\nwant %q", g, seen[g], m)
		}
	}
	if len(seen) != len(want) {
		t.Errorf("groups: %v", seen)
	}
}

// Error Reporting groups by the function name and the message's first three tokens, so the
// first three words of every alert must not change with the figures.
func TestAlertMessagesStartConstant(t *testing.T) {
	first3 := func(m string) string { return strings.Join(strings.Fields(m)[:3], " ") }
	var heads []string
	for _, dollars := range []float64{5.2, 5.3, 12, 13} {
		h, _, mon, logs := setupCheck(t, "dry-run", checkAt)
		mon.values["p1"] = perHour(dollars)
		h.Check()
		for _, a := range alerts(t, logs.String()) {
			if strings.HasPrefix(group(a), "killswitch.at-50pct.p1") || strings.HasPrefix(group(a), "killswitch.usage.p1") {
				heads = append(heads, group(a)+" | "+first3(a["message"].(string)))
			}
		}
	}
	want := []string{
		"killswitch.at-50pct.p1.2026-12 | budget alert for", "killswitch.at-50pct.p1.2026-12 | budget alert for",
		"killswitch.usage.p1.2026-12 | would switch off", "killswitch.usage.p1.2026-12 | would switch off",
	}
	if strings.Join(heads, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s", strings.Join(heads, "\n"))
	}
}

// A percentage alert is logged once a month; a new month is a new group, so it emails again.
func TestPercentAlertOnceAMonth(t *testing.T) {
	h, _, mon, logs := setupCheck(t, "dry-run", checkAt)
	mon.values["p1"] = perHour(6)
	for i := 0; i < 12; i++ { // three hours of checks
		h.Now = func() time.Time { return checkAt.Add(time.Duration(i) * 15 * time.Minute) }
		h.Check()
	}
	if as := alerts(t, logs.String()); len(as) != 1 || group(as[0]) != "killswitch.at-50pct.p1.2026-12" {
		t.Fatalf("%d alerts: %v", len(as), as)
	}
	jan := time.Date(2027, 1, 25, 18, 5, 0, 0, time.UTC) // 586 hours in: past 50% at the same rate
	h.Now = func() time.Time { return jan }
	h.Check()
	as := alerts(t, logs.String())
	if len(as) != 2 || group(as[1]) != "killswitch.at-50pct.p1.2027-01" {
		t.Fatalf("January: %v", as)
	}
}

// At 100% it repeats at most hourly while over (same group: no new email).
func TestNoRepeatWithinTheHour(t *testing.T) {
	h, _, mon, logs := setupCheck(t, "dry-run", checkAt)
	h.Checks.Total = 1e9
	mon.values["p1"] = perHour(12)
	for i := 0; i < 4; i++ { // an hour of 15-minute checks, still over
		h.Now = func() time.Time { return checkAt.Add(time.Duration(i) * 15 * time.Minute) }
		h.Check()
	}
	if n := len(alerts(t, logs.String())); n != 1 {
		t.Fatalf("%d alerts in an hour, want 1", n)
	}
	h.Now = func() time.Time { return checkAt.Add(61 * time.Minute) }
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
	if !strings.HasPrefix(seen["killswitch.budget.p1.2026-12"], "switched off p1:") || !strings.HasPrefix(seen["killswitch.unlink-failed.p2.2026-12"], "couldn't switch off p2: HTTP 403") {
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
