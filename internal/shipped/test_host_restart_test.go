package shipped

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A test host that crashes outside any one test fails no test: xcodebuild
// relaunches it, runs what is left, and exits 0. The Test job was green on a
// run whose host had crashed. The only trace is one line of xcodebuild's raw
// output, and the step under test fails the job on it.

const (
	hostRestartStepName = "Fail on a crashed test host"
	// Verbatim from a raw xcodebuild log of a run whose host crashed.
	hostRestartLine = "Restarting after unexpected exit, crash, or test timeout; summary will include totals from previous launches."
)

// hostRestartSteps returns, per Mac test job, the step that runs the tests and
// the crash step that follows it.
func hostRestartSteps(t *testing.T) map[string][2]reuseStep {
	t.Helper()
	jobs := slotJobs(t, renderIOSCI(t, watchProject()))
	found := map[string][2]reuseStep{}
	for _, job := range []string{"test", "watch-test"} {
		steps := jobs[job].Steps
		tests, crash := -1, -1
		for i, s := range steps {
			switch {
			case s.ID == "tests":
				tests = i
			case s.Name == hostRestartStepName:
				crash = i
			}
		}
		if tests < 0 || crash < 0 {
			t.Fatalf("job %s: tests step at %d, %q at %d; both must exist", job, tests, hostRestartStepName, crash)
		}
		if crash < tests {
			t.Fatalf("job %s: %q runs before the tests", job, hostRestartStepName)
		}
		found[job] = [2]reuseStep{steps[tests], steps[crash]}
	}
	return found
}

func runHostRestartStep(t *testing.T, step reuseStep, log *string) (string, bool) {
	t.Helper()
	dir := t.TempDir()
	if log != nil {
		if err := os.WriteFile(filepath.Join(dir, step.Env["RAW_LOG"]), []byte(*log), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "-e", "-c", step.Run)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "RAW_LOG="+step.Env["RAW_LOG"])
	out, err := cmd.CombinedOutput()
	return string(out), err != nil
}

func TestACrashedTestHostFailsTheTestJob(t *testing.T) {
	green := "Test Suite 'All tests' passed\n** TEST SUCCEEDED **\n"
	for job, pair := range hostRestartSteps(t) {
		step := pair[1]
		t.Run(job, func(t *testing.T) {
			for _, tc := range []struct {
				name     string
				log      *string
				wantFail bool
				wantText string
			}{
				{"a green run whose host was relaunched fails", strp("Suite started\n" + hostRestartLine + "\n" + green), true, "::error title=Test host crashed::xcodebuild relaunched the test host 1 time(s)"},
				{"two relaunches are counted", strp(hostRestartLine + "\nmore\n" + hostRestartLine + "\n" + green), true, "relaunched the test host 2 time(s)"},
				// The step prints the lines before the restart, and a log with
				// bytes that are not text must still print them, not the
				// one-line "Binary file matches".
				{"bytes that are not text do not hide the lines before the restart", strp("\xff\xfe\x00binary\nthe last line before the crash\n" + hostRestartLine + "\n" + green), true, "the last line before the crash"},
				{"a green run with no relaunch passes", strp(green), false, "The test host was never relaunched"},
				{"an empty log passes", strp(""), false, "The test host was never relaunched"},
				{"a missing log cannot rule a crash out", nil, true, "is missing although the tests ran"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					out, failed := runHostRestartStep(t, step, tc.log)
					if failed != tc.wantFail {
						t.Fatalf("failed=%v, want %v\n%s", failed, tc.wantFail, out)
					}
					if !strings.Contains(out, tc.wantText) {
						t.Errorf("the step does not say %q:\n%s", tc.wantText, out)
					}
				})
			}
		})
	}
}

// The step reads the file the tests step writes, runs after a passing AND a
// failing test step, and is the same script in both jobs.
func TestTheCrashStepReadsTheLogTheTestsWrote(t *testing.T) {
	steps := hostRestartSteps(t)
	const wantIf = "${{ !cancelled() && (steps.tests.conclusion == 'success' || steps.tests.conclusion == 'failure') }}"
	for job, pair := range steps {
		tests, crash := pair[0], pair[1]
		log := crash.Env["RAW_LOG"]
		if log == "" {
			t.Errorf("job %s: the crash step names no RAW_LOG", job)
			continue
		}
		if !strings.Contains(tests.Run, "| tee "+log+" |") {
			t.Errorf("job %s: the crash step reads %s, which the tests step does not write", job, log)
		}
		if crash.If != wantIf {
			t.Errorf("job %s: the crash step runs if %q, want %q", job, crash.If, wantIf)
		}
		if crash.ContinueOnError != nil {
			t.Errorf("job %s: the crash step has continue-on-error, so it can never fail the job", job)
		}
	}
	if steps["test"][1].Run != steps["watch-test"][1].Run {
		t.Error("the iOS and watch jobs carry different crash-step scripts; they are one check and must stay one")
	}
}
