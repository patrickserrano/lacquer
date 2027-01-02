// Package audit detects how a project has diverged from what the lacquer would
// produce now, and classifies each managed unit so deviations are scrutinized
// (adopted up, reset down, or accepted) instead of silently overwritten.
//
// It is the read side of the bidirectional loop: sync pushes the baseline down;
// audit surfaces where a project has pushed back. Classification is three-way —
// the project's on-disk content, the .lacquer.lock baseline (what lacquer last
// wrote), and what lacquer would render now — which is what tells "the project
// edited this" apart from "the lacquer moved on".
package audit

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/patrickserrano/lacquer/internal/actionlint"
	"github.com/patrickserrano/lacquer/internal/assets"
	"github.com/patrickserrano/lacquer/internal/config"
	"github.com/patrickserrano/lacquer/internal/gitattributes"
	"github.com/patrickserrano/lacquer/internal/gitignore"
	"github.com/patrickserrano/lacquer/internal/lock"
	"github.com/patrickserrano/lacquer/internal/region"
	"github.com/patrickserrano/lacquer/internal/tokens"
	"github.com/patrickserrano/lacquer/internal/version"
)

// Status is the classification of one managed unit.
type Status string

const (
	OK        Status = "ok"                 // on-disk matches what lacquer would write now
	Add       Status = "add"                // lacquer has it; the project doesn't (sync would create it)
	Behind    Status = "behind"             // project matches the lock; lacquer advanced (sync updates it)
	Modified  Status = "locally-modified"   // project changed from the lock; lacquer didn't (a deviation)
	Conflict  Status = "conflict"           // project AND lacquer both changed from the lock
	Collision Status = "untracked-conflict" // existing baseline does not own this differing unit
	Untracked Status = "untracked"          // differs from lacquer-now, but no lock baseline to attribute it
)

// Clobbers reports whether syncing over this status would overwrite a local
// change the lacquer did not make, including a pre-existing unit absent from an
// existing baseline. Untracked is reserved for first sync, with no lock at all.
func (s Status) Clobbers() bool { return s == Modified || s == Conflict || s == Collision }

// Row is one unit's audit result.
type Row struct {
	Dest    string // project-relative destination path
	Kind    string // "region" or "asset"
	Detail  string // region marker key, or "" for assets
	Status  Status
	Stamped version.Version // region: version in the on-disk start marker (zero if absent/asset)
	// Bumps is non-empty only when this unit's ENTIRE divergence is a set of
	// action-version changes — the Dependabot case. See promote.go.
	Bumps []ActionBump
}

// unit is one thing the lacquer manages: a region body merged into a file, or a
// whole-file asset. Content is what the lacquer would write now (post-token).
type unit struct {
	lockKey   string // ".lacquer.lock" key
	dest      string // project-relative path
	kind      string // "region" | "asset"
	regionKey string // marker key (regions only)
	syntax    region.Syntax
	content   string // rendered content the lacquer would produce
}

// regionSrc is one managed region before token substitution.
type regionSrc struct {
	dest, key, body, prefix string
	syntax                  region.Syntax
}

// regionKey is the ".lacquer.lock" key for a managed region. Assets key on their
// destination alone; a region has to name the marker as well, since one file can
// carry several. Derived in one place so the key sync writes and the key audit
// (and orphan detection) reads cannot drift apart.
func regionKey(dest, marker string) string { return dest + "#" + marker }

// regions re-derives every managed region for this project: the core +
// per-profile instruction regions, including AGENTS.md when a tool that reads
// it is enabled, then .gitignore.
//
// plan is passed in because the .gitignore region's skill rules are derived from
// it (so the lacquer's own skills stay tracked); the region SET does not depend
// on it, which is why orphan detection can reuse this with the ordinary plan.
func regions(lacquerRoot string, cfg *config.Config, plan []assets.Asset) ([]regionSrc, error) {
	var srcs []regionSrc
	coreBody, err := os.ReadFile(filepath.Join(lacquerRoot, "core", "CLAUDE.core.md"))
	if err != nil {
		return nil, fmt.Errorf("read core body: %w", err)
	}
	srcs = append(srcs, regionSrc{"CLAUDE.md", "core", string(coreBody), "", region.Markdown})
	for _, c := range cfg.Components {
		for _, p := range c.Profiles {
			body, err := os.ReadFile(filepath.Join(lacquerRoot, "profiles", p, "CLAUDE."+p+".md"))
			if err != nil {
				return nil, fmt.Errorf("read profile %s body: %w", p, err)
			}
			srcs = append(srcs, regionSrc{filepath.Join(c.Path, "CLAUDE.md"), p, string(body), tokens.Prefix(c.Path), region.Markdown})
		}
	}
	if cfg.Project.WantsAgentsMd() {
		// Separate sources, with the same keys/destinations so existing locks migrate.
		agents := make([]regionSrc, 0, len(srcs))
		for _, r := range srcs {
			source := filepath.Join(lacquerRoot, "profiles", r.key, "AGENTS."+r.key+".md")
			if r.key == "core" {
				source = filepath.Join(lacquerRoot, "core", "AGENTS.core.md")
			}
			body, err := os.ReadFile(source)
			if err != nil {
				return nil, fmt.Errorf("read AGENTS body: %w", err)
			}
			r.dest = filepath.Join(filepath.Dir(r.dest), "AGENTS.md")
			r.body = string(body)
			agents = append(agents, r)
		}
		srcs = append(srcs, agents...)
	}
	ignoreBody, err := gitignore.Body(cfg, plan)
	if err != nil {
		return nil, fmt.Errorf("render %s region: %w", gitignore.Name, err)
	}
	srcs = append(srcs, regionSrc{gitignore.Name, gitignore.Key, ignoreBody, "", gitignore.Syntax})
	// .gitattributes, mirroring sync's set exactly. Both files are `#`-comment
	// regions rather than markdown, and both are derived rather than read off
	// disk; a region sync writes but audit does not re-derive is a region that
	// audit reports as an orphan forever.
	srcs = append(srcs, regionSrc{actionlint.Name, actionlint.Key, actionlint.Body(cfg.CI.IOSRunnerLabel()), "", actionlint.Syntax})
	return append(srcs, regionSrc{gitattributes.Name, gitattributes.Key, gitattributes.Body(cfg), "", gitattributes.Syntax}), nil
}

// managed re-derives every unit the lacquer would write for this project: the
// core + per-profile instruction regions (including AGENTS.md when a tool that
// reads it is enabled), then the whole-file assets. It mirrors sync's set exactly
// so the lock written by sync and the units audited here line up.
func managed(lacquerRoot, projectRoot string) ([]unit, version.Version, error) {
	ver, err := version.Read(lacquerRoot)
	if err != nil {
		return nil, version.Version{}, fmt.Errorf("read version: %w", err)
	}
	cfg, err := config.Load(filepath.Join(projectRoot, ".lacquer.toml"))
	if err != nil {
		return nil, version.Version{}, fmt.Errorf("load manifest: %w", err)
	}

	// The plan is needed before the region list is final: the .gitignore region's
	// skill rules are derived from it (so the lacquer's own skills stay tracked),
	// and this set has to mirror sync's exactly or the lock written by one would
	// not line up with the units audited by the other.
	plan, err := assets.Plan(lacquerRoot, cfg)
	if err != nil {
		return nil, version.Version{}, fmt.Errorf("plan assets: %w", err)
	}
	srcs, err := regions(lacquerRoot, cfg, plan)
	if err != nil {
		return nil, version.Version{}, err
	}

	var units []unit
	for _, r := range srcs {
		body, _ := tokens.Substitute(r.body, tokens.Values(cfg, r.prefix))
		units = append(units, unit{
			lockKey:   regionKey(r.dest, r.key),
			dest:      r.dest,
			kind:      "region",
			regionKey: r.key,
			syntax:    r.syntax,
			content:   body,
		})
	}

	for _, a := range plan {
		// assets.Render, not a read-and-substitute of a.Src: a destination several
		// profiles claim is composed from all of them, and auditing one fragment
		// against a merged file would report drift on every synced project.
		content, _, err := assets.Render(a, cfg)
		if err != nil {
			return nil, version.Version{}, err
		}
		units = append(units, unit{lockKey: a.Dest, dest: a.Dest, kind: "asset", content: string(content)})
	}
	return units, ver, nil
}

// Classify audits projectRoot against lacquerRoot, returning one Row per managed
// unit sorted by destination. The current version is returned for reporting.
func Classify(lacquerRoot, projectRoot string) ([]Row, version.Version, error) {
	units, ver, err := managed(lacquerRoot, projectRoot)
	if err != nil {
		return nil, version.Version{}, err
	}
	lk, locked, err := lock.Read(projectRoot)
	if err != nil {
		return nil, version.Version{}, fmt.Errorf("read lock: %w", err)
	}

	rows := make([]Row, 0, len(units))
	for _, u := range units {
		row := Row{Dest: u.dest, Kind: u.kind, Detail: u.regionKey}
		onDisk, present, stamped := readUnit(projectRoot, u)
		row.Stamped = stamped

		lacquerHash := lock.Hash(u.content)
		switch {
		case !present:
			row.Status = Add
		case lock.Hash(onDisk) == lacquerHash:
			row.Status = OK
		default:
			row.Status = classifyDivergence(lk, locked, u.lockKey, lock.Hash(onDisk), lacquerHash)
			// Attribute action bumps only for previously managed assets. A collision
			// has no ownership baseline, so it must not suggest that adopting an
			// unrelated project file is merely a routine Dependabot promotion.
			//
			// Assets only because a region is a body the lacquer merges into a
			// file the project owns — CLAUDE.md, .gitignore, .gitattributes —
			// and none of them carries workflow steps. Running the line-pair
			// match over them would burn cycles to always return nil.
			if (row.Status == Modified || row.Status == Conflict) && u.kind == "asset" {
				row.Bumps = ActionBumps(u.content, onDisk)
			}
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Dest != rows[j].Dest {
			return rows[i].Dest < rows[j].Dest
		}
		return rows[i].Detail < rows[j].Detail
	})
	return rows, ver, nil
}

// classifyDivergence resolves a unit whose on-disk content differs from what the
// lacquer would write now, using the lock baseline to attribute the change.
func classifyDivergence(lk *lock.Lock, locked bool, key, projectHash, lacquerHash string) Status {
	if !locked {
		return Untracked
	}
	base, ok := lk.Files[key]
	if !ok {
		return Collision // baseline exists but never recorded this unit
	}
	switch {
	case projectHash == base:
		return Behind // project untouched since the lock; lacquer advanced
	case lacquerHash == base:
		return Modified // project changed; lacquer did not
	default:
		return Conflict // both changed from the baseline
	}
}

// readUnit returns the project's current content for u, whether it is present,
// and (for regions) the stamped version. A region's content is the body between
// its markers; an asset's content is the whole file.
func readUnit(projectRoot string, u unit) (content string, present bool, stamped version.Version) {
	data, err := os.ReadFile(filepath.Join(projectRoot, u.dest))
	if err != nil {
		return "", false, version.Version{}
	}
	if u.kind == "region" {
		body, found := u.syntax.ExtractBody(string(data), u.regionKey)
		if !found {
			return "", false, version.Version{}
		}
		v, _ := u.syntax.StampedVersion(string(data), u.regionKey)
		return body, true, v
	}
	return string(data), true, version.Version{}
}

// LockFor builds the lockfile contents for projectRoot from what the lacquer
// would write now, plus the entries for units it no longer ships that are still
// on disk. sync calls this after a successful write so the baseline reflects
// exactly what landed on disk.
//
// Carrying the orphans forward is what makes Orphans survivable. Rebuilding the
// lock purely from the current plan drops the key for a file the lacquer stopped
// shipping — so the FIRST sync after the lacquer retires an asset erases the
// only record that the project ever received it, and the leftover file goes back
// to being invisible. Since `git pull` in the lacquer is normally followed by
// `sync`, not by `audit`, that erasure would usually happen before anyone had a
// chance to see the report. The entry is retained with the hash the lacquer last
// wrote, so it also still says whether the leftover was edited afterwards, and
// it disappears on the sync after the file is actually deleted.
func LockFor(lacquerRoot, projectRoot string) (*lock.Lock, error) {
	units, ver, err := managed(lacquerRoot, projectRoot)
	if err != nil {
		return nil, err
	}
	files := make(map[string]string, len(units))
	for _, u := range units {
		files[u.lockKey] = lock.Hash(u.content)
	}
	prev, locked, err := lock.Read(projectRoot)
	if err != nil {
		return nil, fmt.Errorf("read lock: %w", err)
	}
	if locked {
		orphans, err := Orphans(lacquerRoot, projectRoot)
		if err != nil {
			return nil, err
		}
		for _, o := range orphans {
			if _, taken := files[o.Key]; taken {
				continue // still managed: the current hash wins
			}
			files[o.Key] = prev.Files[o.Key]
		}
	}
	return &lock.Lock{Version: ver, Files: files}, nil
}

// Clobbered returns the destinations whose sync would overwrite a local change
// (Modified/Conflict/Collision). sync uses it to refuse without --force.
func Clobbered(rows []Row) []string {
	var out []string
	for _, r := range rows {
		if r.Status.Clobbers() {
			out = append(out, r.Dest)
		}
	}
	return out
}

// statusOrder is the report order: most-actionable first.
var statusOrder = []Status{Conflict, Modified, Collision, Untracked, Behind, Add, OK}

// statusNote explains what each status means for the operator.
var statusNote = map[Status]string{
	Conflict:  "both you and the lacquer changed it — reconcile",
	Modified:  "you changed it, the lacquer didn't — adopt up or reset with --force",
	Collision: "lacquer now ships this unit and the project already has its own content — review, then --force to take lacquer's, or exclude/disown it",
	Untracked: "no lock baseline yet — first sync replaces this content and starts tracking",
	Behind:    "lacquer advanced — sync updates it",
	Add:       "lacquer has it, project doesn't — sync creates it",
	OK:        "matches the lacquer",
}

// Format renders a human-readable audit report: a per-status summary, then the
// destinations under each non-OK status (most-actionable first).
func Format(rows []Row, ver version.Version) string {
	groups := map[Status][]Row{}
	for _, r := range rows {
		groups[r.Status] = append(groups[r.Status], r)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "lacquer audit — project vs lacquer v%s\n\n", ver)
	for _, s := range statusOrder {
		fmt.Fprintf(&b, "  %-16s %3d   %s\n", s, len(groups[s]), statusNote[s])
	}
	for _, s := range statusOrder {
		if s == OK || len(groups[s]) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s:\n", s)
		for _, r := range groups[s] {
			label := r.Dest
			if r.Kind == "region" {
				label = fmt.Sprintf("%s#%s", r.Dest, r.Detail)
			}
			fmt.Fprintf(&b, "  %s\n", label)
		}
	}
	// Named separately from the status sections above, and BEFORE the clobber
	// count, because it is the one class of divergence whose fix is not in this
	// repository. Dependabot's github-actions ecosystem is repo-scoped — it reads
	// every file under .github/workflows and has no way to be told that some of
	// them have another author — so its bumps land on managed workflows as a
	// matter of course. Measured on whiskey-api-proxy, 2026-09-11: one pull
	// request rewrote `actions/checkout` in two project-owned workflows AND in
	// the lacquer-managed web-ci.yml, in the same diff.
	//
	// Naming the action and both versions is the whole value. The upstream edit
	// is a one-line change to a file in profiles/, and without this the report
	// said only "you changed it, the lacquer didn't" about a file the project
	// never touched — advice whose cheapest reading is "revert", which throws the
	// bump away and guarantees it comes back tomorrow.
	if promo := Promotable(rows); len(promo) > 0 {
		b.WriteString("\npromotable (only action versions differ — the fix is upstream, in profiles/):\n")
		for _, r := range promo {
			fmt.Fprintf(&b, "  %s\n", r.Dest)
			for _, bump := range r.Bumps {
				fmt.Fprintf(&b, "    %s  %s → %s\n", bump.Action, bump.From, bump.To)
			}
		}
		b.WriteString("  Nothing else in these files differs. Merging the bump here is safe and the\n" +
			"  next sync reverts it; the same change in the lacquer reaches every project.\n")
	}
	if n := len(Clobbered(rows)); n > 0 {
		fmt.Fprintf(&b, "\n%d unit(s) would be overwritten by sync — review before adopting (sync --force) or promote into the lacquer.\n", n)
	}
	return b.String()
}
