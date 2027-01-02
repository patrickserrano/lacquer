package shipped

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/patrickserrano/lacquer/internal/config"
	"github.com/patrickserrano/lacquer/internal/tokens"
	"gopkg.in/yaml.v3"
)

// A project may send its iOS CI test jobs to runners with a label of their
// own ([ci].ios_runner_label), so a second machine can carry that label alone
// and share the testing. What it must never be handed is a release: signing
// and the archive need the identity and the disk of the runner the default
// label names. These tests pin which Mac job asks for which label, with and
// without the setting, and that a job no longer told which Xcode to use by the
// workflow settles that itself before it builds anything.

// macJobUse says which label a Mac job asks for once a project has named one
// for its test jobs.
type macJobUse int

const (
	// testsOnly follows [ci].ios_runner_label.
	testsOnly macJobUse = iota
	// signsOrArchives stays on the default label whatever the manifest says.
	signsOrArchives
	// everyLabel runs once for each label, because it acts on the runner it
	// lands on and every runner needs it.
	everyLabel
)

type macJobKey struct{ file, job string }

// macJobUses is every self-hosted Mac job the iOS profile ships. It is
// exhaustive on purpose: a Mac job added later fails
// TestEveryMacJobAsksForTheRightRunnerLabel until it is listed here, so
// whether it may run on a machine that cannot sign is decided in a diff
// someone reads.
var macJobUses = map[macJobKey]macJobUse{
	{"ci.yml", "lint"}:                  testsOnly,
	{"ci.yml", "build-release"}:         testsOnly,
	{"ci.yml", "test"}:                  testsOnly,
	{"ci.yml", "watch-test"}:            testsOnly,
	{"release.yml", "build-and-deploy"}: signsOrArchives,
	{"cleanup-ci.yml", "cleanup"}:       everyLabel,
}

type labelJob struct {
	RunsOn   any `yaml:"runs-on"`
	Strategy struct {
		FailFast *bool `yaml:"fail-fast"`
		// A matrix is a mapping in some jobs and one fromJSON expression in
		// others (the release job's products), so it is read raw.
		Matrix any `yaml:"matrix"`
	} `yaml:"strategy"`
	Env   map[string]string `yaml:"env"`
	Steps []reuseStep       `yaml:"steps"`
}

// labelLegs is the job's matrix.label list, or nil when it has none.
func (j labelJob) labelLegs() []string {
	m, _ := j.Strategy.Matrix.(map[string]any)
	list, _ := m["label"].([]any)
	var out []string
	for _, v := range list {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}

type labelDoc struct {
	Env  map[string]string   `yaml:"env"`
	Jobs map[string]labelJob `yaml:"jobs"`
}

func iosWorkflowNames(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root(t), "profiles", "ios", "workflows"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".yml" {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		t.Fatal("the iOS profile ships no workflows; this test read the wrong directory")
	}
	return names
}

func parseLabelDoc(t *testing.T, name, rendered string) labelDoc {
	t.Helper()
	var doc labelDoc
	if err := yaml.Unmarshal([]byte(rendered), &doc); err != nil {
		t.Fatalf("rendered %s is not valid YAML: %v", name, err)
	}
	return doc
}

// withRunnerLabel is the watch project (so the generated watch job renders)
// with the test jobs' label set. An empty label leaves the manifest silent.
func withRunnerLabel(label string) *config.Config {
	cfg := watchProject()
	if label != "" {
		cfg.CI.IOSRunnerLabelSetting = &label
	}
	return cfg
}

func macLabels(label string) []any {
	return []any{"self-hosted", "macOS", "ARM64", label}
}

func TestEveryMacJobAsksForTheRightRunnerLabel(t *testing.T) {
	const own = "second-mac"
	for _, tc := range []struct {
		name, label string
	}{
		{"no setting", ""},
		{"the default written out", config.DefaultIOSRunnerLabel},
		{"a label of the project's own", own},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := withRunnerLabel(tc.label)
			custom := cfg.CI.IOSRunnerLabelIsCustom()
			seen := map[macJobKey]bool{}
			for _, file := range iosWorkflowNames(t) {
				doc := parseLabelDoc(t, file, renderIOSWorkflow(t, file, cfg, ""))
				for id, job := range doc.Jobs {
					if !isMacJob(job.RunsOn) {
						// A Linux job must never pick the label up.
						if custom && strings.Contains(strings.Join(flatLabels(job.RunsOn), " "), own) {
							t.Errorf("%s job %s is not a Mac job but asks for the test jobs' label: %v", file, id, job.RunsOn)
						}
						continue
					}
					key := macJobKey{file, id}
					use, listed := macJobUses[key]
					if !listed {
						t.Errorf("%s job %s is a Mac job that macJobUses does not list. Decide whether it only tests (it may follow [ci].ios_runner_label onto a machine that cannot sign) or signs/archives (it stays on %q), and list it.", file, id, config.DefaultIOSRunnerLabel)
						continue
					}
					seen[key] = true
					want := macLabels(config.DefaultIOSRunnerLabel)
					switch {
					case custom && use == testsOnly:
						want = macLabels(own)
					case custom && use == everyLabel:
						want = macLabels("${{ matrix.label }}")
					}
					if !reflect.DeepEqual(job.RunsOn, want) {
						t.Errorf("%s job %s: runs-on = %v; want %v", file, id, job.RunsOn, want)
					}
					// One leg per label, and neither may cancel the other: a
					// label with no runner online would otherwise take the
					// cleanup of every other machine down with it.
					wantMatrix := []string(nil)
					if custom && use == everyLabel {
						wantMatrix = []string{config.DefaultIOSRunnerLabel, own}
						if job.Strategy.FailFast == nil || *job.Strategy.FailFast {
							t.Errorf("%s job %s: strategy.fail-fast must be false, so one label's leg cannot cancel the other's", file, id)
						}
					}
					if got := job.labelLegs(); !reflect.DeepEqual(got, wantMatrix) {
						t.Errorf("%s job %s: matrix.label = %v; want %v", file, id, got, wantMatrix)
					}
				}
			}
			for key := range macJobUses {
				if !seen[key] {
					t.Errorf("macJobUses lists %s job %s, which did not render as a Mac job; remove or rename the entry with the job", key.file, key.job)
				}
			}
		})
	}
}

func flatLabels(runsOn any) []string {
	switch v := runsOn.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, l := range v {
			s, _ := l.(string)
			out = append(out, s)
		}
		return out
	}
	return nil
}

// A project that sets nothing, or writes the default out, gets every workflow
// byte for byte as it was; and naming a label for the test jobs changes three
// files and no other. The release workflow and the nightly timer are among the
// unchanged, so no setting here can move a signing job.
func TestTheRunnerLabelChangesOnlyTheTestAndCleanupWorkflows(t *testing.T) {
	follows := map[string]bool{"ci.yml": true, "cleanup-ci.yml": true}
	for _, file := range iosWorkflowNames(t) {
		silent := renderIOSWorkflow(t, file, withRunnerLabel(""), "")
		if spelled := renderIOSWorkflow(t, file, withRunnerLabel(config.DefaultIOSRunnerLabel), ""); spelled != silent {
			t.Errorf("%s: writing the default label out changed the render; it must be the same bytes as saying nothing", file)
		}
		changed := renderIOSWorkflow(t, file, withRunnerLabel("second-mac"), "") != silent
		if changed != follows[file] {
			t.Errorf("%s: a label for the test jobs changed the render = %v; want %v", file, changed, follows[file])
		}
		if strings.Contains(silent, "matrix.label") {
			t.Errorf("%s: a project with no label of its own renders a label matrix", file)
		}
	}
	// The line every Mac job has always carried, to the byte.
	const line = "    runs-on: [self-hosted, macOS, ARM64, dedicated]\n"
	for file, n := range map[string]int{"ci.yml": 4, "cleanup-ci.yml": 1, "release.yml": 1} {
		if got := strings.Count(renderIOSWorkflow(t, file, withRunnerLabel(""), ""), line); got != n {
			t.Errorf("%s: %d jobs carry %q; want %d", file, got, strings.TrimSpace(line), n)
		}
	}
	if got := renderIOSWorkflow(t, "cleanup-ci.yml", withRunnerLabel(""), ""); !strings.Contains(got, line+"    timeout-minutes: 10\n") {
		t.Error("cleanup-ci.yml: the default render no longer has the runs-on line directly above the job's time limit, so something was added to a project that set nothing")
	}
}

// macCIJobs is the four test jobs of the rendered iOS CI workflow.
func macCIJobs(t *testing.T, cfg *config.Config) map[string]labelJob {
	t.Helper()
	doc := parseLabelDoc(t, "ci.yml", renderIOSCI(t, cfg))
	out := map[string]labelJob{}
	for key, use := range macJobUses {
		if key.file != "ci.yml" || use != testsOnly {
			continue
		}
		job, ok := doc.Jobs[key.job]
		if !ok {
			t.Fatalf("ci.yml has no %s job", key.job)
		}
		out[key.job] = job
	}
	if len(out) != 4 {
		t.Fatalf("found %d test jobs in ci.yml, want 4", len(out))
	}
	return out
}

const toolchainStep = "Verify the toolchain"

var usesXcode = regexp.MustCompile(`\b(xcodebuild|xcrun|simctl|xcodegen|swiftlint|swift)\b`)

// The workflow used to set DEVELOPER_DIR for every job, and a workflow-level
// value overrides the runner's own environment, so a runner on a machine with
// more than one Xcode could not say which one CI should use. Nothing in the
// test jobs may set it from YAML again, call xcode-select, or name an Xcode
// path anywhere but the one fallback.
func TestNoTestJobIsToldWhichXcodeByTheWorkflow(t *testing.T) {
	doc := parseLabelDoc(t, "ci.yml", renderIOSCI(t, watchProject()))
	if v, ok := doc.Env["DEVELOPER_DIR"]; ok {
		t.Errorf("ci.yml sets DEVELOPER_DIR=%s for the whole workflow, which overrides what a runner set for itself", v)
	}
	fallback := `DEVELOPER_DIR="${DEVELOPER_DIR:-` + tokens.DefaultDeveloperDir + `}"`
	for name, job := range macCIJobs(t, watchProject()) {
		if v, ok := job.Env["DEVELOPER_DIR"]; ok {
			t.Errorf("job %s sets DEVELOPER_DIR=%s in its env", name, v)
		}
		fallbacks := 0
		for _, st := range job.Steps {
			if v, ok := st.Env["DEVELOPER_DIR"]; ok {
				t.Errorf("job %s step %q sets DEVELOPER_DIR=%s in its env", name, st.Name, v)
			}
			for _, line := range shellLines(st.Run) {
				if strings.Contains(line, "xcode-select") {
					t.Errorf("job %s step %q reads or changes xcode-select, which is host state: %s", name, st.Name, line)
				}
				if strings.Contains(line, "/Applications/Xcode") {
					if line != fallback {
						t.Errorf("job %s step %q names an Xcode path outside the one fallback: %s", name, st.Name, line)
						continue
					}
					fallbacks++
				}
			}
		}
		if fallbacks != 1 {
			t.Errorf("job %s has %d fallback lines (%s); want exactly 1", name, fallbacks, fallback)
		}
	}
}

// Each test job settles its Xcode in "Verify the toolchain", and no step
// before that one, and no line before that one in the step, uses Xcode: a
// build that ran first would use whatever the host's default happened to be.
func TestEveryTestJobSettlesItsXcodeBeforeUsingIt(t *testing.T) {
	settle := strings.TrimSpace(shellLines(tokens.Values(soloConfig(), "")[tokens.IOSDeveloperDirScript])[0])
	for name, job := range macCIJobs(t, watchProject()) {
		found := false
		for _, st := range job.Steps {
			if st.Name != toolchainStep {
				if st.Uses == "" && usesXcode.MatchString(strings.Join(shellLines(st.Run), "\n")) {
					t.Errorf("job %s step %q uses Xcode before %q has settled which one", name, st.Name, toolchainStep)
				}
				continue
			}
			found = true
			lines := shellLines(st.Run)
			at := -1
			for i, line := range lines {
				if line == settle {
					at = i
					break
				}
			}
			if at < 0 {
				t.Errorf("job %s: %q does not settle DEVELOPER_DIR (no line %q)", name, toolchainStep, settle)
				break
			}
			if before := strings.Join(lines[:at], "\n"); usesXcode.MatchString(before) {
				t.Errorf("job %s: %q uses Xcode before settling which one:\n%s", name, toolchainStep, before)
			}
			break
		}
		if !found {
			t.Errorf("job %s has no %q step", name, toolchainStep)
		}
	}
}

// toolchainRun runs one job's real "Verify the toolchain" step the way the
// runner does (bash -e -o pipefail, a script file), against a fake xcodebuild
// that records the DEVELOPER_DIR each call saw and a fake xcode-select that
// records that it was called at all.
type toolchainRun struct {
	out     string
	failed  bool
	saw     []string // DEVELOPER_DIR as each xcodebuild call saw it
	env     string   // what the step wrote to GITHUB_ENV
	selects bool     // xcode-select was called
}

func runToolchainStep(t *testing.T, script string, developerDir *string) toolchainRun {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	sawLog, selectLog := filepath.Join(dir, "saw.log"), filepath.Join(dir, "select.log")
	write("bin/xcodebuild", "#!/bin/bash\necho \"${DEVELOPER_DIR:-<unset>}\" >> '"+sawLog+"'\n"+
		"case \"${1:-}\" in -version) echo 'Xcode 99.0'; echo 'Build version 99A1' ;; esac\nexit 0\n", 0o755)
	write("bin/xcode-select", "#!/bin/bash\necho called >> '"+selectLog+"'\necho /nowhere\n", 0o755)
	ghEnv, summary := write("github_env", "", 0o644), write("summary", "", 0o644)
	step := write("step.sh", script, 0o644)

	cmd := exec.Command("bash", "--noprofile", "--norc", "-e", "-o", "pipefail", step)
	// A closed environment: this machine's own DEVELOPER_DIR must not leak in.
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "GITHUB_ENV=" + ghEnv, "GITHUB_STEP_SUMMARY=" + summary}
	if developerDir != nil {
		cmd.Env = append(cmd.Env, "DEVELOPER_DIR="+*developerDir)
	}
	out, err := cmd.CombinedOutput()
	res := toolchainRun{out: string(out), failed: err != nil}
	if b, err := os.ReadFile(sawLog); err == nil {
		res.saw = strings.Fields(strings.ReplaceAll(strings.TrimSpace(string(b)), " ", "\x00"))
		for i := range res.saw {
			res.saw[i] = strings.ReplaceAll(res.saw[i], "\x00", " ")
		}
	}
	if b, err := os.ReadFile(ghEnv); err == nil {
		res.env = string(b)
	}
	_, err = os.Stat(selectLog)
	res.selects = err == nil
	return res
}

func TestTheToolchainStepUsesTheRunnersXcodeElseTheFixedPath(t *testing.T) {
	for name, job := range macCIJobs(t, watchProject()) {
		var script string
		for _, st := range job.Steps {
			if st.Name == toolchainStep {
				script = st.Run
			}
		}
		if script == "" {
			t.Fatalf("job %s has no %q step to run", name, toolchainStep)
		}
		t.Run(name, func(t *testing.T) {
			// A path with a space, as an Xcode renamed for its version has.
			own := filepath.Join(t.TempDir(), "Xcode 99.0.app", "Contents", "Developer")
			if err := os.MkdirAll(own, 0o755); err != nil {
				t.Fatal(err)
			}

			t.Run("a runner that names its Xcode keeps it", func(t *testing.T) {
				res := runToolchainStep(t, script, &own)
				if res.failed {
					t.Fatalf("the step failed:\n%s", res.out)
				}
				if len(res.saw) == 0 {
					t.Fatal("the step never called xcodebuild, so it checked nothing")
				}
				for _, saw := range res.saw {
					if saw != own {
						t.Errorf("an xcodebuild call saw DEVELOPER_DIR=%s; want the runner's own %s", saw, own)
					}
				}
				if want := "DEVELOPER_DIR=" + own + "\n"; res.env != want {
					t.Errorf("GITHUB_ENV = %q; want %q, so the job's later steps use the same Xcode", res.env, want)
				}
				if res.selects {
					t.Error("the step called xcode-select")
				}
			})

			t.Run("a named Xcode that is not there fails by name", func(t *testing.T) {
				missing := filepath.Join(t.TempDir(), "Xcode-gone.app", "Contents", "Developer")
				res := runToolchainStep(t, script, &missing)
				if !res.failed {
					t.Fatalf("the step passed with DEVELOPER_DIR=%s, which does not exist:\n%s", missing, res.out)
				}
				if !strings.Contains(res.out, "::error::") || !strings.Contains(res.out, missing) {
					t.Errorf("the failure does not name the missing directory:\n%s", res.out)
				}
				if len(res.saw) != 0 || res.env != "" {
					t.Errorf("the step went on after the failure: xcodebuild calls %v, GITHUB_ENV %q", res.saw, res.env)
				}
			})

			t.Run("a runner that names none gets the fixed path", func(t *testing.T) {
				res := runToolchainStep(t, script, nil)
				if res.selects {
					t.Error("the step called xcode-select; an unset DEVELOPER_DIR must fall back to the fixed path, not to host state")
				}
				// Whether the fixed path exists is a fact about the machine
				// running this test. Both outcomes are pinned.
				if _, err := os.Stat(tokens.DefaultDeveloperDir); err == nil {
					if res.failed {
						t.Fatalf("the step failed although %s exists:\n%s", tokens.DefaultDeveloperDir, res.out)
					}
					for _, saw := range res.saw {
						if saw != tokens.DefaultDeveloperDir {
							t.Errorf("an xcodebuild call saw DEVELOPER_DIR=%s; want %s", saw, tokens.DefaultDeveloperDir)
						}
					}
					if want := "DEVELOPER_DIR=" + tokens.DefaultDeveloperDir + "\n"; res.env != want {
						t.Errorf("GITHUB_ENV = %q; want %q", res.env, want)
					}
					return
				}
				if !res.failed || !strings.Contains(res.out, tokens.DefaultDeveloperDir) {
					t.Errorf("with no Xcode at the fixed path the step must fail naming %s:\n%s", tokens.DefaultDeveloperDir, res.out)
				}
				if len(res.saw) != 0 {
					t.Errorf("the step called xcodebuild %d time(s) with no Xcode settled", len(res.saw))
				}
			})
		})
	}
}
