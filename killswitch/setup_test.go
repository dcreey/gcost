package main

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/*.txt from setup.sh's output")

// The owner's setup, with placeholders for the account and projects.
var ownerArgs = []string{"--billing-account", "BILLING_ACCOUNT", "--guard", "gcost-killswitch-guard", "--create-guard",
	"--projects", "P1,P2,P3,P4,P5,P6,P7,P8", "--project-amount", "10", "--total-amount", "25", "--currency", "USD"}

// fakeGcloud is a gcloud that records its arguments (NUL-separated, one call per line) and
// answers the few reads setup.sh makes. It never reaches Google.
const fakeGcloud = `#!/bin/sh
d=$FAKE_GCLOUD_DIR
n=$(( $(cat "$d/count" 2>/dev/null || echo 0) + 1 ))
echo $n > "$d/count"
for a in "$@"; do printf '%s\0' "$a"; done >> "$d/log"
printf '\n' >> "$d/log"
[ "$(cat "$d/fail-at" 2>/dev/null)" = "$n" ] && { echo "fake failure" >&2; exit 1; }
case "$*" in
"projects describe"*) echo 123456789012 ;;
"run services describe"*) echo https://killswitch-abc-uc.a.run.app ;;
"billing budgets list"*"value(name)"*) printf 'billingAccounts/BILLING_ACCOUNT/budgets/b1\nbillingAccounts/BILLING_ACCOUNT/budgets/b2\n' ;;
"billing budgets list"*) cat "$d/budgets" ;;
esac
exit 0
`

type sandbox struct {
	t   *testing.T
	dir string
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	s := &sandbox{t: t, dir: t.TempDir()}
	os.MkdirAll(filepath.Join(s.dir, "bin"), 0o755)
	if err := os.WriteFile(filepath.Join(s.dir, "bin", "gcloud"), []byte(fakeGcloud), 0o755); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *sandbox) run(args ...string) (string, error) {
	s.t.Helper()
	cmd := exec.Command("sh", append([]string{"setup.sh"}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(s.dir, "bin")+":/usr/bin:/bin", "HOME="+s.dir, "XDG_CONFIG_HOME="+s.dir,
		"CLOUDSDK_CONFIG="+filepath.Join(s.dir, "empty-gcloud-config"), "FAKE_GCLOUD_DIR="+s.dir)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// calls is what the fake gcloud ran, each quoted as setup.sh prints it.
func (s *sandbox) calls() []string {
	b, _ := os.ReadFile(filepath.Join(s.dir, "log"))
	var out []string
	for _, line := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		if line == "" {
			continue
		}
		args := strings.Split(strings.TrimSuffix(line, "\x00"), "\x00")
		out = append(out, "gcloud "+shQuote(args))
	}
	return out
}

var safe = regexp.MustCompile(`^[A-Za-z0-9_./:=@,%+-]+$`)

func shQuote(args []string) string {
	var q []string
	for _, a := range args {
		if !safe.MatchString(a) {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		q = append(q, a)
	}
	return strings.Join(q, " ")
}

// planned is the commands a plan lists, in order.
func planned(out string) []string {
	var cmds []string
	re := regexp.MustCompile(`^   (?:[A-Z_]+=\$\()?(gcloud .*?)\)?$`)
	for _, l := range strings.Split(out, "\n") {
		if m := re.FindStringSubmatch(l); m != nil {
			cmds = append(cmds, m[1])
		}
	}
	return cmds
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if *update {
		os.WriteFile(p, []byte(got), 0o644)
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs from setup.sh's output (go test -run Setup -update to rewrite, then review):\n%s", name, got)
	}
}

func TestSetupPlanRunsNothing(t *testing.T) {
	s := newSandbox(t)
	out, err := s.run(ownerArgs...)
	if err != nil {
		t.Fatal(err, out)
	}
	if c := s.calls(); len(c) != 0 {
		t.Fatalf("a plan ran gcloud: %v", c)
	}
	golden(t, "plan.txt", out)
	for _, want := range []string{"--no-allow-unauthenticated", "--max-instances=1", "KILL_MODE=dry-run", "--credit-types-treatment=exclude-all-credits",
		"'--display-name=gcost-killswitch total'", "--push-auth-service-account=killswitch-invoker@", "--dead-letter-topic=killswitch-dead-letter"} {
		if !strings.Contains(out, want) {
			t.Errorf("the plan lacks %s", want)
		}
	}
	if strings.Contains(out, "projects add-iam-policy-binding gcost-killswitch-guard") {
		t.Error("the service account must get no billing role on the guard project")
	}
}

func TestSetupApplyRunsThePlanInOrder(t *testing.T) {
	s := newSandbox(t)
	plan, _ := s.run(ownerArgs...)
	var budgets strings.Builder
	for _, p := range strings.Split("P1,P2,P3,P4,P5,P6,P7,P8", ",") {
		budgets.WriteString("gcost-killswitch: " + p + "\t10\tUSD\n")
	}
	budgets.WriteString("gcost-killswitch total\t25\tUSD\n")
	os.WriteFile(filepath.Join(s.dir, "budgets"), []byte(budgets.String()), 0o644)
	out, err := s.run(append(ownerArgs, "--apply")...)
	if err != nil {
		t.Fatal(err, out)
	}
	want := planned(plan)
	for i := range want { // the placeholders become what the fake answered
		want[i] = strings.NewReplacer("https://SERVICE_URL", "https://killswitch-abc-uc.a.run.app", "service-PROJECT_NUMBER@", "service-123456789012@").Replace(want[i])
	}
	got := s.calls()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("--apply ran:\n%s\n\nthe plan said:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(out, "Budgets checked") {
		t.Fatalf("output: %s", out)
	}
}

func TestSetupStopsAtTheFirstFailure(t *testing.T) {
	s := newSandbox(t)
	os.WriteFile(filepath.Join(s.dir, "fail-at"), []byte("5"), 0o644)
	out, err := s.run(append(ownerArgs, "--apply")...)
	if err == nil || len(s.calls()) != 5 || !strings.Contains(out, "step 5 failed") {
		t.Fatalf("%v, %d calls\n%s", err, len(s.calls()), out)
	}
}

func TestSetupChecksTheBudgetsItReadsBack(t *testing.T) {
	s := newSandbox(t)
	os.WriteFile(filepath.Join(s.dir, "budgets"), []byte("gcost-killswitch: P1\t100\tUSD\n"), 0o644)
	if out, err := s.run(append(ownerArgs, "--apply")...); err == nil || !strings.Contains(out, "isn't 10 USD") {
		t.Fatalf("a wrong amount must fail: %v\n%s", err, out)
	}
}

// --remove deletes everything setup creates, in reverse order.
func TestSetupRemoveReversesIt(t *testing.T) {
	s := newSandbox(t)
	plan, _ := s.run(ownerArgs...)
	out, err := s.run(append(ownerArgs, "--remove")...)
	if err != nil {
		t.Fatal(err, out)
	}
	golden(t, "remove.txt", out)
	created, removed := resources(planned(plan), "create"), resources(planned(out), "delete")
	if len(created) == 0 || len(created) != len(removed) {
		t.Fatalf("created %v\nremoved %v", created, removed)
	}
	for i, r := range created {
		if removed[len(removed)-1-i] != r {
			t.Fatalf("not reversed: created %v, removed %v", created, removed)
		}
	}
	for _, g := range planned(plan) {
		if strings.Contains(g, "add-iam-policy-binding P") || strings.Contains(g, "accounts add-iam-policy-binding") {
			undo := strings.Replace(g, "add-iam-policy-binding", "remove-iam-policy-binding", 1)
			if !strings.Contains(out, undo) {
				t.Errorf("--remove doesn't undo %s", g)
			}
		}
	}
}

// resources names what create (or delete) commands make, by kind and name, in order.
func resources(cmds []string, verb string) []string {
	var out []string
	re := regexp.MustCompile(`^gcloud ((?:projects|pubsub topics|pubsub subscriptions|artifacts repositories|iam service-accounts|scheduler jobs|run services|billing budgets)) ` + verb + ` (?:http )?(\S+)`)
	for _, c := range cmds {
		if verb == "create" && strings.HasPrefix(c, "gcloud run deploy ") {
			out = append(out, "run services killswitch")
			continue
		}
		if verb == "create" && strings.HasPrefix(c, "gcloud billing budgets create") {
			continue // budgets are deleted by id (found by name): checked below
		}
		m := re.FindStringSubmatch(c)
		if m == nil {
			continue
		}
		name := m[2]
		if m[1] == "iam service-accounts" {
			name = strings.SplitN(name, "@", 2)[0]
		}
		if m[1] == "billing budgets" {
			continue
		}
		out = append(out, m[1]+" "+name)
	}
	return out
}

func TestSetupArmTestAndValidation(t *testing.T) {
	s := newSandbox(t)
	out, _ := s.run(append(ownerArgs, "--arm")...)
	if !strings.Contains(out, "--update-env-vars=KILL_MODE=armed") || len(s.calls()) != 0 {
		t.Fatalf("arm plan: %s", out)
	}
	out, _ = s.run(append(ownerArgs, "--disarm")...)
	if !strings.Contains(out, "KILL_MODE=dry-run") {
		t.Fatalf("disarm: %s", out)
	}
	out, _ = s.run(append(ownerArgs, "--test", "throwaway")...)
	if !strings.Contains(out, "--budget-amount=0.01USD") || !strings.Contains(out, "PROJECTS=P1,P2,P3,P4,P5,P6,P7,P8,throwaway") {
		t.Fatalf("test: %s", out)
	}
	if out, err := s.run(append(ownerArgs, "--test", "P3")...); err == nil {
		t.Fatalf("--test on a real project must refuse: %s", out)
	}
	if out, err := s.run("--billing-account", "B", "--guard", "g", "--projects", "a,g"); err == nil || !strings.Contains(out, "can't be one of") {
		t.Fatalf("guard in the list: %s", out)
	}
	if out, err := s.run("--guard", "g", "--projects", "a"); err == nil || !strings.Contains(out, "billing account is missing") {
		t.Fatalf("no account: %s", out)
	}
	// Settings from the config file.
	cfg := filepath.Join(s.dir, "gcost", "killswitch.env")
	os.MkdirAll(filepath.Dir(cfg), 0o700)
	os.WriteFile(cfg, []byte("KS_BILLING_ACCOUNT=FROM_FILE\nKS_GUARD=g\nKS_PROJECTS=a,b\nKS_CHECK_INTERVAL=1h\n"), 0o600)
	out, err := s.run()
	if err != nil || !strings.Contains(out, "--billing-account=FROM_FILE") || !strings.Contains(out, "'--schedule=0 */1 * * *'") {
		t.Fatalf("config file: %v %s", err, out)
	}
	if len(s.calls()) != 0 {
		t.Fatalf("plans ran gcloud: %v", s.calls())
	}
}

// .gcloudignore lets through every file the service is built from, and nothing else.
func TestGcloudignoreCoversTheBuild(t *testing.T) {
	ign, err := os.ReadFile("../.gcloudignore")
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{}
	for _, l := range strings.Split(string(ign), "\n") {
		if p, ok := strings.CutPrefix(l, "!"); ok && !strings.HasSuffix(p, "/") {
			allowed[p] = true
		}
	}
	out, err := exec.Command("go", "list", "-deps", "-f", `{{if .Module}}{{.Dir}}|{{join .GoFiles ","}}|{{join .EmbedFiles ","}}{{end}}`, ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	root, _ := filepath.Abs("..")
	need := map[string]bool{"go.mod": true}
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.Split(l, "|")
		rel, _ := filepath.Rel(root, parts[0])
		for _, f := range append(strings.Split(parts[1], ","), strings.Split(parts[2], ",")...) {
			if f != "" {
				need[filepath.ToSlash(filepath.Join(rel, f))] = true
			}
		}
	}
	for f := range need {
		if !allowed[f] {
			t.Errorf(".gcloudignore leaves out %s, which the service is built from", f)
		}
	}
	for f := range allowed {
		if !need[f] {
			t.Errorf(".gcloudignore uploads %s, which the service doesn't need", f)
		}
	}
}
