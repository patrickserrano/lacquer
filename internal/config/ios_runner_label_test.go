package config

import (
	"strings"
	"testing"
)

// [ci].ios_runner_label names the runner label of the iOS CI jobs that only
// test. It is written unquoted into `runs-on: [self-hosted, macOS, ARM64, …]`
// and into the actionlint label list, so the manifest may only hold a value
// that is one plain label in both.
func TestIOSRunnerLabelValidation(t *testing.T) {
	for _, tc := range []struct{ name, setting, want string }{
		{"absent", "", ""},
		{"a label of the project's own", `ios_runner_label = "test-mac"`, ""},
		{"the default, written out", `ios_runner_label = "dedicated"`, ""},
		{"dots and underscores", `ios_runner_label = "mac_pool.2"`, ""},
		{"64 characters", `ios_runner_label = "` + strings.Repeat("a", 64) + `"`, ""},

		{"empty", `ios_runner_label = ""`, "must not be empty"},
		{"65 characters", `ios_runner_label = "` + strings.Repeat("a", 65) + `"`, "ios_runner_label"},
		{"two labels", `ios_runner_label = "test-mac, dedicated"`, "ios_runner_label"},
		{"a space", `ios_runner_label = "ci mac"`, "ios_runner_label"},
		{"closes the sequence", `ios_runner_label = "test-mac]"`, "ios_runner_label"},
		{"an expression", `ios_runner_label = "${{ github.actor }}"`, "ios_runner_label"},
		{"a quote", `ios_runner_label = "test-mac\""`, "ios_runner_label"},
		{"a YAML comment", `ios_runner_label = "test-mac #"`, "ios_runner_label"},
		{"a newline", `ios_runner_label = "test-mac\nx"`, "ios_runner_label"},
		{"leading hyphen", `ios_runner_label = "-ci"`, "ios_runner_label"},
		{"a number, not a string", `ios_runner_label = 3`, "ios_runner_label"},
		{"a list", `ios_runner_label = ["test-mac"]`, "ios_runner_label"},

		// Labels the job already lists, and labels that select a runner with no
		// Xcode. GitHub compares labels without regard to case.
		{"self-hosted", `ios_runner_label = "self-hosted"`, "not a label of your own"},
		{"macOS", `ios_runner_label = "macOS"`, "not a label of your own"},
		{"ARM64", `ios_runner_label = "ARM64"`, "not a label of your own"},
		{"Linux", `ios_runner_label = "Linux"`, "not a label of your own"},
		{"the Linux gate runner", `ios_runner_label = "pi-gate"`, "not a label of your own"},
		{"ubuntu-latest", `ios_runner_label = "ubuntu-latest"`, "not a label of your own"},
		{"a hosted Linux size", `ios_runner_label = "blacksmith-2vcpu-ubuntu-2404"`, "hosted Linux runner"},
		{"a hosted Ubuntu image", `ios_runner_label = "Ubuntu-24.04"`, "hosted Linux runner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadString(t, "[project]\nname = \"demo\"\n[ci]\n"+tc.setting+"\n")
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v; want one naming %q", err, tc.want)
			}
		})
	}
}

// A manifest that says nothing asks for the label every Mac job always had,
// and only a different label counts as the project's own.
func TestIOSRunnerLabelDefault(t *testing.T) {
	// The literal, not the constant: this is the label the release workflow
	// and every unsynced project ask for, so changing it is a fleet-wide move.
	if got := (CI{}).IOSRunnerLabel(); got != "dedicated" {
		t.Fatalf("label with no setting = %q; want %q", got, "dedicated")
	}
	if (CI{}).IOSRunnerLabelIsCustom() {
		t.Error("no setting reads as a label of the project's own")
	}
	same, other := "dedicated", "test-mac"
	if (CI{IOSRunnerLabelSetting: &same}).IOSRunnerLabelIsCustom() {
		t.Error("the default written out reads as a label of the project's own")
	}
	c := CI{IOSRunnerLabelSetting: &other}
	if c.IOSRunnerLabel() != "test-mac" || !c.IOSRunnerLabelIsCustom() {
		t.Errorf("test-mac: label = %q, custom = %v", c.IOSRunnerLabel(), c.IOSRunnerLabelIsCustom())
	}
}
