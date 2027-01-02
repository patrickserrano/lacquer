package shipped

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/patrickserrano/lacquer/internal/config"
	"github.com/patrickserrano/lacquer/internal/gittest"
	"gopkg.in/yaml.v3"
)

// The lighter-CI rules (2027-01-02). One Mac was building the same code two and
// three times: on the pull request, again on main after the merge, and a
// Release build beside every test run. Three things changed, and each one
// removes a run that used to catch something, so each names here what catches
// it instead:
//
//   - a merge whose tree its pull request did not test is DEFERRED to the
//     nightly run instead of running at once;
//   - a pull request skips Build (Release) unless its diff can reach it;
//   - the nightly run and the release gate are what then prove a commit, and
//     the gate still accepts nothing but a full run of the exact commit
//     (release_lighter_ci_test.go).

const (
	holdGuard         = "needs.changes.outputs.hold != 'true'"
	releaseBuildGuard = "needs.changes.outputs.release_build != 'false'"
	otherTree         = "2222222222222222222222222222222222222222"
)

// assertHeld asserts the step held every Mac job back for the given reason,
// without claiming a reuse.
func assertHeld(t *testing.T, res stepResult, kind, run string) {
	t.Helper()
	if res.outputs["hold"] != "true" || res.outputs["hold_kind"] != kind {
		t.Fatalf("hold=%q hold_kind=%q, want true/%s\n%s", res.outputs["hold"], res.outputs["hold_kind"], kind, res.out)
	}
	if res.outputs["hold_run"] != run {
		t.Errorf("hold_run=%q, want %q: CI OK refuses a hold that names no run", res.outputs["hold_run"], run)
	}
	if res.outputs["reuse"] != "false" || res.outputs["reused_run"] != "" {
		t.Errorf("a hold also claims a reuse (reuse=%q reused_run=%q)", res.outputs["reuse"], res.outputs["reused_run"])
	}
}

// assertRunsNow asserts the step neither reused nor held, and said why.
func assertRunsNow(t *testing.T, res stepResult, reason string) {
	t.Helper()
	assertFull(t, res, reason)
	if res.outputs["hold"] != "false" {
		t.Errorf("hold=%q, want \"false\": the Mac jobs must run\n%s", res.outputs["hold"], res.out)
	}
}

// "Main moved": the PR run is green and ran the whole suite, and only the tree
// comparison separates it from a reuse. That used to run the full suite on
// main at once. It is now left for the nightly run, and the record says so, so
// the release gate cannot read it as tested.
func TestMergeWhoseTreeDiffersIsDeferredToTheNightlyRun(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	for _, mode := range []string{"full", "tests"} {
		t.Run("PR run mode "+mode, func(t *testing.T) {
			f := reuseFixture(t, sha, otherTree)
			f.on("GET /repos/acme/demo/actions/artifacts/555/zip", "200", zipped(t, "test-selection.json", map[string]any{
				"pr": 7, "head": prHead, "tree": otherTree, "mode": mode,
			}))
			res := runReuse(t, f, dir, sha, nil)
			assertHeld(t, res, "deferred", prRunURL)
			for _, want := range []string{"Deferred to the nightly run", otherTree, tree} {
				if !strings.Contains(res.out, want) {
					t.Errorf("the log does not say %q:\n%s", want, res.out)
				}
			}
		})
	}
}

// A deferral skips every Mac job, so it needs everything a reuse needs except
// the equal tree. Each broken precondition must run the suite now: deferring
// on less would leave a commit untested that no green PR run stands behind.
func TestDeferralNeedsAGreenRunOfTheWholeSuite(t *testing.T) {
	dir, sha, _ := commitRepo(t)
	record := func(mode string) map[string]any {
		return map[string]any{"pr": 7, "head": prHead, "tree": otherTree, "mode": mode}
	}
	for name, tc := range map[string]struct {
		breakIt func(f *fakeAPI)
		reason  string
	}{
		"the PR run failed": {func(f *fakeAPI) {
			f.on("GET /repos/acme/demo/actions/workflows/ios-ci.yml/runs?event=pull_request&head_sha="+prHead+"&per_page=100", "200",
				map[string]any{"workflow_runs": []map[string]any{prRun(101, "completed", "failure")}})
		}, "is completed/failure"},
		"its CI OK did not pass": {func(f *fakeAPI) {
			f.on("GET /repos/acme/demo/actions/runs/101/jobs?filter=latest&per_page=100", "200", ciOKJobs("failure"))
		}, "CI OK is failure"},
		"it ran no tests": {func(f *fakeAPI) {
			f.on("GET /repos/acme/demo/actions/artifacts/555/zip", "200", zipped(t, "test-selection.json", record("none")))
		}, "ran mode 'none'"},
		"it was itself deferred": {func(f *fakeAPI) {
			f.on("GET /repos/acme/demo/actions/artifacts/555/zip", "200", zipped(t, "test-selection.json", record("deferred")))
		}, "ran mode 'deferred'"},
		"its record is gone": {func(f *fakeAPI) {
			f.on("GET /repos/acme/demo/actions/runs/101/artifacts?name=test-selection&per_page=100", "200", artifacts())
		}, "has 0 test-selection records"},
		"its record names no tree": {func(f *fakeAPI) {
			f.on("GET /repos/acme/demo/actions/artifacts/555/zip", "200", zipped(t, "test-selection.json",
				map[string]any{"pr": 7, "head": prHead, "mode": "full"}))
		}, "names no tree"},
		"the commit is not a merged PR": {func(f *fakeAPI) {
			f.on("GET /repos/acme/demo/commits/"+sha+"/pulls", "200", []map[string]any{})
		}, "belongs to 0 pull requests"},
		"the API is down": {func(f *fakeAPI) {
			f.on("GET /repos/acme/demo/commits/"+sha+"/pulls", "503", map[string]any{"message": "down"})
		}, "returned HTTP 503"},
	} {
		t.Run(name, func(t *testing.T) {
			f := reuseFixture(t, sha, otherTree)
			tc.breakIt(f)
			assertRunsNow(t, runReuse(t, f, dir, sha, nil), tc.reason)
		})
	}
}

// A PR run that skipped the Release build still ran the whole test suite, so a
// push of the same tree reuses it. What it did NOT do travels with the reuse as
// reused_mode, which the record carries on and the release gate refuses.
func TestPushReusesATestsOnlyRunAndSaysWhatItSkipped(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	for _, mode := range []string{"full", "tests"} {
		t.Run(mode, func(t *testing.T) {
			f := reuseFixture(t, sha, tree)
			f.on("GET /repos/acme/demo/actions/artifacts/555/zip", "200", zipped(t, "test-selection.json", map[string]any{
				"pr": 7, "head": prHead, "tree": tree, "mode": mode,
			}))
			res := runReuse(t, f, dir, sha, nil)
			if res.outputs["reuse"] != "true" || res.outputs["reused_mode"] != mode {
				t.Fatalf("reuse=%q reused_mode=%q, want true/%s\n%s", res.outputs["reuse"], res.outputs["reused_mode"], mode, res.out)
			}
			if res.outputs["hold"] != "false" {
				t.Errorf("a reuse also reports hold=%q", res.outputs["hold"])
			}
		})
	}
}

// nightlyFixture is main's head commit as the nightly run finds it: one green
// push run of this workflow whose record is `record`.
func nightlyFixture(t *testing.T, sha string, record map[string]any) *fakeAPI {
	t.Helper()
	return nightlyFixtureOf(t, sha, iosRun(pushRunID, sha, "push", "completed", "success"), record)
}

// nightlyFixtureOf is the same with the one earlier run given in full.
func nightlyFixtureOf(t *testing.T, sha string, run map[string]any, record map[string]any) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.on("GET /repos/acme/demo/actions/workflows/ios-ci.yml/runs?head_sha="+sha+"&status=success&per_page=100", "200",
		map[string]any{"workflow_runs": []any{run}})
	if record != nil {
		f.on("GET /repos/acme/demo/actions/runs/"+itoa(pushRunID)+"/artifacts?name=test-selection&per_page=100", "200", artifacts(555))
		f.on("GET /repos/acme/demo/actions/artifacts/555/zip", "200", zipped(t, "test-selection.json", record))
	} else {
		f.on("GET /repos/acme/demo/actions/runs/"+itoa(pushRunID)+"/artifacts?name=test-selection&per_page=100", "200", artifacts())
	}
	return f
}

// runNightly runs the reuse step as the run the nightly workflow dispatches:
// a workflow_dispatch with the `nightly` input set.
func runNightly(t *testing.T, f *fakeAPI, dir, sha string) stepResult {
	t.Helper()
	return runReuse(t, f, dir, sha, map[string]string{"EVENT_NAME": "workflow_dispatch", "NIGHTLY": "true"})
}

// The nightly run exists for one thing: a commit whose tests no green run has
// passed for its tree. That is a deferred merge, or a commit with no proof at
// all. It is NOT a tree whose tests passed and whose Release build a pull
// request skipped: the next pull request that needs the build, or the release
// gate, covers that, and running the whole suite again at night for it cost
// three times what the skip saved.
func TestNightlyRunsForADeferredMergeAndNotForASkippedReleaseBuild(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	pushURL := "https://github.com/acme/demo/actions/runs/" + itoa(pushRunID)

	deferred := map[string]any{"head": sha, "tree": tree, "mode": "deferred", "hold_run": prRunURL}
	res := runNightly(t, nightlyFixture(t, sha, deferred), dir, sha)
	assertRunsNow(t, res, "no green run of this workflow has tested")
	if skipped := macJobsHeldBy(t, res.outputs); len(skipped) != 0 {
		t.Errorf("the nightly after a deferred merge skips %v; it is the run that tests that merge", skipped)
	}

	testsOnly := map[string]any{"head": sha, "tree": tree, "mode": "reused", "reused_mode": "tests", "reused_run": prRunURL}
	res = runNightly(t, nightlyFixture(t, sha, testsOnly), dir, sha)
	assertHeld(t, res, "proven", pushURL)
	if skipped := macJobsHeldBy(t, res.outputs); len(skipped) < 4 {
		t.Errorf("the nightly after a merge whose tests passed skips only %v; it must run no Mac job", skipped)
	}
}

// macJobsHeldBy returns the Mac jobs whose hold guard skips them under the
// given `changes` outputs, in a project that also has a watch job.
// TestEveryMacJobCarriesTheHoldGuard holds every Mac job to carrying it.
func macJobsHeldBy(t *testing.T, outputs map[string]string) []string {
	t.Helper()
	var held []string
	for name, job := range parseReuseDoc(t, watchProject()).Jobs {
		if isMacJob(job.RunsOn) && strings.Contains(job.If, holdGuard) && outputs["hold"] == "true" {
			held = append(held, name)
		}
	}
	return held
}

// Every way a green push run can fall short of "the whole test suite passed
// for this tree" is a case here, because a nightly that skips when it should
// not leaves a deferred merge untested until a release.
func TestNightlyRunsTheFullSuiteUnlessTheCommitIsProven(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	pushURL := "https://github.com/acme/demo/actions/runs/" + itoa(pushRunID)
	for name, tc := range map[string]struct {
		record map[string]any
		proven bool
		reason string
	}{
		"a full push run":      {map[string]any{"head": sha, "tree": tree, "mode": "full"}, true, ""},
		"a reuse of a full PR": {map[string]any{"head": sha, "tree": tree, "mode": "reused", "reused_mode": "full"}, true, ""},
		"a reuse of a PR that skipped the Release build": {
			map[string]any{"head": sha, "tree": tree, "mode": "reused", "reused_mode": "tests"}, true, ""},
		"a reuse of a run that failed": {
			map[string]any{"head": sha, "tree": tree, "mode": "reused", "reused_mode": "failed"}, false, "no green run of this workflow has tested"},
		"a run whose jobs did not pass": {map[string]any{"head": sha, "tree": tree, "mode": "failed"}, false, "no green run of this workflow has tested"},
		"a push record that says tests": {map[string]any{"head": sha, "tree": tree, "mode": "tests"}, false, "no green run of this workflow has tested"},
		"a reuse that does not say what it reused": {
			map[string]any{"head": sha, "tree": tree, "mode": "reused"}, false, "no green run of this workflow has tested"},
		"a deferred merge":            {map[string]any{"head": sha, "tree": tree, "mode": "deferred"}, false, "no green run of this workflow has tested"},
		"a push run that says proven": {map[string]any{"head": sha, "tree": tree, "mode": "proven"}, false, "no green run of this workflow has tested"},
		"a full run of another tree":  {map[string]any{"head": sha, "tree": otherTree, "mode": "full"}, false, "no green run of this workflow has tested"},
		"a run whose record is gone":  {nil, false, "no green run of this workflow has tested"},
		"a docs-only run (mode none)": {map[string]any{"head": sha, "tree": tree, "mode": "none"}, false, "no green run of this workflow has tested"},
	} {
		t.Run(name, func(t *testing.T) {
			res := runNightly(t, nightlyFixture(t, sha, tc.record), dir, sha)
			if tc.proven {
				assertHeld(t, res, "proven", pushURL)
				return
			}
			assertRunsNow(t, res, tc.reason)
		})
	}
}

// A record is an artifact, and an artifact expires: in two days where a
// repository caps retention there. If the record were the only proof, a quiet
// repository would run its whole suite again every time one expired. A green
// DISPATCHED run of the commit is proof that lasts: a dispatch that is not the
// nightly always runs everything, and a green nightly either ran everything or
// was held on a proof CI OK checked. So the first green nightly settles a
// commit, and every later night costs one API call.
func TestNightlyTakesAGreenDispatchedRunAsLastingProof(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	pushURL := "https://github.com/acme/demo/actions/runs/" + itoa(pushRunID)
	full := map[string]any{"head": sha, "tree": tree, "mode": "full"}
	for name, tc := range map[string]struct {
		run    map[string]any
		record map[string]any
		proven bool
	}{
		"an earlier nightly whose record expired":       {iosRun(pushRunID, sha, "workflow_dispatch", "completed", "success"), nil, true},
		"the release gate's full run":                   {iosRun(pushRunID, sha, "workflow_dispatch", "completed", "success"), full, true},
		"a push run whose record expired":               {iosRun(pushRunID, sha, "push", "completed", "success"), nil, false},
		"a pull request's run, whatever it recorded":    {iosRun(pushRunID, sha, "pull_request", "completed", "success"), full, false},
		"a dispatched run that is red":                  {iosRun(pushRunID, sha, "workflow_dispatch", "completed", "failure"), full, false},
		"a dispatched run that was cancelled":           {iosRun(pushRunID, sha, "workflow_dispatch", "completed", "cancelled"), full, false},
		"a dispatched run still going":                  {iosRun(pushRunID, sha, "workflow_dispatch", "in_progress", ""), full, false},
		"a dispatched run of another commit":            {iosRun(pushRunID, prHead, "workflow_dispatch", "completed", "success"), full, false},
		"an event this workflow does not have (a cron)": {iosRun(pushRunID, sha, "schedule", "completed", "success"), nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := nightlyFixtureOf(t, sha, tc.run, tc.record)
			res := runNightly(t, f, dir, sha)
			if !tc.proven {
				assertRunsNow(t, res, "no green run of this workflow has tested")
				return
			}
			assertHeld(t, res, "proven", pushURL)
			for _, c := range f.calls() {
				if strings.Contains(c, "/artifacts") {
					t.Errorf("a dispatched run was asked for its record (%s): that proof must not depend on an artifact", c)
				}
			}
		})
	}
}

func TestNightlyLookupFailuresRunTheFullSuite(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	runsKey := "GET /repos/acme/demo/actions/workflows/ios-ci.yml/runs?head_sha=" + sha + "&status=success&per_page=100"
	full := map[string]any{"head": sha, "tree": tree, "mode": "full"}
	for name, tc := range map[string]struct {
		breakIt func(f *fakeAPI)
		reason  string
	}{
		"no run at all":            {func(f *fakeAPI) { f.on(runsKey, "200", map[string]any{"workflow_runs": []any{}}) }, "no green run of this workflow has tested"},
		"the run list fails":       {func(f *fakeAPI) { f.on(runsKey, "500", map[string]any{"message": "boom"}) }, "returned HTTP 500"},
		"the run list is not JSON": {func(f *fakeAPI) { f.on(runsKey, "200", []byte("<html>")) }, "is not JSON"},
		// The release gate never counts a pull-request run, so neither may this.
		"the only full run is a pull request's": {func(f *fakeAPI) {
			f.on(runsKey, "200", map[string]any{"workflow_runs": []any{iosRun(pushRunID, sha, "pull_request", "completed", "success")}})
		}, "no green run of this workflow has tested"},
		"the only full run is on another commit": {func(f *fakeAPI) {
			f.on(runsKey, "200", map[string]any{"workflow_runs": []any{iosRun(pushRunID, prHead, "push", "completed", "success")}})
		}, "no green run of this workflow has tested"},
		"the only full run is red": {func(f *fakeAPI) {
			f.on(runsKey, "200", map[string]any{"workflow_runs": []any{iosRun(pushRunID, sha, "push", "completed", "failure")}})
		}, "no green run of this workflow has tested"},
	} {
		t.Run(name, func(t *testing.T) {
			f := nightlyFixture(t, sha, full)
			tc.breakIt(f)
			assertRunsNow(t, runNightly(t, f, dir, sha), tc.reason)
		})
	}
}

// Only a push to main and the nightly run are ever held or reused. A pull
// request, a dispatch that does not say it is the nightly (the release gate's
// full run) and a push elsewhere leave the step silently and run everything.
//
// The fixture is a commit the nightly WOULD find proven, so a case that took
// the nightly's path by mistake is held and fails here. `nightly` is an input,
// and only a dispatch carries inputs: the same word on any other event, or any
// value of it but exactly `true`, changes nothing.
func TestOnlyAPushAndTheNightlyAreEverHeld(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	proven := map[string]any{"head": sha, "tree": tree, "mode": "full"}
	if res := runNightly(t, nightlyFixture(t, sha, proven), dir, sha); res.outputs["hold"] != "true" {
		t.Fatalf("the fixture is not held on the nightly run, so the cases below prove nothing:\n%s", res.out)
	}
	for name, over := range map[string]map[string]string{
		"pull_request":                      {"EVENT_NAME": "pull_request", "GIT_REF": "refs/pull/7/merge"},
		"a pull request that says nightly":  {"EVENT_NAME": "pull_request", "GIT_REF": "refs/pull/7/merge", "NIGHTLY": "true"},
		"workflow_dispatch":                 {"EVENT_NAME": "workflow_dispatch"},
		"a dispatch with nightly off":       {"EVENT_NAME": "workflow_dispatch", "NIGHTLY": "false"},
		"a dispatch with nightly misspelt":  {"EVENT_NAME": "workflow_dispatch", "NIGHTLY": "True"},
		"a schedule event":                  {"EVENT_NAME": "schedule"},
		"a schedule event that says so too": {"EVENT_NAME": "schedule", "NIGHTLY": "true"},
		"push to a branch":                  {"EVENT_NAME": "push", "GIT_REF": "refs/heads/feat/x"},
		"push to a branch that says so too": {"EVENT_NAME": "push", "GIT_REF": "refs/heads/feat/x", "NIGHTLY": "true"},
	} {
		t.Run(name, func(t *testing.T) {
			f := nightlyFixture(t, sha, proven)
			res := runReuse(t, f, dir, sha, over)
			if res.outputs["hold"] != "false" || res.outputs["reuse"] != "false" {
				t.Errorf("hold=%q reuse=%q on a %s run, want both false\n%s", res.outputs["hold"], res.outputs["reuse"], name, res.out)
			}
			if res.outputs["tree"] != tree {
				t.Errorf("tree=%q, want %q: the record needs it on every run", res.outputs["tree"], tree)
			}
			if len(f.calls()) != 0 {
				t.Errorf("a %s run called the API: %v", name, f.calls())
			}
		})
	}
}

// Every Mac job skips on a hold, and nothing else does. Build (Release) is the
// only job the release_build output may skip.
func TestEveryMacJobCarriesTheHoldGuard(t *testing.T) {
	for name, cfg := range map[string]*config.Config{"solo": soloConfig(), "watch": watchProject()} {
		t.Run(name, func(t *testing.T) {
			doc := parseReuseDoc(t, cfg)
			seen := 0
			for job, j := range doc.Jobs {
				if !isMacJob(j.RunsOn) {
					if strings.Contains(j.If, holdGuard) || strings.Contains(j.If, releaseBuildGuard) {
						t.Errorf("%s is not a Mac job but carries a Mac job's guard: %s", job, j.If)
					}
					continue
				}
				seen++
				if !strings.Contains(j.If, holdGuard) {
					t.Errorf("Mac job %s has no hold guard (`%s`) in its if: %s", job, holdGuard, j.If)
				}
				if got := strings.Contains(j.If, releaseBuildGuard); got != (job == "build-release") {
					t.Errorf("Mac job %s carries the release_build guard = %v; only build-release may skip on it", job, got)
				}
			}
			if seen < 3 {
				t.Fatalf("walked %d Mac jobs, want at least lint, build-release and test", seen)
			}
			for _, out := range []string{"hold", "hold_kind", "hold_run", "reused_mode", "release_build"} {
				if doc.Jobs["changes"].Outputs[out] == "" {
					t.Errorf("the changes job does not publish %q, so every guard and record that reads it sees an empty string", out)
				}
			}
		})
	}
}

// CI OK is the required check, and a held run skips every Mac job, which reads
// as passing. So CI OK is what refuses a hold that no rule allows.
func TestCIOKRequiresAHoldToProveItself(t *testing.T) {
	agg := ciOKAggregator(t)
	for _, k := range []string{"HOLD", "HOLD_KIND", "HOLD_RUN", "NIGHTLY"} {
		if _, ok := agg.Env[k]; !ok {
			t.Fatalf("the CI OK aggregator's env does not define %s (has %v)", k, keysOf(agg.Env))
		}
	}
	// Both readers of `nightly` must read the dispatch input itself. Anything
	// else (a repository variable, a ref name) is a way to skip every Mac job
	// on a run nobody meant as the nightly.
	reuse := parseReuseDoc(t, soloConfig()).stepByID(t, "changes", "reuse")
	for who, got := range map[string]string{"CI OK": agg.Env["NIGHTLY"], "the reuse step": reuse.Env["NIGHTLY"]} {
		if got != "${{ github.event.inputs.nightly }}" {
			t.Errorf("%s reads NIGHTLY from %q, want the dispatch input", who, got)
		}
	}
	green := map[string]string{"changes": "success", "lint": "skipped", "build-release": "skipped", "test": "skipped"}
	env := func(kv ...string) map[string]string {
		m := map[string]string{"REUSE": "false", "REUSED_RUN": "", "EVENT_NAME": "push", "NIGHTLY": "", "TREE": "abc", "HOLD": "true", "HOLD_KIND": "deferred", "HOLD_RUN": prRunURL}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	for _, tc := range []struct {
		name     string
		env      map[string]string
		wantFail bool
		summary  string
	}{
		{"a deferred merge naming the PR run", env(), false, "Deferred to the nightly run"},
		{"a proven commit on the nightly run", env("EVENT_NAME", "workflow_dispatch", "NIGHTLY", "true", "HOLD_KIND", "proven"), false, "Nothing to run tonight"},
		{"no hold", env("HOLD", "false", "HOLD_KIND", "", "HOLD_RUN", ""), false, ""},
		{"a deferral naming no run", env("HOLD_RUN", ""), true, ""},
		{"a deferral on a pull request", env("EVENT_NAME", "pull_request"), true, ""},
		{"a deferral on a dispatch (the release gate's run)", env("EVENT_NAME", "workflow_dispatch"), true, ""},
		{"a deferral on the nightly run", env("EVENT_NAME", "workflow_dispatch", "NIGHTLY", "true"), true, ""},
		{"proven on a dispatch that is not the nightly (the release gate's run)", env("EVENT_NAME", "workflow_dispatch", "HOLD_KIND", "proven"), true, ""},
		{"proven on a dispatch with nightly off", env("EVENT_NAME", "workflow_dispatch", "NIGHTLY", "false", "HOLD_KIND", "proven"), true, ""},
		{"proven on a schedule event", env("EVENT_NAME", "schedule", "HOLD_KIND", "proven"), true, ""},
		{"proven on a pull request that says nightly", env("EVENT_NAME", "pull_request", "NIGHTLY", "true", "HOLD_KIND", "proven"), true, ""},
		{"a deferral on a push that says nightly", env("NIGHTLY", "true"), true, ""},
		{"proven on a push", env("HOLD_KIND", "proven"), true, ""},
		{"a hold of no kind", env("HOLD_KIND", ""), true, ""},
		{"a hold of an unknown kind", env("HOLD_KIND", "later"), true, ""},
		{"a hold together with a reuse", env("REUSE", "true", "REUSED_RUN", prRunURL), true, ""},
		{"a hold output nobody planned", env("HOLD", "maybe"), true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := needsResult.ReplaceAllStringFunc(agg.Run, func(m string) string {
				return green[needsResult.FindStringSubmatch(m)[1]]
			})
			script = changesOutput.ReplaceAllString(script, "")
			res := newFakeAPI(t).run(script, t.TempDir(), tc.env)
			if res.failed != tc.wantFail {
				t.Errorf("CI OK failed=%v, want %v\n%s", res.failed, tc.wantFail, res.out)
			}
			if tc.summary != "" && !strings.Contains(res.summary, tc.summary) {
				t.Errorf("the step summary does not say %q:\n%s", tc.summary, res.summary)
			}
		})
	}
}

// The record is what the release gate and the nightly run read. `full` must
// mean the tests AND the Release build were expected to run in this very run,
// and nothing else may say `full`.
func TestRunRecordNamesEveryWayARunTestedLess(t *testing.T) {
	doc := parseReuseDoc(t, soloConfig())
	rec := doc.stepByID(t, "ci-ok", "record")
	// The results must be the needed jobs' own, all of them, and the script's
	// floor of four must be the fewest the job can have: the path filter,
	// Lint, Build (Release) and Test.
	if got := rec.Env["NEEDS_RESULTS"]; got != "${{ join(needs.*.result, ' ') }}" {
		t.Errorf("NEEDS_RESULTS is %q, want every needed job's result", got)
	}
	if got := rec.Env["BUILD_RESULT"]; got != "${{ needs.build-release.result }}" {
		t.Errorf("BUILD_RESULT is %q, want the Release build's own result", got)
	}
	for name, cfg := range map[string]*config.Config{"solo": soloConfig(), "watch": watchProject()} {
		var jobs ciJobDoc
		if err := yaml.Unmarshal([]byte(renderIOSCI(t, cfg)), &jobs); err != nil {
			t.Fatal(err)
		}
		needs := jobNeedsList(jobs.Jobs["ci-ok"].Needs)
		want := []string{"changes", "lint", "build-release", "test"}
		if name == "watch" {
			want = append(want, "watch-test")
		}
		if !reflect.DeepEqual(needs, want) {
			t.Errorf("%s: CI OK needs %v, want %v: the record counts these results", name, needs, want)
		}
	}
	base := map[string]string{
		"PR_NUMBER": "7", "HEAD_SHA": prHead, "TREE": "abc", "CODE": "true", "XCODEPROJ": "true", "SAME_REPO": "true",
		"REUSE": "false", "REUSED_RUN": "", "REUSED_RUN_ID": "", "REUSED_MODE": "", "RELEASE_BUILD": "true",
		"HOLD": "false", "HOLD_KIND": "", "HOLD_RUN": "",
		"NEEDS_RESULTS": "success success success success", "BUILD_RESULT": "success",
	}
	const skippedMac = "success skipped skipped skipped"
	buildSkipped := []string{"RELEASE_BUILD", "false", "BUILD_RESULT", "skipped", "NEEDS_RESULTS", "success success skipped success"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want map[string]string
	}{
		{"a PR that built Release", base, map[string]string{"mode": "full"}},
		{"a PR that skipped the Release build", with(buildSkipped...), map[string]string{"mode": "tests"}},
		{"release_build unset builds, so full", with("RELEASE_BUILD", ""), map[string]string{"mode": "full"}},
		{"with a watch job, five results", with("NEEDS_RESULTS", "success success success success success"), map[string]string{"mode": "full"}},
		{"a docs-only PR is none even with release_build false", with("CODE", "false", "RELEASE_BUILD", "false", "NEEDS_RESULTS", skippedMac, "BUILD_RESULT", "skipped"), map[string]string{"mode": "none"}},
		{"a push that reused a tests-only run", with("PR_NUMBER", "", "REUSE", "true", "REUSED_RUN", prRunURL, "REUSED_RUN_ID", "101", "REUSED_MODE", "tests", "NEEDS_RESULTS", skippedMac, "BUILD_RESULT", "skipped"),
			map[string]string{"mode": "reused", "reused_mode": "tests", "reused_run": prRunURL}},
		{"a push that reused a full run", with("PR_NUMBER", "", "REUSE", "true", "REUSED_RUN", prRunURL, "REUSED_RUN_ID", "101", "REUSED_MODE", "full", "NEEDS_RESULTS", skippedMac, "BUILD_RESULT", "skipped"),
			map[string]string{"mode": "reused", "reused_mode": "full"}},
		{"a deferred merge", with("PR_NUMBER", "", "HOLD", "true", "HOLD_KIND", "deferred", "HOLD_RUN", prRunURL, "NEEDS_RESULTS", skippedMac, "BUILD_RESULT", "skipped"),
			map[string]string{"mode": "deferred", "hold_run": prRunURL}},
		{"a no-op nightly", with("PR_NUMBER", "", "HOLD", "true", "HOLD_KIND", "proven", "HOLD_RUN", prRunURL, "NEEDS_RESULTS", skippedMac, "BUILD_RESULT", "skipped"),
			map[string]string{"mode": "proven", "hold_run": prRunURL}},
		{"a hold of an unknown kind is never full", with("PR_NUMBER", "", "HOLD", "true", "HOLD_KIND", "full"), map[string]string{"mode": "none"}},

		// `full` and `tests` say what PASSED in this attempt, not what was
		// expected: a run keeps one record per attempt, so a red attempt's
		// record saying `full` could vouch for a later, green attempt that
		// tested nothing.
		{"the tests failed", with("NEEDS_RESULTS", "success success success failure"), map[string]string{"mode": "failed"}},
		{"the Release build failed", with("NEEDS_RESULTS", "success success failure success", "BUILD_RESULT", "failure"), map[string]string{"mode": "failed"}},
		{"the tests were cancelled", with("NEEDS_RESULTS", "success success success cancelled"), map[string]string{"mode": "failed"}},
		{"lint failed, so the rest was skipped", with("NEEDS_RESULTS", "success failure skipped skipped", "BUILD_RESULT", "skipped"), map[string]string{"mode": "failed"}},
		{"the watch tests failed", with("NEEDS_RESULTS", "success success success success failure"), map[string]string{"mode": "failed"}},
		{"the tests were skipped and nothing says why", with("NEEDS_RESULTS", "success success success skipped"), map[string]string{"mode": "failed"}},
		{"the Release build was skipped though the filter asked for it", with("NEEDS_RESULTS", "success success skipped success", "BUILD_RESULT", "skipped"), map[string]string{"mode": "failed"}},
		{"release_build unset and the build skipped is not tests", with("RELEASE_BUILD", "", "NEEDS_RESULTS", "success success skipped success", "BUILD_RESULT", "skipped"), map[string]string{"mode": "failed"}},
		{"a skip that is not the Release build's", with("RELEASE_BUILD", "false", "NEEDS_RESULTS", "success success success skipped"), map[string]string{"mode": "failed"}},
		{"tests failed on a PR that skipped the build", with("RELEASE_BUILD", "false", "BUILD_RESULT", "skipped", "NEEDS_RESULTS", "success success skipped failure"), map[string]string{"mode": "failed"}},
		{"the results were not read at all", with("NEEDS_RESULTS", ""), map[string]string{"mode": "failed"}},
		{"too few results to be the whole list", with("NEEDS_RESULTS", "success success"), map[string]string{"mode": "failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for k := range tc.env {
				if _, ok := rec.Env[k]; !ok {
					t.Fatalf("the record step's env does not define %s (has %v)", k, keysOf(rec.Env))
				}
			}
			tmp := t.TempDir()
			env := map[string]string{"RUNNER_TEMP": tmp}
			for k, v := range tc.env {
				env[k] = v
			}
			res := newFakeAPI(t).run(rec.Run, t.TempDir(), env)
			if res.failed {
				t.Fatalf("the record step failed:\n%s", res.out)
			}
			got := readJSONFile(t, filepath.Join(tmp, "test-selection", "test-selection.json"))
			for k, want := range tc.want {
				if s, _ := got[k].(string); s != want {
					t.Errorf("record[%q] = %v, want %q (record: %v)", k, got[k], want, got)
				}
			}
		})
	}
}

// ---- Build (Release) on a pull request ----

// prRepo makes a repository with a base commit and a head commit on top of it,
// and returns the directory and both SHAs. A nil value in head deletes the file.
func prRepo(t *testing.T, base map[string]string, head map[string]*string) (dir, baseSHA, headSHA string) {
	t.Helper()
	dir = t.TempDir()
	gittest.Init(t, dir, "-q")
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, content string) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("README.md", "demo\n")
	for name, content := range base {
		write(name, content)
	}
	git("add", "-A")
	git("commit", "-qm", "base")
	baseSHA = git("rev-parse", "HEAD")
	for name, content := range head {
		if content == nil {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
			continue
		}
		write(name, *content)
	}
	git("add", "-A")
	git("commit", "-qm", "head")
	return dir, baseSHA, git("rev-parse", "HEAD")
}

// runFilter runs the rendered path-filter step as a pull request from base to head.
func runFilter(t *testing.T, dir, event, base, head string) stepResult {
	t.Helper()
	step := parseReuseDoc(t, soloConfig()).stepByID(t, "changes", "filter")
	script := strings.NewReplacer(
		"${{ github.event_name }}", "$EVENT_NAME",
		"${{ github.event.pull_request.base.sha }}", "$BASE_SHA",
		"${{ github.event.pull_request.head.sha }}", "$HEAD_SHA",
	).Replace(step.Run)
	if m := ghExpr.FindString(script); m != "" {
		t.Fatalf("the filter step reads %s, which this test does not supply", m)
	}
	res := newFakeAPI(t).run(script, dir, map[string]string{"EVENT_NAME": event, "BASE_SHA": base, "HEAD_SHA": head})
	if res.failed {
		t.Fatalf("the filter step failed; a failed `changes` job skips every job that needs it:\n%s", res.out)
	}
	return res
}

func sp(s string) *string { return &s }

const (
	plainSwift = "import SwiftUI\n\nstruct TalkView: View {\n    var body: some View { Text(\"a\") }\n}\n"
	// A view with a DEBUG-only preview below it: the shape most view files have.
	viewWithDebugPreview = "import SwiftUI\n\nstruct TalkView: View {\n    var body: some View { Text(\"a\") }\n}\n\n#if DEBUG\n#Preview { TalkView() }\n#endif\n"
	reporter             = "func start() {\n    #if DEBUG\n    print(\"debug\")\n    #else\n    upload()\n    #endif\n}\n"
)

// The filter is an exclusion. These are the changes it may skip the Release
// build for, and every other change builds.
func TestPullRequestSkipsTheReleaseBuildOnlyWhenTheDiffCannotReachIt(t *testing.T) {
	for name, tc := range map[string]struct {
		base   map[string]string
		head   map[string]*string
		build  bool
		reason string
	}{
		// ---- skipped ----
		"Swift outside every conditional block": {
			map[string]string{"App/Views/TalkView.swift": plainSwift},
			map[string]*string{"App/Views/TalkView.swift": sp(strings.Replace(plainSwift, `"a"`, `"b"`, 1))}, false, ""},
		"a view body, with a DEBUG preview untouched below it": {
			map[string]string{"App/TalkView.swift": viewWithDebugPreview},
			map[string]*string{"App/TalkView.swift": sp(strings.Replace(viewWithDebugPreview, `"a"`, `"b"`, 1))}, false, ""},
		"Swift inside a platform-only block": {
			map[string]string{"a.swift": "#if os(iOS) && canImport(UIKit)\nlet a = 1\n#endif\n"},
			map[string]*string{"a.swift": sp("#if os(iOS) && canImport(UIKit)\nlet a = 2\n#endif\n")}, false, ""},
		"the platform half of a block that nests a DEBUG block": {
			map[string]string{"a.swift": "#if os(iOS)\nlet a = 1\n#if DEBUG\nlet d = 1\n#endif\n#endif\n"},
			map[string]*string{"a.swift": sp("#if os(iOS)\nlet a = 2\n#if DEBUG\nlet d = 1\n#endif\n#endif\n")}, false, ""},
		"a new Swift file with no conditional": {nil, map[string]*string{"New.swift": sp(plainSwift)}, false, ""},
		"a deleted Swift file with no conditional": {
			map[string]string{"Old.swift": plainSwift}, map[string]*string{"Old.swift": nil}, false, ""},
		"a string catalog and an asset": {
			map[string]string{"App/Localizable.xcstrings": "{}\n", "App/Assets.xcassets/Contents.json": "{}\n"},
			map[string]*string{"App/Localizable.xcstrings": sp("{ }\n"), "App/Assets.xcassets/Contents.json": sp("{ }\n")}, false, ""},
		"docs beside plain Swift": {
			map[string]string{"a.swift": plainSwift},
			map[string]*string{"a.swift": sp(plainSwift + "// more\n"), "docs/note.md": sp("x\n")}, false, ""},

		// ---- built: code a configuration can switch ----
		"inside #if DEBUG": {
			map[string]string{"r.swift": reporter},
			map[string]*string{"r.swift": sp(strings.Replace(reporter, `"debug"`, `"dbg"`, 1))}, true, "inside a conditional block"},
		"inside the #else of #if DEBUG (the Release-only path)": {
			map[string]string{"r.swift": reporter},
			map[string]*string{"r.swift": sp(strings.Replace(reporter, "upload()", "uploadNow()", 1))}, true, "inside a conditional block"},
		"inside #if !DEBUG": {
			map[string]string{"a.swift": "#if !DEBUG\nlet a = 1\n#endif\n"},
			map[string]*string{"a.swift": sp("#if !DEBUG\nlet a = 2\n#endif\n")}, true, "inside a conditional block"},
		"inside a custom flag's block": {
			map[string]string{"a.swift": "#if TESTFLIGHT\nlet a = 1\n#endif\n"},
			map[string]*string{"a.swift": sp("#if TESTFLIGHT\nlet a = 2\n#endif\n")}, true, "inside a conditional block"},
		"the platform branch of a chain that also tests DEBUG": {
			map[string]string{"a.swift": "#if os(macOS)\nlet a = 1\n#elseif DEBUG\nlet a = 2\n#else\nlet a = 3\n#endif\n"},
			map[string]*string{"a.swift": sp("#if os(macOS)\nlet a = 9\n#elseif DEBUG\nlet a = 2\n#else\nlet a = 3\n#endif\n")}, true, "inside a conditional block"},
		"a DEBUG block nested in a platform block": {
			map[string]string{"a.swift": "#if os(iOS)\nlet a = 1\n#if DEBUG\nlet d = 1\n#endif\n#endif\n"},
			map[string]*string{"a.swift": sp("#if os(iOS)\nlet a = 1\n#if DEBUG\nlet d = 2\n#endif\n#endif\n")}, true, "inside a conditional block"},
		"a new #if DEBUG around existing code": {
			map[string]string{"a.swift": "let a = 1\nlet b = 2\n"},
			map[string]*string{"a.swift": sp("#if DEBUG\nlet a = 1\n#endif\nlet b = 2\n")}, true, "inside a conditional block"},
		"a removed #if DEBUG, its code kept": {
			map[string]string{"a.swift": "#if DEBUG\nlet a = 1\n#endif\nlet b = 2\n"},
			map[string]*string{"a.swift": sp("let a = 1\nlet b = 2\n")}, true, "inside a conditional block"},
		"a new Swift file with a DEBUG block": {nil, map[string]*string{"New.swift": sp(viewWithDebugPreview)}, true, "inside a conditional block"},
		"a deleted Swift file with a DEBUG block": {
			map[string]string{"Old.swift": viewWithDebugPreview}, map[string]*string{"Old.swift": nil}, true, "inside a conditional block"},
		// Test builds for the simulator and Build (Release) is the only device
		// build a pull request gets, so these two switch code exactly as DEBUG
		// does: nothing else on the pull request compiles the other branch.
		"the device branch of #if targetEnvironment(simulator)": {
			map[string]string{"a.swift": "#if targetEnvironment(simulator)\nlet a = 1\n#else\nlet a = 2\n#endif\n"},
			map[string]*string{"a.swift": sp("#if targetEnvironment(simulator)\nlet a = 1\n#else\nlet a = missing()\n#endif\n")}, true, "inside a conditional block"},
		"inside #if !targetEnvironment(simulator)": {
			map[string]string{"a.swift": "#if !targetEnvironment(simulator)\nlet a = 1\n#endif\n"},
			map[string]*string{"a.swift": sp("#if !targetEnvironment(simulator)\nlet a = 2\n#endif\n")}, true, "inside a conditional block"},
		"inside #if arch(arm64)": {
			map[string]string{"a.swift": "#if arch(arm64)\nlet a = 1\n#endif\n"},
			map[string]*string{"a.swift": sp("#if arch(arm64)\nlet a = 2\n#endif\n")}, true, "inside a conditional block"},
		"a platform test joined to a simulator test": {
			map[string]string{"a.swift": "#if os(iOS) && targetEnvironment(simulator)\nlet a = 1\n#endif\n"},
			map[string]*string{"a.swift": sp("#if os(iOS) && targetEnvironment(simulator)\nlet a = 2\n#endif\n")}, true, "inside a conditional block"},
		"an #if that never closes": {
			map[string]string{"a.swift": "let a = 1\n"},
			map[string]*string{"a.swift": sp("let a = 2\n#if os(iOS)\nlet b = 1\n")}, true, "could not be read"},

		// ---- built: anything that is not plain Swift, a doc or a catalog ----
		"project.yml":               {nil, map[string]*string{"App/project.yml": sp("name: x\n")}, true, "project.yml is not a Swift source"},
		"an xcconfig":               {nil, map[string]*string{"Config/Release.xcconfig": sp("A = 1\n")}, true, "is not a Swift source"},
		"the pbxproj":               {nil, map[string]*string{"Demo.xcodeproj/project.pbxproj": sp("x\n")}, true, "is not a Swift source"},
		"Package.swift":             {nil, map[string]*string{"Packages/Core/Package.swift": sp("// swift-tools-version: 6.0\n")}, true, "is a package manifest"},
		"a versioned manifest":      {nil, map[string]*string{"Packages/Core/Package@swift-6.0.swift": sp("// swift-tools-version: 6.0\n")}, true, "is a package manifest"},
		"a versioned root manifest": {nil, map[string]*string{"Package@swift-5.9.swift": sp("// swift-tools-version: 5.9\n")}, true, "is a package manifest"},
		"Package.resolved":          {nil, map[string]*string{"Package.resolved": sp("{}\n")}, true, "is not a Swift source"},
		"a workflow":                {nil, map[string]*string{".github/workflows/ios-ci.yml": sp("name: x\n")}, true, "is not a Swift source"},
		"a script":                  {nil, map[string]*string{"scripts/build.sh": sp("#!/bin/sh\n")}, true, "is not a Swift source"},
		"an Info.plist":             {nil, map[string]*string{"App/Info.plist": sp("<plist/>\n")}, true, "is not a Swift source"},
		"a file type nobody listed": {nil, map[string]*string{"App/Resources/data.json": sp("{}\n")}, true, "is not a Swift source"},
		"plain Swift beside a project file": {
			map[string]string{"a.swift": plainSwift},
			map[string]*string{"a.swift": sp(plainSwift + "// more\n"), "App/project.yml": sp("name: x\n")}, true, "is not a Swift source"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, base, head := prRepo(t, tc.base, tc.head)
			res := runFilter(t, dir, "pull_request", base, head)
			want := "false"
			if tc.build {
				want = "true"
			}
			if res.outputs["release_build"] != want {
				t.Fatalf("release_build=%q, want %q\n%s", res.outputs["release_build"], want, res.out)
			}
			if tc.build && !strings.Contains(res.out, tc.reason) {
				t.Errorf("the Release build runs, but not because %q:\n%s", tc.reason, res.out)
			}
			if res.outputs["code"] != "true" {
				t.Errorf("code=%q: every case here changes a non-doc file, so the tests must run", res.outputs["code"])
			}
		})
	}
}

// The mistake this filter must not repeat: one project's Release build was
// gated on a `Views/` directory its views did not live in, so it skipped for
// months. Nothing here reads a directory name, so the same change gets the
// same answer wherever the file lives.
func TestReleaseBuildFilterDoesNotDependOnTheLayout(t *testing.T) {
	for _, path := range []string{
		"TalkView.swift", "ios/App/Features/Talk/TalkView.swift", "Sources/Views/TalkView.swift", "App/Dir With Space/TalkView.swift",
	} {
		t.Run(path, func(t *testing.T) {
			dir, base, head := prRepo(t, map[string]string{path: reporter},
				map[string]*string{path: sp(strings.Replace(reporter, "upload()", "uploadNow()", 1))})
			if got := runFilter(t, dir, "pull_request", base, head).outputs["release_build"]; got != "true" {
				t.Errorf("release_build=%q for a Release-only change at %s, want true", got, path)
			}
			dir, base, head = prRepo(t, map[string]string{path: viewWithDebugPreview},
				map[string]*string{path: sp(strings.Replace(viewWithDebugPreview, `"a"`, `"b"`, 1))})
			if got := runFilter(t, dir, "pull_request", base, head).outputs["release_build"]; got != "false" {
				t.Errorf("release_build=%q for a change outside the DEBUG block at %s, want false", got, path)
			}
		})
	}
}

// Only a pull request may skip the Release build. A push that runs at all, the
// release gate's dispatched run and the nightly run are the runs that prove a
// commit, so they always build it.
func TestOnlyAPullRequestMaySkipTheReleaseBuild(t *testing.T) {
	dir, base, head := prRepo(t, map[string]string{"a.swift": plainSwift}, map[string]*string{"a.swift": sp(plainSwift + "// more\n")})
	for _, event := range []string{"push", "workflow_dispatch", "schedule"} {
		if got := runFilter(t, dir, event, base, head).outputs["release_build"]; got != "true" {
			t.Errorf("release_build=%q on a %s run, want true", got, event)
		}
	}
	if got := runFilter(t, dir, "pull_request", base, head).outputs["release_build"]; got != "false" {
		t.Fatalf("release_build=%q on the pull request, want false: the fixture proves nothing", got)
	}
}

// A diff the step cannot read builds. The base commit here does not exist.
func TestReleaseBuildFilterBuildsWhenItCannotReadTheDiff(t *testing.T) {
	dir, _, head := prRepo(t, map[string]string{"a.swift": plainSwift}, map[string]*string{"a.swift": sp(plainSwift + "// more\n")})
	step := parseReuseDoc(t, soloConfig()).stepByID(t, "changes", "filter")
	i := strings.Index(step.Run, "conditional_lines='")
	if i < 0 {
		t.Fatal("the filter step no longer defines conditional_lines; this test reads the wrong script")
	}
	script := "base=0000000000000000000000000000000000000001\nhead=" + head + "\n" + step.Run[i:]
	res := newFakeAPI(t).run(script, dir, nil)
	if res.failed || res.outputs["release_build"] != "true" {
		t.Fatalf("failed=%v release_build=%q, want a passing step that builds\n%s", res.failed, res.outputs["release_build"], res.out)
	}
	if !strings.Contains(res.out, "merge base of this pull request could not be read") {
		t.Errorf("the log does not say why it builds:\n%s", res.out)
	}
}

func readJSONFile(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the step wrote no %s: %v", filepath.Base(path), err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("%s is not JSON: %v\n%s", filepath.Base(path), err, data)
	}
	return m
}
