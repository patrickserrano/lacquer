package shipped

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/patrickserrano/lacquer/internal/config"
	"github.com/patrickserrano/lacquer/internal/tokens"
	"gopkg.in/yaml.v3"
)

// releaseStep returns the `run:` script of the named step in the rendered iOS
// release workflow, failing if the step is missing or appears more than once.
func releaseStep(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root(t), "profiles", "ios", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Project: config.Project{ProjectName: "P", Scheme: "P", BundleID: "com.x.p", AscAppID: "1", Xcodeproj: "P.xcodeproj"}}
	out, missing := tokens.Substitute(string(raw), tokens.Values(cfg, ""))
	if len(missing) > 0 {
		t.Fatalf("unsubstituted tokens: %v", missing)
	}
	var doc struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `yaml:"name"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("rendered release workflow is not valid YAML: %v", err)
	}
	var found []string
	for _, job := range doc.Jobs {
		for _, st := range job.Steps {
			if st.Name == name {
				found = append(found, st.Run)
			}
		}
	}
	if len(found) != 1 {
		t.Fatalf("want exactly one %q step, found %d", name, len(found))
	}
	return found[0]
}

var codemagicPin = regexp.MustCompile(`(?m)^CODEMAGIC_VERSION=(\d+)\.(\d+)\.(\d+)$`)

func pinnedCodemagic(t *testing.T) (string, [3]int) {
	t.Helper()
	m := codemagicPin.FindStringSubmatch(releaseStep(t, "Install Codemagic CLI tools"))
	if m == nil {
		t.Fatal("install step does not set CODEMAGIC_VERSION=<x.y.z>")
	}
	var v [3]int
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return m[1] + "." + m[2] + "." + m[3], v
}

// Before 0.70.1, `app-store-connect publish` looked for altool's
// "UPLOAD SUCCEEDED" with re.match, which only reads the first line. Xcode 27's
// altool prints an ERROR: line (CDUploaderStateInfoResumeFilePath) on every
// upload and exits 0, so every successful upload was reported as
// "Failed to publish" and the release went red with the build already in
// App Store Connect.
func TestCodemagicPinIncludesUploadSuccessFix(t *testing.T) {
	pin, v := pinnedCodemagic(t)
	fixed := [3]int{0, 70, 1}
	for i := range v {
		if v[i] != fixed[i] {
			if v[i] < fixed[i] {
				t.Fatalf("codemagic-cli-tools pinned at %s; 0.70.1 is the first version that accepts an upload when altool also logs ERROR:", pin)
			}
			return
		}
	}
}

// fakeTools writes a pipx that records each call and "installs" an
// app-store-connect reporting the requested version into $PIPX_BIN_DIR, and a
// brew that does nothing.
func fakeTools(t *testing.T, dir string) (bin, calls string) {
	t.Helper()
	bin = filepath.Join(dir, "fakebin")
	calls = filepath.Join(dir, "pipx-calls")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	pipx := `#!/bin/bash
echo "PIPX_HOME=$PIPX_HOME $*" >> "` + calls + `"
spec="${@: -1}"
mkdir -p "$PIPX_BIN_DIR"
printf '#!/bin/sh\necho "app-store-connect %s"\n' "${spec#*==}" > "$PIPX_BIN_DIR/app-store-connect"
chmod +x "$PIPX_BIN_DIR/app-store-connect"
`
	if err := os.WriteFile(filepath.Join(bin, "pipx"), []byte(pipx), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "brew"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, calls
}

func runInstall(t *testing.T, script, home, bin string) (ghPath, ghEnv string) {
	t.Helper()
	dir := t.TempDir()
	ghPath, ghEnv = filepath.Join(dir, "path"), filepath.Join(dir, "env")
	cmd := exec.Command("bash", "-e", "-c", script)
	cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin", "GITHUB_PATH=" + ghPath, "GITHUB_ENV=" + ghEnv}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install step failed: %v\n%s", err, out)
	}
	return ghPath, ghEnv
}

func readOr(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// On a persistent self-hosted runner, `pipx install x==N` with any other
// version already installed exits 0 without installing N. The install step has
// to put the pinned version on PATH whatever the machine already holds, and
// not reinstall it on every run.
func TestCodemagicInstallPutsThePinOnPath(t *testing.T) {
	pin, _ := pinnedCodemagic(t)
	script := releaseStep(t, "Install Codemagic CLI tools")
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	bin, calls := fakeTools(t, dir)

	// An older copy in the default pipx home, as the runner had.
	stale := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "app-store-connect"), []byte("#!/bin/sh\necho 'app-store-connect 0.69.0'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	ghPath, ghEnv := runInstall(t, script, home, bin)
	got := strings.TrimSpace(readOr(t, calls))
	if strings.Count(got, "\n") != 0 || !strings.Contains(got, "codemagic-cli-tools=="+pin) || !strings.Contains(got, "PIPX_HOME="+home+"/") {
		t.Fatalf("first run: want one pipx install of %s into a version-specific PIPX_HOME, got:\n%s", pin, got)
	}
	lines := strings.Split(strings.TrimSpace(readOr(t, ghPath)), "\n")
	last := lines[len(lines)-1]
	out, err := exec.Command(filepath.Join(last, "app-store-connect"), "--version").Output()
	if err != nil || strings.TrimSpace(string(out)) != "app-store-connect "+pin {
		t.Fatalf("last GITHUB_PATH entry %q (highest priority) does not hold app-store-connect %s: %q %v", last, pin, out, err)
	}
	if !strings.Contains(readOr(t, ghEnv), "CODEMAGIC_VERSION="+pin+"\n") {
		t.Fatalf("GITHUB_ENV does not carry CODEMAGIC_VERSION=%s for the verify step", pin)
	}

	// Second run on the same machine: already installed, no pipx call.
	if err := os.Remove(calls); err != nil {
		t.Fatal(err)
	}
	runInstall(t, script, home, bin)
	if c := readOr(t, calls); c != "" {
		t.Fatalf("second run reinstalled an already-installed pin:\n%s", c)
	}
}

// The verify step is what catches an older app-store-connect earlier on PATH
// than the pinned one, before the upload rather than at it.
func TestCodemagicVerifyRejectsAnyOtherVersion(t *testing.T) {
	pin, _ := pinnedCodemagic(t)
	script := releaseStep(t, "Verify Codemagic CLI version")
	run := func(reported string) error {
		bin := t.TempDir()
		if reported != "" {
			body := "#!/bin/sh\necho 'app-store-connect " + reported + "'\n"
			if err := os.WriteFile(filepath.Join(bin, "app-store-connect"), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("bash", "-e", "-c", script)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "CODEMAGIC_VERSION=" + pin}
		return cmd.Run()
	}
	if err := run(pin); err != nil {
		t.Errorf("pinned version %s rejected: %v", pin, err)
	}
	for _, bad := range []string{"0.69.0", pin + "1", ""} {
		if run(bad) == nil {
			t.Errorf("verify passed with app-store-connect reporting %q, want failure", bad)
		}
	}
}
