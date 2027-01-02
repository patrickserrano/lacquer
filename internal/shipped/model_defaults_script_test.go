package shipped

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// check-model-defaults.sh is a pre-commit check run through `env bash`, and on
// a Mac with no other bash installed that is /bin/bash 3.2. The script read
// its file list with `mapfile`, a bash 4 builtin, so there it stopped at
// "mapfile: command not found" (exit 127) before it looked at one model: every
// commit failed the check, whatever the models said.

// bashFourOnly is what bash 3.2 does not have and a shipped iOS script must
// therefore not use: the array-reading builtins, case conversion in an
// expansion, and associative arrays.
var bashFourOnly = regexp.MustCompile(`\b(mapfile|readarray)\b|\$\{[A-Za-z_][A-Za-z0-9_]*(,,|\^\^)\}|\bdeclare -A\b`)

// Static, so it fails on any machine: the Linux runner this suite runs on has
// a newer bash, where the behaviour test below cannot tell the difference.
func TestIOSScriptsRunUnderTheBashAMacShips(t *testing.T) {
	dir := filepath.Join(root(t), "profiles", "ios", "root", "scripts")
	scripts, err := filepath.Glob(filepath.Join(dir, "*.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if len(scripts) == 0 {
		t.Fatalf("no scripts under %s; this test read the wrong directory", dir)
	}
	for _, path := range scripts {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if m := bashFourOnly.FindString(line); m != "" {
				t.Errorf("%s:%d uses %q, which bash 3.2 (the bash a Mac ships) does not have: %s", filepath.Base(path), i+1, m, strings.TrimSpace(line))
			}
		}
	}
}

func TestModelDefaultsCheckReadsEveryModel(t *testing.T) {
	script := filepath.Join(root(t), "profiles", "ios", "root", "scripts", "check-model-defaults.sh")
	// `bash` as the pre-commit entry finds it, and /bin/bash by path: on a Mac
	// that is 3.2, the one the script used to die under.
	shells := []string{"bash"}
	if _, err := os.Stat("/bin/bash"); err == nil {
		shells = append(shells, "/bin/bash")
	}
	const good = "import SwiftData\n\n@Model\nfinal class Good {\n    var name: String = \"\"\n    var note: String?\n}\n"
	const bad = "import SwiftData\n\n@Model\nfinal class Bad {\n    var name: String = \"\"\n    var count: Int\n}\n"
	for _, shell := range shells {
		t.Run(shell, func(t *testing.T) {
			run := func(files map[string]string) (string, int) {
				t.Helper()
				// A directory with a space: the list is read line by line.
				src := filepath.Join(t.TempDir(), "My App")
				for rel, body := range files {
					full := filepath.Join(src, rel)
					if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.MkdirAll(src, 0o755); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(shell, script, src)
				out, err := cmd.CombinedOutput()
				code := 0
				if err != nil {
					ee, ok := err.(*exec.ExitError)
					if !ok {
						t.Fatalf("could not run %s: %v", shell, err)
					}
					code = ee.ExitCode()
				}
				return string(out), code
			}

			if out, code := run(map[string]string{"Models/Good.swift": good, "View.swift": "struct V {}\n"}); code != 0 || !strings.Contains(out, "All @Model stored properties have inline defaults.") {
				t.Errorf("models with defaults: exit %d, want 0 and the all-clear line:\n%s", code, out)
			}
			if out, code := run(map[string]string{"View.swift": "struct V {}\n"}); code != 0 || !strings.Contains(out, "No @Model classes found") {
				t.Errorf("no models: exit %d, want 0 and a line saying none were found:\n%s", code, out)
			}
			// The violation is in the second of two model files, in a folder
			// with a space: a list that held only its first entry, or split a
			// path on the space, would pass this.
			out, code := run(map[string]string{"Models/Good.swift": good, "Other Models/Bad.swift": bad})
			if code != 1 {
				t.Fatalf("a model missing a default: exit %d, want 1:\n%s", code, out)
			}
			if !strings.Contains(out, "Other Models/Bad.swift:6") || !strings.Contains(out, "var count: Int") {
				t.Errorf("the violation is not reported by file and line:\n%s", out)
			}
			if strings.Contains(out, "Good.swift") {
				t.Errorf("a model with defaults is reported:\n%s", out)
			}
		})
	}
}
