// Package sync applies lacquer core + profile CLAUDE.md content into a project.
package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/patrickserrano/lacquer/internal/actionlint"
	"github.com/patrickserrano/lacquer/internal/assets"
	"github.com/patrickserrano/lacquer/internal/audit"
	"github.com/patrickserrano/lacquer/internal/baseline"
	"github.com/patrickserrano/lacquer/internal/config"
	"github.com/patrickserrano/lacquer/internal/detect"
	"github.com/patrickserrano/lacquer/internal/gitattributes"
	"github.com/patrickserrano/lacquer/internal/gitignore"
	"github.com/patrickserrano/lacquer/internal/lock"
	"github.com/patrickserrano/lacquer/internal/ratchet"
	"github.com/patrickserrano/lacquer/internal/region"
	"github.com/patrickserrano/lacquer/internal/safepath"
	"github.com/patrickserrano/lacquer/internal/tokens"
	"github.com/patrickserrano/lacquer/internal/version"
)

// Result summarizes what a sync wrote: the number of CLAUDE.md regions merged
// and the number of whole-file assets copied.
type Result struct {
	Regions, Assets int
	// RemovedDocumentation and PreservedDocumentation report scoped retirement.
	RemovedDocumentation, PreservedDocumentation []string
	Ratchets                                     []ratchet.Finding
	// Replaced lists pre-existing units adopted on first sync (no lock baseline).
	Replaced []string
	// WarningsUnchecked lists components whose warnings-as-errors gate could not
	// run because their generated Xcode project is absent and cannot be
	// regenerated here. The sync went ahead; the gate did not vouch for them.
	WarningsUnchecked []string
}

// region is a managed region to write: destination rel path, marker key, body,
// and the {{COMPONENT_PREFIX}} value for that region's component ("" for core).
//
// syntax is the destination file's comment form. It is per-region rather than
// global because the set is no longer markdown-only: .gitignore takes the same
// merge with `#` comments.
type regionWrite struct {
	rel, key, body, prefix string
	syntax                 region.Syntax
}

// Run syncs core + each component's profiles into the project's CLAUDE.md files,
// then distributes whole-file assets, substituting per-project placeholders.
//
// A token preflight runs first: if any registered {{KEY}} appears in a region
// body or asset with no [project] value, Run aborts before writing anything
// (fail closed), so nothing ever lands half-tokenized.
//
// The asset copy phase is not atomic across files (a mid-copy I/O fault may leave
// some assets written); region/asset writes are otherwise guarded and idempotent,
// so a corrected re-run heals a partial sync.
func Run(lacquerRoot, projectRoot string, force bool) (Result, error) {
	ver, err := version.Read(lacquerRoot)
	if err != nil {
		return Result{}, fmt.Errorf("read version: %w", err)
	}
	cfg, err := config.Load(filepath.Join(projectRoot, ".lacquer.toml"))
	if err != nil {
		return Result{}, fmt.Errorf("load manifest: %w", err)
	}

	// Reject a malformed baseline before writing any managed content.
	if _, err := ratchet.Read(projectRoot); err != nil {
		return Result{}, err
	}

	// Re-run detection. `init` detected once, at onboarding, and nothing ever
	// looked again — so a project that grew a stack afterwards was unmanaged for
	// it permanently, and every subsequent `sync` reported success while writing
	// nothing for it. juliet bootstrapped as TypeScript-only (correctly, it
	// was a spike), gained a Swift package the next day, and a year later still
	// declared `profiles = ["web"]`: no hooks, no CI, 191 tests run by nothing.
	//
	// Refusing rather than warning, because a warning printed by a command that
	// then prints "sync complete" is not read. The escape hatch is
	// [project].exclude, which already means "this path is not the lacquer's
	// business" — not a flag, so the decision lands in the manifest where the next
	// reader will see it.
	findings, err := detect.Drift(lacquerRoot, projectRoot, cfg)
	if err != nil {
		return Result{}, fmt.Errorf("re-detect components: %w", err)
	}
	if adoptable := detect.Adoptable(findings); len(adoptable) > 0 {
		var lines []string
		for _, f := range adoptable {
			lines = append(lines, fmt.Sprintf("%s -> %s", f.Path, f.Profile))
		}
		return Result{}, fmt.Errorf("this project runs stacks .lacquer.toml does not declare, so syncing would leave them ungated:\n  %s\nrun `lacquer adopt` to record them, or add the path to [project].exclude to keep it unmanaged",
			strings.Join(lines, "\n  "))
	}

	// Gather region bodies (core + each component profile) without writing yet.
	var regions []regionWrite
	coreBody, err := os.ReadFile(filepath.Join(lacquerRoot, "core", "CLAUDE.core.md"))
	if err != nil {
		return Result{}, fmt.Errorf("read core body: %w", err)
	}
	regions = append(regions, regionWrite{"CLAUDE.md", "core", string(coreBody), "", region.Markdown})
	for _, c := range cfg.Components {
		for _, p := range c.Profiles {
			body, err := os.ReadFile(filepath.Join(lacquerRoot, "profiles", p, "CLAUDE."+p+".md"))
			if err != nil {
				return Result{}, fmt.Errorf("read profile %s body: %w", p, err)
			}
			regions = append(regions, regionWrite{filepath.Join(c.Path, "CLAUDE.md"), p, string(body), tokens.Prefix(c.Path), region.Markdown})
		}
	}

	if cfg.Project.WantsAgentsMd() {
		// Separate sources, with the same keys/destinations so existing locks migrate.
		agents := make([]regionWrite, 0, len(regions))
		for _, r := range regions {
			source := filepath.Join(lacquerRoot, "profiles", r.key, "AGENTS."+r.key+".md")
			if r.key == "core" {
				source = filepath.Join(lacquerRoot, "core", "AGENTS.core.md")
			}
			body, err := os.ReadFile(source)
			if err != nil {
				return Result{}, fmt.Errorf("read AGENTS body: %w", err)
			}
			r.rel = filepath.Join(filepath.Dir(r.rel), "AGENTS.md")
			r.body = string(body)
			agents = append(agents, r)
		}
		regions = append(regions, agents...)
	}

	plan, err := assets.Plan(lacquerRoot, cfg)
	if err != nil {
		return Result{}, fmt.Errorf("plan assets: %w", err)
	}

	// The .gitignore region. Derived from the manifest and the asset plan rather
	// than read from a file, because its skill rules have to name exactly the
	// third-party skills this project declares — ignoring the directories
	// wholesale would untrack the lacquer's own synced skills with them.
	ignoreBody, err := gitignore.Body(cfg, plan)
	if err != nil {
		return Result{}, fmt.Errorf("render %s region: %w", gitignore.Name, err)
	}
	regions = append(regions, regionWrite{gitignore.Name, gitignore.Key, ignoreBody, "", gitignore.Syntax})

	// The .gitattributes region: the linguist overrides that stop the agent-skill
	// trees the lacquer just planned above from being counted as this project's
	// own source. Derived from the manifest for the same reason the .gitignore
	// region is — the directories depend on [project].tools — and merged as a
	// region rather than shipped as a file because three fleet repositories keep
	// LFS filters and their own linguist rules in theirs.
	regions = append(regions, regionWrite{gitattributes.Name, gitattributes.Key, gitattributes.Body(cfg), "", gitattributes.Syntax})
	// The label list follows the manifest: a project whose iOS CI test jobs ask
	// for a runner label of its own has that label declared here too, or
	// actionlint would reject the workflows this same sync writes.
	runnerLabels := []string{cfg.CI.IOSRunnerLabel()}
	regions = append(regions, regionWrite{actionlint.Name, actionlint.Key, actionlint.Body(runnerLabels...), "", actionlint.Syntax})

	// Check the YAML merge before any region or asset is written.
	actionPath, err := safepath.Resolve(projectRoot, actionlint.Name)
	if err != nil {
		return Result{}, err
	}
	if fi, err := os.Lstat(actionPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return Result{}, fmt.Errorf("refusing to write through symlink: %s", actionPath)
	}
	actionData, err := os.ReadFile(actionPath)
	if err != nil && !os.IsNotExist(err) {
		return Result{}, err
	}
	if _, err := actionlint.Merge(string(actionData), ver, runnerLabels...); err != nil {
		return Result{}, fmt.Errorf("merge actionlint: %w", err)
	}

	// Token preflight — fail closed before any write.
	var missing []string
	// Separate from `missing` because the remedy is different. A missing token is
	// registered but unvalued: the fix is to add it to [project]. A SURVIVING
	// token is one nothing substituted at all — usually because no registry entry
	// names it — and adding it to the manifest would not help.
	var leftover []string
	for _, r := range regions {
		body, m := tokens.Substitute(r.body, tokens.Values(cfg, r.prefix))
		for _, t := range m {
			missing = append(missing, fmt.Sprintf("%s (%s)", t, r.rel))
		}
		for _, t := range tokens.Surviving(body) {
			leftover = append(leftover, fmt.Sprintf("%s (%s)", t, r.rel))
		}
	}
	assetMissing, err := assets.MissingTokens(plan, cfg)
	if err != nil {
		return Result{}, err
	}
	missing = append(missing, assetMissing...)
	if len(missing) > 0 {
		return Result{}, fmt.Errorf("missing [project] values for placeholders (%s):\n  %s",
			tokens.MissingProjectHint(cfg), strings.Join(missing, "\n  "))
	}

	// Surviving-placeholder preflight — the guard that closes the class.
	//
	// requireValue catches a registered token with no value. It cannot catch a
	// token the registry never names, because the check IS registry membership.
	// The second failure is strictly worse: an empty `-only-testing:` degrades to
	// running MORE tests than CI, while a literal `{{IOS_PRECOMMIT_ONLY_TESTING}}`
	// matches nothing and xcodebuild still exits 0 — a hook that ran zero tests is
	// indistinguishable from one that ran all of them and passed.
	//
	// Scanning the rendered bytes covers every token, every asset, and any future
	// render path that forgets to substitute at all. Fails closed, before writing,
	// for the same reason the block above does: a project is better off unsynced
	// than synced with a check that cannot fail.
	assetLeftover, err := assets.SurvivingTokens(plan, cfg)
	if err != nil {
		return Result{}, err
	}
	leftover = append(leftover, assetLeftover...)
	if len(leftover) > 0 {
		return Result{}, fmt.Errorf("unsubstituted placeholder(s) would be written verbatim, which ships a check that cannot fail (this is a lacquer bug, not a manifest one — please report it):\n  %s",
			strings.Join(leftover, "\n  "))
	}

	// Classify before writing, even on first sync so callers can report which
	// pre-existing units were adopted. A baseline missing a unit is not consent
	// to take ownership of it; only a missing baseline permits bootstrapping.
	rows, _, err := audit.Classify(lacquerRoot, projectRoot)
	if err != nil {
		return Result{}, fmt.Errorf("audit before sync: %w", err)
	}
	var replaced, collisions, modified []string
	for _, row := range rows {
		label := row.Dest
		if row.Kind == "region" {
			label += "#" + row.Detail
		}
		switch row.Status {
		case audit.Untracked:
			replaced = append(replaced, label)
		case audit.Collision:
			collisions = append(collisions, label)
		case audit.Modified, audit.Conflict:
			modified = append(modified, label)
		}
	}
	if !force {
		var refusals []string
		if len(modified) > 0 {
			refusals = append(refusals, "refusing to overwrite local changes the lacquer did not make — run `lacquer audit` to review, then either promote the change into the lacquer or re-sync with --force to take the lacquer version:\n  "+strings.Join(modified, "\n  "))
		}
		if len(collisions) > 0 {
			refusals = append(refusals, "refusing to overwrite newly shipped units the project already has (no entry in the existing lock):\n  "+strings.Join(collisions, "\n  ")+"\nreview, then --force to take lacquer's content, or exclude/disown it")
		}
		if len(refusals) > 0 {
			return Result{}, fmt.Errorf("%s", strings.Join(refusals, "\n\n"))
		}
	}

	// Warnings-as-errors gate. Runs with the other refusals, before anything is
	// written, and is NOT bypassable by --force — see baseline.EnforceTargets.
	unchecked, err := baseline.EnforceTargets(projectRoot, cfg.BaselineTargets())
	if err != nil {
		return Result{}, err
	}

	// Asset preflight BEFORE any write. assets.Copy used to preflight itself,
	// which meant a failure there aborted after the region writes below had
	// already landed — leaving a half-synced project that reported failure.
	// Romeo hit exactly that: one uncommitted workflow file made the asset
	// phase refuse, and it was left with rewritten CLAUDE.md and AGENTS.md.
	//
	// Everything that can refuse now refuses before anything is written. The
	// write phase can still fail on a genuine I/O fault partway; that is a
	// different class, and a re-run completes it.
	var assetTargets []string
	if len(plan) > 0 {
		assetTargets, err = assets.Preflight(projectRoot, plan, cfg)
		if err != nil {
			return Result{}, err
		}
	}

	retiredDocs, preservedDocs, err := prepareDocumentationRetirement(lacquerRoot, projectRoot, cfg, plan)
	if err != nil {
		return Result{}, fmt.Errorf("preflight documentation retirement: %w", err)
	}

	// Writes: substitute + merge region bodies.
	for _, r := range regions {
		body, _ := tokens.Substitute(r.body, tokens.Values(cfg, r.prefix))
		if err := mergeInto(projectRoot, r.rel, r.key, ver, body, r.syntax, runnerLabels); err != nil {
			return Result{}, err
		}
	}

	// Whole-file assets. Only run when the lacquer has assets, so a region-only
	// sync into a non-git directory still works (assets.Copy requires git).
	if len(plan) > 0 {
		if err := assets.Write(projectRoot, plan, cfg, assetTargets); err != nil {
			return Result{}, err
		}
	}

	removedDocs, newlyPreserved, err := removeDocumentationRetirements(projectRoot, retiredDocs)
	if err != nil {
		return Result{}, fmt.Errorf("retire documentation files: %w", err)
	}
	preservedDocs = append(preservedDocs, newlyPreserved...)

	// Record the baseline so the next audit/sync can tell a project's edits apart
	// from lacquer updates. Fail loud if it can't be written — a missing or stale
	// lock would silently disable the clobber guard.
	lk, err := audit.LockFor(lacquerRoot, projectRoot)
	if err != nil {
		return Result{}, fmt.Errorf("compute lock: %w", err)
	}
	if err := lock.Write(projectRoot, lk); err != nil {
		return Result{}, fmt.Errorf("write %s: %w", lock.Name, err)
	}

	ratchets, err := ratchet.Tighten(projectRoot, cfg, false)
	if err != nil {
		return Result{}, err
	}
	return Result{Regions: len(regions), Assets: len(plan), Replaced: replaced, Ratchets: ratchets, WarningsUnchecked: unchecked, RemovedDocumentation: removedDocs, PreservedDocumentation: preservedDocs}, nil
}

// mergeInto resolves rel under projectRoot (confining it within the root even
// against symlinked directories), reads the target (a missing file is treated as
// empty), merges the managed region, and writes it back, creating parent
// directories as needed.
//
// runnerLabels is read for one file only: the actionlint configuration, whose
// region is placed inside a YAML sequence by actionlint.Merge rather than by
// the region syntax, and which must list the labels the manifest chose.
func mergeInto(projectRoot, rel, key string, ver version.Version, body string, syn region.Syntax, runnerLabels []string) error {
	target, err := safepath.Resolve(projectRoot, rel)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", rel, err)
	}
	// Refuse a symlinked target before touching it: os.WriteFile would follow it
	// and clobber whatever it points at, potentially outside the project root —
	// and even the ReadFile below must not follow it into an out-of-root file.
	if fi, err := os.Lstat(target); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write through symlink: %s", target)
	}
	existing, err := os.ReadFile(target)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read %s: %w", target, err)
	}
	merged, err := syn.Merge(string(existing), key, ver, body)
	if rel == actionlint.Name {
		merged, err = actionlint.Merge(string(existing), ver, runnerLabels...)
	}
	if err != nil {
		return fmt.Errorf("merge %s region in %s: %w", key, target, err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, []byte(merged), 0o644)
}
