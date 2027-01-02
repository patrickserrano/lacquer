package shipped

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const generateStepName = "Generate Xcode project (XcodeGen)"

// generateSteps returns the generate step of every job that builds the project
// on a Mac, keyed "<workflow>/<job>". The list is exact: a job that gains or
// loses the step fails here, so a new Mac job cannot generate unchecked.
func generateSteps(t *testing.T) map[string]string {
	t.Helper()
	cfg := watchProject()
	renders := map[string]string{
		"ci.yml":      renderIOSCI(t, cfg),
		"release.yml": renderReleaseAt(t, cfg, ""),
	}
	out := map[string]string{}
	for workflow, rendered := range renders {
		for job, body := range parseSPMDoc(t, rendered).Jobs {
			for _, st := range body.Steps {
				if st.Name != generateStepName {
					continue
				}
				key := workflow + "/" + job
				if _, dup := out[key]; dup {
					t.Fatalf("%s has two %q steps", key, generateStepName)
				}
				out[key] = st.Run
			}
		}
	}
	want := []string{"ci.yml/lint", "ci.yml/build-release", "ci.yml/test", "ci.yml/watch-test", "release.yml/build-and-deploy"}
	if len(out) != len(want) {
		t.Fatalf("jobs with a generate step: %v, want exactly %v", generateStepJobs(out), want)
	}
	for _, key := range want {
		if _, ok := out[key]; !ok {
			t.Fatalf("%s has no %q step; have %v", key, generateStepName, generateStepJobs(out))
		}
	}
	return out
}

func generateStepJobs(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// runGenerateStep runs a job's real generate script the way a self-hosted
// runner does when the workflow names no shell (`bash -e`, no pipefail), in a
// checkout with or without a project.yml, against a fake xcodegen that prints
// `output` and exits `status`. It reports the step's output, whether it failed,
// and whether xcodegen was called at all.
func runGenerateStep(t *testing.T, script string, withSpec bool, output string, status string) (out string, failed, called bool) {
	t.Helper()
	dir := t.TempDir()
	bin, work := filepath.Join(dir, "bin"), filepath.Join(dir, "work")
	for _, d := range []string{bin, work} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	calledLog := filepath.Join(dir, "called.log")
	outputFile := filepath.Join(dir, "xcodegen.out")
	if err := os.WriteFile(outputFile, []byte(output), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := "#!/bin/bash\necho called >> '" + calledLog + "'\ncat '" + outputFile + "'\nexit " + status + "\n"
	if err := os.WriteFile(filepath.Join(bin, "xcodegen"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	if withSpec {
		if err := os.WriteFile(filepath.Join(work, "project.yml"), []byte("name: Demo\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	step := filepath.Join(dir, "step.sh")
	if err := os.WriteFile(step, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "--noprofile", "--norc", "-e", step)
	cmd.Dir = work
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "RUNNER_TEMP=" + dir}
	raw, err := cmd.CombinedOutput()
	_, statErr := os.Stat(calledLog)
	return string(raw), err != nil, statErr == nil
}

// The lines XcodeGen prints, and exits 0 after, when the SettingPresets
// directory it ships beside its binary is not where it looks. Copied from a
// runner where that happened: the project it wrote had no PRODUCT_NAME, and the
// build failed two steps later with "Multiple commands produce '.../.app'".
const xcodegenWithoutPresets = "⚙️  Generating plists...\n⚙️  Generating project...\n⚙️  Writing project...\n" +
	"Created project at /work/Demo.xcodeproj\n" +
	"No \"base\" settings found\nNo \"debug config\" settings found\n" +
	"No \"release config\" settings found\nNo \"iOS\" settings found\n"

const xcodegenHealthy = "⚙️  Generating plists...\n⚙️  Generating project...\n⚙️  Writing project...\n" +
	"Created project at /work/Demo.xcodeproj\n"

func TestTheGenerateStepFailsWhenXcodeGenFindsNoDefaultSettings(t *testing.T) {
	for key, script := range generateSteps(t) {
		t.Run(key, func(t *testing.T) {
			out, failed, called := runGenerateStep(t, script, true, xcodegenWithoutPresets, "0")
			if !called {
				t.Fatalf("xcodegen was not run for a checkout with a project.yml:\n%s", out)
			}
			if !failed {
				t.Fatalf("XcodeGen said it found no default settings and the step passed, so the build goes on with a project that has none:\n%s", out)
			}
			if !strings.Contains(out, "::error::") || !strings.Contains(out, "SettingPresets") {
				t.Errorf("the failure does not name the cause (want an ::error:: that mentions SettingPresets):\n%s", out)
			}
			// What XcodeGen printed must reach the log: it is the evidence.
			if !strings.Contains(out, `No "base" settings found`) {
				t.Errorf("XcodeGen's own lines are missing from the step's output:\n%s", out)
			}

			// One missing preset is enough: a spec can turn the project-level
			// ones off and still need the platform's.
			out, failed, _ = runGenerateStep(t, script, true, xcodegenHealthy+"No \"iOS\" settings found\n", "0")
			if !failed {
				t.Fatalf("a single missing preset passed:\n%s", out)
			}
		})
	}
}

func TestTheGenerateStepStillPassesAndStillReportsXcodeGensOwnFailure(t *testing.T) {
	for key, script := range generateSteps(t) {
		t.Run(key, func(t *testing.T) {
			out, failed, called := runGenerateStep(t, script, true, xcodegenHealthy, "0")
			if failed || !called {
				t.Fatalf("a healthy generation: failed=%v called=%v\n%s", failed, called, out)
			}
			if !strings.Contains(out, "Created project at") {
				t.Errorf("XcodeGen's output no longer reaches the log:\n%s", out)
			}
			if strings.Contains(out, "::error::") {
				t.Errorf("a healthy generation printed an error:\n%s", out)
			}

			// The words alone are not the fault: a spec may mention settings.
			out, failed, _ = runGenerateStep(t, script, true, xcodegenHealthy+"Loaded settings found in project.yml\n", "0")
			if failed {
				t.Fatalf("an unrelated line that contains \"settings found\" failed the step:\n%s", out)
			}

			// XcodeGen's own non-zero exit must still fail the step, with its
			// message shown. Capturing the output must not swallow the status.
			out, failed, _ = runGenerateStep(t, script, true, "Spec validation error: no such target\n", "3")
			if !failed {
				t.Fatalf("xcodegen exited 3 and the step passed:\n%s", out)
			}
			if !strings.Contains(out, "Spec validation error") {
				t.Errorf("xcodegen failed and its message is not in the log:\n%s", out)
			}

			// No spec, no generator: a committed project is left alone.
			out, failed, called = runGenerateStep(t, script, false, xcodegenWithoutPresets, "0")
			if failed || called {
				t.Fatalf("a checkout with no project.yml: failed=%v, xcodegen called=%v\n%s", failed, called, out)
			}
		})
	}
}
