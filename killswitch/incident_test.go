package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The December 2026 incident, replayed: a project started writing to an Archive bucket in
// us-central1 at about 85,000 WriteObject calls an hour and kept going (685,682 writes on 23 Dec,
// about $34 on the bill). Budget messages hadn't arrived a day later; the usage metrics showed it
// within minutes. Priced at the bucket's own class (Regional Archive Class A, $0.05 per 1,000), as
// the bill does.
func TestIncidentReplay(t *testing.T) {
	from := time.Date(2026, 12, 23, 14, 2, 0, 0, time.UTC) // 06:02 Pacific, between two checks
	const perHour = 85_000.0
	writes := func(method string, a, z time.Time) float64 {
		if method != "WriteObject" {
			return 0
		}
		if from.After(a) {
			a = from
		}
		if !z.After(a) {
			return 0
		}
		return z.Sub(a).Hours() * perHour
	}
	mon := &fakeMonitoring{values: map[string]map[string][]series{}, buckets: map[string][]fakeBucket{
		"p1": {{name: "p1-labels", location: "us-central1", classes: []string{"ARCHIVE"}, between: writes}},
	}}
	srv := httptest.NewServer(mon)
	t.Cleanup(srv.Close)
	h, _, _ := setup(t, "dry-run")
	var logs strings.Builder
	h.Out, h.Err = &logs, &logs
	h.Checks = &CheckConfig{Monitoring: srv.URL, Total: 25, Percents: []float64{50}, Interval: 15 * time.Minute, RunVCPU: 1, RunGiB: 1,
		Budget: map[string]float64{"p1": 10, "p2": 10, "p3": 10}}
	const price = 0.00005 // Regional Archive Class A
	// The first check at or after the estimate crosses pct% of budget.
	firstCheck := func(budget, pct float64) time.Time {
		crossed := from.Add(time.Duration(budget * pct / 100 / (perHour * price) * float64(time.Hour)))
		at := crossed.Truncate(15 * time.Minute)
		if at.Before(crossed) {
			at = at.Add(15 * time.Minute)
		}
		return at
	}
	fired := map[string][]time.Time{}
	seen := 0
	// Up to the total's 50%, before the 100% alert's hourly repeat (same group: no new email).
	for at := from.Truncate(15 * time.Minute).Add(15 * time.Minute); !at.After(firstCheck(25, 50)); at = at.Add(15 * time.Minute) {
		h.Now = func() time.Time { return at }
		h.Check()
		as := alerts(t, logs.String())
		for _, a := range as[seen:] {
			fired[group(a)] = append(fired[group(a)], at)
			t.Logf("%s, %v after the writes began: %s", at.Format("15:04"), at.Sub(from), a["message"])
		}
		seen = len(as)
	}
	// p1's 50% alert, its 100% (would switch off), and the total budget's 50% ($12.50 of $25, all
	// from p1): each once, on the first check after the estimate crosses it.
	for g, want := range map[string]time.Time{
		"killswitch.at-50pct.p1.2026-12":    firstCheck(10, 50),
		"killswitch.usage.p1.2026-12":       firstCheck(10, 100),
		"killswitch.at-50pct.total.2026-12": firstCheck(25, 50),
	} {
		if len(fired[g]) != 1 || !fired[g][0].Equal(want) {
			t.Errorf("%s: fired at %v, want once at %v", g, fired[g], want)
		}
	}
	if len(fired) != 3 {
		t.Errorf("alerts: %v", fired)
	}
	if !strings.Contains(logs.String(), "p1-labels (ARCHIVE, us-central1): ") {
		t.Error("no per-bucket detail in the alert")
	}
}
