package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The wrapper (setup.sh) is tested against a fake tofu and a fake gcloud that record every call.
// Nothing here reaches Google, and nothing runs the real OpenTofu except TestTofuOffline.

const fakeBin = `#!/bin/sh
d=$FAKE_DIR
me=$(basename "$0")
if [ "$me" = tofu ] && [ "$1" = version ]; then cat "$d/tofu-version" 2>/dev/null || echo "OpenTofu v1.13.1"; exit 0; fi
{ printf '%s' "$me"; for a in "$@"; do printf ' %s' "$a"; done; printf ' |TF_DATA_DIR=%s\n' "${TF_DATA_DIR:-}"; } >> "$d/log"
for a in "$@"; do case $a in init) exit 0 ;; esac; done
if [ "$me" = tofu ]; then
	sub=
	for a in "$@"; do case $a in plan|apply|destroy) sub=$a ;; esac; done
	[ "$(cat "$d/tofu-fail" 2>/dev/null)" = "$sub" ] && { echo "fake tofu failure" >&2; exit 1; }
	[ "$sub" = apply ] && echo '{"version":4}' > "$d/cfg/gcost/killswitch/terraform.tfstate"
fi
exit 0
`

type sandbox struct {
	t   *testing.T
	dir string
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	s := &sandbox{t: t, dir: t.TempDir()}
	for _, d := range []string{"bin", "cfg/gcost"} {
		os.MkdirAll(filepath.Join(s.dir, d), 0o755)
	}
	for _, b := range []string{"tofu", "gcloud"} {
		if err := os.WriteFile(filepath.Join(s.dir, "bin", b), []byte(fakeBin), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s.write("cfg/gcost/killswitch.tfvars", "billing_account = \"BILLING_ACCOUNT\"\nguard = \"guard-p\"\nprojects = [\"p1\", \"p2\"]\nregion = \"us-central1\"\n")
	return s
}

func (s *sandbox) write(rel, content string) {
	os.MkdirAll(filepath.Dir(filepath.Join(s.dir, rel)), 0o755)
	if err := os.WriteFile(filepath.Join(s.dir, rel), []byte(content), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

func (s *sandbox) read(rel string) string {
	b, _ := os.ReadFile(filepath.Join(s.dir, rel))
	return string(b)
}

func (s *sandbox) run(args ...string) (string, error) {
	s.t.Helper()
	cmd := exec.Command("sh", append([]string{"setup.sh"}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(s.dir, "bin")+":/usr/bin:/bin", "HOME="+s.dir,
		"XDG_CONFIG_HOME="+filepath.Join(s.dir, "cfg"), "CLOUDSDK_CONFIG="+filepath.Join(s.dir, "empty-gcloud-config"), "FAKE_DIR="+s.dir)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// calls is what the fakes ran, minus init, one line each.
func (s *sandbox) calls() []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(s.read("log")), "\n") {
		if l != "" && !strings.Contains(l, " init ") {
			out = append(out, l)
		}
	}
	return out
}

func (s *sandbox) last() string {
	c := s.calls()
	if len(c) == 0 {
		s.t.Fatal("nothing ran")
	}
	return c[len(c)-1]
}

func TestWrapperPlanByDefault(t *testing.T) {
	s := newSandbox(t)
	out, err := s.run()
	if err != nil {
		t.Fatal(err, out)
	}
	log := s.read("log")
	cfg := filepath.Join(s.dir, "cfg", "gcost")
	if !strings.Contains(log, "-backend-config=path="+cfg+"/killswitch/terraform.tfstate") {
		t.Errorf("state not kept outside the repo:\n%s", log)
	}
	if !strings.Contains(log, "|TF_DATA_DIR="+cfg+"/killswitch/.terraform") {
		t.Errorf("OpenTofu's working files not kept outside the repo:\n%s", log)
	}
	want := "tofu -chdir=" + mustAbs(t, ".") + "/tofu plan -input=true -var-file=" + cfg + "/killswitch.tfvars -var=mode=dry-run -var=image= -var=test_projects=[] -var=adopt=false"
	if c := s.calls(); len(c) != 1 || !strings.HasPrefix(c[0], want+" |") {
		t.Fatalf("got %q\nwant %q", c, want)
	}
	if strings.Contains(log, "gcloud") || strings.Contains(log, "auto-approve") {
		t.Fatalf("plan ran gcloud or skipped approval:\n%s", log)
	}
}

func mustAbs(t *testing.T, p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestWrapperChecksTofuAndSettings(t *testing.T) {
	s := newSandbox(t)
	s.write("tofu-version", "OpenTofu v1.12.0\n")
	if out, err := s.run(); err == nil || !strings.Contains(out, "OpenTofu 1.13.1 is needed; this is 1.12.0") {
		t.Fatalf("wrong version accepted: %v %s", err, out)
	}
	s.write("tofu-version", "Terraform v1.16.4\n")
	if out, err := s.run(); err == nil || !strings.Contains(out, "this is not OpenTofu") {
		t.Fatalf("terraform accepted: %v %s", err, out)
	}
	s = newSandbox(t)
	os.Remove(filepath.Join(s.dir, "cfg/gcost/killswitch.tfvars"))
	if out, err := s.run(); err == nil || !strings.Contains(out, "no settings file") {
		t.Fatalf("%v %s", err, out)
	}
	if out, err := s.run("--bogus"); err == nil || !strings.Contains(out, "unknown argument") {
		t.Fatalf("%v %s", err, out)
	}
}

// With no state, apply could create a second set of budgets beside the live ones: the wrapper
// refuses unless told it's a first setup (--fresh) or an adoption (--adopt).
func TestWrapperRefusesApplyWithoutState(t *testing.T) {
	for _, action := range []string{"apply", "destroy"} {
		s := newSandbox(t)
		if out, err := s.run(action); err == nil || !strings.Contains(out, "IMPORT.md") || len(s.calls()) != 0 {
			t.Fatalf("%s: %v %s %v", action, err, out, s.calls())
		}
	}
	s := newSandbox(t)
	if out, err := s.run("apply", "--adopt", "--image", "IMG"); err != nil || !strings.Contains(s.last(), "-var=adopt=true") || !strings.Contains(s.last(), "-var=image=IMG") {
		t.Fatalf("adopt: %v %s %v", err, out, s.calls())
	}
	s = newSandbox(t)
	if out, err := s.run("apply", "--fresh"); err != nil || !strings.Contains(s.last(), "tofu/ apply") && !strings.Contains(s.last(), " apply ") {
		t.Fatalf("fresh: %v %s %v", err, out, s.calls())
	}
}

// Mode, image and test projects are remembered only after a successful apply, so a later plain
// apply keeps them, and a plan or a failed apply changes nothing.
func TestWrapperRemembersAfterApply(t *testing.T) {
	s := newSandbox(t)
	if out, err := s.run("apply", "--fresh", "--arm", "--image", "IMG1"); err != nil {
		t.Fatal(err, out)
	}
	if out, err := s.run("apply"); err != nil || !strings.Contains(s.last(), "-var=mode=armed -var=image=IMG1") {
		t.Fatalf("a plain apply after --arm disarmed: %v %s\n%s", err, out, s.last())
	}
	s.run("--disarm") // a plan: not remembered
	if s.run("apply"); !strings.Contains(s.last(), "-var=mode=armed") {
		t.Fatalf("a plan was remembered: %s", s.last())
	}
	s.write("tofu-fail", "apply")
	s.run("apply", "--disarm")
	os.Remove(filepath.Join(s.dir, "tofu-fail"))
	if s.run("plan"); !strings.Contains(s.last(), "-var=mode=armed") {
		t.Fatalf("a failed apply was remembered: %s", s.last())
	}
	if s.run("apply", "--disarm"); !strings.Contains(s.read("cfg/gcost/killswitch/wrapper.tfvars.json"), `"mode": "dry-run"`) {
		t.Fatal(s.read("cfg/gcost/killswitch/wrapper.tfvars.json"))
	}
}

func TestWrapperTestProjects(t *testing.T) {
	s := newSandbox(t)
	out, _ := s.run("apply", "--fresh", "--test", "throwaway1")
	if !strings.Contains(out, "THROWAWAY") || !strings.Contains(s.last(), `-var=test_projects=["throwaway1"]`) {
		t.Fatalf("%s\n%s", out, s.last())
	}
	s.run("apply", "--test", "throwaway2")
	if !strings.Contains(s.last(), `-var=test_projects=["throwaway1","throwaway2"]`) {
		t.Fatal(s.last())
	}
	s.run("apply", "--test", "throwaway2") // already there
	s.run("apply", "--remove-test", "throwaway1")
	if !strings.Contains(s.last(), `-var=test_projects=["throwaway2"]`) {
		t.Fatal(s.last())
	}
	s.run("apply", "--remove-test", "throwaway2")
	if !strings.Contains(s.last(), `-var=test_projects=[]`) {
		t.Fatal(s.last())
	}
}

func TestWrapperBuild(t *testing.T) {
	s := newSandbox(t)
	out, err := s.run("--build")
	if err != nil {
		t.Fatal(err, out)
	}
	c := s.calls()
	if len(c) != 2 {
		t.Fatalf("%q", c)
	}
	build := regexp.MustCompile(`^gcloud builds submit --project=guard-p --region=us-central1 --default-buckets-behavior=regional-user-owned-bucket --pack=image=(us-central1-docker\.pkg\.dev/guard-p/cloud-run-source-deploy/killswitch:[0-9a-f]{12}(-dirty-[0-9]+)?),env=GOOGLE_BUILDABLE=\./killswitch --quiet \. \|`)
	m := build.FindStringSubmatch(c[0])
	if m == nil {
		t.Fatalf("build: %s", c[0])
	}
	if !strings.Contains(c[1], " plan ") || !strings.HasSuffix(c[1], "-var=image="+m[1]+" |TF_DATA_DIR="+filepath.Join(s.dir, "cfg/gcost/killswitch/.terraform")) {
		t.Fatalf("the plan doesn't use the built image (the last -var wins): %s", c[1])
	}
}

// A first setup with --build: what the build needs first (targeted), then the build, then the
// rest with the new image.
func TestWrapperFreshBuild(t *testing.T) {
	s := newSandbox(t)
	out, err := s.run("apply", "--fresh", "--build")
	if err != nil {
		t.Fatal(err, out)
	}
	c := s.calls()
	if len(c) != 3 || !strings.Contains(c[0], " apply ") ||
		!strings.Contains(c[0], "-target=google_project.guard -target=google_billing_project_info.guard -target=google_project_service.api -target=google_artifact_registry_repository.images") ||
		!strings.HasPrefix(c[1], "gcloud builds submit ") || !strings.Contains(c[2], " apply ") || strings.Contains(c[2], "-target") ||
		!strings.Contains(c[2], "-var=image=us-central1-docker.pkg.dev/guard-p/") {
		t.Fatalf("%q", c)
	}
	// With state, --build is just build then apply.
	os.Remove(filepath.Join(s.dir, "log"))
	s.run("apply", "--build")
	if c := s.calls(); len(c) != 2 || !strings.HasPrefix(c[0], "gcloud builds submit ") {
		t.Fatalf("%q", c)
	}
}

// Refusals come before anything is built or uploaded.
func TestWrapperRefusesBeforeBuilding(t *testing.T) {
	s := newSandbox(t)
	if out, err := s.run("apply", "--build"); err == nil || !strings.Contains(out, "No state") || len(s.calls()) != 0 {
		t.Fatalf("%v %s %q", err, out, s.calls())
	}
	if out, err := s.run("apply", "--adopt", "--build"); err == nil || !strings.Contains(out, "build after the import") || len(s.calls()) != 0 {
		t.Fatalf("%v %s %q", err, out, s.calls())
	}
}

func TestWrapperDestroy(t *testing.T) {
	s := newSandbox(t)
	s.run("apply", "--fresh")
	if out, err := s.run("destroy"); err != nil || !strings.Contains(s.last(), " destroy -input=true ") || strings.Contains(s.read("log"), "auto-approve") {
		t.Fatalf("%v %s %s", err, out, s.last())
	}
}

// --- The OpenTofu configuration: the safety rules, checked in its text (no HCL parser in the
// standard library), so they hold whether or not tofu is installed. ---

func hcl(t *testing.T) string {
	t.Helper()
	var all strings.Builder
	files, _ := filepath.Glob("tofu/*.tf")
	if len(files) < 5 {
		t.Fatalf("tofu files: %v", files)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		all.Write(b)
		all.WriteString("\n")
	}
	return all.String()
}

// blocks returns each `resource "TYPE" "NAME" {...}` with its body, by "TYPE.NAME".
func blocks(src string) map[string]string {
	out := map[string]string{}
	re := regexp.MustCompile(`(?m)^resource "([a-z0-9_]+)" "([a-z0-9_]+)" \{$`)
	locs := re.FindAllStringSubmatchIndex(src, -1)
	for i, l := range locs {
		end := len(src)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		body := src[l[1]:end]
		if j := strings.Index(body, "\n}\n"); j >= 0 {
			body = body[:j]
		}
		out[src[l[2]:l[3]]+"."+src[l[4]:l[5]]] = body
	}
	return out
}

func TestTofuSafetyRules(t *testing.T) {
	src := hcl(t)
	rs := blocks(src)
	if len(rs) < 20 {
		t.Fatalf("found only %d resources", len(rs))
	}
	nonComment := regexp.MustCompile(`(?m)^\s*#.*$`).ReplaceAllString(src, "")

	// The guard is never on the service's list.
	if !strings.Contains(src, "condition     = !contains(var.projects, var.guard)") || !strings.Contains(src, "condition     = !contains(var.test_projects, var.guard)") {
		t.Error("the variables don't refuse the guard as a target")
	}
	if !strings.Contains(src, `{ name = "PROJECTS", value = join(",", local.targets) }`) || !strings.Contains(src, "targets    = concat(var.projects, var.test_projects)") {
		t.Error("PROJECTS isn't built from the validated lists only")
	}
	// Not public: no allUsers / allAuthenticatedUsers anywhere; the only invoker is the invoker SA.
	for _, m := range []string{"allUsers", "allAuthenticatedUsers"} {
		if strings.Contains(nonComment, m) {
			t.Errorf("%s granted", m)
		}
	}
	if inv := rs["google_cloud_run_v2_service_iam_member.invoker"]; !strings.Contains(inv, `member   = "serviceAccount:${google_service_account.invoker.email}"`) {
		t.Errorf("invoker grant: %s", inv)
	}
	if strings.Count(src, `"roles/run.invoker"`) != 1 {
		t.Error("run.invoker granted more than once")
	}
	svc := rs["google_cloud_run_v2_service.killswitch"]
	for _, want := range []string{"max_instance_count = 1", "min_instance_count = 0", "cpu_idle = true", "max_instance_request_concurrency = 1"} {
		if !strings.Contains(strings.Join(strings.Fields(svc), " "), want) {
			t.Errorf("the service lacks %q", want)
		}
	}
	if strings.Contains(svc, "ingress") && !strings.Contains(svc, "INGRESS_TRAFFIC_ALL") {
		t.Log("ingress set") // ingress doesn't make it public; IAM does
	}
	// Every budget counts cost before credits.
	n := 0
	for name, body := range rs {
		if strings.HasPrefix(name, "google_billing_budget.") {
			n++
			if !strings.Contains(body, `credit_types_treatment = "EXCLUDE_ALL_CREDITS"`) {
				t.Errorf("%s doesn't exclude credits", name)
			}
			if !strings.Contains(body, "provider        = google.budgets") {
				t.Errorf("%s doesn't bill the Budget API to the guard", name)
			}
			if !strings.Contains(body, "precondition") {
				t.Errorf("%s has no adoption precondition (a missing budget ID would create a duplicate)", name)
			}
		}
	}
	if n != 2 {
		t.Errorf("%d budget resources, want 2 (per project, total)", n)
	}
	// Grants: additive only, project-scoped, except Billing Account Viewer.
	for name, body := range rs {
		typ := strings.SplitN(name, ".", 2)[0]
		switch {
		case strings.HasSuffix(typ, "_iam_binding"), strings.HasSuffix(typ, "_iam_policy"):
			t.Errorf("%s is authoritative: it would remove other grants", name)
		case strings.HasPrefix(typ, "google_organization_"), strings.HasPrefix(typ, "google_folder_"):
			t.Errorf("%s isn't project-scoped", name)
		case typ == "google_billing_account_iam_member":
			if !strings.Contains(body, `role               = "roles/billing.viewer"`) {
				t.Errorf("%s: only Billing Account Viewer is allowed on the account", name)
			}
		case typ == "google_project_iam_member":
			if !strings.Contains(body, "project  = each.value.project") || !strings.Contains(body, "for_each = local.grants") {
				t.Errorf("%s isn't limited to the listed projects", name)
			}
		}
	}
	if !strings.Contains(src, `roles      = ["roles/billing.projectManager", "roles/browser", "roles/monitoring.viewer"]`) {
		t.Error("project roles changed: update README, Permissions, and this test")
	}
	// The guard project keeps its billing link: google_project.billing_account isn't computed,
	// so leaving it out would plan an unlink.
	if g := rs["google_project.guard"]; !strings.Contains(g, "billing_account = var.billing_account") || !strings.Contains(g, `deletion_policy = "ABANDON"`) {
		t.Errorf("google_project.guard must set billing_account and be abandoned on destroy: %s", g)
	}
	if g := rs["google_billing_project_info.guard"]; !strings.Contains(g, `deletion_policy = "ABANDON"`) || !strings.Contains(g, "count           = var.create_guard ? 0 : 1") {
		t.Errorf("google_billing_project_info.guard: %s", g)
	}
	// Disabling an API on destroy could break other things in the guard project.
	for name, body := range rs {
		if strings.HasPrefix(name, "google_project_service.") && !strings.Contains(body, "disable_on_destroy = false") {
			t.Errorf("%s disables its API on destroy", name)
		}
	}
}

// Every resource the gcloud setup made has an import block; only the new ones don't.
func TestTofuImportsCoverTheLiveSetup(t *testing.T) {
	src := hcl(t)
	newOnes := map[string]bool{"google_project_service.error_reporting": true, "google_monitoring_notification_channel.email": true}
	for name := range blocks(src) {
		target := regexp.MustCompile(`to += ` + regexp.QuoteMeta(name) + `(\[|\n)`)
		if !newOnes[name] && !target.MatchString(src) {
			t.Errorf("%s has no import block", name)
		}
		if newOnes[name] && target.MatchString(src) {
			t.Errorf("%s is new; it can't be imported", name)
		}
	}
	if strings.Count(src, "for_each = local.adopt_") < 15 {
		t.Error("import blocks must be gated by adopt (they fail on a fresh setup)")
	}
}

// tofu fmt needs no providers; init, validate and test need the pinned provider from a local
// mirror (GCOST_TOFU_MIRROR, as CI sets). Every provider in the tests is a mock.
func TestTofuOffline(t *testing.T) {
	if _, err := exec.LookPath("tofu"); err != nil {
		t.Skip("tofu isn't installed")
	}
	if out, _ := exec.Command("tofu", "version").Output(); !strings.HasPrefix(string(out), "OpenTofu v1.13.1") {
		t.Skipf("not the pinned OpenTofu: %s", firstLine(out))
	}
	if out, err := exec.Command("tofu", "-chdir=tofu", "fmt", "-check", "-recursive").CombinedOutput(); err != nil {
		t.Fatalf("tofu fmt -check: %v\n%s", err, out)
	}
	// The provider comes from a local mirror made before the tests (CI: "Mirror the pinned
	// OpenTofu provider"; locally: tofu -chdir=killswitch/tofu providers mirror DIR). init installs
	// only from it, and -lockfile=readonly checks it against the lock file's checksums. Nothing here
	// uses the network: the tripwire (TestMain) and a dead proxy block it.
	mirror := os.Getenv("GCOST_TOFU_MIRROR")
	if mirror == "" {
		t.Skip("set GCOST_TOFU_MIRROR to a provider mirror (tofu providers mirror DIR) to run tofu init, validate and test")
	}
	if _, err := os.Stat(filepath.Join(mirror, "registry.opentofu.org", "hashicorp", "google")); err != nil {
		t.Fatalf("GCOST_TOFU_MIRROR=%s has no hashicorp/google: %v", mirror, err)
	}
	cli := filepath.Join(t.TempDir(), "tofu.rc")
	if err := os.WriteFile(cli, []byte(fmt.Sprintf("provider_installation {\n  filesystem_mirror {\n    path = %q\n  }\n}\n", mirror)), 0o644); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "TF_DATA_DIR="+t.TempDir(), "TF_CLI_CONFIG_FILE="+cli, "TF_PLUGIN_CACHE_DIR=",
		"GOOGLE_APPLICATION_CREDENTIALS=/nonexistent", "GOOGLE_OAUTH_ACCESS_TOKEN=", "CLOUDSDK_CONFIG="+t.TempDir(),
		"HTTPS_PROXY=http://127.0.0.1:9", "HTTP_PROXY=http://127.0.0.1:9")
	for _, args := range [][]string{{"init", "-backend=false", "-input=false", "-lockfile=readonly"}, {"validate"}, {"test"}} {
		cmd := exec.Command("tofu", append([]string{"-chdir=tofu"}, args...)...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tofu %s: %v\n%s", args[0], err, out)
		}
	}
}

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
