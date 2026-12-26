package integration

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dcreey/gcost/internal/ledger"
)

// The PATH wrapper, end to end: docs/wrapper.md's snippet makes the scripts (gcloud and gsutil:
// gcost before, the real tool, gcost after) in $GCOST_HOME/wrapper/bin, and every test runs real
// shell lines (/bin/sh) with them first on PATH and the fake gcloud behind them, as Claude's Bash
// does after the SessionStart hook. Stdin is a pipe, never a terminal, as in an agent's shell.

// docBlock returns docs/wrapper.md's sh code block that starts with first.
func docBlock(t *testing.T, first string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "docs", "wrapper.md"))
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(string(b), "```sh\n"+first)
	if i < 0 {
		t.Fatalf("no docs/wrapper.md block starting %q", first)
	}
	block := string(b)[i+6:]
	return block[:strings.Index(block, "```")]
}

// writeScripts runs the doc's snippet, with only its folder changed, and checks that the
// gcloud script it makes is the one the doc shows.
func writeScripts(t *testing.T, e *env, dir string) {
	t.Helper()
	snippet := docBlock(t, `D="$HOME/Library/Application Support/gcost/wrapper/bin"`)
	first, rest, _ := strings.Cut(snippet, "\n")
	_ = first
	cmd := exec.Command("/bin/sh", "-c", "D='"+dir+"'\n"+rest)
	cmd.Env = append(e.environ(), "PATH="+bin+":/usr/bin:/bin")
	if out, err := cmd.CombinedOutput(); err != nil || len(out) > 0 {
		t.Fatalf("docs/wrapper.md snippet: %v %s", err, out)
	}
	shown := docBlock(t, "#!/bin/sh\nreal='/opt/homebrew/bin/gcloud'")
	shown = strings.Replace(shown, "/opt/homebrew/bin/gcloud", filepath.Join(bin, "gcloud"), 1)
	if got, _ := os.ReadFile(filepath.Join(dir, "gcloud")); string(got) != shown {
		t.Fatalf("the snippet's script isn't the doc's:\n%s\n---\n%s", got, shown)
	}
}

func wrapEnv(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	e.bucket("arch", "ARCHIVE", "us-central1", "region", 7)
	e.objects("arch", 0, 0)
	dir := filepath.Join(e.home, "wrapper", "bin")
	writeScripts(t, e, dir)
	e.vars["PATH"] = dir + ":" + bin + ":/usr/bin:/bin"
	return e, dir
}

// sh runs a shell line in the work folder with the test's environment.
func (e *env) sh(line, stdin string) (int, string, string) {
	e.t.Helper()
	cmd := exec.Command("/bin/sh", "-c", line)
	cmd.Dir, cmd.Env, cmd.Stdin = e.work, e.environ(), strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return code, out.String(), errb.String()
}

// held is the ledger's entries other than requests: what counts or counted.
func (e *env) held() []ledger.Entry {
	var out []ledger.Entry
	for _, x := range e.entries() {
		if x.State != ledger.Requested && x.State != ledger.Approved {
			out = append(out, x)
		}
	}
	return out
}

var requestID = regexp.MustCompile(`gcost approve ([0-9a-f]{6,8})`)

// approveAtTerminal runs `gcost approve <id>` on a pseudo-terminal (script(1)), as the person
// would in their own terminal, and answers the prompt.
func (e *env) approveAtTerminal(id, answer string, extra ...string) (int, string) {
	e.t.Helper()
	return e.atTerminal(filepath.Join(bin, "gcost")+" approve "+id, answer, extra...)
}

// atTerminal runs a shell line on a pseudo-terminal and answers the first [y/N] prompt.
func (e *env) atTerminal(line, answer string, extra ...string) (int, string) {
	e.t.Helper()
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		cmd = exec.Command("script", "-q", "/dev/null", "/bin/sh", "-c", line)
	} else {
		cmd = exec.Command("script", "-qec", "/bin/sh -c '"+strings.ReplaceAll(line, "'", `'\''`)+"'", "/dev/null")
	}
	cmd.Dir, cmd.Env = e.work, append(e.environ(), extra...)
	in, _ := cmd.StdinPipe()
	var out syncBuf
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		e.t.Skip("no script(1) to make a terminal:", err)
	}
	go func() {
		for i := 0; i < 100 && !strings.Contains(out.String(), "[y/N]") && !strings.Contains(out.String(), "refused"); i++ {
			time.Sleep(50 * time.Millisecond)
		}
		io.WriteString(in, answer+"\n")
		time.Sleep(300 * time.Millisecond)
		in.Close()
	}()
	err := cmd.Wait()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	}
	return code, out.String()
}

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *syncBuf) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }

// The case the hook can't price: files made earlier in the same line. The wrapper prices the
// upload when it runs, with the files there.
func TestWrapperSeesFilesMadeEarlierInTheLine(t *testing.T) {
	e, _ := wrapEnv(t)
	code, _, errs := e.sh(`mkdir files && i=0 && while [ $i -lt 40 ]; do : > files/f$i; i=$((i+1)); done && gcloud storage cp -r files gs://arch/`, "")
	if code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	es := e.held()
	if len(es) != 1 || es[0].Files != 40 || es[0].State != ledger.Ran || !strings.Contains(es[0].Command, "gs://arch/") {
		t.Fatalf("%+v", es)
	}
	if r := e.ran(); len(r) != 1 || r[0] != "storage cp -r files gs://arch/" {
		t.Fatalf("ran %q", r)
	}
}

// A folder that holds 3 files and then grows: each call is priced with what's there then.
func TestWrapperFolderThatGrows(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 3, 10)
	code, _, errs := e.sh(`gcloud storage cp -r files gs://arch/a/ && i=0 && while [ $i -lt 500 ]; do : > files/g$i; i=$((i+1)); done && gcloud storage cp -r files gs://arch/b/`, "")
	if code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	es := e.held()
	if len(es) != 2 || es[0].Files != 3 || es[1].Files != 503 || es[1].Expected < 100*es[0].Expected {
		t.Fatalf("%+v", es)
	}
}

// Variables, $(...) and cd: the wrapper sees the values.
func TestWrapperSeesVariablesAndCd(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("job/photos", 7, 10)
	os.WriteFile(filepath.Join(e.work, "job", "bucket.txt"), []byte("arch\n"), 0o644)
	code, _, errs := e.sh(`cd job && B=$(cat bucket.txt); gcloud storage cp -r "$(ls -d pho*)" gs://$B/ 2>&1 | tail -3`, "")
	if code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	es := e.held()
	if len(es) != 1 || es[0].Files != 7 || es[0].Command != "gcloud storage cp -r photos gs://arch/" {
		t.Fatalf("%+v", es)
	}
}

// A loop: each call is checked against what's been spent so far, and the budget stops it.
func TestWrapperBudgetStopsALoop(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 200, 1000) // 200 Archive writes: about $0.01 a run
	e.vars["GCOST_BUDGET"] = "0.035/day"
	code, out, errs := e.sh(`for i in 1 2 3 4 5 6; do gcloud storage cp -r files gs://arch/d$i/; echo "run $i: $?"; done`, "")
	if code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	for i, want := range []string{"0", "0", "0", "6", "6", "6"} {
		if !strings.Contains(out, "run "+string(rune('1'+i))+": "+want+"\n") {
			t.Fatalf("run %d isn't %s:\n%s\n%s", i+1, want, out, errs)
		}
	}
	if r := e.ran(); len(r) != 3 {
		t.Fatalf("ran %q", r)
	}
	if day := window(spendJSON(t, e), "day"); day.Expected > 0.035 || day.Commands != 3 {
		t.Fatalf("%+v", day)
	}
}

// A script file that calls gcloud goes through the wrapper too (it inherits PATH).
func TestWrapperSeesScripts(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 5, 10)
	os.WriteFile(filepath.Join(e.work, "up.sh"), []byte("#!/bin/sh\nset -e\ngcloud storage cp -r files gs://arch/\ngsutil -m cp -R files gs://arch/again/\n"), 0o755)
	if code, _, errs := e.sh(`./up.sh`, ""); code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	es := e.held()
	if len(es) != 2 || es[0].Files != 5 || es[1].Files != 5 || es[1].Command != "gcloud storage cp -r files gs://arch/again/" {
		t.Fatalf("%+v", es)
	}
	if r := e.ran(); len(r) != 2 || r[1] != "gsutil -m cp -R files gs://arch/again/" {
		t.Fatalf("ran %q", r)
	}
}

// Over budget with no terminal: gcloud never starts, and the agent is told what it costs and how
// the person approves it. The person approves at a terminal; the command runs once; again, it's
// refused.
func TestWrapperApprovalRunsOnce(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 200, 1000)
	e.vars["GCOST_BUDGET"] = "0.005/day"
	line := `gcloud storage cp -r files gs://arch/`
	code, _, errs := e.sh(line, "")
	m := requestID.FindStringSubmatch(errs)
	if code != 6 || m == nil || len(e.ran()) != 0 {
		t.Fatalf("%d ran %q\n%s", code, e.ran(), errs)
	}
	for _, w := range []string{"command:   gcloud storage cp -r files gs://arch/", "expected:  $0.01", "worst case:", "goes over your budget", "the person (not an agent)"} {
		if !strings.Contains(errs, w) {
			t.Errorf("no %q in:\n%s", w, errs)
		}
	}
	// Asking again gives the same request, not a second one.
	if _, _, errs2 := e.sh(line, ""); !strings.Contains(errs2, "gcost approve "+m[1]) {
		t.Errorf("a second request:\n%s", errs2)
	}
	// No: nothing changes.
	if c, out := e.approveAtTerminal(m[1], "n"); c != 3 || !strings.Contains(out, "not approved") {
		t.Fatalf("no: %d %s", c, out)
	}
	if c, out := e.approveAtTerminal(m[1], "y"); c != 0 || !strings.Contains(out, "Approved: hold") {
		t.Fatalf("yes: %d %s", c, out)
	}
	if code, _, errs := e.sh(line, ""); code != 0 || len(e.ran()) != 1 {
		t.Fatalf("approved run: %d %s", code, errs)
	}
	es := e.held()
	if len(es) != 1 || es[0].State != ledger.Ran || !es[0].OverOK {
		t.Fatalf("one approved hold, used: %+v", es)
	}
	if code, _, _ := e.sh(line, ""); code != 6 || len(e.ran()) != 1 {
		t.Fatalf("second run after one approval: %d", code)
	}
}

// An approval lapses when the command grows: more files than were approved.
func TestWrapperApprovalLapsesWhenFilesGrow(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 200, 1000)
	e.vars["GCOST_BUDGET"] = "0.005/day"
	_, _, errs := e.sh(`gcloud storage cp -r files gs://arch/`, "")
	m := requestID.FindStringSubmatch(errs)
	if m == nil {
		t.Fatal(errs)
	}
	if c, out := e.approveAtTerminal(m[1], "y"); c != 0 {
		t.Fatalf("%d %s", c, out)
	}
	e.files("files", 300, 1000) // 100 more
	code, _, errs := e.sh(`gcloud storage cp -r files gs://arch/`, "")
	m2 := requestID.FindStringSubmatch(errs)
	if code != 6 || m2 == nil || m2[1] == m[1] || len(e.ran()) != 0 {
		t.Fatalf("%d %s", code, errs)
	}
}

// A hold gcost estimate placed for 3 files doesn't cover the upload once the folder holds 500:
// the wrapper prices it again and holds the difference.
func TestWrapperStaleHoldNotAdopted(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 3, 10)
	if code, _, errs := e.gcost("", "estimate", "cp", "-r", "files", "gs://arch/"); code != 0 {
		t.Fatal(errs)
	}
	e.files("files", 500, 10)
	if code, _, errs := e.sh(`gcloud storage cp -r files gs://arch/`, ""); code != 0 {
		t.Fatal(code, errs)
	}
	es := e.held()
	if len(es) != 2 || es[1].Source != ledger.Wrapper || es[1].Files != 500 || es[1].Expected < 100*es[0].Expected {
		t.Fatalf("%+v", es)
	}
	// The same, priced once and unchanged: adopted, counted once.
	e.files("same", 3, 10)
	e.gcost("", "estimate", "cp", "-r", "same", "gs://arch/")
	e.sh(`gcloud storage cp -r same gs://arch/`, "")
	if n := len(e.held()); n != 3 {
		t.Fatalf("not adopted: %d holds", n)
	}
}

// gcloud's own flags reach it unchanged: gcost reads no flags after --shim gcloud.
func TestWrapperLeavesGcloudFlagsAlone(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 200, 1000)
	e.vars["GCOST_BUDGET"] = "0.005/day"
	if code, _, _ := e.sh(`gcloud info --location us --json --yes`, ""); code != 0 {
		t.Fatal(code)
	}
	if r := e.ran(); len(r) != 1 || r[0] != "info --location us --json --yes" {
		t.Fatalf("ran %q", r)
	}
	for _, l := range []string{`gcloud storage cp --quiet -r files gs://arch/`, `gcloud storage cp --yes -r files gs://arch/`} {
		if code, _, errs := e.sh(l, ""); code != 6 || len(e.ran()) != 1 {
			t.Fatalf("%s: %d %s", l, code, errs)
		}
	}
	// A flag gcost doesn't know, before a plain word: it may take the word, so the cost is unknown.
	delete(e.vars, "GCOST_BUDGET")
	if code, _, errs := e.sh(`gcloud storage cp --new-flag files gs://arch/`, ""); code != 6 || !strings.Contains(errs, "--new-flag files") {
		t.Fatalf("unclear flag: %d %s", code, errs)
	}
}

// Stdin reaches the real gcloud: an approved `cp -` (its source is stdin, so its cost is unknown).
func TestWrapperPassesStdinWhenApproved(t *testing.T) {
	e, _ := wrapEnv(t)
	line := `printf 'hello from a pipe' | gcloud storage cp - gs://arch/hello.txt`
	_, _, errs := e.sh(line, "")
	m := requestID.FindStringSubmatch(errs)
	if m == nil || !strings.Contains(errs, "`-` (stdin)") {
		t.Fatal(errs)
	}
	if c, out := e.approveAtTerminal(m[1], "y"); c != 0 {
		t.Fatalf("%d %s", c, out)
	}
	if code, _, errs := e.sh(line, ""); code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	if b, _ := os.ReadFile(filepath.Join(e.fake, "stdin")); string(b) != "hello from a pipe" {
		t.Fatalf("stdin %q", b)
	}
}

// An agent can't approve its own request: no terminal, or an agent's environment, is refused,
// and the hook asks about any line that runs `gcost approve`.
func TestWrapperAgentCantApprove(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 200, 1000)
	e.vars["GCOST_BUDGET"] = "0.005/day"
	_, _, errs := e.sh(`gcloud storage cp -r files gs://arch/`, "")
	m := requestID.FindStringSubmatch(errs)
	if m == nil {
		t.Fatal(errs)
	}
	if code, _, errs := e.sh("gcost approve "+m[1], "y\n"); code != 3 || !strings.Contains(errs, "no terminal") {
		t.Fatalf("no terminal: %d %s", code, errs)
	}
	if code, _, errs := e.sh("echo y | CLAUDECODE=1 gcost approve "+m[1], ""); code != 3 || !strings.Contains(errs, "agent's shell") {
		t.Fatalf("agent env: %d %s", code, errs)
	}
	if c, out := e.approveAtTerminal(m[1], "y", "CLAUDECODE=1"); c != 3 || !strings.Contains(out, "agent's shell") {
		t.Fatalf("agent env on a terminal: %d %s", c, out)
	}
	// No flag, variable or other gcost command approves it.
	for _, l := range []string{
		`GCOST_OVER_BUDGET=allow gcloud storage cp -r files gs://arch/`,
		`gcost --yes gcloud storage cp -r files gs://arch/`,
		`gcost estimate cp -r files gs://arch/ && gcloud storage cp -r files gs://arch/`,
	} {
		if code, _, errs := e.sh(l, ""); code == 0 {
			t.Errorf("%s: ran: %s", l, errs)
		}
	}
	if len(e.ran()) != 0 {
		t.Fatalf("ran %q", e.ran())
	}
	if d, r := e.hook(false, "s", "", "gcost approve "+m[1], nil); d != "ask" || !strings.Contains(r, "Only the person approves") {
		t.Fatalf("hook: %s %s", d, r)
	}
}

// gcost stops counting local files at a limit (1,000,000, or GCOST_MAX_LOCAL_FILES); past it
// the count is unknown, and the command never passes at the partial count.
func TestWrapperCountingLimitNeverPasses(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 50, 10)
	e.vars["GCOST_MAX_LOCAL_FILES"] = "20"
	code, _, errs := e.sh(`gcloud storage cp -r files gs://arch/`, "")
	if code != 6 || !strings.Contains(errs, "past the first") || !strings.Contains(errs, "not a bound") || len(e.ran()) != 0 {
		t.Fatalf("%d %s", code, errs)
	}
}

// Exit codes come back as gcloud's, and the hold records them.
func TestWrapperExitCodes(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 3, 10)
	e.exitCode(7)
	code, _, _ := e.sh(`gcloud storage cp -r files gs://arch/`, "")
	if code != 7 {
		t.Fatalf("exit %d", code)
	}
	if es := e.held(); len(es) != 1 || es[0].State != ledger.Failed || es[0].Exit == nil || *es[0].Exit != 7 {
		t.Fatalf("%+v", es)
	}
	if code, _, _ := e.sh(`gcloud config list --format=json; gcloud info`, ""); code != 7 {
		t.Fatalf("pass-through exit %d", code)
	}
}

// startScript starts the wrapper's gcloud script in its own process group, and waits until the
// fake gcloud has started.
func (e *env) startScript(dir string, args ...string) *exec.Cmd {
	e.t.Helper()
	os.Remove(filepath.Join(e.fake, "started"))
	os.Remove(filepath.Join(e.fake, "signals"))
	cmd := exec.Command(filepath.Join(dir, "gcloud"), args...)
	cmd.Dir, cmd.Env = e.work, e.environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(filepath.Join(e.fake, "started")); err == nil {
			return cmd
		}
		time.Sleep(50 * time.Millisecond)
	}
	e.t.Fatal("gcloud never started")
	return nil
}

func exitOf(cmd *exec.Cmd) int {
	cmd.Wait()
	return cmd.ProcessState.ExitCode()
}

// Signals: Ctrl-C or SIGTERM to the process group stops gcloud, and the script still records how
// it ended (counted); SIGTERM to the script alone lets gcloud finish, then records it; after
// SIGKILL the hold stays open and keeps counting.
func TestWrapperSignals(t *testing.T) {
	e, dir := wrapEnv(t)
	e.files("files", 3, 10)
	sleep := filepath.Join(e.fake, "sleep")
	cp := []string{"storage", "cp", "-r", "files", "gs://arch/"}
	os.WriteFile(sleep, []byte("20"), 0o644)
	for i, c := range []struct {
		sig  syscall.Signal
		code int
		got  string
	}{{syscall.SIGINT, 130, "interrupt"}, {syscall.SIGTERM, 143, "terminated"}} {
		cmd := e.startScript(dir, cp...)
		syscall.Kill(-cmd.Process.Pid, c.sig)
		if code := exitOf(cmd); code != c.code {
			t.Fatalf("%v to the group: exit %d", c.sig, code)
		}
		if b, _ := os.ReadFile(filepath.Join(e.fake, "signals")); !strings.Contains(string(b), c.got) {
			t.Fatalf("gcloud got %q", b)
		}
		if es := e.held(); len(es) != i+1 || es[i].State != ledger.Failed || *es[i].Exit != c.code {
			t.Fatalf("%v: %+v", c.sig, es)
		}
	}
	os.WriteFile(sleep, []byte("1"), 0o644)
	cmd := e.startScript(dir, cp...)
	cmd.Process.Signal(syscall.SIGTERM) // the script alone: gcloud finishes
	if code := exitOf(cmd); code != 0 {
		t.Fatalf("SIGTERM to the script: exit %d", code)
	}
	if es := e.held(); len(es) != 3 || es[2].State != ledger.Ran {
		t.Fatalf("%+v", es)
	}
	cmd = e.startScript(dir, cp...)
	cmd.Process.Kill() // SIGKILL: gcost after never runs
	exitOf(cmd)
	time.Sleep(1500 * time.Millisecond) // the orphaned gcloud finishes
	if es := e.held(); len(es) != 4 || es[3].State != ledger.Held {
		t.Fatalf("%+v", es)
	}
	e.setNow(e.now.Add(time.Hour)) // long past the hold's 15 minutes
	if day := window(spendJSON(t, e), "day"); day.Commands != 4 {
		t.Fatalf("the killed run's hold stopped counting: %+v", day)
	}
	// Pass-through: the script execs the real gcloud, so a signal goes straight to it.
	os.WriteFile(sleep, []byte("20"), 0o644)
	cmd = e.startScript(dir, "version")
	cmd.Process.Signal(syscall.SIGHUP)
	if code := exitOf(cmd); code != 129 {
		t.Fatalf("pass-through: exit %d", code)
	}
}

// Two uploads at once each get their own hold, and both settle.
func TestWrapperTwoAtOnce(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("a", 3, 10)
	e.files("b", 5, 10)
	if code, _, errs := e.sh(`gcloud storage cp -r a gs://arch/a/ & gcloud storage cp -r b gs://arch/b/ & wait`, ""); code != 0 {
		t.Fatal(code, errs)
	}
	es := e.held()
	if len(es) != 2 || es[0].State != ledger.Ran || es[1].State != ledger.Ran || es[0].ID == es[1].ID {
		t.Fatalf("%+v", es)
	}
}

// gcost missing, or failing: gcloud never starts. gcost after failing doesn't change gcloud's code.
func TestWrapperWhenGcostFails(t *testing.T) {
	e, dir := wrapEnv(t)
	e.files("files", 3, 10)
	only := t.TempDir()
	for _, n := range []string{"gcloud", "gsutil"} {
		os.Symlink(filepath.Join(bin, n), filepath.Join(only, n))
	}
	e.vars["PATH"] = dir + ":" + only + ":/usr/bin:/bin" // no gcost
	if code, _, _ := e.sh(`gcloud storage cp -r files gs://arch/`, ""); code != 127 || len(e.ran()) != 0 {
		t.Fatalf("no gcost: %d ran %q", code, e.ran())
	}
	if code, _, _ := e.sh(`gcloud version`, ""); code != 127 || len(e.ran()) != 0 {
		t.Fatalf("no gcost, not storage: %d", code)
	}
	// A gcost that fails before: nothing runs. One whose after fails: gcloud's code stands.
	fake := t.TempDir()
	os.WriteFile(filepath.Join(fake, "gcost"), []byte("#!/bin/sh\n[ \"$1\" = after ] && exit 9\n[ -n \"$BEFORE_FAILS\" ] && exit 1\necho abc123\n"), 0o755)
	e.vars["PATH"] = dir + ":" + fake + ":" + only + ":/usr/bin:/bin"
	e.vars["BEFORE_FAILS"] = "1"
	if code, _, _ := e.sh(`gcloud storage cp -r files gs://arch/`, ""); code != 1 || len(e.ran()) != 0 {
		t.Fatalf("before failed: %d ran %q", code, e.ran())
	}
	delete(e.vars, "BEFORE_FAILS")
	e.exitCode(7)
	if code, _, _ := e.sh(`gcloud storage cp -r files gs://arch/`, ""); code != 7 || len(e.ran()) != 1 {
		t.Fatalf("after failed: %d", code)
	}
}

// gcost before prints only the hold id on stdout, nothing for other commands, and never reads
// stdin.
func TestBeforeOutput(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 3, 10)
	if code, out, _ := e.sh(`gcost before gcloud config list`, ""); code != 0 || out != "" {
		t.Fatalf("%d %q", code, out)
	}
	code, out, _ := e.sh(`gcost before gcloud storage cp - gs://arch/x; cat`, "left for gcloud") // asks (exit 6), then cat
	if code != 0 || out != "left for gcloud" {
		t.Fatalf("stdin was read: %d %q", code, out)
	}
	code, out, _ = e.sh(`gcost before gsutil cp -r files gs://arch/`, "")
	if es := e.held(); code != 0 || len(es) != 1 || out != es[0].ID+"\n" {
		t.Fatalf("%d %q %+v", code, out, es)
	}
	if d, r := e.hook(false, "s", "", "gcost after "+e.held()[0].ID+" 1", nil); d != "ask" || !strings.Contains(r, "by hand") {
		t.Fatalf("hook: %s %s", d, r)
	}
}

// Commands that aren't storage pass straight through: same output, stdin, exit code; nothing
// recorded; little time added.
func TestWrapperPassThrough(t *testing.T) {
	e, _ := wrapEnv(t)
	code, out, _ := e.sh(`gcloud version && printf 'abc' | gcloud cat-stdin && gsutil version`, "")
	if code != 0 || out != "Google Cloud SDK (fake)\nabcGoogle Cloud SDK (fake)\n" {
		t.Fatalf("%d %q", code, out)
	}
	if len(e.entries()) != 0 {
		t.Fatalf("recorded %+v", e.entries())
	}
	if r := e.ran(); len(r) != 3 || r[2] != "gsutil version" {
		t.Fatalf("ran %q", r)
	}
	// Time: 20 pass-through calls against 20 direct calls of the fake.
	timeIt := func(cmd string) time.Duration {
		start := time.Now()
		e.sh(`i=0; while [ $i -lt 20 ]; do `+cmd+` version >/dev/null; i=$((i+1)); done`, "")
		return time.Since(start)
	}
	direct, wrapped := timeIt(filepath.Join(bin, "gcloud")), timeIt("gcloud")
	if per := (wrapped - direct) / 20; per > 50*time.Millisecond {
		t.Errorf("the wrapper adds %v a call", per)
	}
	t.Logf("20 calls: direct %v, through the wrapper %v", direct, wrapped)
}

// The wrapper never runs itself: gcost's own lookups go to the real gcloud, and with no real one
// it fails clearly.
func TestWrapperNoRecursion(t *testing.T) {
	e, dir := wrapEnv(t)
	e.files("files", 3, 10)
	if code, _, errs := e.sh(`gcloud storage cp -r files gs://arch/`, ""); code != 0 {
		t.Fatal(code, errs)
	}
	if es := e.entries(); len(es) != 1 {
		t.Fatalf("lookups were recorded: %+v", es)
	}
	if !strings.Contains(strings.Join(e.log(), "\n"), "storage buckets describe gs://arch") {
		t.Fatalf("no lookup reached the real gcloud: %q", e.log())
	}
	// Only the wrapper and gcost on PATH, or GCOST_GCLOUD naming a script: gcost's own lookups
	// never go through the wrapper (they'd place holds, and could loop).
	only := t.TempDir()
	os.Symlink(filepath.Join(bin, "gcost"), filepath.Join(only, "gcost"))
	e.vars["PATH"] = dir + ":" + only + ":/usr/bin:/bin"
	n := len(e.log())
	for _, gc := range []string{"", filepath.Join(dir, "gcloud")} {
		e.vars["GCOST_GCLOUD"] = gc
		e.sh(`gcost estimate --no-hold cp -r files gs://arch/x/`, "")
		if len(e.entries()) != 1 || len(e.log()) != n {
			t.Fatalf("GCOST_GCLOUD=%q: a lookup went through the wrapper: %+v %q", gc, e.entries(), e.log()[n:])
		}
	}
}

// With the wrapper on for the session, the hook leaves gcloud calls to it (counted once), and
// asks about ways around it.
func TestWrapperAndHookCountOnce(t *testing.T) {
	e, dir := wrapEnv(t)
	e.files("files", 3, 10)
	envFile := filepath.Join(t.TempDir(), "claude-env")
	e.vars["CLAUDE_ENV_FILE"] = envFile
	if code, out, errs := e.gcost(`{"session_id":"s1","hook_event_name":"SessionStart","source":"startup"}`, "hook", "--session-start"); code != 0 || out != "" {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	line := `gcloud storage cp -r files gs://arch/`
	// Until Claude's shell has run the env file, the hook prices as before.
	e.vars["PATH"] = bin + ":/usr/bin:/bin"
	if d, _ := e.hook(false, "s1", "", `gcloud storage ls gs://arch`, nil); d != "" || len(e.entries()) != 1 {
		t.Fatalf("priced before the env file ran: %s %+v", d, e.entries())
	}
	os.Remove(filepath.Join(e.home, "ledger.jsonl"))
	// Claude Code runs the env file before each Bash command: the wrapper comes first.
	if _, out, _ := e.sh(`. '`+envFile+`'; . '`+envFile+`'; command -v gcloud; echo "$PATH"`, ""); !strings.HasPrefix(out, filepath.Join(dir, "gcloud")+"\n"+dir+":"+bin) {
		t.Fatalf("PATH after the env file: %s", out)
	}
	if d, r := e.hook(false, "s1", "t1", line, nil); d != "" {
		t.Fatalf("hook: %s %s", d, r)
	}
	if len(e.entries()) != 0 {
		t.Fatalf("the hook placed a hold: %+v", e.entries())
	}
	if code, _, errs := e.sh(`. '`+envFile+`'; `+line, ""); code != 0 {
		t.Fatal(code, errs)
	}
	e.hook(true, "s1", "t1", line, map[string]any{"stdout": ""})
	if es := e.entries(); len(es) != 1 || es[0].Source != ledger.Wrapper {
		t.Fatalf("counted once, by the wrapper: %+v", es)
	}
	// Ways around the wrapper: asked, and priced by the hook when the wrapper won't see them.
	for l, want := range map[string]string{
		filepath.Join(bin, "gcloud") + " storage cp -r files gs://arch/": "by its full path",
		`PATH=/usr/bin:/bin gcloud storage cp -r files gs://arch/`:       "changes PATH",
		`export PATH=/opt/sdk/bin:$PATH; gcloud storage ls gs://arch`:    "changes PATH",
		`env -i gcloud storage cp -r files gs://arch/`:                   "changed environment",
		`command -p gcloud storage cp -r files gs://arch/`:               "command -p",
		`sudo gcloud storage cp -r files gs://arch/`:                     "another user",
		`alias gcloud=/opt/sdk/bin/gcloud`:                               "alias",
		`rm ` + filepath.Join(dir, "gcloud"):                             "wrapper folder",
		`python3 -c 'from google.cloud import storage'`:                  "without gcloud",
		`GCOST_BUDGET=1000/day gcloud storage cp -r files gs://arch/`:    "gcost's own settings",
		`gcost --yes gcloud storage cp -r files gs://arch/`:              "--yes",
	} {
		if d, r := e.hook(false, "s1", "", l, nil); d != "ask" || !strings.Contains(r, want) {
			t.Errorf("%s: %s %s", l, d, r)
		}
	}
	n := len(e.entries())
	e.hook(false, "s1", "", filepath.Join(bin, "gcloud")+" storage cp -r files gs://arch/x/", nil)
	if len(e.entries()) != n+1 {
		t.Error("a full-path call wasn't priced by the hook")
	}
}

// Without the wrapper (never installed for the session, or its links gone), the hook prices as
// before.
func TestHookWithoutTheWrapper(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 3, 10)
	line := `gcloud storage cp -r files gs://arch/`
	e.hook(false, "no-session-start", "", line, nil)
	if len(e.entries()) != 1 {
		t.Fatalf("not priced: %+v", e.entries())
	}
	e.vars["CLAUDE_ENV_FILE"] = filepath.Join(t.TempDir(), "env")
	e.gcost(`{"session_id":"s2"}`, "hook", "--session-start")
	e.sh(`. '`+e.vars["CLAUDE_ENV_FILE"]+`'`, "")
	os.RemoveAll(filepath.Join(e.home, "wrapper", "bin"))
	e.hook(false, "s2", "", line, nil)
	if len(e.entries()) != 2 {
		t.Fatalf("links gone, not priced: %+v", e.entries())
	}
	// And with no wrapper installed, the session hook adds nothing to PATH.
	b, _ := os.ReadFile(e.vars["CLAUDE_ENV_FILE"])
	e.gcost(`{"session_id":"s3"}`, "hook", "--session-start")
	if b2, _ := os.ReadFile(e.vars["CLAUDE_ENV_FILE"]); len(b2) != len(b) {
		t.Fatalf("env file changed: %q", b2)
	}
}

// With a terminal, the wrapper asks the person there, as gcost always has.
func TestWrapperAsksAtATerminal(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 200, 1000)
	e.vars["GCOST_BUDGET"] = "0.005/day"
	line := `gcloud storage cp -r files gs://arch/`
	if c, out := e.atTerminal(line, "n"); c != 3 || len(e.ran()) != 0 || !strings.Contains(out, "OVER BUDGET") {
		t.Fatalf("no: %d %s", c, out)
	}
	if c, out := e.atTerminal(line, "y"); c != 0 || len(e.ran()) != 1 {
		t.Fatalf("yes: %d %s", c, out)
	}
	if es := e.held(); len(es) != 2 || es[1].State != ledger.Ran || !es[1].OverOK {
		t.Fatalf("%+v", es)
	}
}

// Estimate first (as the agent instructions say), then over GCOST_MAX: the person approves, and
// the approved hold is the one used, once; the estimate's hold is released, not counted twice.
func TestWrapperEstimateThenApprove(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 200, 1000)
	e.vars["GCOST_MAX"] = "0.005"
	e.vars["GCOST_BUDGET"] = "1/day"
	line := `gcloud storage cp -r files gs://arch/`
	if code, _, errs := e.gcost("", "estimate", "cp", "-r", "files", "gs://arch/"); code != 0 {
		t.Fatal(errs)
	}
	code, _, errs := e.sh(line, "")
	m := requestID.FindStringSubmatch(errs)
	if code != 6 || m == nil {
		t.Fatalf("%d %s", code, errs)
	}
	if c, out := e.approveAtTerminal(m[1], "y"); c != 0 {
		t.Fatalf("%d %s", c, out)
	}
	if code, _, errs := e.sh(line, ""); code != 0 || len(e.ran()) != 1 {
		t.Fatalf("approved run: %d %s", code, errs)
	}
	if code, _, _ := e.sh(line, ""); code != 6 || len(e.ran()) != 1 {
		t.Fatalf("second run: %d", code)
	}
	if day := window(spendJSON(t, e), "day"); day.Commands != 1 {
		t.Fatalf("counted %d times", day.Commands)
	}
}

// On a pseudo-terminal in an agent's shell, the wrapper doesn't take a yes: it records a request.
func TestWrapperPromptRefusesAgentShell(t *testing.T) {
	e, _ := wrapEnv(t)
	e.files("files", 200, 1000)
	e.vars["GCOST_BUDGET"] = "0.005/day"
	if c, out := e.atTerminal(`gcloud storage cp -r files gs://arch/`, "y", "CLAUDECODE=1"); c != 6 || len(e.ran()) != 0 || !strings.Contains(out, "gcost approve") {
		t.Fatalf("%d %s", c, out)
	}
}

// The session marker is written only when gcloud and gsutil really are the scripts.
func TestWrapperMarkerOnlyWhenFirst(t *testing.T) {
	e, dir := wrapEnv(t)
	envFile := filepath.Join(t.TempDir(), "env")
	e.vars["CLAUDE_ENV_FILE"] = envFile
	e.gcost(`{"session_id":"s9"}`, "hook", "--session-start")
	marker := filepath.Join(e.home, "wrapper", "sessions", "s9")
	e.vars["PATH"] = bin + ":" + dir + ":/usr/bin:/bin" // the folder there, but behind a real gcloud
	e.sh(`. '`+envFile+`'; gcloud() { :; }; . '`+envFile+`'`, "")
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("marked with a gcloud function in the way")
	}
	e.sh(`. '`+envFile+`'`, "")
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("not marked once the folder is first:", err)
	}
}
