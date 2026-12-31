// Package config parses and validates a project's .lacquer.toml manifest.
package config

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/patrickserrano/lacquer/internal/baseline"
	"github.com/patrickserrano/lacquer/internal/fragments"
	"github.com/patrickserrano/lacquer/internal/swiftformatpin"
)

// profileNameRe restricts profile names to a strict allowlist. Profile names are
// used unescaped in filesystem paths (profiles/<p>/CLAUDE.<p>.md) and as managed-
// region marker keys, so anything outside this set is rejected to prevent path
// traversal and marker injection.
var profileNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

type Project struct {
	Name         string `toml:"name"`
	ProjectName  string `toml:"project_name"`
	Scheme       string `toml:"scheme"`
	BundleID     string `toml:"bundle_id"`
	AscAppID     string `toml:"asc_app_id"`
	Xcodeproj    string `toml:"xcodeproj"`
	SwiftVersion string `toml:"swift_version"`
	GithubOrg    string `toml:"github_org"`
	// Stack is the archetype this project was initialised from (see
	// lacquer's archetypes/). Provenance only — the [[component]] blocks are
	// what sync acts on. It records the answer the brief/PCD gave so a later
	// reader can tell "iOS app with a Supabase backend, deliberately" apart
	// from "whatever happened to exist the day someone ran init".
	Stack   string      `toml:"stack"`
	Tools   []string    `toml:"tools"`
	Exclude []Exclusion `toml:"exclude"`
	// SeedOnce names files the lacquer ships whose CONTENT belongs to the
	// project: sync writes one when it is absent and never touches it again, and
	// audit does not compare it against the lacquer.
	//
	//	seed_once = ["ios/Secrets.xcconfig.example"]
	//
	// The case it exists for is the ios profile's Secrets.xcconfig.example. The
	// lacquer's copy is a generic template; a project's copy names that app's own
	// keys, which is the whole reason it is committed. The only way to say "this
	// is ours now" was [project].exclude, and an exclusion is the wrong
	// statement: it stops the lacquer seeding the file at all, so a fresh clone
	// of the profile gets no template, and it reads as an opt-out from oversight
	// when nothing about the file is being opted out of.
	//
	// Exact paths only, never a directory prefix. A prefix would freeze every
	// file under it, including ones the lacquer adds later, out of every future
	// improvement with nobody having named them. No reason or expiry either:
	// unlike an exclusion this is not debt with a term, it is a statement about
	// who owns the file's content, and it does not stop being true on a date.
	SeedOnce []string `toml:"seed_once"`
	// RetiredSecrets names GitHub Actions secrets this project has deliberately
	// stopped using. The secret-drop guard subtracts them, so a genuine
	// retirement is a one-line reviewable statement rather than a reason to
	// excuse the whole workflow from management.
	RetiredSecrets []RetiredSecret `toml:"retired_secrets"`
	// ExtraTestTargets is the single-product spelling of
	// [[product]].extra_test_targets, folded into the product Products()
	// synthesises when a manifest declares no [[product]] block.
	//
	// [project] is already the implicit single product for asc_app_id,
	// bundle_id, extra_bundle_ids and scheme -- release.yml's own comment says
	// "asc_app_id comes from the matrix product (or [project] when only one)".
	// Accepting release-shaped fields here but not test-shaped ones meant a
	// single-product repo could only reach this field by declaring a [[product]]
	// block, restating every value that feeds the release matrix purely to gain
	// a test selector. That is a real cost, not a hypothetical: alphaapp's
	// release path had just been repaired from an empty asc_app_id, and
	// duplicating those values invites exactly the drift that caused it.
	//
	// The per-product rationale on the [[product]] field is about paid and free
	// variants compiling DIFFERENT bundles. With one product there is no other
	// leg for a selector to be wrong on, so it does not apply.
	//
	// Declaring it here AND a [[product]] block is rejected rather than merged:
	// which product an ambiguous list belonged to would have to be guessed.
	ExtraTestTargets []string `toml:"extra_test_targets"`
	// XcodeVersion is the Xcode this project expects, as `xcodebuild -version`
	// reports it ("27.0", or "27.0 (27A266a)" to pin the build too). OPTIONAL,
	// and deliberately an ASSERTION rather than a path pin.
	//
	// A path pin cannot work on this fleet: the Mac runners carry exactly one
	// Xcode at /Applications/Xcode.app, upgraded IN PLACE, so pointing
	// DEVELOPER_DIR at a versioned bundle would fail every build the moment it
	// was written. What IS achievable is making a toolchain change loud.
	//
	// The failure this exists for: Xcode 27.0 landed on the shared host
	// mid-session and turned a project's `main` red on a merge whose own PR run
	// had passed four minutes earlier. Nothing in the diff was implicated,
	// nothing in the job summary said "toolchain", and the first local symptom
	// was `unable to spawn process '.../embeddedBinaryValidationUtility' (No
	// such file or directory)` for a file that exists — the real cause, an
	// unaccepted licence, was two layers down in a different log.
	//
	// Leaving it unset still buys the two things that cost nothing: the version
	// is echoed into every Mac job, so a change is visible in the log rather
	// than inferred, and an unaccepted licence is reported AS a licence problem.
	XcodeVersion string `toml:"xcode_version"`
	// SwiftFormatVersion is the SwiftFormat release this project's CI and hooks
	// run. OPTIONAL: blank means swiftformatpin.Default.
	//
	// It is a pin, not an assertion like XcodeVersion. Homebrew has no versioned
	// swiftformat formula, so the lacquer installs the release asset itself and
	// verifies it against a checksum table it ships. A version missing from that
	// table is refused at load: an install step with nothing to verify against
	// would render green and protect nothing. Moving a project means a lacquer
	// release that adds the row, then this setting changed in a PR that runs CI.
	SwiftFormatVersion string `toml:"swiftformat_version"`
	// ArchiveRoot is the directory the iOS release workflow writes .xcarchive
	// bundles into. OPTIONAL; defaults to the fleet's dedicated archive volume.
	//
	// Archives used to land inside the repository checkout, where a 60-100 MB
	// bundle per release accumulated on the runner and turned up in anything that
	// walked the working tree. The default points at the volume mounted on the
	// dedicated Mac runner; a project whose runner mounts it elsewhere overrides
	// it here rather than editing the managed workflow (which would read as drift).
	//
	// The workflow FAILS when this path is absent rather than falling back to the
	// repo: a silent fallback would restore the exact problem it exists to prevent.
	ArchiveRoot string   `toml:"archive_root"`
	Skills      []string `toml:"skills"`
	// OptionalWorkflows opts a project INTO a workflow the lacquer ships but does
	// not install by default, named without its `.yml`.
	//
	// THE PROFILES CURRENTLY SHIP NONE, so this selects nothing today and a name
	// with no file behind it is an error rather than a silent no-op. The mechanism
	// is kept because the reason for it has not gone away: a workflow that needs
	// credentials nobody has does not fail loudly, it fails DAILY and quietly.
	//
	// testflight-feedback was the case that produced it. It wanted
	// APP_STORE_CONNECT_FEEDBACK_ISSUER_ID and two siblings, no project in this
	// fleet had them, and it had been red on every scheduled run since it was
	// added, in every repository that received it. A scheduled job nobody can
	// satisfy is worse than a missing feature: it trains people to ignore red.
	//
	// It was made default-off rather than deleted, and then deleted anyway once
	// nothing had opted in. That order is the lesson worth keeping: default-off
	// stopped the bleeding, and the absence of a single opt-in over the months
	// that followed is what made the removal obvious rather than a judgement call.
	OptionalWorkflows []string `toml:"optional_workflows"`
	// BuildEnv names repository secrets the project's build needs at BUILD time,
	// rendered into the synced web CI job's env block as
	// `NAME: ${{ secrets.NAME }}`.
	//
	// This exists because its absence cost a project the entire workflow.
	// examplestudio.com's `npm run build` statically collects page data, and
	// src/sanity/env.ts throws when NEXT_PUBLIC_SANITY_* are unset — so the
	// shared job could never build it. With no slot for five secret names, the
	// only way out was [project].exclude on web-ci.yml, which opted the repo out
	// of the whole shared workflow to add five lines. It has been hand-carrying
	// a full copy since, annotated "tracks the lacquer's web profile" — a copy
	// that drifts the moment the shared one changes.
	//
	// Names only, never values: the manifest is committed. The rendered form
	// reads each from `secrets`, so an unset secret is empty rather than
	// baked in.
	BuildEnv []string `toml:"build_env"`
	// CIRoundCapSetting is how many rounds of CI an agent gets on one pull
	// request before `lacquer ci-round` refuses another and escalates. OPTIONAL;
	// read it through CIRoundCap, which supplies the default of 2.
	//
	// A pointer so "unset" and "0" differ: an absent key means the default, and
	// an explicit 0 is an error (it would forbid the push that opens the PR).
	// Bounded above too — a cap of 100 is no cap, and is more likely a typo than
	// a decision. See internal/cirounds for what a round is.
	CIRoundCapSetting *int `toml:"ci_round_cap"`
	// Retired marks a project that is no longer worth investing in but is not
	// being deleted. Nil for every ordinary project. See Retirement.
	Retired *Retirement `toml:"retired"`
	// ExtraBundleIDs are additional bundle identifiers release.yml must fetch
	// signing files and a provisioning profile for, beyond the app's own
	// BundleID — a widget extension, a watch companion app, a watch
	// complication. Each is its own Apple target with its own App ID; the
	// main app's distribution profile does not cover them.
	//
	// It exists because the profile's release workflow, before this field,
	// signed only the one app bundle id — correct for a single-target app,
	// silently incomplete for one with embedded extensions. A project in
	// this fleet with a widget and a watch app (three extra targets) had to
	// keep an entirely hand-written release workflow rather than adopt the
	// shared one, specifically to fetch a profile per target this field now
	// lets it declare instead.
	//
	// Only meaningful for a single-product project ([[product]] declares
	// none); a multi-product project puts this on each Product instead,
	// since a paid and free variant's embedded targets have different
	// bundle ids. See Product.ExtraBundleIDs.
	ExtraBundleIDs []string `toml:"extra_bundle_ids"`
	// WatchTarget marks a project with a watchOS companion app target, so
	// ci.yml installs the watchOS Simulator runtime before building/testing.
	// A widget or app-extension target does NOT need this — it runs on the
	// same iOS simulator as the host app; only an actual watch app needs its
	// own simulator platform, which is not preinstalled on a fresh runner.
	//
	// Implied by any watch_tests table: a project that declares one has a watch
	// app, so it gets the install step whether or not it also sets this.
	WatchTarget bool `toml:"watch_target"`
	// CoveredElsewhere names test targets run by a workflow this lacquer does
	// not manage, so the uncovered-target report can tell "nothing runs this"
	// apart from "something outside the managed workflows runs this". See
	// CoveredElsewhere.
	CoveredElsewhere []CoveredElsewhere `toml:"covered_elsewhere"`
	// NotRunInCI names test targets that deliberately run in no CI job, each with
	// a reason and a review date, so the uncovered-target report can tell "nobody
	// wired this" apart from "this is run somewhere CI cannot reach, on purpose".
	// See NotRunInCI.
	NotRunInCI []NotRunInCI `toml:"not_run_in_ci"`
	// WatchTests is the single-product spelling of [product.watch_tests], folded
	// into the product Products() synthesises when a manifest declares no
	// [[product]] block — exactly as ExtraTestTargets is, and for the same
	// reason: the project this was built for declares no [[product]], and
	// requiring one here would mean restating scheme, bundle_id and asc_app_id
	// purely to gain a watch test leg. That restatement is where drift comes
	// from; a release path in this fleet had just been repaired from an empty
	// asc_app_id introduced exactly that way.
	//
	// Declaring it here AND a [[product]] block is rejected rather than merged,
	// for the same reason as extra_test_targets: which product the watch bundle
	// belongs to would have to be guessed.
	WatchTests *WatchTests `toml:"watch_tests"`
	// Secrets, SecretsFile, SecretsExample and SecretFormats are the
	// single-product spelling of [[product]].secrets, .secrets_file,
	// .secrets_example and .secret_formats, folded into the
	// product Products() synthesises when a manifest declares no [[product]]
	// block — exactly as ExtraTestTargets and WatchTests are. See Product.Secrets
	// for what each one means; nothing about them differs here.
	//
	// They were the one release-shaped field [project] could not spell, and the
	// cost was not restatement but silence. delta, echo, app-lima and
	// golf all read build-time keys — a RevenueCat appl_ key, Aptabase, a
	// Sentry DSN, an API key — from a gitignored Secrets.xcconfig and declare no
	// [[product]]. With no way to name those keys, the release never wrote the
	// file, and each of them was one tag away from shipping placeholders: a dead
	// paywall, no analytics, no crash reports, all behind a green run.
	//
	// Declaring any of them here AND a [[product]] block is rejected rather than
	// merged: which product the keys belong to would have to be guessed, and a
	// paid app's key written into the free app's build is a bad release, not a
	// failed one.
	Secrets        map[string]string `toml:"secrets"`
	SecretsFile    string            `toml:"secrets_file"`
	SecretsExample string            `toml:"secrets_example"`
	SecretFormats  map[string]string `toml:"secret_formats"`
	// SecretPlistKeys is the single-product spelling of
	// [[product]].secret_plist_keys.
	SecretPlistKeys map[string]string `toml:"secret_plist_keys"`
}

// Retirement is the [project].retired entry: a project the fleet keeps but stops
// spending on.
//
//	[project]
//	retired = { since = "2026-08-18", reason = "not a viable app" }
//
// Retired means STOP THE SPEND, STAY CONSISTENT. The lacquer keeps syncing core
// files — CI that runs on pull requests, lint and format configs, CLAUDE.md /
// AGENTS.md, .gitignore — so the repository does not rot or drift out of the
// fleet, and so an audit still means something. What it stops shipping is
// everything that costs money or attention ON A SCHEDULE: every workflow with a
// `schedule:` trigger, and .github/dependabot.yml. See internal/retire.
//
// Both fields are required, and the shape deliberately mirrors [baseline.relax]
// rather than a bare `retired = true`. A boolean records that someone retired
// the project and nothing else; six months later "why" is the only thing anyone
// actually wants to know, and a comment beside the key is in the one place no
// tool can read or report. A malformed or half-written entry is a hard error,
// because the alternative — ignoring it — is a project that believes it is
// retired while quietly running (and paying for) every nightly job it has.
//
// Unlike [baseline.relax] and the dated form of [project].exclude, retirement
// has NO expiry, and deliberately so. Those two are debt: a temporary divergence
// with a term, which must come back for review or it becomes policy by default.
// Retirement is not debt, it is a decision that has already been made and will
// not be revisited on a timer. An `until` here would either be invented and
// rubber-stamped forever, or would silently un-retire a dead project and turn
// its cron jobs back on — a bill nobody asked for, arriving as a surprise.
type Retirement struct {
	Since  string `toml:"since"`  // required, YYYY-MM-DD
	Reason string `toml:"reason"` // required
}

// UnmarshalTOML rejects everything that is not a table with known keys.
//
// A bare `retired = true` is the specific mistake worth naming: it is what
// anyone would write first, it decodes into nothing useful, and the error has to
// say what to write instead rather than "incompatible types".
func (r *Retirement) UnmarshalTOML(v any) error {
	t, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("[project].retired must be a table like "+
			"`retired = { since = \"2026-08-18\", reason = \"…\" }`, got %T "+
			"(a bare value records that someone retired the project and not why)", v)
	}
	for key := range t {
		switch key {
		case "since", "reason":
		default:
			// `until` is the likely typo, since every other exemption in this
			// manifest carries one. Retirement does not expire; silently dropping
			// the key would leave the author believing it does.
			return fmt.Errorf("unknown [project].retired key %q (known keys: reason, since; retirement has no expiry)", key)
		}
	}
	str := func(key string) (string, error) {
		raw, ok := t[key]
		if !ok {
			return "", nil
		}
		s, ok := raw.(string)
		if !ok {
			return "", fmt.Errorf("[project].retired %s must be a string, got %T", key, raw)
		}
		return s, nil
	}
	var err error
	if r.Since, err = str("since"); err != nil {
		return err
	}
	if r.Reason, err = str("reason"); err != nil {
		return err
	}
	return nil
}

// SinceDate parses Since. Validated at load, so this only fails on a Retirement
// built in memory.
func (r Retirement) SinceDate() (time.Time, error) { return time.Parse("2006-01-02", r.Since) }

// IsRetired reports whether this project has been retired.
func (p Project) IsRetired() bool { return p.Retired != nil }

// Bounds of [project].ci_round_cap and the value an absent key means.
const (
	DefaultCIRoundCap = 2
	maxCIRoundCap     = 10
)

// CIRoundCap is how many CI rounds an agent may spend on one pull request.
func (p Project) CIRoundCap() int {
	if p.CIRoundCapSetting == nil {
		return DefaultCIRoundCap
	}
	return *p.CIRoundCapSetting
}

// Exclusion is one [project].exclude entry: a path the lacquer neither
// distributes nor tracks.
//
// Two spellings are accepted, and the difference is the point:
//
//	exclude = ["typedoc.json"]                                  # bare
//	exclude = [{ path = "x", reason = "...", until = "..." }]   # attributed
//
// The bare form is what every manifest used first, and it is an unattributed,
// unbounded, invisible opt-out — the one exemption in this tool with no reason,
// no expiry, and no report, sitting directly beside [baseline.relax], which
// requires all three. It stays loadable so upgrading the lacquer never breaks a
// project, and is reported on every run until it is migrated.
//
// The attributed form requires a reason. `until` stays OPTIONAL, which is the
// one place this deliberately diverges from [baseline.relax], because the fleet
// showed two genuinely different things wearing the same spelling:
//
//   - Temporary debt. sierra excludes five iOS workflows carrying local
//     fixes "until that upstreaming happens deliberately" — a sentence with no
//     date attached, in a comment no tool can read. That should expire.
//   - Permanent divergence. foxtrot is a macOS-only app and excludes the
//     iOS-simulator CI workflow. No date will ever make that exclusion wrong.
//
// Forcing `until` onto the second kind would mean inventing dates for decisions
// that are simply correct, and renewing them forever. A rubber-stamped expiry
// is worse than an honest permanent one: it teaches the reviewer that dates in
// this file are noise. So presence of `until` IS the declaration of which kind
// this is — dated entries expire and then block, undated ones are reported as
// permanent divergences and never gate.
type Exclusion struct {
	Path   string `toml:"path"`
	Until  string `toml:"until"`  // optional, YYYY-MM-DD
	Reason string `toml:"reason"` // required in the attributed form
}

// UnmarshalTOML accepts either a bare string or a table, so the form every
// existing manifest uses keeps loading unchanged.
func (e *Exclusion) UnmarshalTOML(v any) error {
	switch t := v.(type) {
	case string:
		e.Path = t
		return nil
	case map[string]any:
		str := func(key string) (string, error) {
			raw, ok := t[key]
			if !ok {
				return "", nil
			}
			s, ok := raw.(string)
			if !ok {
				return "", fmt.Errorf("[project].exclude %s must be a string, got %T", key, raw)
			}
			return s, nil
		}
		for key := range t {
			switch key {
			case "path", "until", "reason":
			default:
				// A typo'd key would otherwise be silently dropped, turning an
				// attributed exclusion back into an unattributed one — exactly the
				// failure this type exists to end.
				return fmt.Errorf("unknown [project].exclude key %q (known keys: path, reason, until)", key)
			}
		}
		var err error
		if e.Path, err = str("path"); err != nil {
			return err
		}
		if e.Until, err = str("until"); err != nil {
			return err
		}
		if e.Reason, err = str("reason"); err != nil {
			return err
		}
		if e.Path == "" {
			return fmt.Errorf("[project].exclude entry needs a path")
		}
		return nil
	default:
		return fmt.Errorf("[project].exclude entry must be a string or a table, got %T", v)
	}
}

// Attributed reports whether this exclusion carries a reason — i.e. whether a
// later reader can tell why the path is unmanaged without guessing.
func (e Exclusion) Attributed() bool { return strings.TrimSpace(e.Reason) != "" }

// UntilDate parses Until. Only meaningful when Until is non-empty.
func (e Exclusion) UntilDate() (time.Time, error) { return time.Parse("2006-01-02", e.Until) }

// RetiredSecret is a credential this project has deliberately stopped reading.
//
// The secret-drop guard refuses any sync that would stop a managed workflow
// reading a `${{ secrets.NAME }}` it reads today, because that is how charlie's
// 1.1.0 shipped with unset runtime keys and was rejected under App Store
// Guideline 2.1(a) with every check green.
//
// But "this credential is obsolete" is a real and ordinary thing to want, and
// the guard originally had no way to say it. Its two escapes were both wrong
// for that case: declaring the key in `[[product]].secrets` RESURRECTS a secret
// you are trying to remove, and excluding the workflow freezes the whole file
// out of every future improvement to buy one deletion. examplestudio.com hit
// exactly this migrating off Sanity — five obsolete SANITY_* names it could
// neither drop nor honestly excuse.
//
// `reason` is REQUIRED, and that is the whole design. The guard's principle is
// that a credential may only stop being read by a deliberate act a reviewer can
// see; a bare name list would be a silent opt-out and would defeat it. There is
// no `until`: a retired secret is retired, not deferred.
type RetiredSecret struct {
	Name   string `toml:"name"`
	Reason string `toml:"reason"` // required
}

// UnmarshalTOML requires the table form. Unlike Exclusion there is no bare
// string shorthand, deliberately: the shorthand is what would make dropping a
// credential easy, and it must not be.
func (r *RetiredSecret) UnmarshalTOML(v any) error {
	t, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("[project].retired_secrets entry must be a table with name and reason, got %T", v)
	}
	str := func(key string) (string, error) {
		raw, ok := t[key]
		if !ok {
			return "", nil
		}
		s, ok := raw.(string)
		if !ok {
			return "", fmt.Errorf("[project].retired_secrets %s must be a string, got %T", key, raw)
		}
		return s, nil
	}
	for key := range t {
		switch key {
		case "name", "reason":
		default:
			return fmt.Errorf("unknown [project].retired_secrets key %q (known keys: name, reason)", key)
		}
	}
	var err error
	if r.Name, err = str("name"); err != nil {
		return err
	}
	if r.Reason, err = str("reason"); err != nil {
		return err
	}
	if r.Name == "" {
		return fmt.Errorf("[project].retired_secrets entry needs a name")
	}
	if strings.TrimSpace(r.Reason) == "" {
		return fmt.Errorf("[project].retired_secrets entry %q needs a reason — a credential may only stop being read by a deliberate act a reviewer can see", r.Name)
	}
	return nil
}

// SkillEntry is a parsed "<owner>/<repo>@<skill-name>" entry from
// [project].skills — a third-party (or this lacquer's own) skill package to
// install via `lacquer skills` / the `skills` CLI (vercel-labs/skills).
type SkillEntry struct {
	Source string // "<owner>/<repo>", e.g. "dpearson2699/swift-ios-skills"
	Name   string // "<skill-name>", e.g. "healthkit"
}

// String renders back the "<source>@<name>" manifest form.
func (s SkillEntry) String() string { return s.Source + "@" + s.Name }

// skillSourceVal restricts the "<owner>/<repo>" half to GitHub's safe charset.
// skillNameVal restricts the skill name to the lowercase-kebab convention
// every skill in this fleet uses. Both entries are passed to `npx skills add`
// as separate argv elements (never shell-interpolated), but are still
// charset-validated so a malformed entry fails at `lacquer init`/`skills`
// time with a clear error instead of a confusing third-party CLI failure —
// and so a value can never be mistaken for a flag (no leading "-").
var (
	skillSourceVal = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
	skillNameVal   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

// ParseSkillEntry validates and splits a "<owner>/<repo>@<skill-name>" string.
func ParseSkillEntry(raw string) (SkillEntry, error) {
	source, name, ok := strings.Cut(raw, "@")
	if !ok || !skillSourceVal.MatchString(source) || !skillNameVal.MatchString(name) {
		return SkillEntry{}, fmt.Errorf("invalid [project].skills entry %q (expected \"<owner>/<repo>@<skill-name>\")", raw)
	}
	return SkillEntry{Source: source, Name: name}, nil
}

// ParsedSkills validates and parses every [project].skills entry.
func (p Project) ParsedSkills() ([]SkillEntry, error) {
	entries := make([]SkillEntry, 0, len(p.Skills))
	for _, raw := range p.Skills {
		e, err := ParseSkillEntry(raw)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// orgVal matches a GitHub org/user login (alphanumeric, single internal hyphens,
// no leading hyphen). github_org is substituted into synced docs via
// {{GITHUB_ORG}}, so it is charset-restricted like every other [project] value.
var orgVal = regexp.MustCompile(`^[A-Za-z0-9](-?[A-Za-z0-9])*$`)

// ValidGithubOrg reports whether s is a safe GitHub org/user login. Exported so
// the onboard command validates the same way before passing --org to `gh`.
func ValidGithubOrg(s string) bool { return orgVal.MatchString(s) }

// Excludes reports whether dest (a project-relative asset path) falls under any
// configured exclusion prefix, so sync/audit leave that path project-owned.
// A pattern matches the path itself or anything beneath it: "x/y" excludes
// "x/y" and "x/y/z", but not "x/yz".
//
// An excluded path is opted out of lacquer oversight entirely — it is neither
// distributed by sync nor reported by audit (audit derives its unit set from the
// same filtered plan). That is the intended tradeoff for keeping a path local.
func (p Project) Excludes(dest string) bool {
	for _, e := range p.Exclude {
		if e.Matches(dest) {
			return true
		}
	}
	return false
}

// SeedsOnce reports whether dest (a project-relative asset path) is declared in
// [project].seed_once. Exact match only — see Project.SeedOnce for why there is
// no prefix form.
func (p Project) SeedsOnce(dest string) bool {
	return slices.Contains(p.SeedOnce, filepath.ToSlash(dest))
}

// Matches reports whether dest falls under this exclusion's path.
func (e Exclusion) Matches(dest string) bool {
	pat := strings.TrimSuffix(e.Path, "/")
	return dest == pat || strings.HasPrefix(dest, pat+"/")
}

// knownTools is the set of agent tools the lacquer can provision skills for.
// A tool name maps (in the assets package) to that tool's project-level skills
// directory. Restricted to a strict allowlist because it would otherwise route
// file writes to an attacker-named directory.
var knownTools = map[string]bool{
	"claude":      true, // .claude/skills
	"codex":       true, // .codex/skills
	"antigravity": true, // .agents/skills
}

// EffectiveTools returns the configured tools, defaulting to just "claude" when
// the manifest omits the field (backward-compatible: existing projects keep
// their Claude-only skill layout until they opt other tools in).
func (p Project) EffectiveTools() []string {
	if len(p.Tools) == 0 {
		return []string{"claude"}
	}
	return p.Tools
}

// WantsAgentsMd reports whether any enabled tool reads a project-root AGENTS.md
// (Codex, Antigravity). Claude Code uses CLAUDE.md, so a claude-only project
// gets no AGENTS.md. Shared by sync (what it writes) and audit (what it expects).
func (p Project) WantsAgentsMd() bool {
	for _, t := range p.EffectiveTools() {
		if t == "codex" || t == "antigravity" {
			return true
		}
	}
	return false
}

// Validators for [project] values. These values are substituted into synced CI
// YAML and pre-commit shell, so they are charset-restricted to prevent a crafted
// manifest from injecting structure or commands. A blank value is allowed (init
// stubs them); sync fails closed if a blank value's placeholder is actually used.
var (
	projNameVal    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]*$`)
	projBundleVal  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)
	projAscVal     = regexp.MustCompile(`^[0-9]+$`)
	projVersionVal = regexp.MustCompile(`^[0-9]+(\.[0-9]+)*$`)
	// stackVal mirrors the archetype name charset. `stack` is never substituted
	// into synced content, but it is echoed in CLI output and read back to name a
	// file under archetypes/, so it stays on the same lowercase-kebab allowlist.
	stackVal = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	// envNameVal is the POSIX environment-variable name charset. See
	// [project].build_env — these are rendered into synced workflow YAML.
	envNameVal = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// tagPrefixVal restricts a product's tag prefix. It is compared against a
	// ref name inside shell, so it stays on a charset with no metacharacters.
	tagPrefixVal = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	// secretNameVal is the GitHub Actions secret-name charset. Names are
	// rendered into workflow YAML as `${{ secrets.NAME }}`, so the charset has
	// to exclude anything that could close the expression.
	secretNameVal = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// globPatternVal is the charset allowed in a secret_formats glob. It is
	// rendered unquoted into a shell `case`, so (, ), |, & and every quoting or
	// substitution character are excluded.
	//
	// `@` is allowed because a Sentry DSN cannot be shaped without it
	// ("https://*@*/*"). It is inert in a `case` pattern: its only meaning is
	// extglob's `@(...)`, which needs the parentheses excluded above.
	//
	// scripts/write-release-config.sh re-checks every pattern against its own
	// copy of this set and refuses anything outside it, so the two must stay
	// IDENTICAL. A character allowed here but not there loads cleanly and then
	// fails every release. TestSecretFormatCharsetIsExactly pins this side.
	globPatternVal = regexp.MustCompile(`^[A-Za-z0-9_~.:/*?@-]+$`)
	// plistKeyVal is a secret_plist_keys value. verify-archived-secrets.sh
	// refuses anything outside the same set, so the two must stay identical.
	plistKeyVal = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

// ValidProjectName reports whether s is a safe project/repo name (the same
// charset used for [project].name / project_name). Exported so the onboard
// command can defensively validate a name before passing it to `gh`.
func ValidProjectName(s string) bool {
	return projNameVal.MatchString(s)
}

func validateProject(p Project) error {
	check := func(field, val string, re *regexp.Regexp) error {
		if val == "" {
			return nil
		}
		if !re.MatchString(val) {
			return fmt.Errorf("invalid [project].%s value %q", field, val)
		}
		return nil
	}
	if err := check("name", p.Name, projNameVal); err != nil {
		return err
	}
	if err := check("project_name", p.ProjectName, projNameVal); err != nil {
		return err
	}
	if err := check("scheme", p.Scheme, projNameVal); err != nil {
		return err
	}
	if err := check("bundle_id", p.BundleID, projBundleVal); err != nil {
		return err
	}
	if err := check("asc_app_id", p.AscAppID, projAscVal); err != nil {
		return err
	}
	if err := check("swift_version", p.SwiftVersion, projVersionVal); err != nil {
		return err
	}
	if err := check("github_org", p.GithubOrg, orgVal); err != nil {
		return err
	}
	if err := check("stack", p.Stack, stackVal); err != nil {
		return err
	}
	if v := p.SwiftFormatVersion; v != "" {
		if !swiftformatpin.ValidFormat(v) {
			return fmt.Errorf("invalid [project].swiftformat_version %q (want MAJOR.MINOR.PATCH, e.g. %q)", v, swiftformatpin.Default)
		}
		if _, err := swiftformatpin.Checksum(v); err != nil {
			return fmt.Errorf("[project].%w", err)
		}
	}
	if c := p.CIRoundCapSetting; c != nil && (*c < 1 || *c > maxCIRoundCap) {
		return fmt.Errorf("invalid [project].ci_round_cap %d (want 1-%d; below 1 would refuse the push that opens a PR, and a large cap is no cap)", *c, maxCIRoundCap)
	}
	for _, t := range p.Tools {
		if !knownTools[t] {
			return fmt.Errorf("invalid [project].tools entry %q (known tools: antigravity, claude, codex)", t)
		}
	}
	// build_env names are interpolated into synced YAML twice — as a mapping key
	// and inside ${{ secrets.NAME }} — so they are held to the POSIX environment
	// name charset. Anything else could inject structure into the workflow.
	seenEnv := map[string]bool{}
	for _, e := range p.BuildEnv {
		if !envNameVal.MatchString(e) {
			return fmt.Errorf("invalid [project].build_env entry %q (must match %s)", e, envNameVal.String())
		}
		if seenEnv[e] {
			return fmt.Errorf("[project].build_env lists %q twice (it would render a duplicate YAML key)", e)
		}
		seenEnv[e] = true
	}
	seenExtraBundle := map[string]bool{}
	for i, id := range p.ExtraBundleIDs {
		if id == "" {
			return fmt.Errorf("[project].extra_bundle_ids[%d] is empty", i)
		}
		if !projBundleVal.MatchString(id) {
			return fmt.Errorf("invalid [project].extra_bundle_ids[%d] value %q", i, id)
		}
		if id == p.BundleID || seenExtraBundle[id] {
			return fmt.Errorf("[project].extra_bundle_ids[%d] %q is already fetched (either as bundle_id or an earlier entry)", i, id)
		}
		seenExtraBundle[id] = true
	}
	for _, e := range p.Exclude {
		if err := validateComponentPath(strings.TrimSuffix(e.Path, "/")); err != nil {
			return fmt.Errorf("invalid [project].exclude entry: %w", err)
		}
		// Shape only. Whether a dated exclusion has EXPIRED is evaluated at audit
		// time, not here, for the same reason [baseline.relax] is: load runs inside
		// `sync` and `fix`, and a manifest that cannot load is a manifest whose
		// own repair tooling is unavailable. An expired exemption must block CI,
		// not lock the project out of the command that fixes it.
		if e.Until != "" {
			if _, err := e.UntilDate(); err != nil {
				return fmt.Errorf("[project].exclude %q has an invalid until %q (want YYYY-MM-DD)", e.Path, e.Until)
			}
			if !e.Attributed() {
				return fmt.Errorf("[project].exclude %q has an until but no reason (an expiry no one can interpret cannot be reviewed)", e.Path)
			}
		}
	}
	seenSeed := map[string]bool{}
	for _, s := range p.SeedOnce {
		// The same path rules as an exclusion: relative, inside the project, no
		// traversal. A trailing slash is refused rather than trimmed, because it
		// is the spelling of the directory prefix this key deliberately lacks.
		if strings.HasSuffix(s, "/") {
			return fmt.Errorf("[project].seed_once %q names a directory; seed_once takes exact file paths only", s)
		}
		// And in clean form, because the match is exact: "./ios/x" or "ios//x"
		// would name a file and then match nothing the planner produces.
		if err := validateComponentPath(s); err != nil || s == "." || filepath.ToSlash(filepath.Clean(s)) != s {
			return fmt.Errorf("invalid [project].seed_once entry %q: must be a clean relative file path inside the project", s)
		}
		if seenSeed[s] {
			return fmt.Errorf("[project].seed_once names %q twice", s)
		}
		seenSeed[s] = true
		// Excluded AND seed-once is two opposite answers to "does the lacquer
		// write this file". Exclusion wins in the planner, so the seed_once entry
		// would be dead text that reads as a live decision.
		if p.Excludes(s) {
			return fmt.Errorf("[project].seed_once %q is also under [project].exclude; an excluded file is never seeded. Keep one: seed_once if the project should get the lacquer's copy once and own it after", s)
		}
	}
	// Retirement turns off every scheduled asset the lacquer ships. A half-written
	// entry must fail here rather than be tolerated: the two fields ARE the
	// record, and an entry missing one is a decision nobody can review.
	if r := p.Retired; r != nil {
		if strings.TrimSpace(r.Reason) == "" {
			return fmt.Errorf("[project].retired needs a non-empty reason (six months from now it is the only thing anyone will want to know)")
		}
		if r.Since == "" {
			return fmt.Errorf("[project].retired needs a since date (YYYY-MM-DD); when the spend stopped is half the record")
		}
		if _, err := r.SinceDate(); err != nil {
			return fmt.Errorf("[project].retired has an invalid since %q (want YYYY-MM-DD)", r.Since)
		}
	}
	// Shape only, like the exclusion above: whether a declaration is actually
	// TRUE of this repository is an audit-time question, because it needs the
	// project's files and because a manifest that cannot load cannot be repaired
	// by `sync` or `fix`. See internal/testtargets.Verify.
	seenCovered := map[string]bool{}
	for i, c := range p.CoveredElsewhere {
		if err := validateCoveredElsewhere(i, c); err != nil {
			return err
		}
		if seenCovered[c.Target] {
			return fmt.Errorf("[[project.covered_elsewhere]][%d] names %q twice; one target has one "+
				"reason and one workflow, and a second entry is a second answer nobody will reconcile", i, c.Target)
		}
		seenCovered[c.Target] = true
	}
	// Shape only, again: whether the term has run out, and whether the target
	// still exists and still runs nowhere, are audit-time questions. See
	// internal/testtargets.Deliberate.
	seenNotRun := map[string]bool{}
	for i, n := range p.NotRunInCI {
		if err := validateNotRunInCI(i, n); err != nil {
			return err
		}
		if seenNotRun[n.Target] {
			return fmt.Errorf("[[project.not_run_in_ci]][%d] names %q twice; one suite has one reason "+
				"and one review date, and a second entry is a second answer nobody will reconcile", i, n.Target)
		}
		seenNotRun[n.Target] = true
		if seenCovered[n.Target] {
			return fmt.Errorf("[[project.not_run_in_ci]][%d] %q is also declared in [[project.covered_elsewhere]]; "+
				"one says a workflow runs it and the other that nothing in CI does, and at most one is true", i, n.Target)
		}
		if p.Xcodeproj == "" {
			// The audit reads test targets from the Xcode project. Without one it
			// reads none, so this declaration — and its expiry — would never be
			// evaluated: a date that looks enforced and is not.
			return fmt.Errorf("[[project.not_run_in_ci]][%d] %q needs [project].xcodeproj; the audit reads "+
				"test targets from it, and without one this declaration and its until date are never checked", i, n.Target)
		}
	}
	if _, err := p.ParsedSkills(); err != nil {
		return err
	}
	return validateXcodeproj(p.Xcodeproj)
}

// NotRunInCI is one test target that deliberately runs in no CI job.
//
//	[[project.not_run_in_ci]]
//	target = "BravoAppCoreTests"
//	reason = "needs on-device models; built in CI, run on device before release"
//	until  = "2026-12-31"
//
// It exists because the uncovered-target report had no honest answer for a
// suite that is run on purpose, somewhere CI cannot reach. bravoapp's
// BravoAppCoreTests is built in CI and never run there: it needs on-device
// models, and is written to fail rather than skip without them. None of the
// fixes the report offers fits — a selector or a `swift test` step would run it
// on a runner where it cannot pass, and covered_elsewhere would claim a
// workflow runs it when none does — so the entry stayed reported forever. A
// finding nobody can act on trains people to skip the report, which costs the
// findings they can act on.
//
// It is the opposite claim to CoveredElsewhere ("CI runs this, just not the
// managed workflow") and carries the opposite rule about time. That one has no
// expiry because the project holds no remedy a date could force. This one
// REQUIRES `until`, the rule [[component]].dependabot_ignore and
// [baseline.relax] follow, because the project does hold the remedies: provide
// the models on a runner, rewrite the suite to skip without them, or decide the
// on-device run is no longer happening. A gap in CI coverage with no term is a
// gap nobody revisits. Past `until`, `lacquer audit` reports the target as
// uncovered again and exits 4.
//
// A declaration is also reported as stale when it stops being needed: the target
// no longer exists, or something now covers it (a selector, a verified
// covered_elsewhere, a workflow that runs it). Declaring a target in both tables
// is rejected at load, since the two cannot both be true.
//
// A plain struct, not a custom UnmarshalTOML, so manifestTables' reflection and
// rejectUnknownKeys see its interior: an unknown key is named with the keys this
// table accepts, and a TOML date written unquoted fails to decode rather than
// being dropped.
type NotRunInCI struct {
	// Target is the test target's EXACT name, as project.pbxproj or the local
	// package's Package.swift spells it. Compared case-sensitively.
	Target string `toml:"target"`
	// Reason is why nothing in CI runs it, and where it IS run. Required, and
	// printed beside the target on every audit.
	Reason string `toml:"reason"`
	// Until is the review date, YYYY-MM-DD. Required. Through that whole day the
	// declaration holds; after it, the audit reports it expired and exits 4.
	Until string `toml:"until"`
}

// UntilDate parses Until.
func (n NotRunInCI) UntilDate() (time.Time, error) { return time.Parse("2006-01-02", n.Until) }

// validateNotRunInCI checks one entry's shape. Every field is required.
func validateNotRunInCI(i int, n NotRunInCI) error {
	where := fmt.Sprintf("[[project.not_run_in_ci]][%d]", i)
	if n.Target == "" {
		return fmt.Errorf("%s needs a target (the test target's exact name)", where)
	}
	if !projNameVal.MatchString(n.Target) {
		return fmt.Errorf("%s has an invalid target %q (must match %s)", where, n.Target, projNameVal.String())
	}
	if strings.TrimSpace(n.Reason) == "" {
		return fmt.Errorf("%s %q needs a reason (why nothing in CI runs it, and where it is run); "+
			"it is printed on every audit, and it is the only thing the next reader will have", where, n.Target)
	}
	if n.Until == "" {
		return fmt.Errorf("%s %q needs an until date (YYYY-MM-DD); a coverage gap with no term never "+
			"comes back for review, and is indistinguishable from one nobody noticed", where, n.Target)
	}
	if _, err := n.UntilDate(); err != nil {
		return fmt.Errorf("%s %q has an invalid until %q (want YYYY-MM-DD)", where, n.Target, n.Until)
	}
	return nil
}

// validateXcodeproj accepts a blank value, or a relative, non-escaping,
// charset-safe path ending in ".xcodeproj" (it is substituted into CI -project
// args via {{XCODEPROJ}}).

func validateXcodeproj(p string) error {
	if p == "" {
		return nil
	}
	if filepath.IsAbs(p) {
		return fmt.Errorf("[project].xcodeproj %q must be relative", p)
	}
	clean := filepath.Clean(p)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("[project].xcodeproj %q escapes the project root", p)
	}
	if !xcodeprojVal.MatchString(filepath.ToSlash(clean)) || !strings.HasSuffix(clean, ".xcodeproj") {
		return fmt.Errorf("[project].xcodeproj %q is not a valid .xcodeproj path", p)
	}
	return nil
}

// CoveredElsewhere is one test target run by a workflow this lacquer does not
// manage.
//
//	[[project.covered_elsewhere]]
//	target   = "AlphaAppWatchApp Watch AppTests"
//	workflow = ".github/workflows/watch-ci.yml"
//	reason   = "watchOS bundle: a different scheme and a watch simulator destination, neither expressible in a [[product]] leg (lacquer#334)"
//
// It exists because the uncovered-target report was structurally unable to be
// right about a watch project. A watch test bundle is a testable of a DIFFERENT
// scheme, and `-only-testing:` on the iOS scheme fails hard with "isn't a member
// of the specified test plan or scheme"; `profiles/ios/workflows/ci.yml` carries
// exactly one test destination, `platform=iOS Simulator`, and Product has no
// platform or destination field to change it. So the only way to run those tests
// today is a project-owned workflow — and `lacquer audit` then reported the
// target as running nowhere while CI ran 76 of its tests on every pull request.
// A check that is wrong in a way requiring prose to explain is a check people
// learn to skip.
//
// This does NOT close the capability gap: a watch project still writes and
// maintains its own workflow. It stops the audit being wrong about one.
//
// WHAT IS AND IS NOT TAKEN ON FAITH. A declaration that the audit believed
// unconditionally would be the defect in lacquer#333 — a passing state reachable
// without the checked thing having happened — and it would fail OPEN and
// silently, which is worse than the false positive it replaces. So the audit
// verifies every declaration against the repository and suppresses nothing it
// cannot confirm; see internal/testtargets.Verify for exactly what the evidence
// proves and what it does not. Load checks SHAPE only, as it does for
// [project].exclude, because a manifest that cannot load cannot be repaired by
// the commands that repair it.
//
// NO EXPIRY, deliberately, and this is the divergence from
// [[component]].dependabot_ignore, where `until` is required and an expired
// entry exits 4. That rule is right for an ignore because an ignore is DEBT with
// a term the project itself can pay: upstream ships, the pin is dropped, or the
// breakage is accepted. This is not debt and the project holds none of the
// remedies — the missing capability is in the lacquer (a per-product destination,
// or a rendered watch-test job), and no date the project writes brings it any
// closer. An `until` here would come due on a project whose CI is correct,
// offering exactly two moves: delete a passing test suite, or push the date. The
// same argument this repo already makes for [project].retired — "invented and
// rubber-stamped forever" — applies unchanged, with the extra sting that the
// expiry would re-fire the very false failure this field exists to remove.
//
// What replaces the date is stricter than a date, and event-driven rather than
// calendar-driven: the declaration must go on being TRUE. Rename the workflow,
// delete it, stop naming the target in it, or migrate to a managed watch-test
// job when one exists, and the claim stops verifying and is reported — on the
// next audit, not on some anniversary. A declaration naming a target the project
// no longer has is reported as stale, the same way a dependabot ignore naming a
// dependency the component does not declare is.
type CoveredElsewhere struct {
	// Target is the test target's EXACT name as project.pbxproj spells it —
	// "AlphaAppWatchApp Watch AppTests", quotes and spaces included. Compared
	// case-sensitively against the parsed targets, because a near-miss suppresses
	// nothing and would leave the reader believing it had.
	Target string `toml:"target"`
	// Workflow is the repo-relative path of the workflow that runs it, under
	// .github/workflows/. Required, and required to be a real path rather than a
	// description: it is the thing the audit goes and reads, and a declaration
	// pointing at nothing confirms nothing.
	Workflow string `toml:"workflow"`
	// Job is the id of the job in Workflow that runs it, as written under
	// `jobs:`. Required, and checked against the file: "this workflow" is too
	// coarse to go and look at, and a declaration a reader cannot follow to the
	// job that runs the suite is a mute button with a sentence attached.
	Job string `toml:"job"`
	// Reason is why this target cannot be run by the managed workflows, and
	// where it IS run: it must name the workflow file and the job. Required,
	// same standard as [baseline.relax], an attributed [project].exclude and a
	// dependabot ignore. It is printed in the audit report beside the target, and
	// with no expiry to force the question it is the only thing that will tell a
	// later reader whether the gap that justified this still exists.
	Reason string `toml:"reason"`
}

// UnmarshalTOML accepts only the table form with a closed key set.
//
// Nothing has ever written a bare-string spelling of this, so there is no
// compatible shorthand to keep and a typo'd key is an error rather than a
// silently dropped field. The dropped-field failure mode is specific and bad
// here: a mistyped `workflow` leaves a declaration with nothing to verify
// against, and the honest handling of "nothing to verify" is to keep reporting
// the target — so the author would see their declaration apparently ignored with
// no indication of why.
func (c *CoveredElsewhere) UnmarshalTOML(v any) error {
	t, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("[[project.covered_elsewhere]] entry must be a table "+
			"{ target = \"…\", workflow = \".github/workflows/…\", job = \"…\", reason = \"…\" }, got %T", v)
	}
	for key := range t {
		switch key {
		case "target", "workflow", "job", "reason":
		default:
			// `until` is the likely typo, because every other exemption in this
			// manifest carries one and a reader who knows the others will reach
			// for it. Silently dropping it would leave the author believing this
			// declaration comes back for review on a date. It does not; it comes
			// back when it stops being true. See CoveredElsewhere.
			if key == "until" || key == "expires" {
				return fmt.Errorf("[[project.covered_elsewhere]] does not support %q: this is not a "+
					"time-boxed exception and the project holds no remedy a date could force — it is "+
					"re-verified against the repository on every audit instead, and reported the moment "+
					"it stops being true", key)
			}
			return fmt.Errorf("unknown [[project.covered_elsewhere]] key %q "+
				"(known keys: target, workflow, job, reason)", key)
		}
	}
	str := func(key string) (string, error) {
		raw, ok := t[key]
		if !ok {
			return "", nil
		}
		s, ok := raw.(string)
		if !ok {
			return "", fmt.Errorf("[[project.covered_elsewhere]] %s must be a string, got %T", key, raw)
		}
		return s, nil
	}
	var err error
	if c.Target, err = str("target"); err != nil {
		return err
	}
	if c.Workflow, err = str("workflow"); err != nil {
		return err
	}
	if c.Job, err = str("job"); err != nil {
		return err
	}
	c.Reason, err = str("reason")
	return err
}

// workflowVal is a repo-relative path to a GitHub Actions workflow file.
//
// The .github/workflows/ prefix is REQUIRED rather than conventional. The claim
// this field makes is that CI runs the target, and in this fleet CI is GitHub
// Actions: a path outside that directory is not a workflow, and a declaration
// pointing at a README or a shell script would be verified against a file that
// cannot run anything. No subdirectories, because GitHub does not read them.
var workflowVal = regexp.MustCompile(`^\.github/workflows/[A-Za-z0-9._-]+\.ya?ml$`)

// validateCoveredElsewhere checks one entry's shape. Every field is required:
// a declaration missing any one of them cannot be verified, and an unverifiable
// declaration is exactly the thing this must not become.
func validateCoveredElsewhere(i int, c CoveredElsewhere) error {
	where := fmt.Sprintf("[[project.covered_elsewhere]][%d]", i)
	if c.Target == "" {
		return fmt.Errorf("%s needs a target (the test target's exact name in project.pbxproj)", where)
	}
	if !projNameVal.MatchString(c.Target) {
		return fmt.Errorf("%s has an invalid target %q (must match %s); a watch bundle's real name "+
			"has spaces but nothing else exotic", where, c.Target, projNameVal.String())
	}
	if c.Workflow == "" {
		return fmt.Errorf("%s %q needs a workflow (the .github/workflows/… file that runs it); "+
			"with nothing to read, the claim could only be believed on faith", where, c.Target)
	}
	if !workflowVal.MatchString(c.Workflow) {
		return fmt.Errorf("%s %q has an invalid workflow %q: it must be a repo-relative path like "+
			"\".github/workflows/watch-ci.yml\" — the audit opens this file and reads it", where, c.Target, c.Workflow)
	}
	if c.Job == "" {
		return fmt.Errorf("%s %q needs a job (the id under `jobs:` in %s that runs it); the audit "+
			"checks that the job exists, and a reader needs to know where to look", where, c.Target, c.Workflow)
	}
	if !jobVal.MatchString(c.Job) {
		return fmt.Errorf("%s %q has an invalid job %q: a GitHub Actions job id (letters, digits, - and _, "+
			"starting with a letter or _)", where, c.Target, c.Job)
	}
	if strings.TrimSpace(c.Reason) == "" {
		return fmt.Errorf("%s %q needs a reason (what the managed workflows cannot run and why); "+
			"this declaration has no expiry, so the reason is the only thing that will tell a later "+
			"reader whether the gap still exists", where, c.Target)
	}
	file := path.Base(c.Workflow)
	if !strings.Contains(c.Reason, file) || !strings.Contains(c.Reason, c.Job) {
		return fmt.Errorf("%s %q: the reason must name where the suite actually runs, the workflow "+
			"file %s and the job %s, so the line printed beside the target it silences says where to "+
			"look (got %q)", where, c.Target, file, c.Job, c.Reason)
	}
	return nil
}

// jobVal is a GitHub Actions job id.
var jobVal = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// Product is one shippable app built from this repository.
//
// Most projects ship one, and declare nothing: Products() synthesises a single
// entry from the [project] fields, so the shipped release workflow has exactly
// one shape to maintain rather than a single-app path and a multi-app path that
// drift apart.
//
// Two projects in the fleet this was built for ship a paid and a free variant
// from one repository. Both had to fork the release workflow to do it — hand-
// maintaining the most complex asset the lacquer ships, which is how one of them
// ended up 247 versions behind. `[[product]]` is the seam they were missing.
type Product struct {
	Name     string `toml:"name"`
	Scheme   string `toml:"scheme"`
	BundleID string `toml:"bundle_id"`
	AscAppID string `toml:"asc_app_id"`
	// TagPrefix scopes this product to tags that start with it, so one tag
	// releases one app. Blank means every tag releases this product, which is
	// the correct and only sensible behaviour when there is just one.
	//
	// It exists because releasing both products on one tag cannot work. An App
	// Store version train closes permanently once its version reaches
	// READY_FOR_SALE, so a both-apps tag drags the already-shipped product back
	// through a closed train and fails with error 90186 — every time, for the
	// life of that version. One project discovered this and wrote its own
	// tag-prefix resolver; that lesson belongs to every project shipping more
	// than one app, not to one repository's scripts directory.
	TagPrefix string `toml:"tag_prefix"`
	// Secrets maps an xcconfig key to the name of the GitHub Actions secret
	// holding its value, for keys this product needs REAL values for at release
	// time — monetization SDK keys, ad unit IDs.
	//
	// Release deliberately does not seed placeholders the way ci.yml does. CI
	// seeds them because tests must run without production keys; a release that
	// did the same would sign and ship an IPA wired to `appl_xxxxxxxx`, and
	// nothing would look wrong until the revenue didn't arrive. A missing key
	// must stop a release, not decorate one.
	Secrets map[string]string `toml:"secrets"`
	// SecretsFile is where those values are written, relative to the component
	// root. Defaults to Secrets.xcconfig, which is what the profile's example
	// file and .gitignore already assume.
	SecretsFile string `toml:"secrets_file"`
	// SecretsExample is the committed template the release seeds SecretsFile
	// from, relative to the component root like SecretsFile. Optional: it
	// defaults to SecretsFile + ".example", beside the destination.
	//
	// It exists because "beside the destination" is not where every project
	// keeps it. A project whose base configuration lives in the app's own folder
	// and whose one template sits at the component root had the template
	// silently skipped: the release wrote the declared keys and nothing else,
	// and the check that a secret is not still the template's placeholder had
	// nothing to compare against. The writer now refuses outright when keys are
	// declared and no template is found, so a project in that layout must name
	// its template here rather than keep a second copy in step by hand.
	SecretsExample string `toml:"secrets_example"`
	// SecretFormats optionally constrains the SHAPE of a secret's value, as a
	// shell glob checked at release time: "appl_*", "ca-app-pub-*~*", or
	// "https://*@*/*" for a Sentry DSN.
	//
	// Non-empty is not the same as correct. The keys these guard are copied
	// between dashboards by hand, and the two ways they go wrong — pasting the
	// paid app's key into the free app, or leaving Google's public test AdMob ID
	// in place — both produce a perfectly non-empty value. Nothing downstream
	// notices: it builds, signs, uploads, passes review, and serves the wrong
	// ads or no subscriptions to real users.
	SecretFormats map[string]string `toml:"secret_formats"`
	// SecretPlistKeys optionally names, per declared secret, the Info.plist key
	// that carries its value into the app: { NAME = "PlistKey" }. The release
	// reads that key from the ARCHIVED app and fails when it is missing, empty
	// or still the template's placeholder.
	//
	// Optional, because the common wiring states it already: a source plist
	// entry whose value is exactly $(NAME) carries NAME, and the release finds
	// it there. It is needed when the value takes another route — a build
	// setting that reads $(NAME) and that the plist then reads under its own
	// name, or a key the plist spells differently. A NAME declared nowhere and
	// referenced by no plist cannot be checked, and the release says to declare
	// it here.
	SecretPlistKeys map[string]string `toml:"secret_plist_keys"`
	// TestTarget is the unit-test target CI runs for this product, as an
	// `-only-testing:` selector. Optional: it defaults to `<scheme>Tests`,
	// falling back to `<name>Tests` only when Scheme is empty.
	//
	// It has to be per-product rather than per-project because a paid and a free
	// variant compile DIFFERENT test bundles. Running only the paid target
	// against the free scheme is not a failure — it is a green run over a suite
	// that never covered the code that shipped.
	TestTarget string `toml:"test_target"`
	// UITestTarget is an optional SECOND `-only-testing:` selector for this
	// product's UI test bundle. Blank is the norm and means "no UI tests" — one
	// real project declares a UI target for its paid variant and none for the
	// free one, which is why this is per-product and why blank has to stay a
	// first-class value rather than a missing one.
	UITestTarget string `toml:"ui_test_target"`
	// ExtraTestTargets are ADDITIONAL `-only-testing:` selectors run alongside
	// TestTarget and UITestTarget — typically the test targets of local Swift
	// packages, which live in the repository, ship in the app, and are invisible
	// to a selector naming only the app's own bundle.
	//
	// It exists because `-only-testing:` is a whitelist. A project with a local
	// package holding a maintained suite gets that suite run by exactly nothing:
	// the app's selector excludes it, xcodebuild reports success, and a coverage
	// mandate on code inside that package is enforced by no one. The observed
	// workaround was to copy an assertion into the app's test target via
	// `@testable import` purely so something would execute it.
	//
	// Per-product for the same reason TestTarget is: a paid and a free variant
	// compile different bundles, and a package linked into one scheme and not
	// the other must not be selected on the leg that cannot run it — a selector
	// matching nothing is a green run, not a failure.
	//
	// Declaring any of these turns on the "Verify Test Selectors Matched" CI
	// step, which reads the result bundle and fails the job for any selector
	// that matched no tests. Without it this field would be a per-line licence
	// to run nothing and call it green. A project that declares none renders the
	// pre-existing workflow byte for byte, guard included — that is, absent.
	ExtraTestTargets []string `toml:"extra_test_targets"`
	// AppTarget is the built product name coverage is measured against —
	// `xccov`'s target names, e.g. "Sample Reader Daily.app".
	//
	// An explicit value overrides the `<scheme>.app` default (or `<name>.app`
	// when Scheme is empty) because those two can differ: one project has a
	// scheme "Sample Reader Each Day Free" producing "Sample Reader Daily.app". Using
	// the default there would select no target, and `jq` selecting nothing yields
	// an empty coverage number rather than an error.
	AppTarget string `toml:"app_target"`
	// ExtraBundleIDs are additional bundle identifiers this product's release
	// leg must fetch signing files and a provisioning profile for — a widget
	// extension, a watch companion app — beyond BundleID itself. Per-product
	// because a paid and free variant's embedded targets carry different
	// bundle ids (the free widget is not the paid widget). See
	// Project.ExtraBundleIDs for the single-product equivalent and the
	// reasoning behind this field.
	ExtraBundleIDs []string `toml:"extra_bundle_ids"`
	// WatchTests is this product's watchOS test bundle, run by the managed CI
	// workflow on a WATCH simulator rather than the iPhone one. Nil for almost
	// every product, and nil renders no watch job at all.
	//
	// It is a table rather than two more scalars on Product because the value it
	// carries is a second (scheme, target, destination) TRIPLE, not a variation
	// on the first one. See WatchTests for what makes that bundle unreachable
	// from the iOS test leg.
	WatchTests *WatchTests `toml:"watch_tests"`
}

// WatchTests declares a test bundle that the iOS test leg cannot run, and the
// managed workflow runs on its own simulator instead.
//
//	[[product]]
//	name   = "AlphaApp"
//	scheme = "AlphaApp"
//
//	  [product.watch_tests]
//	  scheme      = "AlphaAppWatchApp Watch App"
//	  test_target = "AlphaAppWatchApp Watch AppTests"
//
// TWO independent things put a watchOS suite out of reach of `test_target`,
// `ui_test_target` and `extra_test_targets`, and fixing either one alone fixes
// nothing:
//
//  1. SCHEME. The bundle is a testable of a different scheme, so naming it as a
//     selector on the iOS scheme fails with `Tests in the target "… Watch
//     AppTests" can't be run because … isn't a member of the specified test plan
//     or scheme`. Product.Scheme is already per-product, so this half was
//     expressible — but only by spending a whole [[product]] on it.
//  2. DESTINATION. ci.yml's test job carries exactly one test destination,
//     `platform=iOS Simulator,id=$DEVICE_ID`. A watch bundle cannot run there
//     under any manifest a project could write.
//
// So a project with watch tests had no supported way to run them and wrote its
// own workflow — which the uncovered-target audit then reported as a violation,
// because the arrangement it forced was not one it recognised. Declaring this
// makes the lacquer render the job instead, and Product.WatchTestSelectors puts
// the target into the audit's covered set.
//
// It is deliberately NOT a second [[product]]. bundle_id and asc_app_id are
// required on every product, the release workflow's matrix, tag filter and
// product catalog are all derived from Products(), and the Build (Release) job
// archives `generic/platform=iOS` — so a watch entry there would mean inventing
// an App Store Connect app id for something that ships inside another app, and
// rendering a release leg that uploads a watch archive.
type WatchTests struct {
	// Scheme is the scheme the watch test bundle is a testable of. Required:
	// there is no sane default, and the whole reason this table exists is that
	// it differs from the product's own scheme.
	Scheme string `toml:"scheme"`
	// TestTarget is the `-only-testing:` selector. Required, and NOT derived
	// from the scheme the way Product.TestTarget is derived from Product.Name:
	// the real pair is ("AlphaAppWatchApp Watch App", "AlphaAppWatchApp
	// Watch AppTests"), and a derivation that appended "Tests" to the scheme
	// would produce a selector that matches nothing — which xcodebuild reports
	// as a pass.
	TestTarget string `toml:"test_target"`
	// Platform selects the simulator the job stands up, from the closed set in
	// SimulatorPlatforms. Blank means DefaultWatchPlatform.
	//
	// An enum, not a free-form `-destination` string. The value is spliced into
	// the rendered job's shell, and a manifest that could write its own
	// destination could write its own command; every character that reaches the
	// runner comes from the table below, keyed by a value checked at load.
	Platform string `toml:"platform"`
}

// DefaultWatchPlatform is what a [product.watch_tests] with no `platform` means.
const DefaultWatchPlatform = "watchOS"

// SimulatorPlatform is everything the rendered watch-test job needs in order to
// stand up a simulator and point xcodebuild at it.
//
// Every field is a CONSTANT chosen here, never a manifest value. That is the
// containment: a manifest picks a key, and nothing it writes becomes shell.
type SimulatorPlatform struct {
	// DestinationPrefix is the `-destination` argument WITHOUT the device id:
	// the job appends `,id=$DEVICE_ID` in shell, once it has created the device.
	//
	// Split that way rather than carried whole because the id is not known until
	// the setup step runs, and a matrix leg's value reaches the shell through the
	// environment — where a `$DEVICE_ID` embedded in the value would arrive as
	// four literal characters, not as the device. An empty or partial
	// `-destination` is NOT an error to xcodebuild; it picks something.
	DestinationPrefix string
	// RuntimeOS is the OS name inside a simctl runtime identifier. The version
	// is NOT here: it comes from DefaultRuntimePin (or a project's dated
	// override), so this table cannot hold a second hard-coded runtime. See
	// Runtime.
	//
	// DownloadPlatform is the name `xcodebuild -downloadPlatform` installs the
	// runtime under. A watch runtime is NOT preinstalled on a fresh runner.
	RuntimeOS        string
	DownloadPlatform string
	// DeviceType is the simctl device type to create. Measured on this fleet's
	// runner (watchOS 27.0): `simctl create` of this type produces a device that
	// `simctl list pairs` does not list — which is the property the tests need.
	DeviceType string
	// ReadyService is the launchd label the setup step polls for once the device
	// reports booted. It is NOT SpringBoard: measured on a booted watchOS 27.0
	// simulator, `launchctl list` carries `com.apple.Carousel` and no SpringBoard
	// at all, so the iOS job's readiness poll copied across would always time out
	// and warn on a device that was in fact ready.
	ReadyService string
	// SimPrefix scopes the simulator name this job creates and deletes. Distinct
	// from the iOS job's `CI-iPhone-` so the two jobs' cleanups cannot reach each
	// other's devices — which on a shared Mac is what "the test runner crashed
	// before establishing connection" actually means.
	SimPrefix string
}

// RuntimePin is a simulator OS version as simctl spells it inside a runtime
// identifier: major and minor, both plain digits.
type RuntimePin struct {
	Major, Minor string
}

// DefaultRuntimePin is the fleet's ONE simulator runtime pin. The iOS Test job
// and the watch-test job both render from it, so they cannot disagree.
//
// There used to be two: ci.yml's `PINNED_RUNTIME="…iOS-27-0"` literal and a
// `watchOS-27-0` string in the platform table below. They agreed, which is the
// only reason the second one went unnoticed; the next bump would have moved one.
// Moving a runtime is not a harmless change either: a sync that moved the pin
// from 26.2 to 27.0 crash-looped two consumers' test hosts. It sits at 27.2
// because the runner host's 27.0 runtime is listed as ready but cannot create a
// device ("runtime path not found").
//
// A var rather than a const only so a test can move it to a value nobody would
// hard-code and prove both jobs follow. Nothing else assigns it. Bump it when the
// host Xcode moves; a project that cannot follow yet declares a dated
// [baseline.relax].simulator_runtime instead of excluding ci.yml.
var DefaultRuntimePin = RuntimePin{Major: "27", Minor: "2"}

// Runtime is the simctl runtime identifier for osName at this pin, e.g.
// com.apple.CoreSimulator.SimRuntime.watchOS-27-0.
func (p RuntimePin) Runtime(osName string) string {
	return "com.apple.CoreSimulator.SimRuntime." + osName + "-" + p.Major + "-" + p.Minor
}

// String is the pin as a person writes it, "27.0".
func (p RuntimePin) String() string { return p.Major + "." + p.Minor }

// SimulatorPlatforms is the closed set of non-iOS destinations a watch_tests
// table may name.
//
// One entry today, and a map rather than a bool because adding tvOS or visionOS
// is not a matter of swapping "watchOS" into a string: each needs its own device
// type, its own runtime pin and its own readiness signal, and none of those can
// be guessed from the platform name. An entry here is a claim that somebody
// measured those three on a real runner.
var SimulatorPlatforms = map[string]SimulatorPlatform{
	DefaultWatchPlatform: {
		DestinationPrefix: "platform=watchOS Simulator",
		RuntimeOS:         "watchOS",
		DownloadPlatform:  "watchOS",
		DeviceType:        "Apple Watch Series 12 (46mm)",
		ReadyService:      "com.apple.Carousel",
		SimPrefix:         "CI-Watch",
	},
}

// Runtime is this platform's simctl runtime identifier at pin.
func (s SimulatorPlatform) Runtime(pin RuntimePin) string { return pin.Runtime(s.RuntimeOS) }

// SimulatorRuntimeOverride is the project's [baseline.relax].simulator_runtime:
// the pin to test on instead of DefaultRuntimePin, and the relaxation carrying
// its date and reason. ok is false when the manifest declares none.
//
// The override is rendered whatever its date. Rendering is deterministic: a file
// that changed on the day an entry expired would read as drift in every audit.
// The rendered steps compare the date themselves and stop applying it once it
// has passed, the Lint job's relaxation step fails the run, and `lacquer audit`
// reports it EXPIRED.
func (c *Config) SimulatorRuntimeOverride() (pin RuntimePin, r baseline.Relax, ok bool) {
	r, ok = c.Baseline.Relax[baseline.SimulatorRuntimeKey]
	if !ok {
		return RuntimePin{}, baseline.Relax{}, false
	}
	pin = RuntimePin{Major: r.Major, Minor: r.Minor}
	if pin.Minor == "" {
		pin.Minor = "0"
	}
	return pin, r, true
}

// RuntimeReport is the baseline report for the simulator_runtime override, for
// callers of baseline.Run to append: baseline cannot evaluate it because the
// fleet pin lives here, and this package imports that one. ok is false when the
// manifest declares no override.
func (c *Config) RuntimeReport(now time.Time) (baseline.Report, bool) {
	pin, r, ok := c.SimulatorRuntimeOverride()
	if !ok {
		return baseline.Report{}, false
	}
	return baseline.Report{Profile: "simulator runtime", Findings: []baseline.Finding{
		baseline.RuntimeFinding(r, pin.String(), DefaultRuntimePin.String(), now),
	}}, true
}

// runtimeMajorVal and runtimeMinorVal hold [baseline.relax].simulator_runtime to
// plain decimal numbers with no leading zero. Both reach `simctl create` inside a
// runtime identifier, so nothing but digits may get through.
var (
	runtimeMajorVal = regexp.MustCompile(`^[1-9][0-9]?$`)
	runtimeMinorVal = regexp.MustCompile(`^(0|[1-9][0-9]?)$`)
)

// validateRuntimeRelax checks the fields only simulator_runtime carries.
func validateRuntimeRelax(k string, r baseline.Relax) error {
	if k != baseline.SimulatorRuntimeKey {
		if r.Major != "" || r.Minor != "" {
			return fmt.Errorf("[baseline.relax].%s takes no major or minor; only simulator_runtime names a runtime", k)
		}
		return nil
	}
	if !runtimeMajorVal.MatchString(r.Major) {
		return fmt.Errorf("[baseline.relax].simulator_runtime needs a major, the simulator OS major version as digits (e.g. \"26\"), got %q", r.Major)
	}
	if r.Minor != "" && !runtimeMinorVal.MatchString(r.Minor) {
		return fmt.Errorf("[baseline.relax].simulator_runtime has an invalid minor %q: digits only (e.g. \"2\"), or leave it out for .0", r.Minor)
	}
	return nil
}

// SimulatorPlatformNames lists the legal `platform` values, sorted, for error
// messages.
func SimulatorPlatformNames() []string {
	out := make([]string, 0, len(SimulatorPlatforms))
	for k := range SimulatorPlatforms {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// PlatformName is the simulator platform this bundle runs on, with the default
// applied.
func (w WatchTests) PlatformName() string {
	if w.Platform == "" {
		return DefaultWatchPlatform
	}
	return w.Platform
}

// Simulator resolves the platform's constants. The bool is false for a value
// Load would have rejected, so callers rendering CI fail closed rather than
// emitting a job with an empty destination — which xcodebuild reads as "any
// destination" and would run the watch suite on whatever it found first.
func (w WatchTests) Simulator() (SimulatorPlatform, bool) {
	s, ok := SimulatorPlatforms[w.PlatformName()]
	return s, ok
}

// WatchTestSelectors is every `-only-testing:` selector this product's WATCH
// test leg runs. Empty when there is no watch_tests table.
//
// Kept separate from TestSelectors rather than folded into it, because the two
// lists are consumed by jobs that cannot run each other's selectors: passing the
// watch target to the iOS leg's "Verify Test Selectors Matched" step would fail
// that job for a bundle it was never asked to run. The audit takes the union —
// see cmd/lacquer's uncovered-target report.
func (p Product) WatchTestSelectors() []string {
	if p.WatchTests == nil || p.WatchTests.TestTarget == "" {
		return nil
	}
	return []string{p.WatchTests.TestTarget}
}

// TestTargetName is the `-only-testing:` selector for this product's unit tests.
// Empty only when there is nothing to derive it from, so a blank manifest fails
// closed at substitution time rather than rendering `-only-testing:Tests`.
func (p Product) TestTargetName() string {
	if p.TestTarget != "" {
		return p.TestTarget
	}
	if p.Scheme != "" {
		return p.Scheme + "Tests"
	}
	if p.Name == "" {
		return ""
	}
	return p.Name + "Tests"
}

// TestSelectors is every `-only-testing:` target this product's CI leg runs, in
// the order the arguments are passed: the unit bundle, the UI bundle when there
// is one, then the extras.
//
// Callers use it to check what ran, so it deliberately omits the blank values a
// selector list must never contain: a missing name renders `-only-testing:` with
// nothing after it, which matches nothing and exits 0.
func (p Product) TestSelectors() []string {
	out := make([]string, 0, 2+len(p.ExtraTestTargets))
	if name := p.TestTargetName(); name != "" {
		out = append(out, name)
	}
	if p.UITestTarget != "" {
		out = append(out, p.UITestTarget)
	}
	for _, t := range p.ExtraTestTargets {
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

// AppTargetName is the built product coverage is reported for.
func (p Product) AppTargetName() string {
	if p.AppTarget != "" {
		return p.AppTarget
	}
	if p.Scheme != "" {
		return p.Scheme + ".app"
	}
	if p.Name == "" {
		return ""
	}
	return p.Name + ".app"
}

// slugRe matches the runs of characters that are not safe in an artifact name or
// a simulator name.
var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

// Slug is the product's name reduced to a lowercase identifier, used to scope
// per-product CI artifacts and simulators.
//
// Derived rather than declared: a product already has a unique name, and an
// extra field would be one more thing to keep in sync for no added expressive
// power. Names are validated to start with an alphanumeric, so this is never
// empty.
func (p Product) Slug() string {
	return strings.Trim(slugRe.ReplaceAllString(strings.ToLower(p.Name), "-"), "-")
}

// SecretsPath is the xcconfig this product's release-time secrets are written
// to.
func (p Product) SecretsPath() string {
	if p.SecretsFile != "" {
		return p.SecretsFile
	}
	return "Secrets.xcconfig"
}

// SecretsTemplate is the committed template the release seeds SecretsPath
// from: the declared secrets_example, or the file beside the destination.
func (p Product) SecretsTemplate() string {
	if p.SecretsExample != "" {
		return p.SecretsExample
	}
	return p.SecretsPath() + ".example"
}

// knownStacks are the stacks `lacquer` can detect, and StackEcosystem maps each
// to the Dependabot ecosystem that watches it. A stack with no entry in
// StackEcosystem is detectable but has no dependency manifest Dependabot
// supports — supabase is the case: `supabase/config.toml` is configuration, not
// a lockfile, and an entry pointing at it would be a promise the tool cannot
// keep.
var knownStacks = map[string]bool{
	"web": true, "ios": true, "supabase": true, "rust": true, "go": true,
}

// StackEcosystem maps a component stack to its Dependabot package-ecosystem.
var StackEcosystem = map[string]string{
	"web":  "npm",
	"ios":  "swift",
	"rust": "cargo",
	"go":   "gomod",
}

func knownStackList() string {
	out := make([]string, 0, len(knownStacks))
	for k := range knownStacks {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

type Component struct {
	Path     string   `toml:"path"`
	Profiles []string `toml:"profiles"`
	// Stack is what this component IS, independent of whether the lacquer
	// manages it. `profiles` says "apply these shared assets here"; `stack` says
	// "this is a Node app" whether or not anyone asked for the shared CI.
	//
	// The two were conflated, and dependency watching paid for it: Dependabot
	// entries rendered from `profiles` alone, so a component with hand-written
	// CI and no profile got no entries at all. One project had a Next.js admin
	// app with 36 npm dependencies watched by nothing for exactly that reason —
	// invisible, because the file it should have appeared in looked complete.
	//
	// Security updates and shared tooling are different decisions. A project may
	// legitimately keep its own CI and still want its dependencies watched.
	Stack string `toml:"stack"`
	// Packages lists local SwiftPM packages nested inside a Swift component whose
	// TESTS CI must compile (#522 U4b), as paths relative to the component:
	// `packages = ["AppCore"]` on the `ios` component names ios/AppCore.
	//
	// It is explicit for the reason the component list is: nothing scans for
	// Package.swift files, so a package gets built because someone said so and
	// can be read off the manifest. A listed package is NOT a second lint
	// component: the outer component still lints its files, once.
	Packages []string `toml:"packages"`
	// DependabotIgnore names dependency versions this component cannot accept, and
	// renders them into the generated .github/dependabot.yml as `ignore` rules.
	//
	// It sits on the COMPONENT rather than on [project] because Dependabot's
	// `ignore` is a property of one update entry, and an update entry is a
	// (ecosystem, directory) pair — which is exactly what a component renders to.
	// A project-level list would have to be broadcast to every entry, silencing a
	// dependency in components that never had the problem.
	//
	// The repo-wide github-actions entry has no component and therefore takes no
	// ignores. That is deliberate and not an oversight: see DependabotIgnore.
	DependabotIgnore []DependabotIgnore `toml:"dependabot_ignore"`
}

// DependabotIgnore is one dependency version range this component cannot take.
//
// This is the ONE exception to "every update opens a PR", and its shape is built
// so it cannot become anything else.
//
// The policy it carves out of exists because grouping, not silencing, is how PR
// volume is managed: grouping changes how many PRs carry the updates, `ignore`
// changes which updates are offered at all. That distinction is worth keeping,
// and an unconstrained `ignore` key erodes it one convenient entry at a time.
//
// But a genuinely unmergeable update is not volume. The measured case: a web
// component pinned to a docs generator whose newest release peers at the
// PREVIOUS major of its compiler, and crashes on the new one before doing any
// work — `TypeError: Cannot read properties of undefined` out of the generator's
// own entry point. Typecheck, lint and the whole test suite pass under the new
// compiler; only the docs build dies, which is the job that looks least like the
// cause. Dependabot re-proposes it on every upstream release, and each one costs
// a CI cycle and ends in a close. Nothing about that is a volume problem, and
// grouping does not touch it.
//
// Four constraints keep this from decaying into the thing it carves out of, and
// each is enforced at load:
//
//   - `until` is REQUIRED. This is the deliberate divergence from Exclusion,
//     which permits a permanent, undated entry because a macOS-only app really
//     does differ from the fleet forever. No incompatibility is like that: it
//     ends when upstream fixes it, when the pin is dropped, or when the project
//     accepts the breakage. An ignore that outlives its reason must come back
//     for review, so there is no undated form to write.
//   - `reason` is REQUIRED, and it is rendered into the generated YAML as a
//     comment. A reader of .github/dependabot.yml sees why an update is being
//     withheld without going to find the manifest.
//   - There is NO `update_types` field, though Dependabot supports one. That
//     key is precisely how an ignore becomes volume control — one line hides
//     every minor and patch in an ecosystem forever. Version ranges name what
//     is broken; update types name how much noise you want.
//   - `dependency` is one exact name, wildcards rejected, and every `versions`
//     entry must contain a digit. Together those mean an ignore can only ever
//     withhold identified versions of an identified package. `dependency-name:
//     "*"` — which Dependabot does accept — cannot be written here.
//
// Expiry is reported and BLOCKS, exactly as an expired exclusion does; an ignore
// naming a dependency the component does not declare is reported as stale. See
// internal/depignore.
type DependabotIgnore struct {
	// Dependency is the package name, spelled as its ecosystem spells it:
	// "typescript", "@scope/pkg", "github.com/owner/mod", "serde_json". It is
	// rendered as Dependabot's `dependency-name`.
	Dependency string `toml:"dependency"`
	// Versions are the ranges to withhold, in the package manager's own range
	// syntax — npm "7.x" or "^7.0.0", Cargo/Bundler "~> 2.0", Maven "[1.4,)".
	// Rendered as Dependabot's `versions`.
	//
	// Dependabot does not validate these against the ecosystem's grammar, and an
	// unparseable range does not error: it matches nothing, and the file goes on
	// looking correct while ignoring nothing. That failure mode is the reason the
	// rendered output is asserted against Dependabot's schema in a test rather
	// than eyeballed.
	Versions []string `toml:"versions"`
	// Reason is why this cannot be merged. Required, and rendered into the
	// generated YAML as a comment above the rule.
	Reason string `toml:"reason"`
	// Until is the review date, YYYY-MM-DD. Required. Past it, `lacquer audit`
	// reports the ignore as expired and exits 4.
	Until string `toml:"until"`
}

// UntilDate parses Until.
func (d DependabotIgnore) UntilDate() (time.Time, error) { return time.Parse("2006-01-02", d.Until) }

// depNameVal is one exact package name across every ecosystem this tool renders
// entries for: npm ("typescript", "@scope/pkg"), Go module paths
// ("github.com/owner/mod"), Cargo ("serde_json"), and SwiftPM identifiers.
//
// "*" is excluded on purpose even though Dependabot accepts it in
// `dependency-name`. A wildcard turns a named incompatibility into a blanket,
// and a blanket is the volume control this whole mechanism is written to avoid.
// The value is also interpolated into generated YAML, so the charset stays
// closed for the same reason every other rendered value's does.
var depNameVal = regexp.MustCompile(`^[A-Za-z0-9@][A-Za-z0-9._/+-]*$`)

// depVersionVal is the union of the range syntaxes Dependabot forwards to the
// package managers: "7.x", "^7.0.0", ">=2.0, <3.0", "~> 2.0", "[1.4,)", "7.*".
//
// Deliberately permissive about GRAMMAR — this tool does not know npm's semver
// dialect from Maven's, and a validator that guessed would reject valid ranges.
// It is strict about CHARSET, because the value lands inside a generated YAML
// scalar.
var depVersionVal = regexp.MustCompile(`^[A-Za-z0-9^~<>=*.,()\[\] +-]+$`)

// hasDigit reports whether s contains a digit.
//
// Every real version range does. The ones that do not — "*", "x", "" — are the
// blanket spellings, and a blanket ignore is not a named incompatibility, it is
// the ecosystem switched off. Cheap, and it catches what someone would actually
// type; it is not a proof that no blanket can be expressed (">=0.0.0" would
// pass), and it is not meant to be one.
func hasDigit(s string) bool {
	return strings.ContainsAny(s, "0123456789")
}

// UnmarshalTOML accepts only the table form with a closed key set.
//
// Unlike Exclusion there is no bare-string spelling to stay compatible with:
// nothing has ever written one of these, so the attributed form is the only
// form, and a typo'd key is an error rather than a silently dropped field. A
// dropped `until` would turn a time-boxed ignore into a permanent one, which is
// the exact decay this type exists to prevent.
func (d *DependabotIgnore) UnmarshalTOML(v any) error {
	t, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("[[component]].dependabot_ignore entry must be a table "+
			"{ dependency = \"…\", versions = [\"…\"], reason = \"…\", until = \"YYYY-MM-DD\" }, got %T", v)
	}
	for key := range t {
		switch key {
		case "dependency", "versions", "reason", "until":
		default:
			// update_types is named explicitly because it is the one somebody
			// will reach for, it is real Dependabot syntax, and the generic
			// "unknown key" message would read as an oversight rather than a
			// decision.
			if key == "update_types" || key == "update-types" {
				return fmt.Errorf("[[component]].dependabot_ignore does not support %q: "+
					"update types silence a whole class of updates forever, which is what grouping is for. "+
					"Name the broken versions instead", key)
			}
			return fmt.Errorf("unknown [[component]].dependabot_ignore key %q "+
				"(known keys: dependency, versions, reason, until)", key)
		}
	}
	str := func(key string) (string, error) {
		raw, ok := t[key]
		if !ok {
			return "", nil
		}
		s, ok := raw.(string)
		if !ok {
			return "", fmt.Errorf("[[component]].dependabot_ignore %s must be a string, got %T", key, raw)
		}
		return s, nil
	}
	var err error
	if d.Dependency, err = str("dependency"); err != nil {
		return err
	}
	if d.Reason, err = str("reason"); err != nil {
		return err
	}
	if d.Until, err = str("until"); err != nil {
		return err
	}
	if raw, ok := t["versions"]; ok {
		list, ok := raw.([]any)
		if !ok {
			return fmt.Errorf("[[component]].dependabot_ignore versions must be an array of strings, got %T", raw)
		}
		for _, item := range list {
			s, ok := item.(string)
			if !ok {
				return fmt.Errorf("[[component]].dependabot_ignore versions must be an array of strings, got a %T element", item)
			}
			d.Versions = append(d.Versions, s)
		}
	}
	return nil
}

// validateDependabotIgnore checks one entry's shape. Every field is required:
// a half-written entry is a decision nobody can review, and — unlike a
// half-written exclusion, which merely fails to exclude — a half-written ignore
// renders a rule that silently matches nothing while the file looks configured.
func validateDependabotIgnore(comp string, d DependabotIgnore) error {
	where := fmt.Sprintf("component %q: dependabot_ignore", comp)
	if d.Dependency == "" {
		return fmt.Errorf("%s entry needs a dependency", where)
	}
	if !depNameVal.MatchString(d.Dependency) {
		if strings.Contains(d.Dependency, "*") {
			return fmt.Errorf("%s %q must name ONE dependency; a wildcard makes it a blanket, "+
				"and blanket silencing is what this deliberately cannot express", where, d.Dependency)
		}
		return fmt.Errorf("%s %q is not a valid dependency name (must match %s)", where, d.Dependency, depNameVal.String())
	}
	if strings.TrimSpace(d.Reason) == "" {
		// Same standard as [baseline.relax] and an attributed exclusion. Six
		// months from now the reason is the only thing anyone wants to know, and
		// it is rendered into the generated file where the reader already is.
		return fmt.Errorf("%s %q needs a reason (it is rendered into .github/dependabot.yml, "+
			"where the next reader of that file will be)", where, d.Dependency)
	}
	if d.Until == "" {
		// The divergence from [project].exclude, which permits an undated
		// permanent entry. An incompatibility is not a permanent divergence; it
		// ends when upstream ships, when the pin is dropped, or when the project
		// takes the breakage. Without a date nobody ever asks which happened.
		return fmt.Errorf("%s %q needs an until date (YYYY-MM-DD); an ignore with no term never "+
			"comes back for review, and \"every update opens a PR\" quietly stops being true", where, d.Dependency)
	}
	if _, err := d.UntilDate(); err != nil {
		return fmt.Errorf("%s %q has an invalid until %q (want YYYY-MM-DD)", where, d.Dependency, d.Until)
	}
	if len(d.Versions) == 0 {
		return fmt.Errorf("%s %q needs at least one versions entry; an ignore with no versions "+
			"withholds the dependency entirely, forever", where, d.Dependency)
	}
	for _, v := range d.Versions {
		if !depVersionVal.MatchString(v) {
			return fmt.Errorf("%s %q has an invalid versions entry %q (must match %s)", where, d.Dependency, v, depVersionVal.String())
		}
		if !hasDigit(v) {
			return fmt.Errorf("%s %q has a versions entry %q with no version in it; "+
				"name the releases that are broken, not every release", where, d.Dependency, v)
		}
	}
	return nil
}

// Baseline is a project's stance on the lacquer-owned project baseline. A project
// may only RELAX the standard, never restate or redefine it — the standard itself
// lives in the lacquer (profiles/<profile>/baseline.toml), so every project
// inherits it by default and a fresh init cannot scaffold a stale one.
type Baseline struct {
	Relax map[string]baseline.Relax `toml:"relax"`
}

// Web holds optional shared web-profile configuration. Patterns use Biome's
// negated files.includes syntax, relative to each web component.
//
// BiomeOverrides and TypeDocEntryPoints are project-owned fragments of the
// managed biome.json and typedoc.json; internal/fragments says what they may
// and may not change. Absent, both configs render exactly as shipped.
type Web struct {
	BiomeIgnores       []string                  `toml:"biome_ignores"`
	BiomeOverrides     []fragments.BiomeOverride `toml:"biome_overrides"`
	TypeDocEntryPoints []string                  `toml:"typedoc_entry_points"`
	// TypeDocEntryPointStrategy is "expand" or absent (TypeDoc's default).
	// Under "expand" a directory entry covers every file under it, so a new
	// exported file is checked without being listed.
	TypeDocEntryPointStrategy string `toml:"typedoc_entry_point_strategy"`
}

// IOS holds optional shared ios-profile configuration.
//
// SwiftLintCustomRules are project-owned custom rules rendered into every iOS
// component's managed .swiftlint.yml. They may only ADD rules; see
// internal/fragments. Absent, .swiftlint.yml renders exactly as shipped.
type IOS struct {
	// DocumentationHook opts into the documentation pre-commit hook and config.
	// Off by default: documentation coverage is a writing convention.
	DocumentationHook    bool                               `toml:"documentation_hook"`
	SwiftLintCustomRules map[string]fragments.SwiftLintRule `toml:"swiftlint_custom_rules"`
	// PackageResolved opts into copying this repository-relative committed file
	// into the generated Xcode project after the existing XcodeGen bootstrap.
	PackageResolved string `toml:"package_resolved"`
}

// Supabase holds optional shared supabase-profile configuration.
type Supabase struct {
	// DeployMigrations = false switches off the managed "Deploy migrations" job,
	// which otherwise starts pushing as soon as its secrets exist: for a project
	// whose database this repository must not migrate on its own. Absent or true
	// leaves the job as shipped.
	DeployMigrations *bool `toml:"deploy_migrations"`
}

type Config struct {
	Supabase   Supabase    `toml:"supabase"`
	CI         CI          `toml:"ci"`
	Web        Web         `toml:"web"`
	IOS        IOS         `toml:"ios"`
	Project    Project     `toml:"project"`
	Components []Component `toml:"component"`
	Product    []Product   `toml:"product"`
	Baseline   Baseline    `toml:"baseline"`
	// Root is the directory the manifest was loaded from: the project root. Set
	// by Load, never read from the file (`toml:"-"`, so a stray top-level `root =`
	// key cannot redirect it).
	//
	// It is here because one rendered value cannot be derived from the manifest
	// alone. A Dependabot `swift` entry has to name a directory that really holds
	// a Swift manifest, and the manifest file does not say where one is — see
	// tokens.dependabotUpdates and detect.IndexSwiftManifests. Carrying the root
	// on the Config rather than threading a second `root` argument through
	// tokens.Values and every caller in internal/{assets,sync,audit} is not only
	// less churn: it makes the two IMPOSSIBLE to disagree. Load is always given
	// <project>/.lacquer.toml, so the root is a property of the manifest that was
	// read, and internal/fleet — which loads many projects' manifests in one
	// process — gets the right root for each without threading anything.
	//
	// Empty for a Config built in memory (tests). Consumers must treat that as
	// "unknown", not as the current directory.
	Root string `toml:"-"`
	// ManagedWorkflows is every .github/workflows file the lacquer renders for
	// this project, sorted: the plan's workflow destinations, less anything the
	// project excluded, seeded or retired away. Set by assets.Plan, never read
	// from the file (`toml:"-"`).
	//
	// It is here for the same reason Root is: the Dependabot entry for GitHub
	// Actions has to name these files in `exclude-paths`, the list is a fact
	// about the PLAN, and tokens.Values sees only the Config. Plan runs before
	// anything is rendered in sync and in audit, so both write and hash the same
	// list. A Config that was never planned (a unit test calling tokens.Values
	// directly) has none, and the entry then renders without `exclude-paths`.
	ManagedWorkflows []string `toml:"-"`
}

// Products returns every shippable app, synthesising one from [project] when
// none is declared.
//
// Callers never branch on "does this project declare products": there is always
// at least one, and the single-product case is the one-entry list. That is what
// keeps the release workflow to a single code path.
func (c *Config) Products() []Product {
	if len(c.Product) > 0 {
		return c.Product
	}
	return []Product{{
		Name:           c.Project.ProjectName,
		Scheme:         c.Project.Scheme,
		BundleID:       c.Project.BundleID,
		AscAppID:       c.Project.AscAppID,
		ExtraBundleIDs: c.Project.ExtraBundleIDs,
		// Same fallback as the fields above it. Validated in Load, against the
		// synthesised product, so it cannot skip the empty/invalid/duplicate
		// guards a declared product gets.
		ExtraTestTargets: c.Project.ExtraTestTargets,
		// Likewise: [project].watch_tests is the single-product spelling, and
		// folding it here is what lets every renderer and the audit read one
		// field instead of branching on where it was written.
		WatchTests: c.Project.WatchTests,
		// And the release secrets, for the same reason. Validated in Load
		// against the synthesised product by the same validateSecrets a declared
		// product goes through, so the [project] route skips none of its guards.
		Secrets:         c.Project.Secrets,
		SecretsFile:     c.Project.SecretsFile,
		SecretsExample:  c.Project.SecretsExample,
		SecretFormats:   c.Project.SecretFormats,
		SecretPlistKeys: c.Project.SecretPlistKeys,
	}}
}

// table is one TOML table a manifest may declare, and the keys it accepts.
type table struct {
	label string   // how the table is spelled in a manifest: "[project]", "[[component]]"
	keys  []string // sorted, so an error message reads the same every run
}

// manifestTables maps a dotted table path to the keys that table accepts, with
// "*" standing for an arbitrary map key ([baseline.relax].<name>). It is derived
// by reflection from the Go types rather than written out, so adding a field can
// never leave this list — and therefore the error messages below — stale.
var manifestTables = buildManifestTables()

func buildManifestTables() map[string]table {
	out := map[string]table{}
	walkTables(reflect.TypeOf(Config{}), "", "the top level", out)
	return out
}

// walkTables records t's keys at path and recurses into every field that is
// itself a table. Slices and pointers are followed to their element type; a map
// contributes a "*" segment for its keys.
func walkTables(t reflect.Type, path, label string, out map[string]table) {
	for t.Kind() == reflect.Ptr || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return
	}
	if _, done := out[path]; done {
		return // already recorded: also the cycle guard
	}
	var keys []string
	type child struct {
		name string
		typ  reflect.Type
	}
	var children []child
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" {
			continue // unexported
		}
		name := strings.Split(f.Tag.Get("toml"), ",")[0]
		if name == "-" {
			continue // deliberately not readable from the file (see Config.Root)
		}
		if name == "" {
			name = f.Name
		}
		keys = append(keys, name)
		children = append(children, child{name, f.Type})
	}
	sort.Strings(keys)
	out[path] = table{label: label, keys: keys}
	for _, c := range children {
		childPath := c.name
		if path != "" {
			childPath = path + "." + c.name
		}
		ft := c.typ
		for ft.Kind() == reflect.Ptr {
			ft = ft.Elem()
		}
		switch ft.Kind() {
		case reflect.Map:
			// [baseline.relax] holds one table per named key, so the tables that
			// carry the keys sit a level below under a wildcard segment.
			walkTables(ft.Elem(), childPath+".*", "["+childPath+"].<name>", out)
		case reflect.Slice:
			walkTables(ft.Elem(), childPath, "[["+childPath+"]]", out)
		default:
			walkTables(ft, childPath, "["+childPath+"]", out)
		}
	}
}

// tableFor resolves the table a dotted key sits in, matching "*" against any one
// segment.
func tableFor(path string) (table, bool) {
	if t, ok := manifestTables[path]; ok {
		return t, true
	}
	want := strings.Split(path, ".")
	for tmpl, t := range manifestTables {
		if tmpl == "" {
			continue
		}
		got := strings.Split(tmpl, ".")
		if len(got) != len(want) {
			continue
		}
		match := true
		for i := range got {
			if got[i] != "*" && got[i] != want[i] {
				match = false
				break
			}
		}
		if match {
			return t, true
		}
	}
	return table{}, false
}

// freeFormTables are manifest subtrees decoded into maps whose key sets are
// closed by their own validator rather than by rejectUnknownKeys.
var freeFormTables = []string{"web.biome_overrides"}

func freeForm(key string) bool {
	for _, t := range freeFormTables {
		if strings.HasPrefix(key, t+".") {
			return true
		}
	}
	return false
}

// rejectUnknownKeys fails the load when the manifest carries a key nothing reads.
//
// A misspelled key would otherwise be dropped in silence, and a manifest that
// quietly ignores half its own entry is the same class of defect as an exclusion
// with no reason: it reads as configured while doing nothing. That is not
// hypothetical here. Spell `profiles` as `profile` in a [[component]] and the
// component gates nothing — no CI, no hooks, no CLAUDE region — while `lacquer
// audit` exits 6 blaming an undeclared stack rather than the typo three
// characters away. A `retired` key written before that feature existed read as a
// working retirement and did nothing at all.
//
// This is a HARD failure at Load, unlike an expired exclusion or an expired
// dependabot ignore, which are reported by audit precisely so that a project is
// never locked out of `sync`/`fix` — the commands that repair it. The difference
// is that an expiry is a time bomb: the manifest was correct when written and
// becomes wrong on a schedule, possibly while nobody is looking, and the repair
// may need tooling. A typo is wrong the moment it is typed, it is wrong in the
// one file the author already has open, and the fix is to correct the spelling.
// Deferring it to audit would mean `sync` keeps writing the wrong thing — the
// component still gates nothing — while a different report blames something
// else. Load already hard-fails for every other shape error in this file (an
// unknown [baseline.relax] key, an unknown stack, an unknown tool, an unknown
// [project].exclude key); tolerating only the misspelled key would be the odd
// exception.
//
// COVERAGE NOTE. md.Undecoded() cannot see inside a type with a custom
// UnmarshalTOML: BurntSushi's decoder hands the whole subtree to the unmarshaler
// and records nothing below it, so this check is blind to the interior of
// Exclusion, Retirement and DependabotIgnore. That is safe only because all
// three close their own key sets and reject an unknown key at decode time — the
// error surfaces from toml.DecodeFile above, not from here. If a nested type
// ever grows a custom unmarshaler WITHOUT a closed key set, this check will go on
// looking like it covers the whole manifest while covering less.
//
// The same blindness applies to [[web.biome_overrides]], decoded into a plain
// map because it is Biome's own open shape: keys written under a nested table
// header there are reported undecoded even though the map holds them. That
// subtree is exempt here because fragments.ValidateBiomeOverrides closes its key
// set instead, refusing every key it does not name (see freeFormTables).
func rejectUnknownKeys(path string, md toml.MetaData) error {
	und := md.Undecoded()
	keys := make([]string, 0, len(und))
	for _, k := range und {
		if freeForm(k.String()) {
			continue
		}
		keys = append(keys, k.String())
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)
	// An unknown TABLE reports itself and every key beneath it. Only the
	// outermost is worth saying; the rest are consequences of it.
	top := make([]string, 0, len(keys))
	for _, k := range keys {
		if n := len(top); n > 0 && strings.HasPrefix(k, top[n-1]+".") {
			continue
		}
		top = append(top, k)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "manifest %s has unknown key(s):", path)
	for _, k := range top {
		var parent string
		if i := strings.LastIndex(k, "."); i >= 0 {
			parent = k[:i]
		}
		if t, ok := tableFor(parent); ok {
			fmt.Fprintf(&b, "\n  %s — %s accepts: %s", k, t.label, strings.Join(t.keys, ", "))
		} else {
			fmt.Fprintf(&b, "\n  %s — %q is not a known table", k, parent)
		}
	}
	b.WriteString("\nNothing reads these. A misspelled key is dropped in silence, so the manifest reads as configured while that setting does nothing.")
	return fmt.Errorf("%s", b.String())
}

// Load reads, parses, and validates the .lacquer.toml at path. It rejects any
// component path that is absolute or escapes the project root, and any profile
// name that is not a simple lowercase identifier — both are used to build
// filesystem paths, so untrusted manifests must not be able to reach outside the
// intended directories.
func Load(path string) (*Config, error) {
	// Absolute, so a caller that loaded with a relative path still yields a root
	// that means the same thing after any chdir — and so renders memoised by root
	// key on it consistently.
	root := filepath.Dir(path)
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return loadRooted(path, root)
}

// LoadWithoutTree is Load for a manifest read away from the repository it
// describes, such as a copy of the file as some git ref has it. It applies every
// check the text alone can answer and skips those that look for the declared
// files on disk. Config.Root is left empty, so the result is for reading
// settings, never for rendering or syncing a project.
func LoadWithoutTree(path string) (*Config, error) {
	return loadRooted(path, "")
}

// loadRooted is Load with the project root given. An empty root means there is no tree
// to check the manifest against.
func loadRooted(path, root string) (*Config, error) {
	var cfg Config
	md, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return nil, err
	}
	if err := rejectUnknownKeys(path, md); err != nil {
		return nil, err
	}
	cfg.Root = root
	if err := validateProject(cfg.Project); err != nil {
		return nil, err
	}
	if err := validateCI(cfg.CI); err != nil {
		return nil, err
	}
	if err := validatePackageResolved(&cfg); err != nil {
		return nil, err
	}
	if err := validateBaseline(cfg.Baseline); err != nil {
		return nil, err
	}
	seenProduct := map[string]bool{}
	seenSlug := map[string]bool{}
	for i, p := range cfg.Product {
		// Every field is substituted into synced CI YAML and shell, so each is
		// held to the same charset as its [project] counterpart.
		if !projNameVal.MatchString(p.Name) {
			return nil, fmt.Errorf("[[product]] %d: invalid name %q", i, p.Name)
		}
		if !projNameVal.MatchString(p.Scheme) {
			return nil, fmt.Errorf("[[product]] %q: invalid scheme %q", p.Name, p.Scheme)
		}
		if !projBundleVal.MatchString(p.BundleID) {
			return nil, fmt.Errorf("[[product]] %q: invalid bundle_id %q", p.Name, p.BundleID)
		}
		if !projAscVal.MatchString(p.AscAppID) {
			return nil, fmt.Errorf("[[product]] %q: invalid asc_app_id %q (want the numeric Apple ID)", p.Name, p.AscAppID)
		}
		// The CI targets. Substituted into the test job's shell (inside
		// `-only-testing:"…"`) and into a jq program, so they are held to the same
		// charset as scheme — which already permits the spaces a real Xcode target
		// name carries ("Sample Reader Each Day FreeTests") and excludes every
		// quote, backslash and shell metacharacter. Blank is valid for all three
		// and means "derive it" (test/app) or "there are none" (ui).
		for _, f := range []struct{ field, val string }{
			{"test_target", p.TestTarget},
			{"ui_test_target", p.UITestTarget},
			{"app_target", p.AppTarget},
		} {
			if f.val != "" && !projNameVal.MatchString(f.val) {
				return nil, fmt.Errorf("[[product]] %q: invalid %s %q", p.Name, f.field, f.val)
			}
		}
		// The extra selectors. Held to the same charset, but — unlike the three
		// above — blank is NOT valid here and neither is a repeat.
		//
		// Blank is rejected because there is nothing for it to mean. A missing
		// test_target derives one and a missing ui_test_target passes no argument
		// at all, whereas a blank entry in this list is an entry: it renders
		// `-only-testing:` with no target after it, which xcodebuild accepts,
		// matches against nothing, and exits 0. That is the defect this feature
		// is most able to introduce, so it is rejected at the manifest.
		//
		// A repeat is rejected because it is silent either way — passing the same
		// selector twice changes nothing — and it is the shape a copy-pasted list
		// takes when somebody meant to name a DIFFERENT suite and did not.
		seenTarget := map[string]bool{}
		for _, t := range []string{p.TestTargetName(), p.UITestTarget} {
			if t != "" {
				seenTarget[t] = true
			}
		}
		for j, t := range p.ExtraTestTargets {
			if t == "" {
				return nil, fmt.Errorf("[[product]] %q: extra_test_targets[%d] is empty — that renders a bare `-only-testing:` selector, which matches no tests and still exits 0", p.Name, j)
			}
			if !projNameVal.MatchString(t) {
				return nil, fmt.Errorf("[[product]] %q: invalid extra_test_targets[%d] %q", p.Name, j, t)
			}
			if seenTarget[t] {
				return nil, fmt.Errorf("[[product]] %q: extra_test_targets[%d] %q is already selected by this product; a repeated selector runs nothing extra", p.Name, j, t)
			}
			seenTarget[t] = true
		}
		// Additional embedded-target bundle ids (widget, watch app) release.yml
		// fetches signing files for alongside BundleID. Held to the bundle-id
		// charset like BundleID itself; blank and repeats are rejected for the
		// same reason as extra_test_targets — a blank entry fetches signing
		// files for "", which errors at release time rather than at the
		// manifest, and a repeat fetches (and pays App Store Connect API rate
		// limit for) the same profile twice.
		seenExtraBundle := map[string]bool{}
		for j, id := range p.ExtraBundleIDs {
			if id == "" {
				return nil, fmt.Errorf("[[product]] %q: extra_bundle_ids[%d] is empty", p.Name, j)
			}
			if !projBundleVal.MatchString(id) {
				return nil, fmt.Errorf("[[product]] %q: invalid extra_bundle_ids[%d] %q", p.Name, j, id)
			}
			if id == p.BundleID || seenExtraBundle[id] {
				return nil, fmt.Errorf("[[product]] %q: extra_bundle_ids[%d] %q is already fetched (either as bundle_id or an earlier entry)", p.Name, j, id)
			}
			seenExtraBundle[id] = true
		}
		// The slug scopes this product's test-results artifact and its CI
		// simulator. Two products sharing one would have the second leg's artifact
		// upload collide with the first's, and — far worse — one leg's stale-
		// simulator cleanup would delete the simulator the other leg is mid-test
		// on, which surfaces as "the test runner crashed before establishing
		// connection" and reads like an app bug rather than a name collision.
		slug := p.Slug()
		if seenSlug[slug] {
			return nil, fmt.Errorf("[[product]] %q reduces to the same CI slug %q as an earlier product; give them names that differ by more than punctuation", p.Name, slug)
		}
		seenSlug[slug] = true
		// A blank prefix means "every tag releases this product". That is exactly
		// right with one product and incoherent with two: the other product's
		// tags would release this one as well, which is the fan-out that fails
		// with error 90186.
		if len(cfg.Product) > 1 && p.TagPrefix == "" {
			return nil, fmt.Errorf("[[product]] %q: tag_prefix is required when a project declares more than one product, or every tag releases it", p.Name)
		}
		if p.TagPrefix != "" && !tagPrefixVal.MatchString(p.TagPrefix) {
			return nil, fmt.Errorf("[[product]] %q: invalid tag_prefix %q (letters, digits, - and _ only)", p.Name, p.TagPrefix)
		}
		if err := validateSecrets(fmt.Sprintf("[[product]] %q", p.Name), p); err != nil {
			return nil, err
		}
		if err := validateWatchTests(fmt.Sprintf("[[product]] %q", p.Name), p.WatchTests, seenTarget); err != nil {
			return nil, err
		}
		if seenProduct[p.Name] {
			// Names become artifact names and matrix keys; duplicates would
			// collide silently and one product's build would overwrite another's.
			return nil, fmt.Errorf("[[product]] %q is declared twice", p.Name)
		}
		seenProduct[p.Name] = true
	}

	// [project].extra_test_targets is the single-product spelling of the
	// [[product]] field above. Validate it with the SAME guards: the loop above
	// only sees declared products, so without this a manifest could reach the
	// field by the [project] route and skip the empty/invalid/duplicate checks
	// entirely — and those checks are the only thing standing between this
	// field and "a per-line licence to run nothing and call it green", in the
	// field's own words.
	if len(cfg.Project.ExtraTestTargets) > 0 {
		if len(cfg.Product) > 0 {
			return nil, fmt.Errorf("[project].extra_test_targets is set alongside %d [[product]] block(s) — it is the single-product spelling of [[product]].extra_test_targets, and which product these belong to would have to be guessed. Declare them on the product instead", len(cfg.Product))
		}
		p := cfg.Products()[0] // the synthesised product
		seen := map[string]bool{}
		for _, t := range []string{p.TestTargetName(), p.UITestTarget} {
			if t != "" {
				seen[t] = true
			}
		}
		for j, t := range cfg.Project.ExtraTestTargets {
			if t == "" {
				return nil, fmt.Errorf("[project]: extra_test_targets[%d] is empty — that renders a bare `-only-testing:` selector, which matches no tests and still exits 0", j)
			}
			if !projNameVal.MatchString(t) {
				return nil, fmt.Errorf("[project]: invalid extra_test_targets[%d] %q", j, t)
			}
			if seen[t] {
				return nil, fmt.Errorf("[project]: extra_test_targets[%d] %q is already selected by this project; a repeated selector runs nothing extra", j, t)
			}
			seen[t] = true
		}
	}

	// [project].watch_tests, same story as extra_test_targets directly above:
	// the product loop only sees DECLARED products, so without this a manifest
	// could reach the field by the [project] route and skip every guard —
	// including the platform allowlist, which is the only thing keeping manifest
	// text out of the rendered job's shell.
	if cfg.Project.WatchTests != nil {
		if len(cfg.Product) > 0 {
			return nil, fmt.Errorf("[project].watch_tests is set alongside %d [[product]] block(s) — it is the single-product spelling of [product.watch_tests], and which product the watch bundle belongs to would have to be guessed. Declare it on the product instead", len(cfg.Product))
		}
		p := cfg.Products()[0] // the synthesised product
		seen := map[string]bool{}
		for _, t := range p.TestSelectors() {
			seen[t] = true
		}
		if err := validateWatchTests("[project]", cfg.Project.WatchTests, seen); err != nil {
			return nil, err
		}
	}

	// [project].secrets, .secrets_file and .secret_formats: the same story
	// again. The product loop only sees DECLARED products, so without this the
	// [project] route would skip the pasted-credential check and the shell-
	// pattern charset — the one thing keeping manifest text out of an unquoted
	// `case` in the release. Each field is refused on its own alongside a
	// [[product]] block, so a stray secret_formats cannot slip through merely
	// because secrets was written on the product.
	for _, f := range []struct {
		field string
		set   bool
	}{
		{"secrets", len(cfg.Project.Secrets) > 0},
		{"secrets_file", cfg.Project.SecretsFile != ""},
		{"secrets_example", cfg.Project.SecretsExample != ""},
		{"secret_formats", len(cfg.Project.SecretFormats) > 0},
		{"secret_plist_keys", len(cfg.Project.SecretPlistKeys) > 0},
	} {
		if f.set && len(cfg.Product) > 0 {
			return nil, fmt.Errorf("[project].%s is set alongside %d [[product]] block(s) — it is the single-product spelling of [[product]].%s, and which product these belong to would have to be guessed. Declare them on the product instead", f.field, len(cfg.Product), f.field)
		}
	}
	if len(cfg.Product) == 0 {
		if err := validateSecrets("[project]", cfg.Products()[0]); err != nil {
			return nil, err
		}
	}

	// Two products writing one file must agree on its template: the release
	// seeds a shared file once per leg, and a sibling's seed-only step would
	// otherwise take whichever template the renderer met first.
	templateFor := map[string]Product{}
	for _, p := range cfg.Products() {
		if len(p.Secrets) == 0 {
			continue
		}
		d := filepath.Clean(p.SecretsPath())
		if prev, ok := templateFor[d]; ok && filepath.Clean(prev.SecretsTemplate()) != filepath.Clean(p.SecretsTemplate()) {
			return nil, fmt.Errorf("[[product]] %q and %q both write %s but name different templates (%s, %s); a shared file has one template",
				prev.Name, p.Name, p.SecretsPath(), prev.SecretsTemplate(), p.SecretsTemplate())
		}
		templateFor[d] = p
	}

	seenProfile := map[string]string{} // profile -> first component path that declared it
	for _, c := range cfg.Components {
		if err := validateComponentPath(c.Path); err != nil {
			return nil, err
		}
		for _, p := range c.Profiles {
			if !profileNameRe.MatchString(p) {
				return nil, fmt.Errorf("invalid profile name %q (must match %s)", p, profileNameRe.String())
			}
			if prev, ok := seenProfile[p]; ok {
				return nil, fmt.Errorf("profile %q is declared by two components (%q and %q); one component per profile is supported", p, prev, c.Path)
			}
			seenProfile[p] = c.Path
		}
		// A typo here silently drops dependency coverage for the component,
		// which is the failure this field exists to prevent — so the set is
		// closed rather than free-form.
		if c.Stack != "" && !knownStacks[c.Stack] {
			return nil, fmt.Errorf("component %q: unknown stack %q (known: %s)", c.Path, c.Stack, knownStackList())
		}
		// Shape only, and loudly. Whether an ignore has EXPIRED is an audit-time
		// question for the same reason a dated exclusion's is: Load runs inside
		// `sync` and `fix`, and a manifest that will not load is a manifest whose
		// own repair tooling is unavailable. An expired ignore must fail CI, not
		// lock the project out of the command that renews or removes it.
		seenDep := map[string]bool{}
		for _, d := range c.DependabotIgnore {
			if err := validateDependabotIgnore(c.Path, d); err != nil {
				return nil, err
			}
			// Two entries for one dependency render two `dependency-name` rules
			// in the same `ignore` list. Dependabot takes the union, so the
			// narrower one is invisible — including its reason and its date,
			// which is how an ignore outlives the term somebody wrote for it.
			if seenDep[d.Dependency] {
				return nil, fmt.Errorf("component %q: dependabot_ignore names %q twice; "+
					"the rules merge, so one entry's until date silently stops meaning anything", c.Path, d.Dependency)
			}
			seenDep[d.Dependency] = true
		}
	}
	if err := validateSecretsPrefixes(cfg.Root, cfg.Components, cfg.Products(), func(p Product) string {
		if len(cfg.Product) == 0 {
			return "[project]"
		}
		return fmt.Sprintf("[[product]] %q", p.Name)
	}); err != nil {
		return nil, err
	}
	if err := validateSwiftNesting(cfg.Components); err != nil {
		return nil, err
	}
	if err := validatePackages(cfg.Root, cfg.Components); err != nil {
		return nil, err
	}
	for _, pattern := range cfg.Web.BiomeIgnores {
		if !strings.HasPrefix(pattern, "!") || strings.TrimSpace(strings.TrimLeft(pattern, "!")) == "" || strings.ContainsAny(pattern, "\r\n") {
			return nil, fmt.Errorf("web.biome_ignores entries must be nonempty negated Biome patterns, got %q", pattern)
		}
	}
	if err := fragments.ValidateBiomeOverrides(cfg.Web.BiomeOverrides); err != nil {
		return nil, err
	}
	if err := fragments.ValidateTypeDoc(cfg.Web.TypeDocEntryPoints, cfg.Web.TypeDocEntryPointStrategy); err != nil {
		return nil, err
	}
	if err := fragments.ValidateSwiftLintRules(cfg.IOS.SwiftLintCustomRules); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// BaselineTargets returns one baseline target per (component, profile) pair, with
// the project's xcodeproj attached to the component that actually contains it.
//
// Attaching it to the owning component rather than to all of them matters for a
// multi-component project: handing a Supabase component the iOS project would
// have it checked — and reported — against the wrong standard.
func (c *Config) BaselineTargets() []baseline.Target {
	var out []baseline.Target
	xc := filepath.ToSlash(c.Project.Xcodeproj)
	for _, comp := range c.Components {
		for _, p := range comp.Profiles {
			t := baseline.Target{Profile: p, Component: comp.Path}
			if xc != "" && componentOwns(comp.Path, xc) {
				t.Xcodeproj = xc
			}
			out = append(out, t)
		}
	}
	return out
}

// validateSwiftNesting refuses a Swift component (ios profile or stack) inside
// another. Each is linted from inside its own directory with its own config, so
// a nested one would be linted twice, and the outer config would decide what
// the inner one's files are held to. A root-layout app ("." ) therefore takes
// no package component: everything under it is already the app's.
func validateSwiftNesting(comps []Component) error {
	var swift []string
	for _, c := range comps {
		isSwift := c.Stack == "ios"
		for _, p := range c.Profiles {
			isSwift = isSwift || p == "ios"
		}
		if isSwift {
			swift = append(swift, filepath.ToSlash(filepath.Clean(c.Path)))
		}
	}
	for _, outer := range swift {
		for _, inner := range swift {
			if inner != outer && componentOwns(outer, inner) {
				return fmt.Errorf("component %q is inside Swift component %q; Swift components are linted from their own "+
					"directories, so a nested one would be linted twice under two configs. Declare side-by-side "+
					"directories, or drop the inner component and let the outer one lint its files", inner, outer)
			}
		}
	}
	return nil
}

// componentOwns reports whether a component path contains the given
// project-relative path. "." (a root layout) contains everything.
func componentOwns(component, path string) bool {
	if component == "." || component == "" {
		return true
	}
	return strings.HasPrefix(path, component+"/")
}

// validateSecrets checks one product's release secrets, from either spelling.
// label is how the containing table is written in a manifest ("[[product]]
// \"Free\"" or "[project]"), so the error names the line the reader has to go and
// fix. One function for both routes is what makes the guards impossible to
// diverge: a check added here reaches [project] without anyone remembering to.
func validateSecrets(label string, p Product) error {
	for key, secret := range p.Secrets {
		// The xcconfig key. Written to the left of `=` in a generated
		// Secrets.xcconfig, so it stays on the identifier charset.
		if !envNameVal.MatchString(key) {
			return fmt.Errorf("%s: invalid secrets key %q", label, key)
		}
		if !secretNameVal.MatchString(secret) {
			return fmt.Errorf("%s: secrets.%s must be the NAME of a GitHub secret, not a value (got %q)", label, key, secret)
		}
		// The whole point is that the value lives in GitHub and the name
		// lives here. A manifest is committed; a pasted key is a leaked key,
		// and these prefixes are what the real ones actually look like.
		for _, prefix := range []string{"appl_", "goog_", "sk_", "sk-", "ca-app-pub-", "https://"} {
			if strings.HasPrefix(secret, prefix) {
				return fmt.Errorf("%s: secrets.%s looks like a real credential, not a secret name — this file is committed", label, key)
			}
		}
		if strings.HasPrefix(secret, "GITHUB_") {
			return fmt.Errorf("%s: secrets.%s = %q — GitHub refuses secret names starting with GITHUB_", label, key, secret)
		}
	}
	for key, pattern := range p.SecretFormats {
		if _, ok := p.Secrets[key]; !ok {
			return fmt.Errorf("%s: secret_formats.%s has no matching entry in secrets", label, key)
		}
		if pattern == "" {
			return fmt.Errorf("%s: secret_formats.%s is empty", label, key)
		}
		// Rendered UNQUOTED as a `case` pattern, where (, ), | and & change
		// the parse. Restricting the charset is what keeps a manifest from
		// injecting shell into a release.
		if !globPatternVal.MatchString(pattern) {
			return fmt.Errorf("%s: secret_formats.%s = %q has characters that are unsafe in a shell pattern", label, key, pattern)
		}
	}
	for key, plistKey := range p.SecretPlistKeys {
		if _, ok := p.Secrets[key]; !ok {
			return fmt.Errorf("%s: secret_plist_keys.%s has no matching entry in secrets", label, key)
		}
		// Rendered into the release's command line, and matched as a key in
		// the archived Info.plist: an identifier, never shell.
		if !plistKeyVal.MatchString(plistKey) {
			return fmt.Errorf("%s: secret_plist_keys.%s = %q is not an Info.plist key name (letters, digits, '_', '.' and '-')", label, key, plistKey)
		}
	}
	if p.SecretsFile != "" {
		if filepath.IsAbs(p.SecretsFile) || !filepath.IsLocal(p.SecretsFile) {
			return fmt.Errorf("%s: secrets_file %q must be a relative path inside the project", label, p.SecretsFile)
		}
		if len(p.Secrets) == 0 {
			return fmt.Errorf("%s: secrets_file set but no secrets declared", label)
		}
	}
	if p.SecretsExample != "" {
		if filepath.IsAbs(p.SecretsExample) || !filepath.IsLocal(p.SecretsExample) {
			return fmt.Errorf("%s: secrets_example %q must be a relative path inside the project", label, p.SecretsExample)
		}
		// Only a product that writes a file has a template to seed it from. A
		// sibling sharing that file seeds it from the template its OWNER names.
		if len(p.Secrets) == 0 {
			return fmt.Errorf("%s: secrets_example set but no secrets declared", label)
		}
		if filepath.Clean(p.SecretsExample) == filepath.Clean(p.SecretsPath()) {
			return fmt.Errorf("%s: secrets_example %q is the secrets_file itself; the template is the committed file the release copies before writing real values into secrets_file", label, p.SecretsExample)
		}
	}
	// Both paths are spliced, double-quoted, into rendered shell: the release
	// writer's arguments and the bundle-secrets check. Quoting stops a space and
	// nothing else; a $ or a backtick still expands. So they take xcodeprojVal,
	// the charset already chosen for a quoted path, which admits the spaces a
	// real folder carries and no shell metacharacter.
	for _, f := range []struct{ field, val string }{
		{"secrets_file", p.SecretsFile},
		{"secrets_example", p.SecretsExample},
	} {
		if f.val != "" && !xcodeprojVal.MatchString(filepath.ToSlash(f.val)) {
			return fmt.Errorf("%s: %s %q contains characters that are unsafe in a shell command (allowed: letters, digits, space, . _ - and /)", label, f.field, f.val)
		}
	}
	return nil
}

// validateSecretsPrefixes rejects a secrets_file or secrets_example that repeats
// the iOS component's own path. Both are relative to the COMPONENT, so under
// component ios/ the value "ios/App/Secrets.xcconfig" names
// ios/ios/App/Secrets.xcconfig: the writer creates that directory, writes the
// real keys into it, and the archive reads the file it always read — which still
// holds placeholders. Nothing fails until the app does.
//
// The prefix alone is not evidence. Xcode's default layout puts an app's sources
// in a folder named like the project, so under component App/ the value
// "App/Secrets.xcconfig" is correct and starts with the component's name. The
// tree decides: a value is refused only when its folder exists from the
// REPOSITORY root and not from the component root. A tree that has neither (a
// project with no code yet, or a manifest loaded away from its checkout) says
// nothing, and loads.
func validateSecretsPrefixes(root string, components []Component, products []Product, labelFor func(Product) string) error {
	var comp string
	for _, c := range components {
		if slices.Contains(c.Profiles, "ios") {
			comp = filepath.ToSlash(filepath.Clean(c.Path))
		}
	}
	if comp == "" || comp == "." || root == "" {
		return nil
	}
	isDir := func(rel string) bool {
		fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
		return err == nil && fi.IsDir()
	}
	for _, p := range products {
		for _, f := range []struct{ key, value string }{
			{"secrets_file", p.SecretsFile},
			{"secrets_example", p.SecretsExample},
		} {
			v := filepath.ToSlash(filepath.Clean(f.value))
			if f.value == "" || !strings.HasPrefix(v, comp+"/") {
				continue
			}
			dir := path.Dir(v)
			if isDir(comp+"/"+dir) || !isDir(dir) {
				continue
			}
			return fmt.Errorf("%s: %s %q is relative to the component %s/, so it names %s/%s, which nothing reads; write %s = %q",
				labelFor(p), f.key, f.value, comp, comp, v, f.key, strings.TrimPrefix(v, comp+"/"))
		}
	}
	return nil
}

// validateWatchTests checks one watch_tests table, from either spelling. label
// is how the containing table is written in a manifest, so the error names the
// line the reader has to go and fix.
//
// seenSelectors is the set of `-only-testing:` selectors the product's IOS leg
// already runs. A watch target repeated there is rejected: the iOS leg would
// fail outright on it (the bundle is a testable of another scheme), and a
// manifest declaring both is a reader who believes one of the two runs it, which
// is the belief this whole feature exists to correct.
func validateWatchTests(label string, w *WatchTests, seenSelectors map[string]bool) error {
	if w == nil {
		return nil
	}
	// Held to the same charset as scheme and test_target everywhere else: it
	// permits the spaces a real watch scheme carries ("AlphaAppWatchApp Watch
	// App") and excludes every quote, backslash and shell metacharacter, which is
	// what makes it safe to splice into the rendered job's command line.
	if !projNameVal.MatchString(w.Scheme) {
		return fmt.Errorf("%s: watch_tests.scheme %q is missing or invalid — the watch bundle is a testable of a DIFFERENT scheme, which is the whole reason this table exists, so there is nothing to default it to", label, w.Scheme)
	}
	if !projNameVal.MatchString(w.TestTarget) {
		return fmt.Errorf("%s: watch_tests.test_target %q is missing or invalid — it is not derived from the scheme, because the real pair is (%q, %q) and appending \"Tests\" to a scheme produces a selector that matches nothing and still exits 0", label, w.TestTarget, "AlphaAppWatchApp Watch App", "AlphaAppWatchApp Watch AppTests")
	}
	if _, ok := w.Simulator(); !ok {
		return fmt.Errorf("%s: watch_tests.platform %q is not a platform this lacquer can stand up a simulator for (have: %s). It is a closed set rather than a free-form -destination because the value is spliced into the rendered job's shell, and because each platform needs its own device type, runtime pin and boot-readiness signal — none of which can be guessed from the name", label, w.PlatformName(), strings.Join(SimulatorPlatformNames(), ", "))
	}
	if seenSelectors[w.TestTarget] {
		return fmt.Errorf("%s: watch_tests.test_target %q is already an -only-testing: selector on the iOS test leg, where it cannot run — xcodebuild reports `isn't a member of the specified test plan or scheme` and fails that job. Name it here or there, not both", label, w.TestTarget)
	}
	return nil
}

// validateBaseline checks every [baseline.relax] entry.
//
// All three failures below are hard errors rather than warnings, because each one
// silently produces a permanent exemption if tolerated: an unknown key never
// matches a finding, a missing reason makes the debt unattributable, and a
// missing or unparseable expiry makes it unbounded. A relaxation that cannot
// expire is not a relaxation, it is a redefinition of the standard.
func validateBaseline(b Baseline) error {
	keys := make([]string, 0, len(b.Relax))
	for k := range b.Relax {
		keys = append(keys, k)
	}
	sort.Strings(keys) // deterministic error for a manifest with several problems
	for _, k := range keys {
		r := b.Relax[k]
		if !baseline.ValidKey(k) {
			return fmt.Errorf("unknown [baseline.relax] key %q (known keys: %s)", k, strings.Join(baseline.KnownKeys(), ", "))
		}
		if strings.TrimSpace(r.Reason) == "" {
			return fmt.Errorf("[baseline.relax].%s needs a non-empty reason (the debt must be attributable)", k)
		}
		if r.Until == "" {
			return fmt.Errorf("[baseline.relax].%s needs an until date (YYYY-MM-DD); a relaxation without an expiry is a redefinition of the standard", k)
		}
		if _, err := r.UntilDate(); err != nil {
			return fmt.Errorf("[baseline.relax].%s has an invalid until %q (want YYYY-MM-DD)", k, r.Until)
		}
		if err := validateRuntimeRelax(k, r); err != nil {
			return err
		}
	}
	return nil
}

// componentPathVal allows "." or slash-separated segments of safe characters
// only. component.path is substituted into CI YAML / shell via the derived
// {{COMPONENT_PREFIX}}, so it must not carry spaces, shell metacharacters, or
// path separators beyond simple nesting.
// Each segment must START with an alphanumeric / "." / "_" (never "-"), so a
// path can't become a shell flag once glued into {{COMPONENT_PREFIX}} (e.g.
// "-rf" -> `cd -rf/.`). Subsequent chars may include "-".
var componentPathVal = regexp.MustCompile(`^(\.|[A-Za-z0-9._][A-Za-z0-9._-]*(/[A-Za-z0-9._][A-Za-z0-9._-]*)*)$`)

// xcodeprojVal is componentPathVal plus spaces. An Xcode project named after a
// human-readable app title — "Sample Reader Each Day.xcodeproj" — is completely
// ordinary, and rejecting it locked the oldest app in the fleet out of lacquer
// entirely. Spaces are safe here and NOT in a component path because every
// {{XCODEPROJ}} substitution site is quoted (`-project "{{XCODEPROJ}}"`),
// whereas {{COMPONENT_PREFIX}} is glued directly into paths like
// `cd {{COMPONENT_PREFIX}}.` where a space would split the argument.
//
// Everything genuinely dangerous is still rejected: quotes, $, backticks,
// backslashes, ;, |, &, newlines, and any other shell metacharacter. Each
// segment must still START with an alphanumeric / "." / "_" so the value can
// never be read as a flag.
//
// If you ever un-quote a {{XCODEPROJ}} substitution, this must go back to
// componentPathVal — the two are one decision.
var xcodeprojVal = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9 ._-]*(/[A-Za-z0-9._][A-Za-z0-9 ._-]*)*$`)

// validateComponentPath rejects empty, absolute, and root-escaping component
// paths. The path must stay within the project root once joined.
func validateComponentPath(p string) error {
	if p == "" {
		return fmt.Errorf("component path must not be empty")
	}
	if filepath.IsAbs(p) {
		return fmt.Errorf("component path %q must be relative, not absolute", p)
	}
	clean := filepath.Clean(p)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("component path %q escapes the project root", p)
	}
	// ToSlash so nested paths validate on Windows (filepath.Clean yields "\" there).
	if !componentPathVal.MatchString(filepath.ToSlash(clean)) {
		return fmt.Errorf("component path %q contains unsafe characters", p)
	}
	return nil
}
