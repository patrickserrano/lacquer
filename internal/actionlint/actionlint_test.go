package actionlint

import (
	"strings"
	"testing"

	"github.com/patrickserrano/lacquer/internal/version"
)

func TestCheckRejectsEveryMissingLabel(t *testing.T) {
	good, err := Merge("", version.Version{})
	if err != nil {
		t.Fatal(err)
	}
	for _, label := range strings.Split(Labels, "\n") {
		broken := strings.Replace(good, "    - "+label+"\n", "", 1)
		if err := Check([]byte(broken)); err == nil {
			t.Fatalf("accepted missing label %s", label)
		}
	}
}

func TestMergeRejectsMalformedConfig(t *testing.T) {
	for _, input := range []string{"self-hosted-runner: [bad]\n", "self-hosted-runner:\n  labels: nope\n", "self-hosted-runner:\n  labels: [1]\n", "paths: [\n", "# lacquer:actionlint:start v1.0.0\n"} {
		if _, err := Merge(input, version.Version{}); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
}

func TestHostedRunnerValues(t *testing.T) {
	for _, ok := range []string{"blacksmith-2vcpu-ubuntu-2404", "ubuntu-latest"} {
		if err := ValidHostedValue(ok); err != nil {
			t.Errorf("rejected allowed value %q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "blacksmith-4vcpu-ubuntu-2404", "blacksmith-2vcpu-ubuntu-2404-arm", "ubuntu-24.04", "macos-latest", "Ubuntu-Latest"} {
		if err := ValidHostedValue(bad); err == nil {
			t.Errorf("accepted unknown value %q", bad)
		}
	}
}

func TestCheckHostedRunsOn(t *testing.T) {
	for _, expr := range []string{HostedRunsOn, "${{ vars.CI_RUNNER || 'ubuntu-latest' }}"} {
		if err := CheckHostedRunsOn(expr); err != nil {
			t.Errorf("rejected %q: %v", expr, err)
		}
	}
	for _, expr := range []string{
		"blacksmith-2vcpu-ubuntu-2404",                                // allowed label, but hardcoded: ignores the switch
		"ubuntu-latest",                                               // same
		"blacksmith-4vcpu-ubuntu-2404",                                // 4-core
		"${{ vars.CI_RUNNER || 'blacksmith-4vcpu-ubuntu-2404' }}",     // 4-core fallback
		"${{ vars.CI_RUNNER || 'blacksmith-2vcpu-ubuntu-2404-arm' }}", // ARM fallback
		"${{ vars.CI_RUNNER || 'some-unknown-label' }}",               // unknown fallback
		"${{ vars.CI_RUNNER || '' }}",                                 // empty fallback
		"${{ vars.OTHER_RUNNER || 'blacksmith-2vcpu-ubuntu-2404' }}",  // a second variable
		"${{ vars.CI_RUNNER }}",                                       // no fallback: an unset variable is an empty label
		"${{ vars.CI_RUNNER || 'blacksmith-2vcpu-ubuntu-2404' }} ",    // trailing junk
	} {
		if err := CheckHostedRunsOn(expr); err == nil {
			t.Errorf("accepted %q", expr)
		}
	}
}

// A project may name a runner label of its own for its iOS CI test jobs. The
// managed list then holds it after the shipped ones; a project that names none,
// or names one the list already has, keeps the list it had, to the byte.
func TestAProjectsOwnRunnerLabelJoinsTheList(t *testing.T) {
	const shipped = "    - dedicated\n    - pi-gate\n    - blacksmith-2vcpu-ubuntu-2404"
	for name, project := range map[string][]string{"none": nil, "empty": {""}, "the default": {"dedicated"}, "another shipped label": {"pi-gate"}} {
		if got := Body(project...); got != shipped {
			t.Errorf("%s: Body = %q; want the shipped list unchanged, %q", name, got, shipped)
		}
	}
	if got, want := Body("second-mac"), shipped+"\n    - second-mac"; got != want {
		t.Errorf("Body(second-mac) = %q; want %q", got, want)
	}
	if got, want := Body("second-mac", "second-mac"), shipped+"\n    - second-mac"; got != want {
		t.Errorf("a label given twice is listed twice: %q", got)
	}

	plain, err := Merge("", version.Version{})
	if err != nil {
		t.Fatal(err)
	}
	with, err := Merge("", version.Version{}, "second-mac")
	if err != nil {
		t.Fatal(err)
	}
	if err := Check([]byte(with), "second-mac"); err != nil {
		t.Errorf("the merged file does not satisfy its own check: %v", err)
	}
	// The label the manifest chose is required exactly as the shipped ones are.
	if err := Check([]byte(plain), "second-mac"); err == nil || !strings.Contains(err.Error(), "second-mac") {
		t.Errorf("a file without the project's label passed the check: %v", err)
	}
	// Dropping the setting drops the label on the next merge, and nothing else.
	back, err := Merge(with, version.Version{})
	if err != nil {
		t.Fatal(err)
	}
	if back != plain {
		t.Errorf("merging without the label over a file that had it left:\n%s\nwant:\n%s", back, plain)
	}
	// And a project's own entry outside the managed region is left alone.
	project := "self-hosted-runner:\n  labels:\n    - mine\n"
	merged, err := Merge(project, version.Version{}, "second-mac")
	if err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"mine", "dedicated", "second-mac"} {
		if !strings.Contains(merged, "- "+label+"\n") {
			t.Errorf("merged file lost %q:\n%s", label, merged)
		}
	}
}
