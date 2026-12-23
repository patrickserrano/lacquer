package shipped

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/patrickserrano/lacquer/internal/tokens"
	"gopkg.in/yaml.v3"
)

// The deploy job starts pushing migrations the moment its secrets exist, so a
// project that must not migrate its database from this repository needs a switch
// that a later secret cannot undo. Unset, the workflow has to stay exactly as it
// was: every supabase project's drift audit compares these bytes.
func TestSupabaseDeployMigrationsSwitch(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(root(t), "profiles", "supabase", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	render := func(manifest string) string {
		t.Helper()
		cfg := ciConfig()
		if _, err := toml.Decode(manifest, cfg); err != nil {
			t.Fatal(err)
		}
		out, missing := tokens.Substitute(string(raw), tokens.Values(cfg, ""))
		if len(missing) != 0 {
			t.Fatalf("unsubstituted tokens: %v", missing)
		}
		return out
	}

	const shipped = "github.event_name == 'push' && github.ref == 'refs/heads/main'"
	unset := render("")
	if on := render("[supabase]\ndeploy_migrations = true\n"); on != unset {
		t.Error("deploy_migrations = true must render the same bytes as leaving it out")
	}
	off := render("[supabase]\ndeploy_migrations = false\n")

	for name, tc := range map[string]struct{ body, want string }{
		"unset": {unset, shipped},
		"off":   {off, shipped + " && false"},
	} {
		var doc ciDoc
		if err := yaml.Unmarshal([]byte(tc.body), &doc); err != nil {
			t.Fatalf("%s: rendered ci.yml is not valid YAML: %v", name, err)
		}
		if got := doc.Jobs["deploy-database"].If; got != tc.want {
			t.Errorf("%s: deploy-database if = %q, want %q", name, got, tc.want)
		}
	}

	// Only that one line may move: the switch must not touch checks or pgTAP.
	want := strings.Replace(unset, "    if: "+shipped+"\n", "    if: "+shipped+" && false\n", 1)
	if want == unset || off != want {
		t.Error("turning deploys off changed something other than the deploy job's `if:`")
	}

	// A bare `if: false` is an actionlint error, so lint the switched-off form.
	if _, err := exec.LookPath("actionlint"); err != nil {
		t.Skip("actionlint is not installed (CI requires it)")
	}
	workflow := filepath.Join(t.TempDir(), "ci.yml")
	if err := os.WriteFile(workflow, []byte(off), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("actionlint", "-pyflakes=", "-shellcheck=", "-ignore", "label .* is unknown", workflow).CombinedOutput()
	if err != nil {
		t.Fatalf("actionlint on the switched-off workflow: %v\n%s", err, out)
	}
}
