package tokens

import (
	"strings"

	"github.com/patrickserrano/lacquer/internal/config"
)

// IOSCIRunnerLabel is the custom runner label of the iOS CI jobs that only
// test: Lint, Build (Release), Test and Watch Tests. It renders
// config.DefaultIOSRunnerLabel unless the manifest sets [ci].ios_runner_label,
// so a project that sets nothing keeps the `runs-on:` lines it has.
//
// The release workflow does not carry this token and must not: it signs and
// archives, which needs the signing identity and the archive volume of the
// runner that label names. A second machine can therefore be given the test
// jobs' label alone and never be handed a release.
const IOSCIRunnerLabel = "{{IOS_CI_RUNNER_LABEL}}"

// IOSCleanupRunsOn is the cleanup job's `runs-on:` line, and, when the test
// jobs have a label of their own, the matrix that sends one leg to each label.
const IOSCleanupRunsOn = "{{IOS_CLEANUP_RUNS_ON}}"

// IOSDeveloperDirScript is the shell, at the start of each Mac job's "Verify
// the toolchain" step, that settles which Xcode the job uses.
const IOSDeveloperDirScript = "{{IOS_DEVELOPER_DIR_SCRIPT}}"

// macRunsOn is the `runs-on:` value of a self-hosted Mac job with one custom
// label.
func macRunsOn(label string) string {
	return "[self-hosted, macOS, ARM64, " + label + "]"
}

// cleanupRunsOn renders IOSCleanupRunsOn.
//
// The cleanup acts on the runner its job lands on and nothing else, so it
// reaches a machine only through a label that machine's runners carry. With
// one label for every Mac job that is the single line the workflow always had.
// With a second label for the test jobs there may be a machine that carries
// only that one, and a job that asks for the default label would never land
// there; its simulators and orphaned processes would be cleaned by nothing.
// So the job becomes one leg per label.
//
// A leg still lands on ONE runner, whichever matching runner the queue hands
// it to, exactly as the single job always has on a host with several runners.
// What turns that into every runner is what the workflow's header describes:
// every repository sends its legs each night, and the per-runner stamp makes
// a second visit to a runner that was already cleaned a few seconds' no-op.
func cleanupRunsOn(cfg *config.Config) string {
	if !cfg.CI.IOSRunnerLabelIsCustom() {
		return "runs-on: " + macRunsOn(config.DefaultIOSRunnerLabel)
	}
	return strings.Join([]string{
		`runs-on: [self-hosted, macOS, ARM64, "${{ matrix.label }}"]`,
		`    # One leg per runner label this project's Mac jobs ask for: the release`,
		`    # workflow's, and the CI test jobs' own ([ci].ios_runner_label). A machine`,
		`    # that carries only the second is reached by no job that asks for the`,
		`    # first. Each leg cleans the one runner it lands on; the stamp in the step`,
		`    # below makes a repeat visit to a runner a no-op.`,
		`    strategy:`,
		`      # One label with no runner online must not cancel the other's leg.`,
		`      fail-fast: false`,
		`      matrix:`,
		`        label: [` + config.DefaultIOSRunnerLabel + `, ` + cfg.CI.IOSRunnerLabel() + `]`,
	}, "\n")
}

// DefaultDeveloperDir is the Xcode a Mac job uses on a runner that names none.
const DefaultDeveloperDir = "/Applications/Xcode.app/Contents/Developer"

// developerDirScript renders IOSDeveloperDirScript at the given indentation.
//
// The workflow used to set DEVELOPER_DIR itself, for every job, to the one
// path above. A workflow-level value wins over the runner's own environment,
// so a runner on a machine that keeps more than one Xcode, and says which one
// CI should use by setting DEVELOPER_DIR, was silently given the other. The
// step now keeps a value the runner already has and falls back to the fixed
// path, and it never reads `xcode-select`: what that points at is host state
// that changes without a PR, which is the reason the path was pinned at all.
//
// It writes the result to GITHUB_ENV, so every later step of the job builds
// with the same Xcode this step checked, and it fails by name when the
// directory is not there rather than letting the licence check below report a
// missing Xcode as an unaccepted licence.
func developerDirScript(indent string) string {
	return indent + strings.ReplaceAll(strings.TrimSpace(developerDirShell), "\n", "\n"+indent)
}

const developerDirShell = `
# Which Xcode. A runner that sets DEVELOPER_DIR in its own environment keeps
# it (a machine with more than one Xcode says which one CI uses that way); a
# runner that sets nothing gets the fixed path, never what xcode-select
# points at. Later steps of this job read the same value from GITHUB_ENV.
DEVELOPER_DIR="${DEVELOPER_DIR:-` + DefaultDeveloperDir + `}"
if [ ! -d "$DEVELOPER_DIR" ]; then
  echo "::error::DEVELOPER_DIR is '$DEVELOPER_DIR', which is not a directory on this runner. Install Xcode there, or set DEVELOPER_DIR in this runner's environment to the Xcode it should use."
  exit 1
fi
export DEVELOPER_DIR
echo "DEVELOPER_DIR=$DEVELOPER_DIR" >> "$GITHUB_ENV"
echo "DEVELOPER_DIR=$DEVELOPER_DIR"
`
