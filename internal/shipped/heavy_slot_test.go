package shipped

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/patrickserrano/lacquer/internal/tokens"
	"gopkg.in/yaml.v3"
)

// One heavy job per Mac at a time, across every repository and runner on it.
// A GitHub concurrency group ends at the repository, so the slot is a lock on
// the host, taken by the first step of each heavy job and held by a background
// process until the job ends. These tests run the rendered step as real
// processes against a real lock file: the claims that matter (a second job
// waits, a dead job frees the slot, a stuck slot cannot block CI forever) are
// claims about processes and the kernel, and a reading of the script proves
// none of them.

const (
	slotWaitName = "Wait for this host's heavy-job slot"
	slotFreeName = "Free this host's heavy-job slot"
)

type slotJob struct {
	Name    string      `yaml:"name"`
	RunsOn  any         `yaml:"runs-on"`
	Timeout int         `yaml:"timeout-minutes"`
	Steps   []reuseStep `yaml:"steps"`
}

func slotJobs(t *testing.T, rendered string) map[string]slotJob {
	t.Helper()
	var doc struct {
		Jobs map[string]slotJob `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(rendered), &doc); err != nil {
		t.Fatalf("the rendered workflow is not valid YAML: %v", err)
	}
	return doc.Jobs
}

// heavyJobs is every job that must hold the slot, with the minutes of work its
// timeout has to leave after the longest wait.
func heavyJobs(t *testing.T) map[string]struct {
	job  slotJob
	work int
} {
	t.Helper()
	ci := slotJobs(t, renderIOSCI(t, watchProject()))
	rel := slotJobs(t, renderRelease(t, soloProject()))
	return map[string]struct {
		job  slotJob
		work int
	}{
		"ci build-release":         {ci["build-release"], 25},
		"ci test":                  {ci["test"], 20},
		"ci watch-test":            {ci["watch-test"], 20},
		"release build-and-deploy": {rel["build-and-deploy"], 45},
	}
}

// Every heavy Mac job waits for the slot before anything else and frees it
// last, whatever happened in between, and its own time limit leaves its full
// working time after the longest wait. A heavy job added later without the
// pair is caught by TestEveryMacJobHoldsTheSlotOrSaysWhyNot.
func TestHeavyJobsHoldTheHostSlotFromFirstStepToLast(t *testing.T) {
	var script string
	for name, h := range heavyJobs(t) {
		t.Run(name, func(t *testing.T) {
			steps := h.job.Steps
			if len(steps) < 3 {
				t.Fatalf("the job has %d steps; it did not render", len(steps))
			}
			first, last := steps[0], steps[len(steps)-1]
			if first.Name != slotWaitName {
				t.Fatalf("the first step is %q, want %q: work that starts before the wait runs beside another heavy job", first.Name, slotWaitName)
			}
			if last.Name != slotFreeName {
				t.Fatalf("the last step is %q, want %q", last.Name, slotFreeName)
			}
			if !strings.Contains(strings.ReplaceAll(last.If, " ", ""), "always()") {
				t.Errorf("the free step has `if: %s`; a failed job must free the slot too", last.If)
			}
			if !strings.Contains(last.Run, `rm -f "$RUNNER_TEMP/heavy-slot/held"`) {
				t.Errorf("the free step does not remove the marker the holder watches: %q", last.Run)
			}
			hold, err := strconv.Atoi(first.Env["SLOT_HOLD_MINUTES"])
			if err != nil || hold != h.work {
				t.Errorf("SLOT_HOLD_MINUTES=%q, want %d (the job's working limit): the holder gives the slot back at that limit", first.Env["SLOT_HOLD_MINUTES"], h.work)
			}
			if first.TimeoutMinutes < tokens.HeavySlotWaitMinutes || first.TimeoutMinutes > tokens.HeavySlotWaitMinutes+10 {
				t.Errorf("the wait step's timeout is %d minutes, want just above the %d-minute wait it bounds itself to", first.TimeoutMinutes, tokens.HeavySlotWaitMinutes)
			}
			if h.job.Timeout != h.work+tokens.HeavySlotWaitMinutes {
				t.Errorf("the job's timeout is %d minutes, want %d: %d of work after a %d-minute wait, or a waiting job is killed for waiting",
					h.job.Timeout, h.work+tokens.HeavySlotWaitMinutes, h.work, tokens.HeavySlotWaitMinutes)
			}
			if script == "" {
				script = first.Run
			} else if first.Run != script {
				t.Error("this job's wait script differs from another heavy job's; they must take the same lock the same way")
			}
		})
	}
}

// A Mac job either holds the slot or is on the short list of light ones. A new
// Mac job therefore has to choose, here, in a diff someone reads.
func TestEveryMacJobHoldsTheSlotOrSaysWhyNot(t *testing.T) {
	light := map[string]string{
		"lint": "no simulator and no app build; a pull request gets its lint result while another repository tests",
	}
	check := func(file string, jobs map[string]slotJob) {
		for name, j := range jobs {
			if !isMacJob(j.RunsOn) {
				for _, st := range j.Steps {
					if st.Name == slotWaitName {
						t.Errorf("%s job %s is not a Mac job but waits for the Mac's slot", file, name)
					}
				}
				continue
			}
			holds := len(j.Steps) > 0 && j.Steps[0].Name == slotWaitName
			_, isLight := light[name]
			if holds == isLight {
				t.Errorf("%s Mac job %s: holds the slot = %v, listed as light = %v; it must be exactly one", file, name, holds, isLight)
			}
		}
	}
	check("ci.yml", slotJobs(t, renderIOSCI(t, watchProject())))
	check("release.yml", slotJobs(t, renderRelease(t, soloProject())))
}

// slotHost is one Mac: a lock file every job on it shares.
type slotHost struct {
	t      *testing.T
	lock   string
	script string
	free   string
}

func newSlotHost(t *testing.T) *slotHost {
	t.Helper()
	steps := slotJobs(t, renderIOSCI(t, soloConfig()))["test"].Steps
	return &slotHost{t: t, lock: filepath.Join(t.TempDir(), "heavy.lock"), script: steps[0].Run, free: steps[len(steps)-1].Run}
}

// slotLog is a step's output, kept in a file so that no goroutine has to copy
// it: this package is not run under the race detector and stays free of
// concurrency (TestShippedSuiteStaysFreeOfConcurrency).
type slotLog string

func (l slotLog) String() string {
	data, _ := os.ReadFile(string(l))
	return string(data)
}

// slotRun is one job's wait step, running or finished.
type slotRun struct {
	host    *slotHost
	temp    string // the job's RUNNER_TEMP
	cmd     *exec.Cmd
	out     slotLog
	exited  bool
	exitErr string // why the step failed, empty when it exited 0
}

// poll reports whether the step has exited, without blocking.
func (r *slotRun) poll() bool {
	if r.exited {
		return true
	}
	var ws syscall.WaitStatus
	pid, err := syscall.Wait4(r.cmd.Process.Pid, &ws, syscall.WNOHANG, nil)
	if err != nil {
		r.host.t.Fatalf("could not read the step's state: %v", err)
	}
	if pid == 0 {
		return false
	}
	r.exited = true
	switch {
	case ws.Signaled():
		r.exitErr = "killed by " + ws.Signal().String()
	case ws.ExitStatus() != 0:
		r.exitErr = "exit status " + strconv.Itoa(ws.ExitStatus())
	}
	return true
}

// start runs the wait step as a job on this host. parent, when set, is a shell
// command that stands in for the runner's worker process: the step runs as its
// child, so the holder watches it.
func (h *slotHost) start(env map[string]string, viaParent bool) *slotRun {
	h.t.Helper()
	r := &slotRun{host: h, temp: h.t.TempDir()}
	r.out = slotLog(filepath.Join(r.temp, "step.log"))
	logFile, err := os.Create(string(r.out))
	if err != nil {
		h.t.Fatal(err)
	}
	defer logFile.Close()
	if viaParent {
		// The outer shell is the "runner worker": it runs the step, then stays
		// alive until the test kills it.
		r.cmd = exec.Command("bash", "-c", `bash -e -c "$SLOT_SCRIPT"; echo "step exit $?"; exec sleep 300`)
	} else {
		r.cmd = exec.Command("bash", "-e", "-c", h.script)
	}
	r.cmd.Env = append(os.Environ(),
		"SLOT_SCRIPT="+h.script,
		"HEAVY_SLOT_LOCK="+h.lock,
		"HEAVY_SLOT_POLL_SECONDS=0.1",
		"HEAVY_SLOT_WAIT_SECONDS=30",
		"SLOT_HOLD_MINUTES=20",
		"RUNNER_TEMP="+r.temp,
	)
	for k, v := range env {
		r.cmd.Env = append(r.cmd.Env, k+"="+v)
	}
	r.cmd.Stdout, r.cmd.Stderr = logFile, logFile
	if err := r.cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() {
		_ = os.Remove(filepath.Join(r.temp, "heavy-slot", "held"))
		if !r.exited {
			_ = r.cmd.Process.Kill()
			_, _ = syscall.Wait4(r.cmd.Process.Pid, nil, 0, nil)
		}
	})
	return r
}

func (r *slotRun) held() bool {
	_, err := os.Stat(filepath.Join(r.temp, "heavy-slot", "held"))
	return err == nil
}

// holderPID is the background process that owns the kernel lock.
func (r *slotRun) holderPID() int {
	r.host.t.Helper()
	data, err := os.ReadFile(filepath.Join(r.temp, "heavy-slot", "held"))
	if err != nil {
		r.host.t.Fatalf("no holder: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		r.host.t.Fatalf("the marker holds %q, not a pid", data)
	}
	return pid
}

// kill ends the job's process the way a dead runner worker ends: killed and
// reaped. Reaping matters. An unreaped child is a zombie, which still answers
// a signal, so the holder would go on believing its job is alive.
func (r *slotRun) kill() {
	r.host.t.Helper()
	if err := r.cmd.Process.Kill(); err != nil {
		r.host.t.Fatal(err)
	}
	if _, err := syscall.Wait4(r.cmd.Process.Pid, nil, 0, nil); err != nil {
		r.host.t.Fatal(err)
	}
	r.exited, r.exitErr = true, "killed by the test"
}

// finished waits for the step to exit and fails the test if it does not.
func (r *slotRun) finished(within time.Duration) {
	r.host.t.Helper()
	deadline := time.Now().Add(within)
	for !r.poll() {
		if time.Now().After(deadline) {
			r.host.t.Fatalf("the wait step was still running after %s:\n%s", within, r.out)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if r.exitErr != "" {
		r.host.t.Fatalf("the wait step FAILED (%s); it must never fail a job:\n%s", r.exitErr, r.out)
	}
}

// takes waits for the step to finish holding the slot.
func (r *slotRun) takes(within time.Duration) {
	r.host.t.Helper()
	r.finished(within)
	if !r.held() {
		r.host.t.Fatalf("the step finished without the slot:\n%s", r.out)
	}
	if !strings.Contains(r.out.String(), "Took the slot") {
		r.host.t.Errorf("the step holds the slot but did not say so:\n%s", r.out)
	}
}

// stillWaiting asserts the step has neither finished nor taken the slot.
func (r *slotRun) stillWaiting(after time.Duration) {
	r.host.t.Helper()
	time.Sleep(after)
	if r.poll() {
		r.host.t.Fatalf("a second job did not wait for the slot (%s):\n%s", r.exitErr, r.out)
	}
	if r.held() {
		r.host.t.Fatalf("two jobs hold the slot at once:\n%s", r.out)
	}
}

// release runs the rendered free step for this job.
func (r *slotRun) release() {
	r.host.t.Helper()
	cmd := exec.Command("bash", "-e", "-c", r.host.free)
	cmd.Env = append(os.Environ(), "RUNNER_TEMP="+r.temp)
	if out, err := cmd.CombinedOutput(); err != nil {
		r.host.t.Fatalf("the free step failed: %v\n%s", err, out)
	}
}

func TestASecondHeavyJobWaitsUntilTheFirstFreesTheSlot(t *testing.T) {
	h := newSlotHost(t)
	first := h.start(nil, false)
	first.takes(10 * time.Second)

	second := h.start(nil, false)
	second.stillWaiting(1500 * time.Millisecond)

	first.release()
	second.takes(10 * time.Second)
	second.release()

	// And the slot is free again afterwards, not left behind by either job.
	third := h.start(nil, false)
	third.takes(10 * time.Second)
}

// A job that dies without running its last step (cancelled, timed out, the
// runner crashed) must free the slot. The holder watches the step's parent,
// the runner's worker process, and lets go when it is gone.
func TestADeadJobFreesTheSlot(t *testing.T) {
	h := newSlotHost(t)
	first := h.start(nil, true)
	deadline := time.Now().Add(10 * time.Second)
	for !first.held() {
		if time.Now().After(deadline) {
			t.Fatalf("the first job never took the slot:\n%s", first.out)
		}
		time.Sleep(50 * time.Millisecond)
	}
	second := h.start(nil, false)
	second.stillWaiting(1500 * time.Millisecond)

	// Kill the "worker" only. The holder is a different process, and nothing
	// removes the marker: the free step never runs.
	first.kill()
	second.takes(10 * time.Second)
	if !first.held() {
		t.Error("the dead job's marker is gone; this test no longer proves the slot was freed without the free step")
	}
}

// A job that dies while it is still waiting must stop waiting. Its holder
// would otherwise sit in the queue and take the slot, for a job that no longer
// exists, the moment the running job frees it.
func TestAJobThatDiesWhileWaitingNeverTakesTheSlot(t *testing.T) {
	h := newSlotHost(t)
	first := h.start(nil, false)
	first.takes(10 * time.Second)

	second := h.start(nil, true)
	second.stillWaiting(1500 * time.Millisecond)
	second.kill()
	// Long enough for the dead job's holder to notice (it polls every 0.1 s).
	time.Sleep(1500 * time.Millisecond)

	first.release()
	time.Sleep(1500 * time.Millisecond)
	if second.held() {
		t.Fatalf("a dead job's holder took the slot after its job was gone:\n%s", second.out)
	}
	third := h.start(nil, false)
	third.takes(10 * time.Second)
}

// The lock is the kernel's, held by the holder process. If that process dies
// for any reason the slot is free, and no file left on disk says otherwise.
func TestAKilledHolderFreesTheSlot(t *testing.T) {
	h := newSlotHost(t)
	first := h.start(nil, false)
	first.takes(10 * time.Second)
	second := h.start(nil, false)
	second.stillWaiting(1500 * time.Millisecond)

	if err := syscall.Kill(first.holderPID(), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	second.takes(10 * time.Second)
	if _, err := os.Stat(h.lock); err != nil {
		t.Errorf("the lock file is gone (%v); its existence must not be what locks", err)
	}
}

// Nothing holds the slot longer than its job may run.
func TestTheSlotIsGivenBackAtTheJobsTimeLimit(t *testing.T) {
	h := newSlotHost(t)
	first := h.start(map[string]string{"HEAVY_SLOT_HOLD_SECONDS": "2"}, false)
	first.takes(10 * time.Second)
	second := h.start(nil, false)
	second.takes(15 * time.Second)
}

// A job that cannot get the slot runs anyway, with a warning, and takes
// nothing. The slot keeps the Mac usable; a fault in it must never fail a
// required check or leave one queued forever.
func TestAJobThatCannotGetTheSlotRunsAnywayAndSaysSo(t *testing.T) {
	h := newSlotHost(t)
	first := h.start(nil, false)
	first.takes(10 * time.Second)

	t.Run("the slot stays busy past the wait", func(t *testing.T) {
		second := h.start(map[string]string{"HEAVY_SLOT_WAIT_SECONDS": "2"}, false)
		second.finished(20 * time.Second)
		if second.held() {
			t.Fatal("the job gave up waiting and still took the slot")
		}
		for _, want := range []string{"::warning title=No heavy-job slot::", "still held the slot", "runs without the slot"} {
			if !strings.Contains(second.out.String(), want) {
				t.Errorf("the log does not say %q:\n%s", want, second.out)
			}
		}
		// Its abandoned holder must not take the slot later for a job that moved on.
		first.release()
		time.Sleep(time.Second)
		if second.held() {
			t.Fatal("the job that gave up took the slot after all, and nothing will free it")
		}
		third := h.start(nil, false)
		third.takes(10 * time.Second)
		third.release()
	})

	t.Run("the lock file cannot be opened", func(t *testing.T) {
		bad := h.start(map[string]string{"HEAVY_SLOT_LOCK": filepath.Join(t.TempDir(), "no-such-dir", "lock")}, false)
		bad.finished(20 * time.Second)
		if bad.held() {
			t.Fatal("the job reports a slot it could not have taken")
		}
		if !strings.Contains(bad.out.String(), "::warning title=No heavy-job slot::") {
			t.Errorf("the job ran without the slot and did not warn:\n%s", bad.out)
		}
	})
}

// One Mac can run runners under more than one macOS user, and the slot only
// works if each of them can open the same file. Its mode must not follow the
// umask of whichever job created it first: under `umask 077` it used to come
// out 0600, and every job of another user then ran without the slot.
func TestTheLockFileIsOpenToEveryRunnerOnTheHost(t *testing.T) {
	h := newSlotHost(t)
	h.script = "umask 077\n" + h.script
	job := h.start(nil, false)
	job.takes(10 * time.Second)
	info, err := os.Stat(h.lock)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Errorf("the lock file is %04o under umask 077, want 0644: a runner under another user cannot open it", got)
	}
	job.release()

	// An existing file that is too tight is put right by its owner's next job.
	if err := os.Chmod(h.lock, 0o600); err != nil {
		t.Fatal(err)
	}
	next := h.start(nil, false)
	next.takes(10 * time.Second)
	if info, err = os.Stat(h.lock); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("the owner's next job left the lock file %v (err %v), want 0644", info.Mode().Perm(), err)
	}
	next.release()
}

// One path, and no second one to fall back to: two paths are two locks, and
// macOS clears old files out of /tmp.
func TestTheSlotHasOnePath(t *testing.T) {
	script := newSlotHost(t).script
	if !strings.Contains(script, `lock="${HEAVY_SLOT_LOCK:-/Users/Shared/ci-heavy-job.lock}"`) {
		t.Errorf("the wait step no longer defaults to /Users/Shared/ci-heavy-job.lock:\n%s", script)
	}
	if strings.Contains(script, "/tmp/ci-heavy-job.lock") {
		t.Error("the wait step names a second lock path under /tmp")
	}
}

// A heavy job's timeout-minutes carries an hour for the slot wait, whether or
// not the job waited, so it no longer stops a build that hangs: the holder
// gives the slot back at the working limit while the job could run on for
// another hour beside the next one. The long step of each job that had no
// limit of its own therefore has one, equal to the job's working limit.
func TestTheLongStepOfAHeavyJobHasItsOwnLimit(t *testing.T) {
	type stepDoc struct {
		Jobs map[string]struct {
			Timeout int `yaml:"timeout-minutes"`
			Steps   []struct {
				Name    string            `yaml:"name"`
				Timeout int               `yaml:"timeout-minutes"`
				Env     map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	for _, tc := range []struct {
		label, rendered, job, step string
		limit                      int
	}{
		{"ci.yml", renderIOSCI(t, soloConfig()), "build-release", "Build Release", 25},
		{"release.yml", renderRelease(t, soloProject()), "build-and-deploy", "Build and archive", 45},
	} {
		var doc stepDoc
		if err := yaml.Unmarshal([]byte(tc.rendered), &doc); err != nil {
			t.Fatalf("%s: %v", tc.label, err)
		}
		job, ok := doc.Jobs[tc.job]
		if !ok {
			t.Fatalf("%s has no job %s", tc.label, tc.job)
		}
		found := false
		hold := ""
		for _, st := range job.Steps {
			if v, ok := st.Env["SLOT_HOLD_MINUTES"]; ok {
				hold = v
			}
			if st.Name != tc.step {
				continue
			}
			found = true
			if st.Timeout != tc.limit {
				t.Errorf("%s: step %q has timeout-minutes %d, want %d", tc.label, tc.step, st.Timeout, tc.limit)
			}
		}
		if !found {
			t.Errorf("%s: job %s has no step %q", tc.label, tc.job, tc.step)
		}
		if hold != strconv.Itoa(tc.limit) {
			t.Errorf("%s: job %s holds the slot for %q minutes, want %d: the step's limit and the hold must be the same working limit", tc.label, tc.job, hold, tc.limit)
		}
		if job.Timeout != tc.limit+tokens.HeavySlotWaitMinutes {
			t.Errorf("%s: job %s has timeout-minutes %d, want the working limit plus the slot wait (%d)", tc.label, tc.job, job.Timeout, tc.limit+tokens.HeavySlotWaitMinutes)
		}
	}
}
