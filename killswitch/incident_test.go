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

func TestIncidentReplay(t *testing.T) {
	from := time.Date(2026, 12, 23, 14, 2, 0, 0, time.UTC) // 06:02 Pacific, between two checks
	srv := httptest.NewServer(incidentMonitoring{from: from, perHour: 85_000})
	t.Cleanup(srv.Close)
	h, _, _ := setup(t, "dry-run")
	var logs strings.Builder
	h.Out, h.Err = &logs, &logs
	h.Checks = &CheckConfig{Monitoring: srv.URL, Total: 25, Percents: []float64{50}, Interval: 15 * time.Minute, RunVCPU: 1, RunGiB: 1,
		Budget: map[string]float64{"p1": 10, "p2": 10, "p3": 10}}
	c, err := newChecker(h, h.Checks)
	if err != nil {
		t.Fatal(err)
	}
	perHour := 85_000 * c.classA // the check prices every write at the dearest Class A
	// The first check at or after the estimate crosses pct% of budget.
	firstCheck := func(budget, pct float64) time.Time {
		crossed := from.Add(time.Duration(budget * pct / 100 / perHour * float64(time.Hour)))
		at := crossed.Truncate(15 * time.Minute)
		if at.Before(crossed) {
			at = at.Add(15 * time.Minute)
		}
		return at
	}
	fired := map[string][]time.Time{}
	seen := 0
	for at := from.Truncate(15 * time.Minute).Add(15 * time.Minute); !at.After(from.Add(2 * time.Hour)); at = at.Add(15 * time.Minute) {
		h.Now = func() time.Time { return at }
		h.Check()
		as := alerts(t, logs.String())
		for _, a := range as[seen:] {
			fired[group(a)] = append(fired[group(a)], at)
			t.Logf("%s, %v after the writes began: %s", at.Format("15:04"), at.Sub(from), a["message"])
		}
		seen = len(as)
	}
	// p1's 50% alert, its 100% (would switch off), and the total budget's 50% ($12.50 of $25,
	// all from p1): each once, on the first check after the estimate crosses it.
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
}
