package shipped

import (
	"strings"
	"testing"
)

// The release gate is the safety net under the lighter-CI rules. iOS CI now has
// three ways to be green on a commit with less than a full run behind it, and a
// release of that commit must refuse each one, start a full run (the tests AND
// the Release build) of the exact commit, and ship only if that run is green.
//
// Every fixture here starts from noIOSRunFixture, which carries the dispatch
// and a FULL, green dispatched run, and then adds the green-but-not-full run
// under test. So "released" in these tests always means: refused what was
// there, dispatched, and accepted the dispatched run.

// withGreenPushRun adds a green push run of iOS CI on sha whose record is
// `record`, the way the gate finds it: through CI OK's check suite.
func withGreenPushRun(t *testing.T, f *fakeAPI, sha string, record map[string]any) {
	t.Helper()
	run := iosRun(pushRunID, sha, "push", "completed", "success")
	f.on("GET /repos/acme/demo/commits/"+sha+"/check-runs?per_page=100", "200", checkRuns(sha, 900))
	f.on("GET /repos/acme/demo/actions/runs?check_suite_id=900", "200", map[string]any{"workflow_runs": []any{run}})
	greenRun(f, run)
	recordFor(t, f, pushRunID, record)
	f.on("GET /repos/acme/demo/actions/workflows/ios-ci.yml/runs?head_sha="+sha+"&per_page=100", "200",
		map[string]any{"workflow_runs": []any{run}})
}

// assertDispatchedThenReleased asserts the gate refused what it found for the
// given reason, started its own full run, and released on that run.
func assertDispatchedThenReleased(t *testing.T, f *fakeAPI, res stepResult, refusal string) {
	t.Helper()
	assertReleased(t, res)
	if !dispatched(f) {
		t.Fatalf("the release went through WITHOUT a full run of its own: nothing was dispatched\n%s", res.out)
	}
	if !strings.Contains(res.out, refusal) {
		t.Errorf("the gate dispatched, but not because %q:\n%s", refusal, res.out)
	}
	if !strings.Contains(res.out, "Accepted the dispatched iOS CI run "+itoa(dispatchID)) {
		t.Errorf("the gate did not say it accepted the run it dispatched:\n%s", res.out)
	}
}

// "PR skipped the Release build": the pull request ran the tests only, the push
// to main reused that run for the same tree, and everything is green. No run
// has built Release on this commit, so the gate starts one.
func TestReleaseStartsAFullRunWhenThePRSkippedTheReleaseBuild(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	f := noIOSRunFixture(t, sha, tree)
	withGreenPushRun(t, f, sha, map[string]any{
		"pr": nil, "head": sha, "tree": tree, "mode": "reused", "reused_run": prRunURL, "reused_run_id": 101, "reused_mode": "tests",
	})
	greenRun(f, iosRun(101, prHead, "pull_request", "completed", "success"))
	recordFor(t, f, 101, map[string]any{"pr": 7, "head": prHead, "tree": tree, "mode": "tests"})
	assertDispatchedThenReleased(t, f, runProvenance(t, f, dir, sha, nil), "which ran mode 'tests', not FULL")
}

// The push record's own word is not enough: a reuse that CLAIMS the reused run
// was full is checked against that run's record, which says it skipped the
// Release build.
func TestReleaseDoesNotTakeAReusesWordThatTheRunWasFull(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	f := noIOSRunFixture(t, sha, tree)
	withGreenPushRun(t, f, sha, map[string]any{
		"pr": nil, "head": sha, "tree": tree, "mode": "reused", "reused_run": prRunURL, "reused_run_id": 101, "reused_mode": "full",
	})
	greenRun(f, iosRun(101, prHead, "pull_request", "completed", "success"))
	recordFor(t, f, 101, map[string]any{"pr": 7, "head": prHead, "tree": tree, "mode": "tests"})
	assertDispatchedThenReleased(t, f, runProvenance(t, f, dir, sha, nil), "which ran mode 'tests', not FULL")
}

// "Main moved": the merge's tree differs from the tree the pull request tested,
// so the push run deferred to the nightly run and ran nothing. It is green, and
// it proves nothing.
func TestReleaseStartsAFullRunWhenMainMoved(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	f := noIOSRunFixture(t, sha, tree)
	withGreenPushRun(t, f, sha, map[string]any{"pr": nil, "head": sha, "tree": tree, "mode": "deferred", "hold_run": prRunURL})
	assertDispatchedThenReleased(t, f, runProvenance(t, f, dir, sha, nil), "ran mode 'deferred', and only a FULL run proves a release")
}

// A nightly run that found the commit already proven ran nothing itself. Alone
// on a commit it proves nothing either.
func TestReleaseStartsAFullRunWhenTheOnlyRunIsANoOpNightly(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	f := noIOSRunFixture(t, sha, tree)
	withGreenPushRun(t, f, sha, map[string]any{"pr": nil, "head": sha, "tree": tree, "mode": "proven", "hold_run": prRunURL})
	run := iosRun(pushRunID, sha, "workflow_dispatch", "completed", "success")
	f.on("GET /repos/acme/demo/actions/runs?check_suite_id=900", "200", map[string]any{"workflow_runs": []any{run}})
	greenRun(f, run)
	assertDispatchedThenReleased(t, f, runProvenance(t, f, dir, sha, nil), "ran mode 'proven', and only a FULL run proves a release")
}

// None of the three may go through when the gate cannot start its own run: the
// refusal is what stands, and the release is blocked.
func TestReleaseIsBlockedWhenItCannotStartTheFullRunItNeeds(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	for name, record := range map[string]map[string]any{
		"PR skipped the Release build": {"pr": nil, "head": sha, "tree": tree, "mode": "reused", "reused_run": prRunURL, "reused_run_id": 101},
		"main moved":                   {"pr": nil, "head": sha, "tree": tree, "mode": "deferred"},
		"a tests-only push record":     {"pr": nil, "head": sha, "tree": tree, "mode": "tests"},
	} {
		t.Run(name, func(t *testing.T) {
			f := noIOSRunFixture(t, sha, tree)
			withGreenPushRun(t, f, sha, record)
			greenRun(f, iosRun(101, prHead, "pull_request", "completed", "success"))
			recordFor(t, f, 101, map[string]any{"pr": 7, "head": prHead, "tree": tree, "mode": "tests"})
			f.on("POST /repos/acme/demo/actions/workflows/ios-ci.yml/dispatches", "403", map[string]any{"message": "Resource not accessible"})
			assertBlocked(t, runProvenance(t, f, dir, sha, nil), "dispatching one on refs/tags/v1.2.3 failed")
		})
	}
}

// And when the full run the gate started is red, the release is blocked: a
// Release build that fails on the exact commit is the break the pull request
// was allowed to skip past.
func TestReleaseIsBlockedWhenTheFullRunItStartedFails(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	f := noIOSRunFixture(t, sha, tree)
	withGreenPushRun(t, f, sha, map[string]any{"pr": nil, "head": sha, "tree": tree, "mode": "deferred"})
	failed := iosRun(dispatchID, sha, "workflow_dispatch", "completed", "failure")
	failed["display_title"] = "iOS CI provenance @@NONCE@@"
	f.on("GET /repos/acme/demo/actions/workflows/ios-ci.yml/runs?event=workflow_dispatch&created=*", "200",
		map[string]any{"workflow_runs": []any{failed}})
	f.seq("GET /repos/acme/demo/actions/runs/"+itoa(dispatchID), failed, failed)
	assertBlocked(t, runProvenance(t, f, dir, sha, nil), "is completed/failure")
}

// The nightly run is a full run of main's head commit, so a release of that
// commit the next morning needs no run of its own. It is a dispatched run: the
// nightly workflow starts it, and it carries no dispatch id of the gate's.
func TestReleaseAcceptsTheNightlyFullRun(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	f := fullPushFixture(t, sha, tree)
	run := iosRun(pushRunID, sha, "workflow_dispatch", "completed", "success")
	run["display_title"] = "iOS CI nightly"
	f.on("GET /repos/acme/demo/actions/runs?check_suite_id=900", "200", map[string]any{"workflow_runs": []any{run}})
	greenRun(f, run)
	f.on("GET /repos/acme/demo/actions/workflows/ios-ci.yml/runs?head_sha="+sha+"&per_page=100", "200",
		map[string]any{"workflow_runs": []any{run}})
	assertReleased(t, runProvenance(t, f, dir, sha, nil))
	if dispatched(f) {
		t.Error("the gate dispatched a run although the nightly run already tested this commit in full")
	}
}

// A red nightly on the commit blocks the release without a dispatch: a fresh
// green run must not launder it.
func TestReleaseRefusesARedNightlyWithoutDispatching(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	f := noIOSRunFixture(t, sha, tree)
	f.on("GET /repos/acme/demo/actions/workflows/ios-ci.yml/runs?head_sha="+sha+"&per_page=100", "200",
		map[string]any{"workflow_runs": []any{iosRun(pushRunID, sha, "workflow_dispatch", "completed", "failure")}})
	assertBlocked(t, runProvenance(t, f, dir, sha, nil), "its iOS CI runs are not all green")
	if dispatched(f) {
		t.Error("the gate dispatched a fresh run over a red nightly")
	}
}

// iOS CI has no timer of its own (the nightly workflow dispatches it), so a
// `schedule` run of it can only come from a copy somebody edited. The gate
// knows three kinds of run and does not guess at a fourth: it starts its own.
func TestReleaseDoesNotCountAScheduleRun(t *testing.T) {
	dir, sha, tree := commitRepo(t)
	f := noIOSRunFixture(t, sha, tree)
	withGreenPushRun(t, f, sha, map[string]any{"pr": nil, "head": sha, "tree": tree, "mode": "full"})
	run := iosRun(pushRunID, sha, "schedule", "completed", "success")
	f.on("GET /repos/acme/demo/actions/runs?check_suite_id=900", "200", map[string]any{"workflow_runs": []any{run}})
	greenRun(f, run)
	f.on("GET /repos/acme/demo/actions/workflows/ios-ci.yml/runs?head_sha="+sha+"&per_page=100", "200",
		map[string]any{"workflow_runs": []any{run}})
	assertDispatchedThenReleased(t, f, runProvenance(t, f, dir, sha, nil), "is a schedule run, which cannot prove this release")
}
