package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The December 2026 incident, replayed: a project started writing to an Archive bucket at about
// 85,000 WriteObject calls an hour and kept going (685,682 writes on 23 Dec, $34 on the bill).
// Budget messages hadn't arrived a day later; the usage metrics showed it within minutes.
//
// incidentMonitoring answers timeSeries.list the way Monitoring does for a counter: the writes in
// [start, end], one point, the rate integrated over the overlap with the incident.
type incidentMonitoring struct {
	from    time.Time
	perHour float64
}

func (m incidentMonitoring) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	start, _ := time.Parse(time.RFC3339, q.Get("interval.startTime"))
	end, _ := time.Parse(time.RFC3339, q.Get("interval.endTime"))
	if q.Get("filter") != `metric.type="storage.googleapis.com/api/request_count"` || !strings.HasSuffix(r.URL.Path, "/projects/p1/timeSeries") {
		fmt.Fprint(w, `{}`)
		return
	}
	var pts []string
	for z := end; !z.Add(-time.Hour).Before(start); z = z.Add(-time.Hour) {
		pts = append(pts, fmt.Sprintf(`{"interval":{"startTime":%q,"endTime":%q},"value":{"int64Value":"%d"}}`,
			z.Add(-time.Hour).Format(time.RFC3339), z.Format(time.RFC3339), int64(m.writes(z.Add(-time.Hour), z))))
	}
	fmt.Fprintf(w, `{"timeSeries":[{"metric":{"labels":{"method":"WriteObject"}},"points":[%s]}]}`, strings.Join(pts, ","))
}

// writes is how many writes fell in [a, z].
func (m incidentMonitoring) writes(a, z time.Time) float64 {
	if m.from.After(a) {
		a = m.from
	}
	if !z.After(a) {
		return 0
	}
	return z.Sub(a).Hours() * m.perHour
}

// replay runs the 15-minute checks from the start of the incident and returns the first check
// that would switch p1 off, and why.
func replay(t *testing.T, cfg func(*CheckConfig)) (time.Duration, string, int) {
	t.Helper()
	from := time.Date(2026, 12, 23, 14, 2, 0, 0, time.UTC) // 06:02 Pacific, between two checks
	srv := httptest.NewServer(incidentMonitoring{from: from, perHour: 85_000})
	t.Cleanup(srv.Close)
	h, g, _ := setup(t, "dry-run")
	var logs strings.Builder
	h.Out, h.Err = &logs, &logs
	h.Checks = &CheckConfig{Monitoring: srv.URL, Burn: 2, Factor: 2, Interval: 15 * time.Minute, RunVCPU: 1, RunGiB: 1,
		Budget: map[string]float64{"p1": 10, "p2": 10, "p3": 10}}
	cfg(h.Checks)
	checks := 0
	for at := from.Truncate(15 * time.Minute).Add(15 * time.Minute); at.Before(from.Add(4 * time.Hour)); at = at.Add(15 * time.Minute) {
		h.Now = func() time.Time { return at }
		h.Check()
		checks++
		if len(g.calls) > 0 {
			for _, a := range alerts(t, logs.String()) {
				if group(a) == "killswitch.usage.p1" {
					return at.Sub(from), a["message"].(string), checks
				}
			}
			t.Fatalf("billing read without an alert: %v\n%s", g.calls, logs.String())
		}
	}
	return 0, "", checks
}

func TestIncidentReplay(t *testing.T) {
	after, msg, n := replay(t, func(*CheckConfig) {})
	t.Logf("defaults: alert on check %d, %v after the writes began: %s", n, after, msg)
	if n != 1 || !strings.Contains(msg, "projected month") {
		t.Fatalf("want the first check to alert on the projection: check %d, %q", n, msg)
	}

	// The burn limit alone (projection and budget out of reach): the first check after the
	// first full hour of writes at the latest.
	after, msg, n = replay(t, func(c *CheckConfig) { c.Factor = 1e12; c.Budget["p1"] = 1e12 })
	t.Logf("burn limit only: alert on check %d, %v after: %s", n, after, msg)
	if after == 0 || after > 75*time.Minute || !strings.Contains(msg, "over the burn limit $2.00") {
		t.Fatalf("burn: %v %q", after, msg)
	}

	// The old $5 limit alone, at the check's dearest Class A price, for comparison.
	after, msg, n = replay(t, func(c *CheckConfig) { c.Burn = 5; c.Factor = 1e12; c.Budget["p1"] = 1e12 })
	t.Logf("old $5 burn limit only: alert on check %d, %v after: %s", n, after, msg)
}
