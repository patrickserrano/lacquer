package tokens

import "strings"

// IOSHeavySlotScript is the shell of the "Wait for this host's heavy-job slot"
// step, the first step of every heavy Mac job: Build (Release), Test, Watch
// Tests and the release archive.
//
// A GitHub concurrency group ends at the repository, and one Mac serves every
// repository through more than one runner, so two repositories' test runs
// start side by side and each makes the other slower and flakier. The slot is
// one file on the host that every runner on it can see, locked with flock(2).
//
// The lock is held by a small background process, not by the step, because a
// job is many steps and each is its own shell. The process gives the lock
// back when:
//
//   - the job's last step removes the marker file (the normal end);
//   - the runner's worker process, the step's parent, is gone (a cancelled,
//     timed-out or crashed job, whether or not its last step ran);
//   - SLOT_HOLD_MINUTES plus five have passed (the job's own time limit, so
//     nothing can hold the slot longer than a job may run);
//   - the process itself dies, for any reason at all: the kernel drops a
//     flock with the process that held it, and no stale lock file can outlive
//     that, because the file's existence is not the lock.
//
// The file is one fixed path, /Users/Shared/ci-heavy-job.lock, and there is
// no second place to fall back to: two paths are two locks. A host where it
// cannot be opened runs the job without the slot, with the warning below.
// Whoever creates the file sets its mode to 0644 whatever their umask, and
// every later holder sets it again when it can (the owner can, another user
// cannot and need not), so a runner under another macOS user can open it.
//
// A job waits up to HEAVY_SLOT_WAIT_SECONDS (an hour) and then RUNS ANYWAY,
// with a warning annotation. The slot keeps the machine usable; it does not
// decide whether code is correct, so a fault in it must never turn every
// repository red or leave a required check queued forever. Each heavy job's
// timeout-minutes carries the same hour on top of its working time.
const IOSHeavySlotScript = "{{IOS_HEAVY_SLOT_SCRIPT}}"

// HeavySlotWaitMinutes is how long a heavy job may wait for the slot. Job
// limits add it to their working time; IOSCITestJobTimeoutWithSlot is the one
// that is computed, because the Test job's working time is configurable.
const HeavySlotWaitMinutes = 60

// IOSCITestJobTimeoutWithSlot is the Test job's timeout-minutes: its working
// limit plus the slot wait.
const IOSCITestJobTimeoutWithSlot = "{{IOS_CI_TEST_JOB_TIMEOUT_WITH_SLOT}}"

func heavySlotScript(indent string) string {
	return indent + strings.ReplaceAll(strings.TrimSpace(heavySlotShell), "\n", "\n"+indent)
}

const heavySlotShell = `
# bash -e is GitHub's default; this step must reach its own verdict.
set +e
set -uo pipefail
lock="${HEAVY_SLOT_LOCK:-/Users/Shared/ci-heavy-job.lock}"
wait_max="${HEAVY_SLOT_WAIT_SECONDS:-3600}"
hold_max="${HEAVY_SLOT_HOLD_SECONDS:-$(( (${SLOT_HOLD_MINUTES:-45} + 5) * 60 ))}"
poll="${HEAVY_SLOT_POLL_SECONDS:-2}"
dir="${RUNNER_TEMP:-/tmp}/heavy-slot"
mkdir -p "$dir"
rm -f "$dir/held" "$dir/failed"
proceed() {
  echo "::warning title=No heavy-job slot::$* This job runs without the slot, so another heavy job may run beside it."
  exit 0
}
command -v perl >/dev/null 2>&1 || proceed "perl is not installed on this runner."

# The holder. It polls for the lock instead of blocking on it, so it can see
# its job end while it is still waiting and never takes a slot for a dead job.
# shellcheck disable=SC2016  # the single-quoted text is Perl, not shell
nohup perl -e '
  use Fcntl qw(:DEFAULT :flock);
  my ($lock, $dir, $hold, $wait, $poll, $watch) = @ARGV;
  sub alive { return 1 if $watch <= 1; return kill(0, $watch) || $!{EPERM} }
  sub nap { select(undef, undef, undef, $poll) }
  sub fail { open(my $f, ">", "$dir/failed"); print $f "$_[0]\n"; exit 3 }
  sysopen(my $fh, $lock, O_RDONLY | O_CREAT | O_NOFOLLOW, 0644) or fail("cannot open $lock: $!");
  chmod 0644, $fh;
  my $give_up = time + $wait + 30;
  until (flock($fh, LOCK_EX | LOCK_NB)) {
    exit 0 unless alive() && time < $give_up;
    nap();
  }
  open(my $h, ">", "$dir/held") or fail("cannot write $dir/held: $!");
  print $h "$$\n";
  close $h;
  my $end = time + $hold;
  nap() while time < $end && -e "$dir/held" && alive();
' "$lock" "$dir" "$hold_max" "$wait_max" "$poll" "$PPID" > "$dir/holder.log" 2>&1 < /dev/null &
holder=$!

echo "Waiting for this host's heavy-job slot ($lock)."
started=$(date +%s)
last_note=$started
while [ ! -e "$dir/held" ]; do
  now=$(date +%s)
  if [ -e "$dir/failed" ] || ! kill -0 "$holder" 2>/dev/null; then
    [ -e "$dir/held" ] && break
    proceed "The slot could not be taken ($(cat "$dir/failed" "$dir/holder.log" 2>/dev/null | tr '\n' ' '))."
  fi
  if [ $(( now - started )) -ge "$wait_max" ]; then
    kill "$holder" 2>/dev/null
    proceed "Another job still held the slot after $(( wait_max / 60 )) minutes."
  fi
  if [ $(( now - last_note )) -ge 300 ]; then
    echo "Still waiting after $(( (now - started) / 60 )) minutes: another heavy job is running on this host."
    last_note=$now
  fi
  sleep "$poll"
done
echo "Took the slot after $(( $(date +%s) - started ))s. It is freed by this job's last step, when this job's runner process ends, or after $(( hold_max / 60 )) minutes, whichever comes first."
`

// heavySlotWaitStep renders the wait step for a job whose steps are generated
// in Go (the watch job), at the step indentation ci.yml uses. heavySlotFreeStep
// is the step that gives the slot back, which is that job's last.
func heavySlotWaitStep(holdMinutes string) string {
	return `      # One heavy job per Mac at a time, across every repository and runner on
      # it. internal/tokens/heavy_slot.go says how the slot is held and freed.
      - name: Wait for this host's heavy-job slot
        timeout-minutes: 65
        env:
          SLOT_HOLD_MINUTES: ` + holdMinutes + `
        run: |
` + heavySlotScript("          ")
}

const heavySlotFreeStep = `      - name: Free this host's heavy-job slot
        if: always()
        run: rm -f "$RUNNER_TEMP/heavy-slot/held"`
