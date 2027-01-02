package shipped

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/patrickserrano/lacquer/internal/actionlint"
	"github.com/patrickserrano/lacquer/internal/audit"
	"github.com/patrickserrano/lacquer/internal/baseline"
	"github.com/patrickserrano/lacquer/internal/config"
	"github.com/patrickserrano/lacquer/internal/tokens"
	"github.com/patrickserrano/lacquer/internal/version"
	"gopkg.in/yaml.v3"
)

// Keep ShellCheck enabled: workflow schema lint alone misses invalid directive
// comments and the redirection patterns in embedded shell scripts.
func TestIOSWorkflowActionlintWithShellcheck(t *testing.T) {
	for _, tool := range []string{"actionlint", "shellcheck"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed (CI requires both tools)", tool)
		}
	}
	cfg := watchProject()
	if _, err := toml.Decode("[ios]\npackage_resolved = 'ci_scripts/Package.resolved'\n", cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Baseline.Relax = map[string]baseline.Relax{"lint": {Until: "2099-01-01", Reason: "existing lint debt"}, "format": {Until: "2099-02-01", Reason: "existing format debt"}}
	// The opt-in warnings gate adds a shell step to two jobs; lint it under the
	// same rules, with the default allowlist and with a custom one, for a single
	// product and for a matrix.
	gateSolo := gateConfigOn()
	gateProducts := twoIOSProducts()
	gateProducts.CI.IOSFailOnOwnSourceWarnings = true
	customAllowlist := "ci/warning allowlist.txt"
	gateProducts.CI.IOSOwnSourceWarningsAllowlistSetting = &customAllowlist
	// A runner label of the project's own moves the test jobs (the generated
	// watch job among them) and turns the cleanup job into a matrix; both files
	// are linted against the label list the same manifest produces.
	ownLabel := withRunnerLabel("second-mac")
	for name, c := range map[string]*config.Config{"defaults": soloConfig(), "products": twoIOSProducts(), "options": cfg,
		"own-source warnings gate": gateSolo, "own-source warnings gate with products and a custom allowlist": gateProducts,
		"a runner label of the project's own": ownLabel} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			workflow, cleanup := filepath.Join(dir, "ci.yml"), filepath.Join(dir, "cleanup-ci.yml")
			if err := os.WriteFile(workflow, []byte(renderIOSCI(t, c)), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cleanup, []byte(renderIOSWorkflow(t, "cleanup-ci.yml", c, "")), 0600); err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(dir, "actionlint.yaml")
			body, err := actionlint.Merge("", version.Version{Major: 1}, c.CI.IOSRunnerLabel())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(configPath, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("actionlint", "-config-file", configPath, "-pyflakes=", workflow, cleanup)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("actionlint with ShellCheck: %v\n%s", err, out)
			}
			// The negative control for the label list: without the project's
			// label in it, actionlint must reject the same workflows. Otherwise
			// the pass above would say nothing about the list.
			if !c.CI.IOSRunnerLabelIsCustom() {
				return
			}
			shippedOnly, err := actionlint.Merge("", version.Version{Major: 1})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(configPath, []byte(shippedOnly), 0600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("actionlint", "-config-file", configPath, "-shellcheck=", "-pyflakes=", workflow, cleanup).CombinedOutput()
			if err == nil || !strings.Contains(string(out), c.CI.IOSRunnerLabel()) {
				t.Fatalf("actionlint accepted a runner label its configuration does not list (err=%v):\n%s", err, out)
			}
		})
	}
}

// Cover every non-iOS shell variant, rather than trusting a shared-looking
// template comment to parse the same way in every profile.
func TestWebAndSupabaseActionlintWithShellcheck(t *testing.T) {
	for _, tool := range []string{"actionlint", "shellcheck"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is required for rendered workflow coverage", tool)
		}
	}
	for _, profile := range []string{"web", "supabase"} {
		for _, nested := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/nested=%t", profile, nested), func(t *testing.T) {
				cfg := ciConfig()
				cfg.Root = t.TempDir()
				prefix := ""
				if nested {
					prefix = "component/"
					cfg.Project.BuildEnv = []string{"PUBLIC_API_URL", "SERVER_TOKEN"}
					if err := os.MkdirAll(filepath.Join(cfg.Root, "component"), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(cfg.Root, "component/package.json"), []byte(`{"packageManager":"pnpm@10.0.0"}`), 0600); err != nil {
						t.Fatal(err)
					}
				}
				raw, err := os.ReadFile(filepath.Join(root(t), "profiles", profile, "workflows", "ci.yml"))
				if err != nil {
					t.Fatal(err)
				}
				rendered, missing := tokens.Substitute(string(raw), tokens.Values(cfg, prefix))
				if len(missing) != 0 {
					t.Fatal(missing)
				}
				if profile == "web" {
					want := "npm ci"
					if nested {
						want = "pnpm install --frozen-lockfile"
					}
					if !strings.Contains(rendered, want) {
						t.Fatalf("package-manager variant missing %q", want)
					}
					if nested && !strings.Contains(rendered, "PUBLIC_API_URL:") {
						t.Fatal("build environment variant was not rendered")
					}
				}
				dir := t.TempDir()
				workflow, configPath := filepath.Join(dir, "ci.yml"), filepath.Join(dir, "actionlint.yaml")
				if err := os.WriteFile(workflow, []byte(rendered), 0600); err != nil {
					t.Fatal(err)
				}
				body, err := actionlint.Merge("", version.Version{Major: 1})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(configPath, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command("actionlint", "-config-file", configPath, "-pyflakes=", workflow)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("actionlint with ShellCheck: %v\n%s", err, out)
				}
			})
		}
	}
}

// Compare actual runs-on values in synced workflows with the production list,
// not another handwritten test config. A new workflow label must fail here.
func TestActionlintLabelsEqualRenderedWorkflowLabels(t *testing.T) {
	t.Run("no setting", func(t *testing.T) { checkSyncedLabelsEqualTheList(t, "") })
	// With a runner label of the project's own, the synced workflows ask for it
	// and the synced list declares it: the two come from the same manifest key.
	t.Run("a runner label of the project's own", func(t *testing.T) { checkSyncedLabelsEqualTheList(t, "second-mac") })
}

func checkSyncedLabelsEqualTheList(t *testing.T, ownLabel string) {
	p := fromFixture(t, "multistack")
	if ownLabel != "" {
		manifest := filepath.Join(p.root, ".lacquer.toml")
		f, err := os.OpenFile(manifest, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintf(f, "\n[ci]\nios_runner_label = %q\n", ownLabel); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		p.commit("name a runner label for the iOS test jobs")
	}
	p.sync()
	files, err := filepath.Glob(filepath.Join(p.root, ".github/workflows/*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no workflows checked")
	}
	builtin := map[string]bool{"self-hosted": true, "linux": true, "macos": true, "arm64": true, "x64": true, "windows": true}
	have := map[string]bool{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var workflow struct {
			Jobs map[string]labelJob `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(data, &workflow); err != nil {
			t.Fatal(err)
		}
		for _, job := range workflow.Jobs {
			var labels []string
			switch runs := job.RunsOn.(type) {
			case string:
				// A hosted job's runs-on is the switch expression; the label
				// actionlint must know is its literal fallback.
				if err := actionlint.CheckHostedRunsOn(runs); err == nil {
					runs = actionlint.HostedDefault
				}
				labels = []string{runs}
			case []any:
				for _, v := range runs {
					s, ok := v.(string)
					if !ok {
						t.Fatalf("non-string runs-on in %s", file)
					}
					// A label taken from the job's matrix stands for every leg.
					if s == "${{ matrix.label }}" {
						legs := job.labelLegs()
						if len(legs) == 0 {
							t.Fatalf("%s: runs-on reads matrix.label, and the job has no such matrix", file)
						}
						labels = append(labels, legs...)
						continue
					}
					labels = append(labels, s)
				}
			default:
				t.Fatalf("unhandled runs-on in %s: %#v", file, runs)
			}
			for _, label := range labels {
				if !builtin[strings.ToLower(label)] {
					have[label] = true
				}
			}
		}
	}
	var got []string
	for label := range have {
		got = append(got, label)
	}
	sort.Strings(got)
	want := actionlint.LabelList(ownLabel)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("workflow custom labels=%q; managed labels=%q", got, want)
	}
	if err := actionlint.Check([]byte(p.read(actionlint.Name)), ownLabel); err != nil {
		t.Fatal(err)
	}
	// The synced file is the one the project lints with: the real tool must
	// accept the synced workflows against it, and audit must find nothing to
	// report about a region this same manifest produced.
	for _, row := range rowsOf(t, p) {
		if row.Dest == actionlint.Name && row.Status != audit.OK {
			t.Errorf("audit reports the synced label list as %+v", row)
		}
	}
	runActionlint(t, p)
}
