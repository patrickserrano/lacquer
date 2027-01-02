# iOS profile

Shared iOS CI builds and tests declared products after generating any
`project.yml` with XcodeGen. The settings below are opt-in; omitted settings
retain the profile's default behavior.

## Test timeouts

For a project whose unit suite exceeds the default step timeout, set both
limits in `.lacquer.toml`:

```toml
[ci]
ios_test_job_timeout_minutes = 90
ios_test_step_timeout_minutes = 60
```

The defaults are **20 minutes for the Test job** and **10 minutes for its Run
Tests step**. Each value must be an integer from 1 to 360, and the step limit
must not exceed the job limit, including when the other value is omitted.
These settings do not change test selection or other jobs' timeouts.

The rendered `timeout-minutes` of each heavy Mac job is its working limit plus
60: the time the job may wait for the host's heavy-job slot (see below).

## A second Mac for the test jobs

Every Mac job asks for `[self-hosted, macOS, ARM64, dedicated]`. To let another
machine share the testing without ever being handed a release, give the test
jobs a runner label of their own:

```toml
[ci]
ios_runner_label = "test-mac"
```

| Job | Label with the setting |
|---|---|
| `Lint`, `Build (Release)`, `Test`, `Watch Tests` | the one you named |
| The release workflow's archive-and-upload job | `dedicated`, always |
| `Cleanup Runner` | one leg for each of the two |

Put the new label on every runner that should take test jobs, the existing
ones included, **before** a project that names it merges: a job whose label no
online runner carries waits in the queue. A machine that must not sign gets
the new label and not `dedicated`. A project that sets nothing renders the
same `runs-on` lines as before, so it stays on the `dedicated` runners.

The label is also added to the managed list in `.github/actionlint.yaml`. It
must be one plain label (letters, digits, `.`, `_`, `-`; at most 64
characters) and not one the job already lists or one that selects a Linux
runner.

**What a second machine needs.** The test jobs keep nothing on one host: the
proof that a commit was tested is read from the GitHub API and the run's
artifact, and the heavy-job slot and the cleanup locks are per host on purpose.
What each machine must have for itself:

- Xcode at `/Applications/Xcode.app`, or `DEVELOPER_DIR` set in the runner's
  own environment to the Xcode it should use. The test jobs no longer set
  `DEVELOPER_DIR` for the whole workflow, which used to override the runner's
  value; each job's `Verify the toolchain` step keeps the runner's and falls
  back to the fixed path. It never reads `xcode-select`. Licence accepted and
  first-launch tasks done for that Xcode.
- The same Xcode version as the other machines. A project that sets
  `xcode_version` fails by name on a machine that differs; one that does not
  is built by whichever Xcode the job lands on.
- The pinned iOS simulator runtime (and the watchOS one, for a project with
  watch tests). Without it the Test job falls back to the newest installed
  runtime with a warning, so two machines would test on two iOS versions.
- `swiftlint`, `xcodegen`, `jq` and `git-lfs` on the runner's `PATH`, at the
  versions the other machines have: none of them is pinned by the workflow,
  and a different SwiftLint is a different set of rules. `xcbeautify` is
  installed by Homebrew on first use, so `brew` must be on `PATH` too.
  SwiftFormat is pinned and downloads itself.
- Network access to GitHub releases (the pinned SwiftFormat and the lacquer
  binary) and to the Actions cache.

The first run of each project on a new machine is slower: DerivedData and the
Swift package checkout live in that runner's own work directory and start
empty, with the Actions cache as the fallback for packages.

`Cleanup Runner` cleans only the runner its job lands on. With two labels it
sends one leg to each every night from every repository, and the per-runner
stamp makes a repeat visit a no-op; which runner a leg lands on, among those
that carry its label, is the queue's choice and not the workflow's.

## What runs when

| Event | Mac jobs |
|---|---|
| Pull request | `Lint` and `Test` (and `Watch Tests` when declared). `Build (Release)` only when the diff can reach it. |
| Push to the default branch, same tree as the pull request's green run | None. The run reuses the pull request's result. |
| Push to the default branch, tree differs (the branch moved after the pull request's last run) | None. The run is recorded as `deferred`; the nightly run tests the combined branch. |
| Any other push | Everything. |
| Nightly (`ios-nightly.yml` starts an iOS CI run of the default branch) | Everything, when no green run has passed the tests for the head commit's tree: a deferred merge, or a commit with no proof. Otherwise nothing. |
| Release | The release workflow accepts only a full green run (tests and Release build) of the exact commit, and starts one if there is none. |

**Build (Release) on a pull request.** It is skipped only when every changed
file is a doc, a string or asset catalog, or a Swift source whose changed lines
all sit outside every `#if` block that a build configuration can switch
or a destination can switch (`#if DEBUG`, `#if !DEBUG`, any custom flag,
`#if targetEnvironment(simulator)`, `#if arch(...)`; `#else` branches included).
`Test` builds for the simulator, so this job is the only device build a pull
request gets. `#if os(iOS)` and `#if canImport(UIKit)` do not count.
Every other file builds Release: a project file, a package manifest
(`Package.swift` or `Package@swift-6.0.swift`), a build setting, a workflow, an
entitlement, a script, a file of a kind the list does not name.
So does any diff the step cannot read.

A Swift change outside every such block can still break only Release, for
example a call to a helper that exists only under `#if DEBUG`. It can reach the
default branch. It cannot ship: the release workflow builds Release on the
exact commit first. Before that, the next pull request that needs the build
finds it. The nightly run does not run for it: a tree whose tests passed is
not tested again at night for the sake of one build.

**The nightly run.** `ios-nightly.yml` holds the timer (02:23 UTC) and does one
thing: it dispatches `ios-ci.yml` on the default branch with the `nightly`
input set. It runs on the free Linux role and spends no Mac time. It starts
nothing while another push or dispatched iOS CI run of the same commit is still
going (that run decides), and a night on which the run cannot be started is
red.

The run it starts is iOS CI's own, named `iOS CI nightly`, in a concurrency
group of its own per branch, so that it never holds up or cancels a merge's
run and a nightly started by hand on another branch never cancels this one. It skips
every Mac job when the head commit's tests are already proven green: iOS CI
has, on this commit, a green dispatched run (an earlier nightly, or a release's
full run) or a green push run whose record says the whole test suite ran for
this tree. The first kind of proof does not expire with an artifact, so a
branch nobody pushes to costs two API calls a night, however short the
repository's artifact retention is.

The timer is a workflow of its own because a retired project
(`[project].retired`) stops receiving every scheduled workflow. It loses
`ios-nightly.yml` and keeps `ios-ci.yml`, so its pull requests are still
checked and nothing runs there at night.

**The run record.** Every run's `CI OK` job uploads `test-selection.json` with a
`mode`: `full` (tests and Release build), `tests` (Release build skipped),
`failed` (a job did not pass in this attempt), `reused`, `deferred`, `proven`
(the nightly found the commit's tests already green) or `none`. `full` and
`tests` are written only when the jobs they speak for passed. The release
workflow reads the record and accepts `full` only.

**A crashed test host fails the job.** `xcodebuild` relaunches a test host that
exits unexpectedly and runs the tests that are left. A crash that belongs to no
single test fails none of them, so the run exits 0. `Test` and `Watch Tests`
read the raw `xcodebuild` log and fail when it says the host was restarted.

## One heavy job per Mac

`Build (Release)`, `Test`, `Watch Tests` and the release archive each wait for
one host-wide slot in their first step and give it back in their last. Two
repositories' jobs, or two runners on the same Mac, therefore never build or
boot a simulator side by side. A GitHub `concurrency` group cannot do this: it
ends at the repository.

- The slot is an exclusive `flock(2)` on `/Users/Shared/ci-heavy-job.lock`, held
  by a small background process for the length of the job. There is one path
  and no fallback; the file is kept at mode 0644 so runners under different
  macOS users can all open it.
- It is given back when the job's last step runs (`if: always()`), when the
  runner's worker process is gone, at the job's own time limit, or when the
  holding process dies. The lock is the kernel's, so no stale file can hold it.
- A job waits up to 60 minutes, then runs anyway with a
  `No heavy-job slot` warning. The slot keeps the machine usable; it never fails
  a check.
- The job limit carries that hour, so the long steps have limits of their own:
  `Build Release` 25 minutes and the release's `Build and archive` 45, the
  limits those jobs had before.
- Any other workflow on the same Mac joins by holding `flock` on the same file
  while it does heavy work.

## Failing on Swift warnings in your own sources

Some Swift 6 diagnostics (the `[#SendableMetatypes]` group is one) stay
warnings on current Xcode even under `SWIFT_TREAT_WARNINGS_AS_ERRORS=YES`,
`-warnings-as-errors` or `-Werror <group>`, while an ordinary warning escalates
under the same flags. A CI that relies on those flags alone goes green with the
warning printed in its log. This opt-in gate reads the log instead:

```toml
[ci]
ios_fail_on_own_source_warnings = true
# optional; this is the default
ios_own_source_warnings_allowlist = ".lacquer-warning-allowlist"
```

**Default off.** With the key absent or `false` the rendered workflow is
byte-for-byte what it was before the option existed.

When on, a step follows the Release build and another follows the tests. Each
reads the raw `xcodebuild` log the job already keeps (`xcodebuild-release.log`,
`xcodebuild.log`) and fails if it holds a Swift warning, a line of the form
`<path>.swift:<line>:<col>: warning: …`, whose file is inside the repository.
These are not gated: a path under `SourcePackages`, `.build` or any
`*DerivedData*` directory (SPM checkouts and generated sources), and a path
outside the checkout. A relative path counts as the repository's own. The
checkout is recognised however the runner spells it (`$PWD`, `$GITHUB_WORKSPACE`
and their physical paths). Objective-C, linker and build-setting warnings are
not Swift warnings and are not gated.

On failure the step prints each offending line, once however often xcodebuild
repeated it, then a count, and exits non-zero. It runs only after the build or
test step passed, so `xcodebuild`'s own failure still fails the job first and
its exit status is never replaced. A passing run prints how many warnings it
scanned and how they split, so a pass shows the scan ran.

**Allowlist.** Known and accepted warnings go in a file of extended regular
expressions, one per line, in the repository (default
`.lacquer-warning-allowlist`, beside `.lacquer.toml`). Each is matched against
the whole warning line, path included, so `SendableMetatypes` allows the group
and `Feature\.swift:41:17` allows one site. Blank lines and `#` comments are
ignored. A missing file is an empty allowlist. The step fails, whether or not a
warning needed the allowlist, if a line is not a valid regex or matches an empty
string (which would allow everything). Setting
`ios_own_source_warnings_allowlist` without the gate on is an error at sync.
Edit the allowlist in a pull request like any code: it is a project file, not
managed by lacquer.

**What it cannot see.** The gate reads what the build printed. The dedicated
runner keeps `DerivedData` between runs, so a warm incremental build reprints
only the files that recompiled. A warning enters through a changed file, which
recompiles, so it is caught on the pull request that introduces it; one already
on the default branch and untouched is not reprinted and not re-reported. The
Swift package and watchOS test steps are not covered.

## Generated projects and package pins

A project that git-ignores its generated `.xcodeproj` can keep one committed
lockfile outside that directory:

```toml
[ios]
package_resolved = "ci_scripts/Package.resolved"
```

The path is relative to the repository root, even for a nested iOS component;
an existing source path such as `Config/Package.resolved` works too. Commit
that file and retain it as the only source of truth. Do not commit another
copy inside the generated project.

When enabled, the existing XcodeGen bootstrap is followed by a copy into
`<project.xcodeproj>/project.xcworkspace/xcshareddata/swiftpm/Package.resolved`
before package resolution, caching, or builds. CI and release workflows use
the same source. Missing or untracked sources fail rather than falling back
to a fresh resolution. A tracked destination is rejected to prevent two
committed lockfiles from drifting. With no `ios.package_resolved`, no copy step
is rendered.

Both `project.xcodeproj` and `ios.package_resolved` are repository-relative.
For a component at `ios/`, declare `xcodeproj = "ios/Demo.xcodeproj"` under
`[project]`. XcodeGen runs inside `ios/`; the copy step explicitly runs at the
repository root, so neither path gets the component prefix applied twice.

The package guard remains strict: pins that disagree with the generated
project's package requirements fail the job. Update the source lockfile when
changing requirements; copying it never resolves or repairs pins.

## CI release downloads

CI installers across the iOS, web and Supabase profiles retry transient release
downloads five times, waiting 15, 30, 60 and 120 seconds. Each curl attempt has a
5-second connect timeout and 10-second total timeout; HTTP 404 fails immediately.
HTTP 403 retries only when the final response has a rate-limit signal
(`x-ratelimit-remaining: 0` or `retry-after`). Retry-After seconds/HTTP dates
can extend a delay within the total 225-second wait budget; a delay that will
not fit goes straight to authenticated fallback. Plain 403 still fails fast.
After exhaustion, the step uses `gh release download` with the workflow token,
bounded to 30 seconds. Hosted runner images include gh; self-hosted runners
without it use authenticated API requests with curl and Python 3's JSON parser.
The API requests have 15-second limits each. No extra token scope is required
for these public assets. Both the archive and `checksums.txt` use this policy.
The pinned tag and checksum source stay the same; checksum mismatches fail
without retrying, and the checks never run an unverified download.

## Temporary lint and formatting debt

```toml
[baseline.relax]
lint = { until = "2026-12-01", reason = "Existing style violations being migrated" }
format = { until = "2026-12-31", reason = "Existing formatting violations being migrated independently" }
```

`lint` applies only to SwiftLint; `format` applies only to SwiftFormat. Each
tool still runs and logs findings, but its failure is non-blocking through its
own date (inclusive, UTC). Each entry needs its own nonempty reason and valid
expiry date. Expired or malformed entries fail their tool's step, even when
the tool passes. Removing an entry restores strict checks for that tool.
The existing `scripts/docs-relaxation.sh` reader applies the runtime date; no
workflow regeneration is needed when the date passes.

## Documentation commit hook (opt-in)

Documentation coverage is a writing convention, not a default commit gate.
A default iOS sync installs no `swiftlint-docs` pre-commit entry,
`scripts/docs-hook.sh`, or component `.swiftlint-docs.yml`. To retain the
previous documentation check explicitly:

```toml
[ios]
documentation_hook = true
```

This installs the existing hook and files unchanged. Its two doctor probes
run only with the opt-in; otherwise doctor explicitly reports them skipped.
In iOS-only projects, `scripts/docs-relaxation.sh` is included only for the
opt-in or a declared lint/format relaxation, including a project-owned style
workflow. Other profiles, including
mixed-profile projects, retain their existing reader bytes. The ordinary
SwiftLint and SwiftFormat gates are unchanged.

Existing projects lose the hook entry on their next sync. Sync also removes
these retired files when they are clean tracked regular files, recorded in
the lock, and match a known published legacy render byte-for-byte. Their lock entries
are cleared, so the next `lacquer audit --ci` passes without hand deletions.
The now-unused reader is retired too in iOS-only projects.
Edited, untracked, symlinked or project-owned files are preserved and reported
for review; a matching hand-edited lock alone cannot authorize removal.
The general orphan policy is unchanged and still blocks audit on leftovers.
Existing `[baseline.relax] documentation` entries remain valid and can be
removed when the documentation hook is disabled. With the opt-in, the existing
runtime relaxation and expiry checks still apply.
