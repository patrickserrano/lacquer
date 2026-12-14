package shipped

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The release workflow unlocks the runner's login keychain for the job and has
// to put it back the way the machine had it. On a persistent self-hosted runner
// that is also its owner's logged-in account, that keychain is unlocked all day,
// and an unconditional `lock-keychain` at the end left every app and CLI on the
// machine prompting or hanging after each release.
//
// These tests run the real step scripts under bash with a fake `security` (and
// a fake `python3`, which stands in for the lock-state probe) that record every
// call. Nothing here touches a real keychain.

const (
	unlockStep  = "Unlock login keychain"
	restoreStep = "Restore keychain settings and lock"
)

type keychainEnv struct {
	home, runnerTemp, bin, calls string
}

// newKeychainEnv builds a sandbox: a HOME and RUNNER_TEMP of their own, and a
// bin dir whose `security` appends "$*" to calls and answers show-keychain-info
// with a keychain that has lock-on-sleep and a 300 s timeout. The fake
// `python3` records "PROBE" and then behaves per $FAKE_PROBE:
// locked|unlocked print that, fail exits 1, garbage prints noise, hang sleeps.
func newKeychainEnv(t *testing.T) keychainEnv {
	t.Helper()
	dir := t.TempDir()
	e := keychainEnv{
		home:       filepath.Join(dir, "home"),
		runnerTemp: filepath.Join(dir, "runner-temp"),
		bin:        filepath.Join(dir, "fakebin"),
		calls:      filepath.Join(dir, "calls"),
	}
	for _, d := range []string{e.home, e.runnerTemp, e.bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	security := `#!/bin/bash
echo "$*" >> "` + e.calls + `"
if [ "$1" = show-keychain-info ]; then
  echo 'Keychain "'"$2"'" lock-on-sleep timeout=300s'
fi
exit 0
`
	python := `#!/bin/bash
echo PROBE >> "` + e.calls + `"
case "$FAKE_PROBE" in
  locked|unlocked) echo "$FAKE_PROBE" ;;
  fail) exit 1 ;;
  garbage) echo "something else entirely" ;;
  hang) exec sleep 30 ;;
esac
`
	for name, body := range map[string]string{"security": security, "python3": python} {
		if err := os.WriteFile(filepath.Join(e.bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e keychainEnv) keychain() string {
	return filepath.Join(e.home, "Library", "Keychains", "login.keychain-db")
}

// run executes a step script the way the runner does (bash -e -o pipefail) and
// returns the recorded calls, one per line.
func (e keychainEnv) run(t *testing.T, script string, extra ...string) []string {
	t.Helper()
	cmd := exec.Command("bash", "-e", "-o", "pipefail", "-c", script)
	cmd.Env = append([]string{
		"HOME=" + e.home,
		"RUNNER_TEMP=" + e.runnerTemp,
		"PATH=" + e.bin + ":/usr/bin:/bin",
		"KEYCHAIN_PASSWORD=not-a-real-password",
	}, extra...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("step failed: %v\n%s", err, out)
	}
	return e.recorded(t)
}

func (e keychainEnv) recorded(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(e.calls)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func index(calls []string, line string) int {
	for i, c := range calls {
		if c == line {
			return i
		}
	}
	return -1
}

// A restore always happens, whatever the lock state was: the machine's own
// timeout and lock-on-sleep go back as they were.
func assertSettingsRestored(t *testing.T, e keychainEnv, calls []string) {
	t.Helper()
	want := "set-keychain-settings -l -u -t 300 " + e.keychain()
	if index(calls, want) < 0 {
		t.Errorf("settings were not restored; want call %q in:\n%s", want, strings.Join(calls, "\n"))
	}
}

func lockCalls(calls []string) []string {
	var out []string
	for _, c := range calls {
		if strings.HasPrefix(c, "lock-keychain ") {
			out = append(out, c)
		}
	}
	return out
}

// (a) Unlocked before the job: the job unlocks it, and must leave it unlocked.
func TestReleaseKeychainStaysUnlockedWhenItWasUnlocked(t *testing.T) {
	e := newKeychainEnv(t)
	e.run(t, releaseStep(t, unlockStep), "FAKE_PROBE=unlocked")
	calls := e.run(t, releaseStep(t, restoreStep))
	if got := lockCalls(calls); len(got) != 0 {
		t.Errorf("login keychain was unlocked before the job but the final step locked it: %v", got)
	}
	assertSettingsRestored(t, e, calls)
}

// (b) Locked before the job: lock it again.
func TestReleaseKeychainRelocksWhenItWasLocked(t *testing.T) {
	e := newKeychainEnv(t)
	e.run(t, releaseStep(t, unlockStep), "FAKE_PROBE=locked")
	calls := e.run(t, releaseStep(t, restoreStep))
	if want := "lock-keychain " + e.keychain(); index(calls, want) < 0 {
		t.Errorf("login keychain was locked before the job but was not re-locked; want %q in:\n%s", want, strings.Join(calls, "\n"))
	}
	assertSettingsRestored(t, e, calls)
}

// (c) State unknown: lock, the safe direction. Covers a probe that fails, one
// that prints something else, one that never returns (it must be cut off by the
// watchdog, not hang the job), and a record that was never written.
func TestReleaseKeychainLocksWhenStateIsUnknown(t *testing.T) {
	for _, probe := range []string{"fail", "garbage", "hang"} {
		t.Run("probe-"+probe, func(t *testing.T) {
			e := newKeychainEnv(t)
			start := time.Now()
			e.run(t, releaseStep(t, unlockStep), "FAKE_PROBE="+probe, "KEYCHAIN_PROBE_TIMEOUT=1")
			if d := time.Since(start); d > 20*time.Second {
				t.Fatalf("unlock step took %s: a probe that never returns must be cut off", d)
			}
			rec, err := os.ReadFile(filepath.Join(e.runnerTemp, "keychain-lock-before.txt"))
			if err != nil || strings.TrimSpace(string(rec)) != "unknown" {
				t.Fatalf("lock-state record = %q, %v; want unknown", rec, err)
			}
			calls := e.run(t, releaseStep(t, restoreStep))
			if want := "lock-keychain " + e.keychain(); index(calls, want) < 0 {
				t.Errorf("state unknown but the keychain was not locked; want %q in:\n%s", want, strings.Join(calls, "\n"))
			}
			assertSettingsRestored(t, e, calls)
		})
	}
	t.Run("record-missing", func(t *testing.T) {
		e := newKeychainEnv(t)
		// Only the settings record exists; the lock record does not.
		if err := os.WriteFile(filepath.Join(e.runnerTemp, "keychain-settings-before.txt"),
			[]byte("Keychain \"x\" lock-on-sleep timeout=300s\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		calls := e.run(t, releaseStep(t, restoreStep))
		if want := "lock-keychain " + e.keychain(); index(calls, want) < 0 {
			t.Errorf("no lock record but the keychain was not locked; want %q in:\n%s", want, strings.Join(calls, "\n"))
		}
		assertSettingsRestored(t, e, calls)
	})
}

// The state has to be read before the job changes it. Probing after the unlock
// would report "unlocked" for every machine.
func TestReleaseKeychainStateIsReadBeforeTheUnlock(t *testing.T) {
	e := newKeychainEnv(t)
	calls := e.run(t, releaseStep(t, unlockStep), "FAKE_PROBE=locked")
	probe := index(calls, "PROBE")
	unlock := index(calls, "unlock-keychain -p not-a-real-password "+e.keychain())
	if probe < 0 || unlock < 0 || probe > unlock {
		t.Errorf("lock state must be probed before unlock-keychain; calls:\n%s", strings.Join(calls, "\n"))
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "show-keychain-info") && index(calls, c) < probe {
			t.Errorf("probe ran after show-keychain-info, which prompts on a locked keychain:\n%s", strings.Join(calls, "\n"))
		}
	}
}

// The probe must never go through a command that raises an unlock prompt on a
// locked keychain. `security show-keychain-info` does; the workflow may run it
// only for the settings record, never as the lock-state probe.
func TestReleaseKeychainProbeDoesNotUseShowKeychainInfo(t *testing.T) {
	script := releaseStep(t, unlockStep)
	if !strings.Contains(script, "SecKeychainGetStatus") {
		t.Error("lock-state probe should read SecKeychainGetStatus")
	}
	if n := strings.Count(script, "show-keychain-info \""); n != 1 {
		t.Errorf("want show-keychain-info used once (the settings record), found %d", n)
	}
}

// The real probe, against a real keychain that this test creates and removes.
// A freshly created keychain is unlocked, so nothing here can raise a prompt;
// locked keychains are deliberately not exercised on a real machine.
func TestReleaseKeychainRealProbeSeesAnUnlockedKeychain(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("needs the macOS Security framework")
	}
	if err := exec.Command("/usr/bin/python3", "-c", "import ctypes").Run(); err != nil {
		t.Skipf("no usable /usr/bin/python3: %v", err)
	}
	e := newKeychainEnv(t)
	if err := os.Remove(filepath.Join(e.bin, "python3")); err != nil {
		t.Fatal(err)
	}
	kc := e.keychain()
	if err := os.MkdirAll(filepath.Dir(kc), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "/usr/bin/security", "create-keychain", "-p", "throwaway", kc).CombinedOutput(); err != nil {
		t.Skipf("cannot create a throwaway keychain here: %v\n%s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("/usr/bin/security", "delete-keychain", kc).Run() })

	e.run(t, releaseStep(t, unlockStep))
	rec, err := os.ReadFile(filepath.Join(e.runnerTemp, "keychain-lock-before.txt"))
	if err != nil || strings.TrimSpace(string(rec)) != "unlocked" {
		t.Fatalf("real probe on a fresh keychain recorded %q, %v; want unlocked", rec, err)
	}
}
