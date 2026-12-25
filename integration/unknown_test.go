package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Inputs gcost can't see make the cost unknown: the hook asks, gating on the worst case, and
// the command counts at its worst case. Everything here runs through `gcost hook` with Claude
// Code's hook JSON, against the fake gcloud.

func unknownEnv(t *testing.T) *env {
	e := newEnv(t)
	e.bucket("arch", "ARCHIVE", "us-central1", "region", 7)
	e.objects("arch", 0, 0)
	e.files("photos", 3, 1<<20)
	return e
}

func mustAsk(t *testing.T, e *env, line string, want ...string) string {
	t.Helper()
	d, r := e.hook(false, "s", "", line, nil)
	if d != "ask" {
		t.Errorf("%s: decision %q, want ask (%s)", line, d, r)
		return r
	}
	for _, w := range want {
		if !strings.Contains(r, w) {
			t.Errorf("%s: reason lacks %q:\n%s", line, w, r)
		}
	}
	return r
}

func mustPass(t *testing.T, e *env, line string) {
	t.Helper()
	if d, r := e.hook(false, "s", "", line, nil); d != "" {
		t.Errorf("%s: decision %q, want none:\n%s", line, d, r)
	}
}

// The live test: 1,000 empty files uploaded to an Archive bucket named in a shell variable,
// after a cd. gcost recorded it as a $0.000005 download (the `2>` of `2>&1` was read as the
// destination, and `files` was looked for in the wrong directory), so a 2¢ budget let it through.
func TestTheLiveUploadToAVariableBucket(t *testing.T) {
	e := unknownEnv(t)
	e.vars["GCOST_BUDGET"] = "0.02/day"
	job := filepath.Join(e.work, "job")
	e.files("job/files", 1000, 0)
	os.WriteFile(filepath.Join(job, "bucket.txt"), []byte("arch\n"), 0o644)
	e.cwd = t.TempDir() // Claude Code's cwd: not where the files are
	for _, line := range []string{
		"cd " + job + " && B=$(cat bucket.txt); gcloud storage cp -r files gs://$B/",
		"cd " + job + " && B=$(cat bucket.txt); gcloud storage cp -r files gs://$B/ 2>&1 | tail -3",
	} {
		r := mustAsk(t, e, line, "gcost can't see what `gs://$B/` is", "worst case", "over budget")
		if strings.Contains(r, "Downloads") || strings.Contains(r, "No local files found") {
			t.Errorf("%s: priced as a download or as no files:\n%s", line, r)
		}
		if !strings.Contains(r, "1,000 one-shot") {
			t.Errorf("%s: didn't find the 1,000 files after the cd:\n%s", line, r)
		}
		es := e.entries()
		last := es[len(es)-1]
		// The files were found, so the worst case is 1,000 writes at the dearest class, Archive: the
		// real bill (about $0.05).
		if last.Expected != last.Worst || last.Worst < 0.05 || last.Worst > 0.06 {
			t.Errorf("%s: recorded expected %v, worst %v; want both at the worst case", line, last.Expected, last.Worst)
		}
	}
}

func TestUnresolvedInputsAsk(t *testing.T) {
	e := unknownEnv(t)
	e.vars["GCOST_MAX"] = "100000" // above any worst case here: the asks below come from the unknown inputs alone
	for line, want := range map[string]string{
		`B=arch; gcloud storage cp -r photos gs://$B`:                "`gs://$B` is",
		`gcloud storage cp -r photos "gs://${BUCKET}/x"`:             "`gs://${BUCKET}/x` is",
		`gcloud storage cp $(ls photos/*.jpg) gs://arch`:             "`$(ls photos/*.jpg)` is",
		`gcloud storage cp "$(ls photos/*.jpg)" gs://arch`:           "`$(ls photos/*.jpg)` is",
		"gcloud storage cp `ls photos/*.jpg` gs://arch":              "`ls photos/*.jpg``",
		`gcloud storage cp -r nothere gs://arch`:                     "`nothere` (not found in " + e.work + ")",
		`gcloud storage cp photos/*.png gs://arch`:                   "`photos/*.png` (not found",
		`echo hi | gcloud storage cp - gs://arch/hi.txt`:             "`-` (stdin)",
		`ls photos/* | gcloud storage cp -I gs://arch`:               "the file list on stdin",
		`cd $D && gcloud storage cp -r photos gs://arch`:             "`photos` (after `cd $D`)",
		`cd "$(mktemp -d)" && gcloud storage cp -r photos gs://arch`: "(after `cd $(mktemp -d)`)",
		`gcloud storage cp -r photos gs://arch --storage-class=$C`:   "`--storage-class=$C`",
		`D=gs://arch; gcloud storage cp -r photos $D/`:               "`$D/` is",
		`gcloud storage rm -r $U`:                                    "`$U` is",
		`gcloud storage cat "$U"`:                                    "`$U` is",
	} {
		mustAsk(t, e, line, want, "so the cost is unknown: worst case")
	}
	// A comment isn't an argument (it once could be read as a local destination), and an
	// apostrophe in one opens no quote.
	e.objects("arch", 0, 0)
	mustAsk(t, e, "# don't run twice\ngcloud storage cp -r nothere gs://arch # the photos", "`nothere` (not found")
	// A loop around a substitution is still a loop.
	mustAsk(t, e, `while true; do out=$(gcloud storage ls gs://arch); sleep 1; done`, "can't tell how many times")
	// No budget is set: the unknown cost still asks (above). With a budget, the check uses the
	// worst case, not the expected one.
	e.vars["GCOST_BUDGET"] = "5/day"
	mustAsk(t, e, `gcloud storage cp -r nothere gs://arch`, "over budget", "checked at its worst case")
}

func TestCdIsFollowed(t *testing.T) {
	e := unknownEnv(t)
	e.files("up/photos", 3, 1<<20)
	elsewhere := filepath.Join(e.work, "elsewhere")
	os.MkdirAll(elsewhere, 0o755)
	e.cwd = elsewhere
	want := e.estimate("cp", "-r", "up/photos", "gs://arch").Expected
	for _, line := range []string{
		`cd ../up && gcloud storage cp -r photos gs://arch`,
		`cd ..; cd up; gcloud storage cp -r photos gs://arch 2>/dev/null`,
		"cd " + filepath.Join(e.work, "up") + " && gcloud storage cp -r ./photos gs://arch",
	} {
		mustPass(t, e, line)
		es := e.entries()
		near(t, line, es[len(es)-1].Expected, want)
	}
	// A cd in a subshell doesn't move the command after it: photos is in the hook's cwd.
	e.cwd = e.work
	mustPass(t, e, `(cd /tmp && ls) && gcloud storage cp -r photos gs://arch`)
	// A cd in a subshell, and the command in the parent's directory, where photos isn't.
	e.cwd = elsewhere
	mustAsk(t, e, `(cd ../up) && gcloud storage cp -r photos gs://arch`, "`photos` (not found in "+elsewhere+")")
}

// Ordinary commands gcost can see still run without a prompt.
func TestResolvableCommandsStaySilent(t *testing.T) {
	e := unknownEnv(t)
	e.object("arch", "old.jpg", "ARCHIVE", 1000, T0.AddDate(-2, 0, 0))
	for _, line := range []string{
		`gcloud storage cp -r photos gs://arch`,
		`gcloud storage cp -r photos gs://arch/ 2>&1 | tail -1`,
		`gcloud storage cp -r photos gs://arch > upload.log`,
		`for f in photos/f00000.jpg photos/f00001.jpg; do gcloud storage cp $f gs://arch; done`,
		`gcloud storage cp gs://arch/old.jpg restored/`,
		`gcloud storage cp gs://arch/old.jpg "./out/$NAME.jpg"`, // a local destination in a variable doesn't change the price
	} {
		mustPass(t, e, line)
	}
}

// A prefix copy: gcost can't count the objects under it without listing, so the expected total
// leaves them out and the worst case is the whole bucket. The gate uses the worst case.
func TestPrefixCopyGatesOnWorst(t *testing.T) {
	e := unknownEnv(t)
	e.bucket("big", "STANDARD", "us-central1", "region", 7)
	e.objects("big", 2_000_000, 4_000_000_000_000)
	e.bucket("small", "STANDARD", "us-central1", "region", 7)
	e.objects("small", 100, 100_000)
	mustAsk(t, e, `gcloud storage cp -r gs://big/2026/ restore/`, "may cost more than $1.00")
	mustPass(t, e, `gcloud storage cp -r gs://small/2026/ restore/`)
	// Within GCOST_MAX, the budget is still checked at the worst case.
	e.vars["GCOST_MAX"] = "100000"
	e.vars["GCOST_BUDGET"] = "5/day"
	mustAsk(t, e, `gcloud storage cp -r gs://big/2026/ restore/`, "over budget", "checked at its worst case")
}

// Through MCP, the unknown cost is asked of the person by elicitation; their yes carries over to
// the hook, which then doesn't ask again.
func TestMCPAsksWhenInputsAreUnknown(t *testing.T) {
	e := unknownEnv(t)
	cmd := "gcloud storage cp -r nothere gs://arch"
	if sc := mcpEstimate(t, e, cmd, decline); sc["hold_id"] != "" {
		t.Fatalf("declined, yet a hold: %v", sc["hold"])
	}
	sc := mcpEstimate(t, e, cmd, accept)
	h := sc["hold"].(map[string]any)
	if sc["hold_id"] == "" || h["approved"] != true {
		t.Fatalf("accepted: %v", h)
	}
	if u, _ := sc["unresolved"].([]any); len(u) != 1 {
		t.Errorf("unresolved: %v", sc["unresolved"])
	}
	mustPass(t, e, cmd)
	// A command substitution is one command with an input gcost can't see, not two commands.
	sc = mcpEstimate(t, e, "gcloud storage cp $(ls photos/*.jpg) gs://arch", decline)
	if sc["hold_id"] != "" {
		t.Fatalf("$(...): declined, yet a hold: %v", sc)
	}
	if u, _ := sc["unresolved"].([]any); len(u) != 1 {
		t.Errorf("$(...): unresolved %v", sc["unresolved"])
	}
}

// gcost estimate places a hold the hook adopts. For a prefix copy, whose expected total leaves out
// the uncounted objects, that hold must not let the worst case past the budget.
func TestEstimateHoldKeepsTheWorstCaseGate(t *testing.T) {
	e := unknownEnv(t)
	e.bucket("mid", "STANDARD", "us-central1", "region", 7)
	e.objects("mid", 1_000_000, 1_000_000)
	e.vars["GCOST_BUDGET"] = "0.02/day"
	code, out, errs := e.gcostDevNull("estimate", "cp", "-r", "gs://mid/2026/", "restore/")
	if strings.Contains(out, "gcost: hold ") {
		t.Fatalf("estimate placed a hold past the budget at the worst case: %d %s %s", code, out, errs)
	}
	mustAsk(t, e, `gcloud storage cp -r gs://mid/2026/ restore/`, "over budget")
}

// The wrapper asks too (in a script, with no terminal, it refuses), and --max-cost compares
// the worst case.
func TestWrapperUnknownInputs(t *testing.T) {
	e := unknownEnv(t)
	code, _, errs := e.gcostDevNull("cp", "-r", "nothere", "gs://arch")
	if code == 0 || !strings.Contains(errs, "gcost can't see what `nothere` (not found") {
		t.Errorf("no terminal: %d %s", code, errs)
	}
	code, _, errs = e.gcostDevNull("--max-cost", "5", "cp", "-r", "nothere", "gs://arch")
	if code == 0 || !strings.Contains(errs, "the worst case (gcost can't see what") {
		t.Errorf("--max-cost: %d %s", code, errs)
	}
	if len(e.ran()) != 0 {
		t.Errorf("ran %v", e.ran())
	}
	if code, _, errs := e.gcostDevNull("--max-cost", "5", "cp", "-r", "photos", "gs://arch"); code != 0 {
		t.Errorf("a command gcost can see: %d %s", code, errs)
	}
}
