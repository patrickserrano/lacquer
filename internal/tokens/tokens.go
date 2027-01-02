// Package tokens substitutes the fixed set of per-project placeholders into
// synced content. Values come from the manifest's [project] block plus a derived
// component prefix. Only these exact {{KEY}} literals are touched; GitHub Actions
// ${{ ... }} is never matched.
package tokens

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/patrickserrano/lacquer/internal/config"
	"github.com/patrickserrano/lacquer/internal/detect"
	"github.com/patrickserrano/lacquer/internal/procgroup"
	"github.com/patrickserrano/lacquer/internal/swiftcomponents"
	"github.com/patrickserrano/lacquer/internal/swiftformatpin"
)

// Token names.
const (
	ProjectName     = "{{PROJECT_NAME}}"
	Scheme          = "{{SCHEME}}"
	BundleID        = "{{BUNDLE_ID}}"
	AscAppID        = "{{ASC_APP_ID}}"
	Xcodeproj       = "{{XCODEPROJ}}"
	SwiftVersion    = "{{SWIFT_VERSION}}"
	GithubOrg       = "{{GITHUB_ORG}}"
	ComponentPrefix = "{{COMPONENT_PREFIX}}"
	// SupabaseDeployOff ends the deploy job's `if:`. Empty, so the job renders as
	// shipped, unless [supabase].deploy_migrations is false. "&& false" rather
	// than a bare `if: false`, which actionlint rejects as a constant condition.
	SupabaseDeployOff = "{{SUPABASE_DEPLOY_OFF}}"
	// ComponentToRoot is the inverse of ComponentPrefix: the relative path from
	// a component's own directory back UP to the repo root — "." at the root,
	// ".." one level down, "../.." two. ComponentPrefix points down and can only
	// be read from the repo root; this points up and can only be read from inside
	// the component. A config file that ships INTO the component dir and has to
	// name something at the repo root needs the second one, and until this token
	// existed there was no way to write it.
	//
	// It exists because of biome. profiles/web/config/biome.json sets
	// `vcs.useIgnoreFile: true`, and biome resolves that against biome.json's OWN
	// folder: with the config in `admin/` and the only .gitignore at the repo
	// root, biome does not merely skip the ignore file, it refuses to start —
	// "Biome couldn't find an ignore file in the following folder: …/admin",
	// then "Biome exited because the configuration resulted in errors". Every
	// fresh web component was lint-broken out of the box. `vcs.root` moves the
	// lookup to the repo root, and its value is exactly this token.
	//
	// The root layout is why this cannot be a hardcoded "..": a component AT the
	// repo root would point vcs.root one level ABOVE the repository, where biome
	// aborts with the same error against the parent directory (measured). "." is
	// the only correct value there.
	//
	// vcs.root is relative to the CONFIG FILE's directory, not to the working
	// directory. Those are the same on every shipped invocation — CI, lefthook
	// and `lacquer fix` all run biome FROM the component directory — so the two
	// readings are indistinguishable there, and getting it wrong would put the
	// value on the wrong thing the first time something ran from elsewhere. It
	// was measured apart on biome 2.5.5 by running from a directory BELOW the
	// config: config in `admin/`, cwd `admin/src/`, `root: ".."` looked in the
	// repo root and `root: "../.."` one above it. So the depth that decides this
	// value is the CONFIG's depth — which is exactly what the component prefix
	// records.
	//
	// (Under `--config-path` the resolution is not this simple; it was measured
	// and not characterised. No shipped invocation passes that flag; the only
	// caller that does is `lacquer doctor`, whose biome probes this fix repairs
	// — see profiles/web/doctor.toml.)
	ComponentToRoot = "{{COMPONENT_TO_ROOT}}"
	// WebBuildEnv expands to an entire job-level `env:` block, or to nothing.
	// Unlike every other token it is not a scalar spliced into a line: a project
	// with no [project].build_env must get NO env key at all, and one with
	// entries must get a correctly indented block. So it sits alone at column 0
	// on its own line in the template and owns its own indentation.
	//
	// That is the one place a template stops being parseable YAML on its own,
	// which is a real property to give up — it is what let this repo extract and
	// `bash -n` every run: block. TestRenderedWorkflowsAreValidYAML in
	// internal/shipped replaces it with something stronger: the RENDERED output
	// is parsed, for both the empty and populated cases. What ships is what gets
	// checked.
	WebBuildEnv = "{{WEB_BUILD_ENV}}"
	// WebPackageManager is "pnpm" or "npm" — see detect.WebPackageManager for
	// how it's read. Spliced straight into `cache:` in setup-node, which takes
	// exactly those two literal values.
	WebPackageManager = "{{WEB_PACKAGE_MANAGER}}"
	// WebPMSetup is the `pnpm/action-setup` step, or "" for an npm component —
	// only a pnpm project pays for a step it does not need.
	//
	// It has to run BEFORE actions/setup-node, not after: `cache: pnpm` asks
	// setup-node to locate the pnpm store, which it does by running pnpm — so
	// pnpm has to exist first. Reversed, the run fails with "Unable to locate
	// executable file: pnpm", which reads like a missing dependency rather than
	// an ordering mistake. That trap is exactly what examplestudio.com's
	// hand-carried web-ci.yml had already documented before this profile could
	// render it at all.
	//
	// Like WebBuildEnv it stands alone at column 0 and owns its own
	// indentation, and renders to nothing for the common case that predates
	// pnpm detection: an npm project, or one with no package.json yet.
	WebPMSetup = "{{WEB_PM_SETUP}}"
	// WebLockfile is the lockfile setup-node's `cache-dependency-path` and the
	// "no lockfile" ban both care about: "pnpm-lock.yaml" or
	// "package-lock.json".
	WebLockfile = "{{WEB_LOCKFILE}}"
	// WebInstall is the frozen, non-mutating install command: `pnpm install
	// --frozen-lockfile` or `npm ci`. Both refuse to run when the lockfile
	// disagrees with package.json instead of quietly fixing it up, which is
	// the property that makes either one safe to run unattended in CI.
	WebInstall = "{{WEB_INSTALL}}"
	// WebRun is the two-word script runner prefix — "pnpm run" or "npm run" —
	// spliced in front of a bare script name ("typecheck", "build", …).
	WebRun = "{{WEB_RUN}}"
	// WebAudit is the dependency-audit invocation: "pnpm audit
	// --audit-level=critical" or "npm audit --audit-level=critical".
	WebAudit = "{{WEB_AUDIT}}"
	// WebExec names the "run this dev-tool binary, falling through to a global
	// install if the project doesn't have one locally" verb — "pnpm exec" or
	// "npx" — used ONLY in lefthook.yml's install-lefthook-itself prose, where
	// that fallback is correct and intended (lefthook is a single
	// self-contained binary; see the resolver-dispatch ban in
	// internal/shipped/shipped_test.go for why every OTHER tool in this profile
	// is never invoked this way).
	WebExec = "{{WEB_EXEC}}"
	// IOSProductCatalog is every product as a single-line JSON array, embedded in
	// the release workflow's selection step. That step filters it by tag prefix
	// and emits the matrix, because GitHub does not expose the `matrix` context
	// to a job-level `if:` — a leg cannot skip itself, so the set has to be
	// decided before the matrix exists.
	IOSProductCatalog = "{{IOS_PRODUCT_CATALOG}}"
	// IOSProductChoices is the workflow_dispatch dropdown of releasable
	// products: `all` plus one entry per product.
	//
	// A dropdown rather than free text because this is where an operator picks
	// by hand, and a typo would otherwise reach the fail-closed branch and waste
	// a run. Like WebBuildEnv it stands alone at column 0 and owns its own
	// indentation, because product names contain spaces ("Sample Reader Each Day
	// Paid") and each option has to be quoted on its own line.
	IOSProductChoices = "{{IOS_PRODUCT_CHOICES}}"
	// IOSProductSecrets expands to one release-time configuration step per
	// product that declares [[product]].secrets, or to nothing at all.
	//
	// One static step per product rather than a single step indexing
	// `secrets[matrix.product.…]`. GitHub does support dynamic context indexing,
	// but it makes the secret names invisible in the workflow — you could no
	// longer grep a repo to learn which secrets its release needs, and a secret
	// nobody knows to set is one that fails at release time. The names are the
	// documentation.
	//
	// Like WEB_BUILD_ENV it stands alone at column 0 and owns its indentation,
	// because the common case renders NOTHING and a leftover blank `- name:`
	// would be a syntax error.
	IOSProductSecrets = "{{IOS_PRODUCT_SECRETS}}"
	// IOSReleaseTags is the release workflow's push-tag filter, derived from the
	// products' tag prefixes.
	//
	// It has to be derived, not fixed at 'v*'. One project tags `mike-v1.2.3`
	// and `mikefree-v1.2.3`, neither of which starts with `v` — under a fixed
	// filter, adopting this workflow would mean no tag ever starts a release.
	// Nothing errors and nothing runs, which is the worst way for a release
	// pipeline to break.
	IOSReleaseTags = "{{IOS_RELEASE_TAGS}}"
	// The IOS_CI_* family makes the iOS CI workflow build and test EVERY declared
	// [[product]] instead of the one scheme in [project].
	//
	// They exist as a family of small tokens, rather than one big block, because
	// of a constraint that dominates every other consideration here: TWELVE
	// projects declare no [[product]] at all, and each of these must render to
	// EXACTLY the text ci.yml carried before products reached it. Any difference
	// — a re-indented line, a stray blank line, a variable where a literal was —
	// is drift in twelve repositories at once, on the same day.
	//
	// So each token sits inline, at the one place its value differs, and the
	// single-product value is by construction the old spelling. The matrix legs
	// only appear when there is genuinely more than one product to build.
	//
	// TestIOSCISingleProductRenderIsUnchanged pins that: it renders the template
	// twice — once through these functions, once with each token replaced by its
	// documented legacy spelling — and requires the two to be byte-identical.
	//
	// IOSCIProductSuffix is appended to the `name:` of the matrixed jobs, so the
	// legs are distinguishable in the checks list. Empty for one product, where
	// GitHub would otherwise show "Test (Demo)" where it has always shown "Test".
	IOSCIProductSuffix = "{{IOS_CI_PRODUCT_SUFFIX}}"
	// IOSCIBuildStrategy and IOSCITestStrategy expand to the `strategy:` block
	// (plus the job-level `env:` hoisting the leg's values) for the build and
	// test jobs, or to nothing at all.
	//
	// They sit at the END of the preceding line — `timeout-minutes: 25{{…}}` —
	// and open with their own newline. A token alone on its own line would leave
	// a BLANK line behind when it renders empty, and a blank line is a byte
	// difference in twelve repositories.
	IOSCIBuildStrategy = "{{IOS_CI_BUILD_STRATEGY}}"
	IOSCITestStrategy  = "{{IOS_CI_TEST_STRATEGY}}"
	// IOSCIScheme is what `xcodebuild -scheme` is given: the literal scheme for
	// one product, the hoisted `$PRODUCT_SCHEME` for a matrix.
	IOSCIScheme = "{{IOS_CI_SCHEME}}"
	// IOSCIOnlyTesting is the `-only-testing:` argument list — one selector, or
	// two when the product declares a UI test target, plus one per entry in
	// extra_test_targets.
	IOSCIOnlyTesting = "{{IOS_CI_ONLY_TESTING}}"
	// IOSCIExtraTestSetup builds the `-only-testing:` arguments for a MATRIX
	// leg's extra_test_targets, as a bash array, before xcodebuild is invoked.
	//
	// An array rather than a bare string because an Xcode target name may contain
	// spaces ("Sample Reader Each Day FreeTests" is a real one), so word-splitting
	// a joined value would pass two selectors that each match nothing — and
	// matching nothing exits 0. The legs' lists are carried through the matrix
	// newline-separated for the same reason: the target charset admits spaces and
	// forbids newlines, so the newline is the only separator that cannot occur
	// inside a value.
	//
	// Empty unless the project has a matrix AND some product declares extras, so
	// every project that predates this field renders the workflow it already had.
	IOSCIExtraTestSetup = "{{IOS_CI_EXTRA_TEST_SETUP}}"
	// IOSCIVerifySelectors is the whole "Verify Test Selectors Matched" step, or
	// nothing.
	//
	// `xcodebuild` exits 0 for an `-only-testing:` selector that matches no
	// tests. Every additional selector is therefore an additional way to convert
	// a maintained suite into a no-op and report it as a pass — the same silent
	// green this repository keeps finding. The step reads the result bundle back
	// and fails the job for any selector that produced no test bundle.
	//
	// It renders only for a product that declares extra_test_targets. Rendering
	// it for everyone would be the better guard and is not available: it would
	// change the workflow in every repository that has one, which is the one
	// thing this file is not allowed to do. Opting in hardens test_target and
	// ui_test_target too, since the step checks every selector the job passed.
	IOSCIVerifySelectors = "{{IOS_CI_VERIFY_SELECTORS}}"
	// IOSWatchSimulatorSetup is the "Install watchOS Simulator Runtime" step,
	// or nothing.
	//
	// A widget or app-extension target runs on the SAME iOS simulator as the
	// host app and needs nothing extra; only an actual watchOS companion app
	// target needs its own simulator platform, which is not preinstalled on
	// a fresh runner. Renders only for [project].watch_target = true, for the
	// same reason IOSCIVerifySelectors is conditional: downloading a
	// platform costs real CI time, and every project that does not declare a
	// watch app must render the workflow it already had.
	IOSWatchSimulatorSetup = "{{IOS_WATCH_SIMULATOR_SETUP}}"
	// IOSCISimRuntime is the iOS simulator runtime the Test job pins, rendered
	// from config.DefaultRuntimePin so the watch job's runtime cannot drift from
	// it. It renders the identical string the template used to carry literally.
	IOSCISimRuntime = "{{IOS_CI_SIM_RUNTIME}}"
	// IOSCIAppTarget is the built product coverage is reported for, as it appears
	// in prose and in the step summary.
	IOSCIAppTarget = "{{IOS_CI_APP_TARGET}}"
	// IOSCICoverageJQ is the whole `jq` argument for the coverage query. It is a
	// token rather than a scalar inside the program because the program is in
	// SINGLE quotes, where a shell variable does not expand — the matrix form has
	// to pass the target through `--arg` instead, which changes the argument list
	// and not just a value inside it.
	IOSCICoverageJQ = "{{IOS_CI_COVERAGE_JQ}}"
	// IOSCICoverageProduct is the coverage gate's --product: "-" for the lone
	// product, and the leg's slug in a matrix, which is the suffix of that
	// product's ios_uncovered_lines_<slug> ratchet key.
	IOSCICoverageProduct = "{{IOS_CI_COVERAGE_PRODUCT}}"
	// IOSCIArtifactSuffix scopes the test-results artifact per product. Two legs
	// uploading `ios-test-results` would collide.
	IOSCIArtifactSuffix = "{{IOS_CI_ARTIFACT_SUFFIX}}"
	// IOSCISimSuffix and IOSCISimMatch scope the CI simulator per product.
	//
	// This is the sharp edge of putting a matrix on the test job. The simulator
	// is named `CI-iPhone-${GITHUB_REPOSITORY_ID}` and the job DELETES every
	// simulator matching that name before creating its own — a design that is
	// correct only while one job per repository exists at a time. Two matrix legs
	// on the same repository would share the name, and the second leg's cleanup
	// would delete the simulator the first is mid-test on. That failure is not
	// hypothetical: it is the same one the repository-scoping was introduced to
	// fix, reported as "the test runner crashed before establishing connection".
	//
	// IOSCISimMatch exists because the cleanup greps UNANCHORED. With products
	// named Mike and MikeFree — a real pair — `CI-iPhone-1-mike` is a
	// substring of `CI-iPhone-1-mikefree`, so scoping the name alone would not
	// have fixed anything. Matching `"$SIM_NAME ("` pins the match to the end of
	// the name in `simctl list devices` output, where ` (` always follows it.
	IOSCISimSuffix = "{{IOS_CI_SIM_SUFFIX}}"
	// IOSXcodeExpected is the Xcode version the project asserts, or empty. Empty
	// renders a step that ECHOES the toolchain without asserting it, which is the
	// state most of the fleet is in and must keep working in.
	IOSXcodeExpected = "{{IOS_XCODE_EXPECTED}}"

	// IOSSwiftFormatVersion and IOSSwiftFormatSHA256 are the SwiftFormat release
	// the project is pinned to and the sha256 of its swiftformat.zip. The first is
	// the project's swiftformat_version or swiftformatpin.Default, so it is never
	// empty. The second is empty only for a version the checksum table does not
	// carry, which config.Load already refuses; it is registered as required so a
	// config built without Load fails the sync instead of rendering an install
	// step with nothing to verify the download against.
	IOSSwiftFormatVersion = "{{IOS_SWIFTFORMAT_VERSION}}"
	IOSSwiftFormatSHA256  = "{{IOS_SWIFTFORMAT_SHA256}}"

	// IOSArchiveRoot is the directory the release workflow writes .xcarchive
	// bundles into. Never empty: it falls back to DefaultArchiveRoot, because an
	// empty value would render `-archivePath "/$PRODUCT_NAME.xcarchive"` and try
	// to write to the filesystem root.
	IOSArchiveRoot = "{{IOS_ARCHIVE_ROOT}}"
	IOSCISimMatch  = "{{IOS_CI_SIM_MATCH}}"
	// IOSCIBundleSecretsBuild, IOSCIBundleSecretsTest and
	// IOSReleaseBundleSecrets are the step that fails when a bundle other than
	// the app carries a key from the product's secrets template: after the
	// Release build, after the tests, and after the archive. Each renders one
	// step per product declaring secrets, or nothing, and sits at the end of the
	// preceding step's last line so the empty rendering leaves no blank line.
	IOSCIBundleSecretsBuild = "{{IOS_CI_BUNDLE_SECRETS_BUILD}}"
	IOSCIBundleSecretsTest  = "{{IOS_CI_BUNDLE_SECRETS_TEST}}"
	IOSReleaseBundleSecrets = "{{IOS_RELEASE_BUNDLE_SECRETS}}"
	// IOSReleaseArchivedSecrets is the step that fails when a declared
	// build-time key did not reach the archived app's Info.plist with a real
	// value: one per product declaring secrets, or nothing. It sits right after
	// IOSReleaseBundleSecrets, at the end of a line, for the same reason.
	IOSReleaseArchivedSecrets = "{{IOS_RELEASE_ARCHIVED_SECRETS}}"
	// DependabotUpdates expands to the `updates:` list of .github/dependabot.yml:
	// one github-actions entry for the repo, plus one npm entry per web
	// component, each pointing at that component's directory.
	//
	// It has to be generated because `directory:` is per-component and Dependabot
	// has no glob for it — a hand-written file silently covers only the paths
	// somebody remembered, and a dependency manifest nobody watches is the thing
	// this is meant to prevent.
	DependabotUpdates = "{{DEPENDABOT_UPDATES}}"
)

// entry is a registered token and whether a non-empty value is required. A
// required token present in content with an empty value is a fail-closed
// "missing"; ComponentPrefix is not required (empty is valid for a root layout).
type entry struct {
	token        string
	requireValue bool
}

var registry = []entry{
	{ProjectName, true},
	{Scheme, true},
	{BundleID, true},
	{AscAppID, true},
	{Xcodeproj, true},
	{SwiftVersion, true},
	{GithubOrg, false}, // empty is valid: a project may not have a repo/org yet
	{ComponentPrefix, false},
	// Required, unlike ComponentPrefix. The two are not symmetric: the empty
	// prefix is the correct rendering for a root layout, whereas ToRoot never
	// returns "" for any valid component path — the root case is ".". An empty
	// value here could only mean the derivation broke, and the failure it would
	// ship is silent: `"root": ""` sends biome's ignore-file lookup back to the
	// config's own folder, which is the exact abort this token exists to prevent.
	{ComponentToRoot, true},
	{WebBuildEnv, false}, // empty is valid and common: most projects need no build secrets
	// Never legitimately empty — WebPackageManager always resolves to "pnpm" or
	// "npm" — so requiring a value here fails closed on a derivation bug rather
	// than shipping `cache: ""`, which setup-node rejects anyway but only after
	// the job has already started.
	{WebPackageManager, true},
	{WebPMSetup, false}, // empty is valid and common: an npm component needs no pnpm setup step
	{WebLockfile, true},
	{WebInstall, true},
	{WebRun, true},
	{WebAudit, true},
	{WebExec, true},
	{IOSProductCatalog, false},
	{IOSProductChoices, false},
	{IOSProductSecrets, false},
	{IOSReleaseTags, false},
	{IOSCIProductSuffix, false},
	{IOSCIBuildStrategy, false},
	{IOSCITestStrategy, false},
	{IOSCILintResult, true},
	{IOSCIFormatCheck, true},
	{IOSCITestJobTimeout, true},
	{IOSCITestJobTimeoutWithSlot, true},
	{IOSCIRunnerLabel, true},
	{IOSCleanupRunsOn, true},
	{IOSDeveloperDirScript, true},
	{IOSHeavySlotScript, true},
	{IOSCITestStepTimeout, true},
	{IOSPackageResolvedBootstrap, false},
	{LacquerReleaseDownload, true},
	{SupabaseDeployOff, false}, // empty is the default: the job deploys
	// Required, exactly as {{SCHEME}} and {{PROJECT_NAME}} were before these
	// replaced them in ci.yml. A manifest with a blank scheme or project_name
	// must keep failing the sync loudly; it must not quietly render
	// `-only-testing:Tests` against a scheme nobody named.
	{IOSCIScheme, true},
	{IOSCIOnlyTesting, true},
	// Not required: empty is the correct and overwhelmingly common rendering —
	// no extra selectors declared, so no array to build and nothing to verify.
	{IOSCIExtraTestSetup, false},
	{IOSCIVerifySelectors, false},
	{IOSWatchSimulatorSetup, false},
	// All four empty for every project that declares no [product.watch_tests],
	// which is what keeps the rest of the fleet's ci.yml byte-identical.
	{IOSCIWatchTestJob, false},
	{IOSCIWatchNeed, false},
	{IOSCIWatchEcho, false},
	{IOSCIWatchResult, false},
	{IOSCIAppTarget, true},
	{IOSCICoverageJQ, true},
	{IOSCICoverageProduct, true},
	{IOSCISimRuntime, true},
	// Both empty unless the project declares [baseline.relax].simulator_runtime.
	{IOSCISimRuntimeOverride, false},
	{IOSCIRelaxKeys, false},
	{IOSCIArtifactSuffix, false},
	{IOSCISimSuffix, false},
	{IOSXcodeExpected, false},
	{IOSSwiftFormatVersion, true},
	{IOSSwiftFormatSHA256, true},
	{IOSArchiveRoot, false},
	{IOSCISimMatch, false},
	// All three empty unless a product declares secrets.
	{IOSCIBundleSecretsBuild, false},
	{IOSCIBundleSecretsTest, false},
	// Both empty unless [ci].ios_fail_on_own_source_warnings is true.
	{IOSCIOwnSourceWarningsBuild, false},
	{IOSCIOwnSourceWarningsTest, false},
	{IOSReleaseBundleSecrets, false},
	{IOSReleaseArchivedSecrets, false},
	// Empty for every project with one Swift component: no package for Lint to
	// build.
	{IOSCIPackageDirs, false},
	{IOSCIPackageSkips, false},
	// Never empty: the app's own push path is always its first line.
	{IOSCIPushPaths, true},
	// Never empty: there is always at least the app component to lint, and an
	// empty list would render a loop that lints nothing and passes.
	{IOSCILintComponents, true},
	{IOSSwiftComponents, true},
	{IOSSwiftGateFrom, true},
	{DependabotUpdates, false},
}

// Prefix converts a component path to a path prefix: "." -> "", "ios" -> "ios/".
func Prefix(path string) string {
	if path == "." || path == "" {
		return ""
	}
	return path + "/"
}

// ToRoot inverts Prefix: given a component PREFIX ("", "ios/", "apps/web/") it
// returns the relative path from that component's directory back up to the repo
// root — ".", "..", "../..".
//
// It takes the prefix rather than the raw component path because that is what
// every substitution site already carries (assets.Asset.Prefix, regionWrite.
// prefix); deriving both values from the same input keeps them from drifting
// apart on a layout the other one handled.
//
// "." for the root case, not "": callers splice this into a config value where
// the empty string means something else entirely (see the ComponentToRoot
// comment), and "." is what a path-relative-to-itself is written as.
//
// Segment counting is safe here because config.validateComponentPath has
// already rejected absolute paths, "..", and anything that is not a plain
// slash-separated name — so a prefix is always N literal segments deep.
func ToRoot(prefix string) string {
	p := strings.Trim(prefix, "/")
	if p == "" || p == "." {
		return "."
	}
	return strings.TrimSuffix(strings.Repeat("../", strings.Count(p, "/")+1), "/")
}

// projectOrLoneProduct resolves a project-wide token that [project] and a
// product can both name: scheme, bundle_id, asc_app_id. [project]'s value wins
// when it has one. When it is blank and there is exactly ONE product, that
// product's value is the only possible answer, so it is used.
//
// Without this, a project declaring its one app as a lone [[product]] was
// refused by sync ("missing [project] values for placeholders: {{SCHEME}}")
// for templates like build.md and ci.yml, and the only way through was to state
// the scheme twice, once in each table. That duplication is how the values
// drift apart.
//
// With two or more products it stays blank on purpose: which app a project-wide
// template means would have to be guessed, and the sync preflight refuses with
// that explanation instead.
func projectOrLoneProduct(project string, products []config.Product, field func(config.Product) string) string {
	if project != "" || len(products) != 1 {
		return project
	}
	return field(products[0])
}

// MissingProjectHint is the remedy sync prints when a required [project] token
// has no value. With several products it says why no product can fill it, so
// the reader does not go looking for a fallback that deliberately does not
// exist.
func MissingProjectHint(cfg *config.Config) string {
	if n := len(cfg.Product); n > 1 {
		return fmt.Sprintf("add them to .lacquer.toml [project], then re-run. With %d [[product]] blocks, "+
			"[project].scheme, bundle_id and asc_app_id cannot be taken from a product: which one a "+
			"project-wide template means would have to be guessed", n)
	}
	return "add them to .lacquer.toml [project], then re-run"
}

func supabaseDeployOff(cfg *config.Config) string {
	if on := cfg.Supabase.DeployMigrations; on != nil && !*on {
		return " && false"
	}
	return ""
}

// Values builds the substitution map from the [project] values plus the derived
// component prefix for the content being substituted.
//
// products is the project's shippable apps. Pass cfg.Products(), which is never
// empty — it synthesises a single entry from [project] when none is declared, so
// there is no "has products" branch anywhere downstream.
func Values(cfg *config.Config, prefix string) map[string]string {
	p := cfg.Project
	products := cfg.Products()
	pm := detect.WebPackageManager(cfg.Root, prefix)
	return map[string]string{
		ProjectName:       p.ProjectName,
		Scheme:            projectOrLoneProduct(p.Scheme, products, func(x config.Product) string { return x.Scheme }),
		BundleID:          projectOrLoneProduct(p.BundleID, products, func(x config.Product) string { return x.BundleID }),
		AscAppID:          projectOrLoneProduct(p.AscAppID, products, func(x config.Product) string { return x.AscAppID }),
		Xcodeproj:         p.Xcodeproj,
		SwiftVersion:      p.SwiftVersion,
		GithubOrg:         p.GithubOrg,
		ComponentPrefix:   prefix,
		ComponentToRoot:   ToRoot(prefix),
		WebBuildEnv:       BuildEnvBlock(p.BuildEnv),
		WebPackageManager: pm,
		WebPMSetup:        WebPMSetupBlock(pm, prefix),
		WebLockfile:       WebLockfileName(pm),
		WebInstall:        WebInstallCmd(pm),
		WebRun:            WebRunPrefix(pm),
		WebAudit:          WebAuditCmd(pm),
		WebExec:           WebExecPrefix(pm),
		IOSProductCatalog: ProductCatalog(products),
		IOSProductChoices: ProductChoices(products),
		IOSProductSecrets: ProductSecrets(products, prefix),
		IOSReleaseTags:    ReleaseTags(products),

		IOSCIProductSuffix:          CIProductSuffix(products),
		IOSCIBuildStrategy:          CIBuildStrategy(products),
		IOSCITestStrategy:           CITestStrategy(products),
		IOSCILintResult:             CILintResult(cfg),
		IOSCIFormatCheck:            CIFormatCheck(cfg, prefix),
		IOSCITestJobTimeout:         fmt.Sprint(cfg.CI.IOSTestJobTimeoutMinutes()),
		IOSCITestJobTimeoutWithSlot: fmt.Sprint(cfg.CI.IOSTestJobTimeoutMinutes() + HeavySlotWaitMinutes),
		IOSHeavySlotScript:          heavySlotScript("          "),
		IOSCIRunnerLabel:            cfg.CI.IOSRunnerLabel(),
		IOSCleanupRunsOn:            cleanupRunsOn(cfg),
		IOSDeveloperDirScript:       developerDirScript("          "),
		IOSCITestStepTimeout:        fmt.Sprint(cfg.CI.IOSTestStepTimeoutMinutes()),
		IOSPackageResolvedBootstrap: PackageResolvedBootstrap(cfg),
		LacquerReleaseDownload:      releaseDownloadScript(),
		SupabaseDeployOff:           supabaseDeployOff(cfg),
		IOSCIScheme:                 CIScheme(products),
		IOSCIOnlyTesting:            CIOnlyTesting(products),
		IOSCIExtraTestSetup:         CIExtraTestSetup(products),
		IOSCIVerifySelectors:        CIVerifySelectors(products),
		IOSWatchSimulatorSetup:      WatchSimulatorSetup(p.WatchTarget || len(watchLegs(products)) > 0),

		IOSCIWatchTestJob: CIWatchTestJob(cfg, prefix),
		IOSCIWatchNeed:    CIWatchNeed(products),
		IOSCIWatchEcho:    CIWatchEcho(products),
		IOSCIWatchResult:  CIWatchResult(products),

		IOSCIAppTarget:          CIAppTarget(products),
		IOSCICoverageJQ:         CICoverageJQ(products),
		IOSCICoverageProduct:    CICoverageProduct(products),
		IOSCISimRuntime:         config.DefaultRuntimePin.Runtime("iOS"),
		IOSCISimRuntimeOverride: CISimRuntimeOverride(cfg),
		IOSCIRelaxKeys:          CIRelaxKeys(cfg),
		IOSCIArtifactSuffix:     CIArtifactSuffix(products),
		IOSCISimSuffix:          CISimSuffix(products),
		IOSXcodeExpected:        cfg.Project.XcodeVersion,
		IOSSwiftFormatVersion:   swiftformatpin.Resolve(cfg.Project.SwiftFormatVersion),
		IOSSwiftFormatSHA256:    swiftFormatSum(cfg.Project.SwiftFormatVersion),
		IOSArchiveRoot:          archiveRoot(cfg.Project.ArchiveRoot),
		IOSCISimMatch:           CISimMatch(products),

		IOSCIBundleSecretsBuild:   CIBundleSecretsBuild(products, prefix),
		IOSCIBundleSecretsTest:    CIBundleSecretsTest(products, prefix),
		IOSReleaseBundleSecrets:   ReleaseBundleSecrets(products, prefix),
		IOSReleaseArchivedSecrets: ReleaseArchivedSecrets(products, prefix),

		IOSCIOwnSourceWarningsBuild: CIOwnSourceWarningsBuild(cfg),
		IOSCIOwnSourceWarningsTest:  CIOwnSourceWarningsTest(cfg),

		IOSCIPushPaths:      CIPushPaths(cfg, prefix),
		IOSCILintComponents: CILintComponents(cfg, prefix),
		IOSCIPackageDirs:    CIPackageDirs(cfg, false),
		IOSCIPackageSkips:   CIPackageDirs(cfg, true),
		IOSSwiftComponents:  SwiftComponentList(cfg, prefix),
		IOSSwiftGateFrom:    swiftcomponents.GateDate(),

		DependabotUpdates: dependabotUpdates(cfg),
	}
}

// multi reports whether the iOS CI workflow needs a matrix at all.
//
// One product — declared or synthesised from [project] — renders the flat,
// pre-matrix workflow. That is not an optimisation; it is the requirement. The
// twelve projects that declare nothing must receive a byte-identical file.
func multi(products []config.Product) bool { return len(products) > 1 }

// CIProductSuffix distinguishes the matrix legs in the checks list.
func CIProductSuffix(products []config.Product) string {
	if !multi(products) {
		return ""
	}
	return " ${{ matrix.product.name }}"
}

// CIBuildStrategy renders the Build (Release) job's matrix, or nothing.
func CIBuildStrategy(products []config.Product) string {
	if !multi(products) {
		return ""
	}
	var b strings.Builder
	// The job's env: key lives in the template, which carries the Homebrew
	// switches every project needs; the entries below continue that block. That
	// is why they come BEFORE the strategy and why this renders no env: key of
	// its own (a second one is a duplicate mapping key).
	//
	// Hoisted once, exactly as the release workflow does it: shell steps read
	// $PRODUCT_*, and `with:` / `name:` blocks read ${{ matrix.product.* }}
	// directly because job env is not in scope there.
	b.WriteString("\n      PRODUCT_SCHEME: ${{ matrix.product.scheme }}")
	b.WriteString("\n    # One leg per shippable app. This block is GENERATED from the manifest's")
	b.WriteString("\n    # [[product]] entries and is absent entirely for a project that declares")
	b.WriteString("\n    # none — which is what lets one workflow serve both without a second code")
	b.WriteString("\n    # path, and why forking it to build a free variant is no longer necessary.")
	b.WriteString(ciMatrixHeader())
	for _, p := range products {
		fmt.Fprintf(&b, "\n          - name: %q", p.Name)
		fmt.Fprintf(&b, "\n            scheme: %q", p.Scheme)
	}
	return b.String()
}

// CITestStrategy renders the Test job's matrix, or nothing.
//
// It carries more per-leg values than the build matrix because a paid and a free
// variant do not merely build from different schemes — they compile different
// test bundles and produce differently-named .app targets. Running the paid
// product's test target against the free scheme is not a failure; it is a green
// run over a suite that never touched the code that shipped, which is the exact
// silent pass this change exists to prevent.
func CITestStrategy(products []config.Product) string {
	if !multi(products) {
		return ""
	}
	hasExtras := anyExtra(products)
	var b strings.Builder
	// Continues the template's env: block; see CIBuildStrategy.
	b.WriteString("\n      PRODUCT_SCHEME: ${{ matrix.product.scheme }}")
	b.WriteString("\n      PRODUCT_SLUG: ${{ matrix.product.artifact }}")
	b.WriteString("\n      TEST_TARGET: ${{ matrix.product.test_target }}")
	b.WriteString("\n      UI_TEST_TARGET: ${{ matrix.product.ui_test_target }}")
	if hasExtras {
		b.WriteString("\n      EXTRA_TEST_TARGETS: ${{ matrix.product.extra_test_targets }}")
	}
	b.WriteString("\n      APP_TARGET: ${{ matrix.product.app_target }}")
	b.WriteString("\n    # One leg per shippable app, GENERATED from [[product]]. A paid and a free")
	b.WriteString("\n    # variant compile DIFFERENT test bundles, so testing one target is not a")
	b.WriteString("\n    # partial result — it is a green run over a suite that never covered the")
	b.WriteString("\n    # code the other app ships.")
	b.WriteString("\n    #")
	b.WriteString("\n    # PRODUCT_SLUG below also scopes this leg's simulator name and its uploaded")
	b.WriteString("\n    # results. Two legs sharing either one would have the second delete the")
	b.WriteString("\n    # simulator the first is mid-test on, or fail its artifact upload.")
	b.WriteString(ciMatrixHeader())
	for _, p := range products {
		fmt.Fprintf(&b, "\n          - name: %q", p.Name)
		fmt.Fprintf(&b, "\n            scheme: %q", p.Scheme)
		fmt.Fprintf(&b, "\n            test_target: %q", p.TestTargetName())
		// Always emitted, blank included: a key missing from one leg and present
		// on another makes `matrix.product.ui_test_target` undefined there, and
		// the job env would render an empty value anyway. Stating it keeps the
		// legs the same shape and the intent readable.
		fmt.Fprintf(&b, "\n            ui_test_target: %q", p.UITestTarget)
		// Only when some product declares extras, so a project that predates the
		// field keeps the exact legs it already renders. Emitted for EVERY leg
		// once any leg needs it, blank included, for the reason above: a key
		// present on one leg and absent on another makes the expression undefined
		// where it is missing.
		//
		// Newline-separated inside a double-quoted YAML scalar (Go's %q writes the
		// separator as \n, which YAML unescapes). Target names may contain spaces
		// and may not contain newlines, so this is the one separator that cannot
		// appear inside a value and split a target in half.
		if hasExtras {
			fmt.Fprintf(&b, "\n            extra_test_targets: %q", strings.Join(p.ExtraTestTargets, "\n"))
		}
		fmt.Fprintf(&b, "\n            app_target: %q", p.AppTargetName())
		fmt.Fprintf(&b, "\n            artifact: %q", p.Slug())
	}
	return b.String()
}

// anyExtra reports whether any product declares extra `-only-testing:`
// selectors.
//
// Every renderer below branches on it rather than on "does this product have
// extras", because the matrix legs and the job env must have the same SHAPE as
// each other — and because a project that declares none has to receive the
// workflow it already has, byte for byte.
func anyExtra(products []config.Product) bool {
	for _, p := range products {
		if len(p.ExtraTestTargets) > 0 {
			return true
		}
	}
	return false
}

// ciMatrixHeader is the part every matrixed CI job shares.
//
// fail-fast stays false for the reason it is false in the release workflow: one
// product failing must not cancel the other's run. A cancelled sibling reports
// as `cancelled`, which the CI OK aggregator treats as a failure — so a single
// real failure in the paid app would present as both apps being broken, and the
// free app's genuine result would never have been computed.
func ciMatrixHeader() string {
	return "\n    strategy:" +
		"\n      # One product failing must not cancel the other's run: they are" +
		"\n      # separate apps with separate outcomes, and a cancelled sibling" +
		"\n      # reports no result at all." +
		"\n      fail-fast: false" +
		"\n      matrix:" +
		"\n        product:"
}

// CIScheme is the value of `xcodebuild -scheme`, already inside quotes in the
// template.
func CIScheme(products []config.Product) string {
	if multi(products) {
		return "$PRODUCT_SCHEME"
	}
	return products[0].Scheme
}

// CIOnlyTesting renders the `-only-testing:` arguments.
//
// The matrix form uses `${UI_TEST_TARGET:+…}` rather than a GitHub expression so
// a blank UI target contributes no argument at all. An empty `-only-testing:`
// selector is not ignored by xcodebuild — it matches nothing, and a test run
// that selects nothing exits 0.
//
// The single-product form inlines the extras as literals; the matrix form
// appends the array CIExtraTestSetup built, and only when there is one, so a
// project declaring no extras renders the argument list it already renders.
func CIOnlyTesting(products []config.Product) string {
	if multi(products) {
		out := `"-only-testing:$TEST_TARGET" ${UI_TEST_TARGET:+"-only-testing:$UI_TEST_TARGET"}`
		if anyExtra(products) {
			// Quoted array expansion, so a target name with a space stays one
			// argument. Empty on a leg that declares no extras, which adds no
			// argument rather than an empty one.
			out += ` "${EXTRA_ONLY_TESTING[@]}"`
		}
		return out
	}
	p := products[0]
	name := p.TestTargetName()
	if name == "" {
		return "" // fail closed: the token is required, so sync reports it missing
	}
	out := fmt.Sprintf("%q", "-only-testing:"+name)
	if p.UITestTarget != "" {
		out += " " + fmt.Sprintf("%q", "-only-testing:"+p.UITestTarget)
	}
	for _, t := range p.ExtraTestTargets {
		out += " " + fmt.Sprintf("%q", "-only-testing:"+t)
	}
	return out
}

// CIExtraTestSetup builds the matrix leg's extra selectors into a bash array.
//
// Only the matrix form needs it: with one product the selectors are literals in
// the command line already. Empty otherwise, including for a matrix where no
// product declares extras.
// WatchSimulatorSetup renders the "Install watchOS Simulator Runtime" step,
// or "" when the project has no watch companion app.
//
// `xcodebuild -downloadPlatform watchOS` is idempotent (a no-op if already
// installed) and cheap to attempt, but not free — this is why it is
// conditional rather than run unconditionally for every project: a project
// with no watch target must render the workflow it already had.
func WatchSimulatorSetup(watchTarget bool) string {
	if !watchTarget {
		return ""
	}
	// One leading newline, not two: this token is appended to the END of the
	// preceding step's last line (the checkout step), and the template's own
	// existing blank line before the NEXT step stays in the template text
	// unchanged either way. Two leading newlines would insert an extra blank
	// line only when this renders non-empty, which is not the point — the
	// point is that a project with no watch target renders byte-identically
	// to before this token existed.
	return "\n      - name: Install watchOS Simulator Runtime" +
		"\n        run: |" +
		"\n          xcodebuild -downloadPlatform watchOS 2>&1 | tail -5 || true" +
		"\n          echo \"watchOS runtime step complete\""
}

func CIExtraTestSetup(products []config.Product) string {
	if !multi(products) || !anyExtra(products) {
		return ""
	}
	return "\n" +
		"\n          # This leg's extra `-only-testing:` selectors, newline-separated in" +
		"\n          # EXTRA_TEST_TARGETS. Built as an ARRAY because an Xcode target name may" +
		"\n          # contain spaces, and a joined string would word-split into selectors that" +
		"\n          # each match nothing — which xcodebuild reports as success." +
		"\n          EXTRA_ONLY_TESTING=()" +
		"\n          while IFS= read -r extra_target; do" +
		"\n            [ -n \"$extra_target\" ] || continue" +
		"\n            EXTRA_ONLY_TESTING+=(\"-only-testing:$extra_target\")" +
		"\n          done <<< \"$EXTRA_TEST_TARGETS\""
}

// CIVerifySelectors renders the step that proves the selectors this job passed
// actually selected something.
//
// This is the defence the extra selectors are not safe without. xcodebuild does
// not fail on an `-only-testing:` selector that matches no tests: it runs the
// rest, exits 0, and the check goes green over a suite that did not execute. A
// stale target name, a renamed package, a typo — each produces a passing run
// that covers less than the day before, and nothing in the output says so.
//
// So the step reads the result bundle back and requires every selector to appear
// among the bundles that ran. It fails CLOSED: an unreadable bundle, a missing
// tool or a changed schema all leave the executed-bundle list empty, every
// selector unmatched, and the job red. "I could not tell" is not a pass.
//
// Empty for a project with no extras, which is what keeps every existing
// repository's workflow byte-identical.
func CIVerifySelectors(products []config.Product) string {
	if !anyExtra(products) {
		return ""
	}
	// The heredoc body: literal names with one product, the hoisted env values
	// with a matrix. It is an UNQUOTED heredoc either way — target names are
	// charset-validated to letters, digits, space, dot, underscore and dash, so
	// a literal name cannot contain anything the shell would expand.
	var body string
	if multi(products) {
		body = "\n          $TEST_TARGET" +
			"\n          $UI_TEST_TARGET" +
			"\n          $EXTRA_TEST_TARGETS"
	} else {
		for _, sel := range products[0].TestSelectors() {
			body += "\n          " + sel
		}
	}
	return "\n" +
		"\n      - name: Verify Test Selectors Matched" +
		"\n        # `xcodebuild` exits 0 when an `-only-testing:` selector matches NOTHING." +
		"\n        # Every selector is therefore a way to turn a maintained suite into a" +
		"\n        # no-op and still report a pass — a renamed package, a stale target, a" +
		"\n        # typo. This step reads the results back and fails the job for any" +
		"\n        # selector that produced no test bundle, so \"it ran\" is checked rather" +
		"\n        # than assumed." +
		"\n        #" +
		"\n        # GENERATED from [[product]].extra_test_targets. A project declaring none" +
		"\n        # does not render this step at all." +
		"\n        if: always() && hashFiles('TestResults.xcresult') != ''" +
		"\n        run: |" +
		"\n          set -o pipefail" +
		"\n          # The bundles that actually executed, one name per line. `.xctest` is" +
		"\n          # stripped because a selector names the TARGET, not the built bundle." +
		"\n          #" +
		"\n          # No `|| true` anywhere: if this cannot be read the list is empty, every" +
		"\n          # selector below is unmatched, and the job fails. That is deliberate —" +
		"\n          # a verification that cannot verify must not report success." +
		"\n          RAN=$(xcrun xcresulttool get test-results tests --path TestResults.xcresult \\" +
		"\n            | jq -r '.. | objects | select(.nodeType? == \"Unit test bundle\" or .nodeType? == \"UI test bundle\") | .name' \\" +
		"\n            | sed 's/\\.xctest$//')" +
		"\n          MISSED=\"\"" +
		"\n          while IFS= read -r selector; do" +
		"\n            [ -n \"$selector\" ] || continue" +
		"\n            printf '%s\\n' \"$RAN\" | grep -Fxq \"$selector\" || MISSED=\"${MISSED}${MISSED:+, }$selector\"" +
		"\n          done <<SELECTORS" +
		body +
		"\n          SELECTORS" +
		"\n          if [ -n \"$MISSED\" ]; then" +
		"\n            echo \"::error::These -only-testing: selectors matched no tests: $MISSED. xcodebuild exits 0 for a selector that matches nothing, so those suites did not run and this job would otherwise be green.\"" +
		"\n            echo \"Test bundles that did run:\"" +
		"\n            printf '%s\\n' \"$RAN\"" +
		"\n            exit 1" +
		"\n          fi" +
		"\n          echo \"Every -only-testing: selector matched a test bundle that ran.\""
}

// CIAppTarget is the built product coverage is reported for.
func CIAppTarget(products []config.Product) string {
	if multi(products) {
		return "$APP_TARGET"
	}
	return products[0].AppTargetName()
}

// CICoverageJQ is the full `jq` argument list for the coverage query.
//
// The single-product form inlines the target into the program, which is what
// shipped and is safe: the value is charset-validated and the program is single-
// quoted. The matrix form cannot do that — a shell variable does not expand
// inside single quotes — so it passes the name in with `--arg` instead, which is
// also the form that would survive a target name containing a quote if the
// charset ever widened.
func CICoverageJQ(products []config.Product) string {
	if multi(products) {
		return `--arg app "$APP_TARGET" '.targets[] | select(.name == $app) | .lineCoverage * 100'`
	}
	app := products[0].AppTargetName()
	if app == "" {
		return "" // fail closed, as above
	}
	return fmt.Sprintf(`'.targets[] | select(.name == %q) | .lineCoverage * 100'`, app)
}

// CICoverageProduct names the product the coverage gate measures.
func CICoverageProduct(products []config.Product) string {
	if multi(products) {
		return "${PRODUCT_SLUG}"
	}
	return "-"
}

// CIArtifactSuffix scopes the uploaded test results per product.
func CIArtifactSuffix(products []config.Product) string {
	if !multi(products) {
		return ""
	}
	// `with:` cannot read job env, so this reads the matrix directly.
	return "-${{ matrix.product.artifact }}"
}

// CISimSuffix scopes the CI simulator's NAME per product, and CISimMatch scopes
// what the stale-simulator cleanup matches. See the token declarations for why
// the second one is not redundant.
func CISimSuffix(products []config.Product) string {
	if !multi(products) {
		return ""
	}
	return "-${PRODUCT_SLUG}"
}

// CISimMatch anchors the cleanup's grep to the end of the simulator name.
func CISimMatch(products []config.Product) string {
	if !multi(products) {
		return ""
	}
	// `simctl list devices` prints "    <name> (<udid>) (<state>)", so " (" is
	// always what follows a name and never appears inside a slug.
	return " ("
}

// ProductCatalog renders every product as one line of JSON.
//
// Hand-built rather than encoding/json because the output must be a single line
// with no surprises inside a YAML scalar, and every value is already charset-
// validated at config.Load — no quote, backslash or newline can reach here.
func ProductCatalog(products []config.Product) string {
	var b strings.Builder
	b.WriteString("[")
	for i, p := range products {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"name":%q,"scheme":%q,"bundle_id":%q,"asc_app_id":%q,"tag_prefix":%q,"extra_bundle_ids":%s}`,
			p.Name, p.Scheme, p.BundleID, p.AscAppID, p.TagPrefix, jsonStringArray(p.ExtraBundleIDs))
	}
	b.WriteString("]")
	return b.String()
}

// jsonStringArray renders a string slice as a single-line JSON array, "[]" for
// nil/empty. Hand-built for the same reason ProductCatalog is: every value
// reaching here is already charset-validated at config.Load.
func jsonStringArray(vals []string) string {
	if len(vals) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.WriteString("[")
	for i, v := range vals {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, "%q", v)
	}
	b.WriteString("]")
	return b.String()
}

// BuildEnvBlock renders [project].build_env as a job-level YAML env block, or
// "" when there is nothing to declare.
//
// Names only — the values are read from `secrets` at run time, so nothing
// sensitive is ever written into a synced file. Names are charset-validated at
// config.Load (POSIX env-name only), which is what keeps this interpolation from
// being able to inject YAML structure.
//
// Indentation is baked in rather than inherited, because the token stands alone
// at column 0: four spaces for the `env:` key (job level) and six for entries.
func BuildEnvBlock(names []string) string {
	if len(names) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("    env:")
	for _, n := range names {
		fmt.Fprintf(&b, "\n      %s: ${{ secrets.%s }}", n, n)
	}
	return b.String()
}

// WebPMSetupBlock renders the `pnpm/action-setup` step for a pnpm component,
// or "" for an npm one. See the WebPMSetup token doc for why this step exists
// and why it must precede actions/setup-node.
//
// prefix is spliced in directly (not left as a second {{COMPONENT_PREFIX}}
// token for a later pass) because Substitute walks the registry once, in
// order: a token whose OWN rendered value still contained another token's
// literal text would only be caught if that second token were registered
// later in the same slice, which is exactly the kind of ordering dependency
// nobody should have to maintain by hand.
func WebPMSetupBlock(pm, prefix string) string {
	if pm != detect.PackageManagerPnpm {
		return ""
	}
	return "      - uses: pnpm/action-setup@v6\n" +
		"        with:\n" +
		"          # The action reads `packageManager` from the REPO ROOT package.json by\n" +
		"          # default. A component in a subdirectory keeps its package.json there, so\n" +
		"          # without this the action reads the wrong file — or no file — and the\n" +
		"          # version pin silently stops applying.\n" +
		"          package_json_file: \"" + prefix + "package.json\"\n"
}

// WebLockfileName is the lockfile the chosen package manager commits.
func WebLockfileName(pm string) string {
	if pm == detect.PackageManagerPnpm {
		return "pnpm-lock.yaml"
	}
	return "package-lock.json"
}

// WebInstallCmd is the frozen, non-mutating install invocation for pm.
func WebInstallCmd(pm string) string {
	if pm == detect.PackageManagerPnpm {
		return "pnpm install --frozen-lockfile"
	}
	return "npm ci"
}

// WebRunPrefix is the two-word script-runner prefix for pm, meant to sit in
// front of a bare script name.
func WebRunPrefix(pm string) string {
	if pm == detect.PackageManagerPnpm {
		return "pnpm run"
	}
	return "npm run"
}

// WebAuditCmd is the dependency-audit invocation for pm.
func WebAuditCmd(pm string) string {
	if pm == detect.PackageManagerPnpm {
		return "pnpm audit --audit-level=critical"
	}
	return "npm audit --audit-level=critical"
}

// WebExecPrefix names the "run this dev-tool binary, falling through to a
// global install if there is no local one" verb for pm. Used only for
// lefthook — see the WebExec token doc for why every other tool in this
// profile deliberately avoids this fallback.
func WebExecPrefix(pm string) string {
	if pm == detect.PackageManagerPnpm {
		return "pnpm exec"
	}
	return "npx"
}

// Substitute replaces each registered token present in content with its value
// from vals. A required token that is empty is returned in missing and left
// untouched in the output (deduplicated, in registry order).
//
// Values are validated upstream (config.Load forbids "{"/"}"/newlines/quotes/
// shell metacharacters in [project] values and component paths), so a substituted
// value cannot re-trigger a token or inject structure. That validation is the
// security boundary — keep it.
// survivingRe matches a token this system could have written: the exact
// SCREAMING_SNAKE spelling every registry entry uses. It deliberately does NOT
// match `${{ ... }}` (GitHub Actions expressions), `${VAR}` (shell), or JSON/jq
// object braces, all of which appear throughout shipped workflows and are none
// of this system's business. Requiring `{{` NOT preceded by `$`, plus an
// uppercase-only body, separates the two without a parser.
var survivingRe = regexp.MustCompile(`(^|[^$])(\{\{[A-Z][A-Z0-9_]*\}\})`)

// Surviving returns every lacquer-shaped token still present in rendered
// content.
//
// This exists because Substitute iterates the REGISTRY, not the content: a token
// that no registry entry names is never examined, never substituted, and never
// reported as missing. It survives into the written file and reaches the tool as
// a literal argument.
//
// That is strictly worse than the empty case requireValue already guards. An
// empty `-only-testing:` degrades to running MORE tests than CI; a literal
// `{{IOS_PRECOMMIT_ONLY_TESTING}}` matches nothing and xcodebuild still exits 0
// — a hook that runs zero tests looks exactly like one that ran everything and
// passed. Every token defect in this system has that shape: a render that
// quietly produces a check which cannot fail.
//
// A registry-membership check cannot close that class, because the failure is
// precisely non-membership. Scanning the OUTPUT closes it for every token, every
// asset, and every future render path that forgets to call Substitute at all.
func Surviving(content string) []string {
	ms := survivingRe.FindAllStringSubmatch(content, -1)
	if len(ms) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		if seen[m[2]] {
			continue
		}
		seen[m[2]] = true
		out = append(out, m[2])
	}
	sort.Strings(out)
	return out
}

func Substitute(content string, vals map[string]string) (string, []string) {
	var missing []string
	for _, e := range registry {
		if !strings.Contains(content, e.token) {
			continue
		}
		v := vals[e.token]
		if v == "" && e.requireValue {
			missing = append(missing, e.token)
			continue
		}
		content = strings.ReplaceAll(content, e.token, v)
	}
	return content, missing
}

// ProductChoices renders the dispatch dropdown's options list, indented to sit
// under `options:` in the workflow's inputs block.
func ProductChoices(products []config.Product) string {
	var b strings.Builder
	b.WriteString("          - all")
	for _, p := range products {
		fmt.Fprintf(&b, "\n          - %q", p.Name)
	}
	return b.String()
}

// exampleFlag is the writer's --example argument for a product that declares
// secrets_example, with a trailing space, or "" for one that does not. Empty
// rather than an explicit default, so every project that never declares one
// renders the step it always has, byte for byte.
func exampleFlag(p config.Product, prefix string) string {
	if p.SecretsExample == "" {
		return ""
	}
	return fmt.Sprintf("--example=%q ", prefix+p.SecretsExample)
}

// ProductSecrets renders the release-time configuration steps: for each product
// declaring secrets, a step gated on that product's matrix leg which hands the
// real values to scripts/write-release-config.sh.
//
// Release deliberately does not fall back to the placeholder seeding ci.yml
// does. CI seeds placeholders because tests must run without production keys; a
// release doing the same would sign and ship an IPA wired to `appl_xxxxxxxx`,
// and nothing would look wrong until the revenue did not arrive.
//
// The step is a CALL, not an inlined program, and the reason is the incident
// this whole path exists for. Charlie's release carried a hand-written secret step,
// onboarding replaced the workflow with one that had none, and the archive
// shipped with every app-runtime key unset — App Review rejected 1.1.0 under
// Guideline 2.1(a) and CI was green throughout. A script can be RUN against
// known-bad input; a program pasted into a YAML string can only be read. The
// doctor probes in profiles/ios/doctor.toml run this one with a required secret
// missing and require it to fail, which is the only form of evidence this
// repository accepts that the guard still guards.
//
// What is still inlined is the part that is documentation: the `env:` block
// names every GitHub secret by name. GitHub does support dynamic context
// indexing, but it makes the names invisible — you could no longer grep a repo
// to learn which secrets its release needs, and a secret nobody knows to set is
// one that fails at release time.
//
// prefix is the component prefix. The secrets_file is declared relative to the
// COMPONENT root while the workflow runs from the REPOSITORY root, so a nested
// component (ios/) needs it prepended. The script itself is a root asset and is
// always at scripts/, whatever the component layout.
func ProductSecrets(products []config.Product, prefix string) string {
	// Every distinct destination any product declares. A sibling product that
	// declares no secrets of its own still reads the same base configuration
	// file, and `xcodebuild archive` fails before compiling when that file does
	// not exist — so it gets a seed-only step rather than nothing.
	var dests []string
	// The template flag each destination is written with, taken from the
	// product that declares it. config.Load refuses two products naming one
	// destination with different templates, so the first is the only one.
	flags := map[string]string{}
	for _, p := range products {
		if len(p.Secrets) == 0 {
			continue
		}
		d := prefix + p.SecretsPath()
		if _, ok := flags[d]; !ok {
			flags[d] = exampleFlag(p, prefix)
			dests = append(dests, d)
		}
	}
	// The overwhelmingly common case: no product declares release secrets, so
	// nothing renders. Twelve projects are in it, and a stray blank step would
	// be a syntax error in every one of them.
	if len(dests) == 0 {
		return ""
	}
	sort.Strings(dests)

	var b strings.Builder
	for _, p := range products {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		// Single quotes: a GitHub expression takes single-quoted string literals
		// only, and `== "Free"` is a syntax error there, not a failed match. A
		// literal quote inside is escaped by doubling it.
		gate := strings.ReplaceAll(p.Name, "'", "''")

		if len(p.Secrets) == 0 {
			fmt.Fprintf(&b, "      - name: Seed release configuration (%s)\n", p.Name)
			b.WriteString("        # Declares no secrets of its own, but shares a base configuration\n")
			b.WriteString("        # file with a sibling that does. A clean checkout has no such file\n")
			b.WriteString("        # (it is gitignored), and xcodebuild fails before compiling without\n")
			b.WriteString("        # it — so seed the committed example and archive against that.\n")
			fmt.Fprintf(&b, "        if: matrix.product.name == '%s'\n", gate)
			b.WriteString("        run: |\n")
			for _, d := range dests {
				fmt.Fprintf(&b, "          scripts/write-release-config.sh %s%q\n", flags[d], d)
			}
			continue
		}

		// Sorted: a map's iteration order is random, and an unstable render
		// would rewrite the workflow on every sync and show as permanent drift.
		keys := make([]string, 0, len(p.Secrets))
		for k := range p.Secrets {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		fmt.Fprintf(&b, "      - name: Write release configuration (%s)\n", p.Name)
		// Gated on the matrix leg. A product's keys must never be written into
		// another product's build: shipping the free app's ad unit IDs inside
		// the paid app is not a build failure, it is a bad release.
		fmt.Fprintf(&b, "        if: matrix.product.name == '%s'\n", gate)
		b.WriteString("        env:\n")
		for _, k := range keys {
			fmt.Fprintf(&b, "          %s: ${{ secrets.%s }}\n", k, p.Secrets[k])
		}
		b.WriteString("        run: |\n")
		// The values reach the script through the environment, never as
		// arguments: a command line is readable by every process on the runner,
		// and this one runs on shared, long-lived hardware.
		fmt.Fprintf(&b, "          scripts/write-release-config.sh %s%q \\\n", exampleFlag(p, prefix), prefix+p.SecretsPath())
		for i, k := range keys {
			arg := k
			if pattern, ok := p.SecretFormats[k]; ok {
				// Non-empty is not the same as correct. Pasting the paid app's
				// key into the free app, or shipping Google's public test AdMob
				// ID, both produce a perfectly non-empty value that builds,
				// signs, uploads and passes review.
				arg = k + "=" + pattern
			}
			cont := " \\"
			if i == len(keys)-1 {
				cont = ""
			}
			fmt.Fprintf(&b, "            %q%s\n", arg, cont)
		}
	}
	return b.String()
}

// ReleaseTags renders the push-tag filter: one pattern per product prefix, or
// the historical 'v*' when nothing declares one.
func ReleaseTags(products []config.Product) string {
	var pats []string
	for _, p := range products {
		if p.TagPrefix != "" {
			pats = append(pats, p.TagPrefix+"*")
		}
	}
	if len(pats) == 0 {
		// The single-product case, and every project that predates products.
		return "      - 'v*'"
	}
	sort.Strings(pats)
	var b strings.Builder
	for i, pat := range pats {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "      - '%s'", pat)
	}
	return b.String()
}

// dependabotUpdates renders one Dependabot entry per ecosystem present in the
// project: github-actions for the repo itself, plus npm for each web component
// and swift for each ios one that has a Swift manifest Dependabot can read.
//
// Swift used to be impossible here. Dependabot's swift ecosystem required a
// top-level Package.swift, and every iOS project in this fleet declares its SPM
// dependencies inside the Xcode project instead. As of 2026-03-31 it discovers
// Package.resolved inside .xcodeproj/.xcworkspace bundles and reads version
// rules from project.pbxproj, which is exactly the layout these projects use:
//
//	Mike.xcodeproj/project.xcworkspace/xcshareddata/swiftpm/Package.resolved
//
// Swift is also the ONLY ecosystem here whose directory cannot be derived from
// the manifest. This function used to emit a swift entry for every ios component
// at that component's own directory, reasoning that a project with no SPM
// dependencies has nothing for Dependabot to find and the entry is therefore
// harmless. That was wrong twice over, and both halves were failing daily in
// production:
//
//   - Dependabot does not no-op, it ABORTS THE JOB — "Error during file fetching;
//     aborting: Repo must contain a Package.swift configuration file or an
//     .xcodeproj/.xcworkspace directory with a Package.resolved file" — taking the
//     repo's github-actions updates down with it. Romeo and charlie, twice each.
//   - The manifest is not always at the component root. foxtrot has one, at
//     FoxtrotKit/Package.resolved, while its entry pointed at "/".
//
// So the directory is resolved against the repository (see
// detect.IndexSwiftManifests) instead of assumed, and a component with nothing
// readable gets NO swift entry. A missing entry silently stops watching
// dependencies and a wrong one fails a job every day; both are bad, and the
// second one is the one that also takes the other ecosystems with it.
func dependabotUpdates(cfg *config.Config) string {
	// ignore is "" for every component that declares none, and the format string
	// below is otherwise byte-for-byte what it was before ignores existed. That
	// is a requirement, not tidiness: every project in the fleet declares no
	// ignores, so a stray newline here is a diff in every repository at once.
	entry := func(ecosystem, dir, ignore, exclude string) string {
		return fmt.Sprintf(`  - package-ecosystem: %s
    directory: %q
    schedule:
      interval: daily
    open-pull-requests-limit: 20
%s%s    groups:
      # Minor and patch updates arrive as ONE pull request per ecosystem.
      #
      # Nothing is hidden: grouping changes how many PRs carry the updates, not
      # which updates are offered. That is why it is the lever for VOLUME, and
      # why the ignore block above — when a component declares one — is not: an
      # ignore names updates that cannot be merged at all, and carries a reason
      # and an expiry precisely so it can never do this job.
      #
      # It exists because the first daily run opened roughly forty pull requests
      # across the fleet, and this fleet builds iOS on ONE self-hosted Mac. Forty
      # PRs is forty full builds queued behind each other, which starved the CI
      # and releases that actually needed the runner.
      #
      # MAJORS stay separate, deliberately. They are the ones that break: this
      # fleet lost Dead Code Analysis in seven repositories to a
      # download-artifact v7.0.1 that never existed. A major buried in a batch
      # of twenty is a major nobody read.
%s      routine:
        patterns:
          - "*"
        update-types:
          - minor
          - patch
`, ecosystem, dir, exclude, ignore, lockstep(ecosystem))
	}

	var b strings.Builder
	// Every repo has workflows, and pinned action SHAs are the dependency most
	// likely to rot unnoticed: nothing fails when one goes stale.
	//
	// No ignore block, and there is no way to write one: dependabot_ignore lives
	// on a component, and this entry belongs to no component. That is a real
	// limit rather than an oversight — an action that breaks a repo breaks it in
	// the workflow, where the fix is a version bump somebody makes, not a
	// third-party peer-dependency conflict nobody in the repo can resolve.
	//
	// LACQUER-MANAGED workflows are listed in `exclude-paths` (#522 U10). This
	// entry used to bump them too, which was recorded here as not fixable:
	// `directory` must be "/", `directories` has no negation, and `ignore` names
	// dependencies rather than files. `exclude-paths` is the lever that was
	// missing. It takes file globs relative to `directory`, so the ownership
	// boundary — PER FILE — is now expressible: the plan's workflow destinations
	// (cfg.ManagedWorkflows) are excluded, and a workflow the project owns still
	// gets its updates.
	//
	// Why they are excluded: a managed workflow's action refs are the lacquer's
	// to bump. Dependabot turns a floating tag the template uses on purpose
	// (`@v3`) into a pinned patch (`@v3.0.1`), the drift check then fails, and
	// that pull request can never pass.
	//
	// The cost is real and is the lacquer's to carry: Dependabot cannot see
	// profiles/ — that path is not .github/workflows in any repository, including
	// this one — so the refs these workflows ship (actions/upload-artifact,
	// actions/cache, supabase/setup-cli, softprops/action-gh-release,
	// denoland/setup-deno, actions/dependency-review-action) are now bumped by
	// NOTHING except a lacquer release. A stale action pin never fails; it just
	// stops being current. That is why the entry itself stays rather than being
	// dropped for a fully-managed project: project-owned workflows still need it.
	//
	// A divergence that is only action versions, from a bump made before this
	// change or by hand, is still handled on the read side: `lacquer audit`
	// reports it as promotable, naming the action and both refs. See
	// internal/audit/promote.go.
	b.WriteString(entry("github-actions", "/", "", excludePaths(cfg.ManagedWorkflows)))

	// One entry per component, at that component's directory: Dependabot has no
	// glob for `directory`, so a manifest outside a listed path is simply never
	// looked at. echo keeps its project at Echo/Echo.xcodeproj, so "/" would find
	// nothing.
	//
	// Keyed on the component's STACK, falling back to its profiles. Those are
	// different questions — `stack` is what the component IS, `profiles` is what
	// the lacquer manages there — and rendering from profiles alone meant a
	// component with hand-written CI got NO dependency coverage. One project had
	// a Next.js app with 36 npm dependencies watched by nothing for exactly that
	// reason, and the gap was invisible because the config file it should have
	// appeared in looked complete.
	swift := swiftManifests(cfg.Root)
	for _, c := range cfg.Components {
		seen := map[string]bool{}
		// Rendered once per component and shared by every entry that component
		// produces. A component can yield more than one — a swift component with
		// two bundled manifests gets an entry per directory — and the ignore
		// belongs to the component's dependencies, not to one of its paths.
		ignore := dependabotIgnores(c.DependabotIgnore)
		emit := func(stack string) {
			eco, ok := config.StackEcosystem[stack]
			// A stack with no ecosystem is detectable but has no manifest
			// Dependabot supports — supabase's config.toml is configuration,
			// not a lockfile. Emitting an entry there would be a promise the
			// tool cannot keep.
			if !ok || seen[eco] {
				return
			}
			seen[eco] = true
			// swift is the one ecosystem whose directory is a fact about the
			// repository rather than about the manifest, so it is looked up. Zero
			// directories means zero entries.
			if eco == "swift" {
				for _, d := range swift.DependabotDirs(c.Path) {
					b.WriteString(entry(eco, dependabotDir(d), ignore, ""))
				}
				return
			}
			b.WriteString(entry(eco, dependabotDir(c.Path), ignore, ""))
		}
		if c.Stack != "" {
			emit(c.Stack)
		}
		for _, p := range c.Profiles {
			emit(p)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// excludePaths renders a Dependabot `exclude-paths` list, or "" for none.
// Paths are relative to the entry's `directory` ("/"), so a workflow's
// repo-relative path is used as is. Quoted, as `directory` is, so a name can
// never be read as YAML syntax.
func excludePaths(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("    exclude-paths:\n")
	for _, p := range paths {
		fmt.Fprintf(&b, "      - %q\n", p)
	}
	return b.String()
}

// lockstep renders group entries for dependency families that MUST move
// together, or "" for an ecosystem that has none.
//
// It sits above `routine` because Dependabot places a dependency in the first
// group whose patterns match it, so a family named here is grouped for every
// update type — majors included. That is the one deliberate exception to the
// "majors stay separate" rule above, and it exists because for these packages a
// major is not a decision that CAN be taken one package at a time.
//
// Measured on whiskey-api-proxy, 2026-09-11. Dependabot offered vitest 5.0.0
// and @vitest/coverage-v8 5.0.0 as two pull requests, and BOTH failed before a
// test ran:
//
//	npm error Conflicting peer dependency: vitest@4.1.11
//	npm error   peer vitest@"4.1.11" from @vitest/coverage-v8@4.1.11
//
// The peer is an EXACT version, not a range, so neither pull request can
// install on its own no matter what order they are merged in. Each one cost a
// full CI cycle and a failed preview deployment, and could only ever end in a
// close. Four repositories in the fleet declare both packages, so the same pair
// of dead pull requests is waiting in each of them on the next vitest major.
//
// The rule for adding a family here is the exact-peer-pin, not scope: two
// packages published from one repository at one version, where one names the
// other as a peer at `=x.y.z`. A family whose peer range is `^x` resolves fine
// split up and belongs in `routine` with everything else. Only vitest is listed
// because only vitest has been observed failing this way — a family added on
// suspicion would silently batch majors that were fine to read one at a time.
func lockstep(ecosystem string) string {
	if ecosystem != "npm" {
		return ""
	}
	return `      # vitest and its plugins are published together and peer-pin each other at
      # an EXACT version, so a major that moves one without the others cannot
      # install. Grouped for ALL update types, majors included: splitting them
      # does not produce two reviewable pull requests, it produces two dead ones.
      vitest:
        patterns:
          - "vitest"
          - "@vitest/*"
`
}

// dependabotIgnores renders a component's declared ignores as Dependabot's
// `ignore` list, or "" when it declares none.
//
// The key names are Dependabot's and are not negotiable: `dependency-name` and
// `versions`, both hyphenated, inside a list under `ignore`. Getting one wrong
// costs nothing visible — Dependabot does not reject an unknown key inside an
// ignore entry, so the file parses, looks configured, and withholds nothing,
// which is this repository's signature failure mode. TestDependabotIgnoreUses
// DependabotsSchema in internal/shipped asserts the rendered keys rather than
// trusting this comment.
//
// `update-types` is absent by construction, not by omission: config has no field
// for it. It is the key that turns an ignore into volume control, and volume is
// what `groups` below is for.
//
// The reason and the expiry are rendered as COMMENTS. They are not Dependabot
// syntax and it never sees them; they are for the person reading
// .github/dependabot.yml and asking why an update stopped arriving. Sending them
// to go read .lacquer.toml instead is how the reasons ended up in TOML comments
// nothing could report in the first place.
func dependabotIgnores(ignores []config.DependabotIgnore) string {
	if len(ignores) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("    # Updates this component cannot take, declared in .lacquer.toml.\n")
	b.WriteString("    #\n")
	b.WriteString("    # Each one is a known incompatibility with a name, a reason and a review\n")
	b.WriteString("    # date — not a volume control. `lacquer audit` fails once a date passes,\n")
	b.WriteString("    # so an ignore that outlives its reason comes back rather than persisting.\n")
	b.WriteString("    ignore:\n")
	for _, ig := range ignores {
		// Single-line: a reason with an embedded newline would break out of the
		// comment and into the YAML. TOML permits one via a multi-line string.
		fmt.Fprintf(&b, "      # %s\n", strings.Join(strings.Fields(ig.Reason), " "))
		fmt.Fprintf(&b, "      # Review by %s.\n", ig.Until)
		fmt.Fprintf(&b, "      - dependency-name: %q\n", ig.Dependency)
		b.WriteString("        versions:\n")
		for _, v := range ig.Versions {
			// Quoted, always. "7.x" survives unquoted but ">=2.0" does not — a
			// leading `>` opens a YAML folded scalar — and the difference between
			// those two is exactly the kind of thing that renders a file which
			// parses into something other than what was written.
			fmt.Fprintf(&b, "          - %q\n", v)
		}
	}
	return b.String()
}

// dependabotDir spells a component path as a Dependabot `directory` value: "."
// and "" are the repo root, "/".
func dependabotDir(compPath string) string {
	if compPath == "" || compPath == "." {
		return "/"
	}
	return "/" + strings.TrimSuffix(compPath, "/")
}

// swiftManifests resolves root's Swift manifests, memoised per root for the life
// of the process.
//
// Memoised because Values is called once per managed unit — `lacquer audit`
// re-renders every region and every asset, so a single run asks this question
// around a hundred times, and each answer costs a `git ls-files`. Caching it is
// safe for the reason the cache is keyed the way it is: the answer is a property
// of one repository's index, and nothing the lacquer does writes a Package.swift
// or a Package.resolved — sync writes CLAUDE.md, workflows and configs. A run
// that could invalidate this does not exist.
//
// An unknown root (a Config built in memory rather than loaded) and a root that
// is not a git repository both yield the empty index, which renders no swift
// entry. Nothing is silently mis-pointed; something is silently absent, which is
// the direction to fail in, and sync refuses to write assets outside a git
// repository anyway.
func swiftManifests(root string) detect.SwiftManifestIndex {
	ix, _ := swiftManifestsErr(root)
	return ix
}

// swiftManifestsErr is swiftManifests plus the error that produced an empty
// index. Only Preflight reads it: Values has no error path, so every other git
// failure still renders as "no entry".
func swiftManifestsErr(root string) (detect.SwiftManifestIndex, error) {
	if root == "" {
		return detect.SwiftManifestIndex{}, nil
	}
	swiftMu.Lock()
	defer swiftMu.Unlock()
	if e, ok := swiftCache[root]; ok {
		return e.ix, e.err
	}
	// A git failure is indistinguishable here from "no manifests", and Values has
	// no error path to report it on. Fail closed: no entry. A TIMEOUT is the one
	// failure that must not render that way; Preflight reports it before any
	// render, from this same cache.
	ix, err := detect.IndexSwiftManifests(root)
	swiftCache[root] = swiftEntry{ix: ix, err: err}
	return ix, err
}

type swiftEntry struct {
	ix  detect.SwiftManifestIndex
	err error
}

var (
	swiftMu    sync.Mutex
	swiftCache = map[string]swiftEntry{}
)

// Preflight reports a git timeout that Values would otherwise swallow. Values
// has no error path, so the repository indexes it renders from (the Dependabot
// swift manifests, the Swift package list) fall back to "nothing found" on any
// git failure. That is the right direction for a failed git, and the wrong one
// for a git that never answered: the render would write a file computed from an
// index that timed out, and say nothing. Call it before rendering; it reads the
// same memoised indexes Values will, so it costs no extra git call.
func Preflight(cfg *config.Config) error {
	if cfg.Root == "" {
		return nil
	}
	if _, err := swiftManifestsErr(cfg.Root); procgroup.IsTimeout(err) {
		return fmt.Errorf("cannot render the Dependabot swift entries: %w", err)
	}
	if _, err := packagesErr(cfg); procgroup.IsTimeout(err) {
		return fmt.Errorf("cannot list the Swift packages: %w", err)
	}
	return nil
}

// DefaultArchiveRoot is where iOS release archives land when a project does not
// set [project].archive_root: the dedicated volume on the Mac runner, chosen so
// that archives stop accumulating inside repository checkouts.
const DefaultArchiveRoot = "/Volumes/Developer Archives/CI Archives"

// archiveRoot resolves the configured archive root, falling back to the fleet
// default. It never returns "" — an empty root would render an -archivePath
// rooted at "/".
func archiveRoot(configured string) string {
	if strings.TrimSpace(configured) == "" {
		return DefaultArchiveRoot
	}
	return strings.TrimSpace(configured)
}

// swiftFormatSum is the checksum for the project's pinned SwiftFormat, or "" for
// a version the table does not carry. Blank is deliberate: IOSSwiftFormatSHA256
// is a required token, so the sync refuses it by name instead of installing an
// unverified binary.
func swiftFormatSum(configured string) string {
	sum, err := swiftformatpin.Checksum(swiftformatpin.Resolve(configured))
	if err != nil {
		return ""
	}
	return sum
}
