package shipped

// profiles/ios/workflows/nightly.yml is the timer for iOS CI's nightly run.
// It exists as a workflow of its own for one reason: a retired project stops
// receiving every workflow that has a `schedule` trigger (internal/retire), and
// it must keep its pull-request checks. So the timer cannot live in ci.yml.
//
// What has to stay true, and is pinned here:
//   - ci.yml has no timer and the nightly workflow has nothing else, so
//     retirement takes the timer and only the timer;
//   - the nightly workflow spends no Mac time and checks nothing out;
//   - it starts the run iOS CI actually treats as the nightly (the input it
//     sends is the input ci.yml declares and reads);
//   - a night that starts nothing is red.

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const nightlyWorkflow = "nightly.yml"

// nightlyDoc is the part of a rendered workflow these tests read.
type nightlyDoc struct {
	On          map[string]yaml.Node `yaml:"on"`
	Permissions map[string]string    `yaml:"permissions"`
	Jobs        map[string]struct {
		RunsOn      yaml.Node         `yaml:"runs-on"`
		Timeout     int               `yaml:"timeout-minutes"`
		Permissions map[string]string `yaml:"permissions"`
		Steps       []struct {
			Name string            `yaml:"name"`
			Uses string            `yaml:"uses"`
			Env  map[string]string `yaml:"env"`
			Run  string            `yaml:"run"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func parseNightlyDoc(t *testing.T, name string) nightlyDoc {
	t.Helper()
	var doc nightlyDoc
	if err := yaml.Unmarshal([]byte(renderIOSWorkflow(t, name, soloConfig(), "")), &doc); err != nil {
		t.Fatalf("rendered %s is not valid YAML: %v", name, err)
	}
	return doc
}

func triggersOf(doc nightlyDoc) []string {
	var out []string
	for k := range doc.On {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// The timer and the checks are in different files, and each file has only its
// own half. Retirement reads `schedule` off the content, so this is the whole
// of what keeps a retired project's pull-request checks in place.
func TestTheNightlyTimerLivesApartFromThePullRequestChecks(t *testing.T) {
	ci := parseNightlyDoc(t, "ci.yml")
	if got, want := triggersOf(ci), []string{"pull_request", "push", "workflow_dispatch"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ci.yml is triggered by %v, want %v: a timer here takes a retired project's pull-request checks away with it", got, want)
	}
	nightly := parseNightlyDoc(t, nightlyWorkflow)
	if got, want := triggersOf(nightly), []string{"schedule", "workflow_dispatch"}; !reflect.DeepEqual(got, want) {
		t.Errorf("%s is triggered by %v, want %v: it must never run on a pull request or a push", nightlyWorkflow, got, want)
	}
	var crons []struct {
		Cron string `yaml:"cron"`
	}
	sched := nightly.On["schedule"]
	if err := sched.Decode(&crons); err != nil || len(crons) != 1 || crons[0].Cron == "" {
		t.Fatalf("%s must carry exactly one cron line (got %v, err %v): two timers are two full runs a night", nightlyWorkflow, crons, err)
	}
}

// One job, on the free Linux role, that checks nothing out and may do exactly
// one thing with its token: start a workflow.
func TestTheNightlyWorkflowSpendsNoMacTimeAndHoldsOnePermission(t *testing.T) {
	doc := parseNightlyDoc(t, nightlyWorkflow)
	if !reflect.DeepEqual(doc.Permissions, map[string]string{"contents": "read"}) {
		t.Errorf("workflow permissions = %v, want contents: read only", doc.Permissions)
	}
	if len(doc.Jobs) != 1 {
		t.Fatalf("%s has %d jobs, want 1", nightlyWorkflow, len(doc.Jobs))
	}
	for id, j := range doc.Jobs {
		if got := jobRunsOnList(j.RunsOn); !reflect.DeepEqual(got, piGate) {
			t.Errorf("job %s runs on %v, want %v: the timer must not take a Mac or a billed runner", id, got, piGate)
		}
		if !reflect.DeepEqual(j.Permissions, map[string]string{"actions": "write"}) {
			t.Errorf("job %s permissions = %v, want actions: write only", id, j.Permissions)
		}
		if j.Timeout < 1 || j.Timeout > 5 {
			t.Errorf("job %s timeout-minutes = %d, want 1 to 5: it makes one API call", id, j.Timeout)
		}
		if len(j.Steps) != 1 {
			t.Fatalf("job %s has %d steps, want the one dispatch step", id, len(j.Steps))
		}
		if j.Steps[0].Uses != "" {
			t.Errorf("job %s uses %s: it must not check out or run anything but its own script", id, j.Steps[0].Uses)
		}
	}
}

// nightlyStep is the dispatch step's script and env.
func nightlyStep(t *testing.T) (run string, env map[string]string) {
	t.Helper()
	doc := parseNightlyDoc(t, nightlyWorkflow)
	for _, j := range doc.Jobs {
		return j.Steps[0].Run, j.Steps[0].Env
	}
	t.Fatalf("%s has no job", nightlyWorkflow)
	return "", nil
}

const (
	nightlySHA          = "1111111111111111111111111111111111111111"
	nightlyRunsKey      = "GET /repos/acme/demo/actions/workflows/ios-ci.yml/runs?head_sha=" + nightlySHA + "&per_page=100"
	nightlyRunsCall     = "GET_/repos/acme/demo/actions/workflows/ios-ci.yml/runs?head_sha=" + nightlySHA + "&per_page=100"
	nightlyDispatchCall = "POST_/repos/acme/demo/actions/workflows/ios-ci.yml/dispatches"
)

// quietNight is a fake API on which no run of the commit is still going.
func quietNight(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.on(nightlyRunsKey, "200", map[string]any{"workflow_runs": []any{
		iosRun(pushRunID, nightlySHA, "push", "completed", "success"),
	}})
	return f
}

// runNightlyDispatch runs the step against the fake API. The backoffs are zero
// and the API bound short, so a retry costs nothing here.
func runNightlyDispatch(t *testing.T, f *fakeAPI, overrides map[string]string) stepResult {
	t.Helper()
	run, declared := nightlyStep(t)
	env := map[string]string{
		"GH_TOKEN": "fake-token",
		"REPO":     fakeRepo,
		"GIT_REF":  "refs/heads/trunk",
		"SHA":      nightlySHA,
		"API_URL":  "https://api.test",
	}
	for k, v := range overrides {
		env[k] = v
	}
	for k := range env {
		if _, ok := declared[k]; !ok {
			t.Fatalf("the dispatch step's env does not define %s (has %v)", k, keysOf(declared))
		}
	}
	env["NIGHTLY_API_TIMEOUT"] = "2"
	env["NIGHTLY_BACKOFF_1"] = "0"
	env["NIGHTLY_BACKOFF_2"] = "0"
	return f.run(run, t.TempDir(), env)
}

func countCalls(f *fakeAPI, call string) int {
	n := 0
	for _, c := range f.calls() {
		if c == call {
			n++
		}
	}
	return n
}

// The run it starts must be the run iOS CI treats as the nightly. The input
// the step sends is read back out of the request and checked against what
// ci.yml declares and what its two readers compare with, so renaming either
// side alone fails here instead of turning every nightly into a run that is
// refused (HTTP 422) or, worse, one that silently is not the nightly.
func TestTheNightlyStartsTheRunIOSCITreatsAsTheNightly(t *testing.T) {
	f := quietNight(t)
	f.on("POST /repos/acme/demo/actions/workflows/ios-ci.yml/dispatches", "204", nil)
	res := runNightlyDispatch(t, f, nil)
	if res.failed {
		t.Fatalf("the dispatch step failed on a 204:\n%s", res.out)
	}
	if got := f.calls(); !reflect.DeepEqual(got, []string{nightlyRunsCall, nightlyDispatchCall}) {
		t.Fatalf("calls = %v, want one look at this commit's runs and one dispatch of ios-ci.yml", got)
	}
	var body struct {
		Ref    string            `json:"ref"`
		Inputs map[string]string `json:"inputs"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(f.fields())), &body); err != nil {
		t.Fatalf("the request body is not one JSON object: %v\n%s", err, f.fields())
	}
	if body.Ref != "refs/heads/trunk" {
		t.Errorf("dispatched on %q, want the ref this run is on (on a schedule, the default branch)", body.Ref)
	}
	if !reflect.DeepEqual(body.Inputs, map[string]string{"nightly": "true"}) {
		t.Errorf("inputs = %v, want only nightly=true", body.Inputs)
	}
	if !strings.Contains(res.summary, "Started iOS CI's nightly run on refs/heads/trunk") {
		t.Errorf("the step summary does not say what was started:\n%s", res.summary)
	}
	_, declared := nightlyStep(t)
	if declared["GIT_REF"] != "${{ github.ref }}" {
		t.Errorf("GIT_REF is %q, want ${{ github.ref }}: a scheduled run is on the default branch, whatever it is called", declared["GIT_REF"])
	}
	if declared["SHA"] != "${{ github.sha }}" {
		t.Errorf("SHA is %q, want ${{ github.sha }}: the commit whose runs are looked at must be the one the nightly would test", declared["SHA"])
	}

	// The other side: ci.yml declares that input, and reads exactly it.
	var ci struct {
		On struct {
			Dispatch struct {
				Inputs map[string]struct {
					Type     string `yaml:"type"`
					Required bool   `yaml:"required"`
					Default  any    `yaml:"default"`
				} `yaml:"inputs"`
			} `yaml:"workflow_dispatch"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal([]byte(renderIOSCI(t, soloConfig())), &ci); err != nil {
		t.Fatal(err)
	}
	for name := range body.Inputs {
		in, ok := ci.On.Dispatch.Inputs[name]
		if !ok {
			t.Fatalf("the nightly sends input %q, which ci.yml does not declare (has %v): GitHub refuses the dispatch", name, ci.On.Dispatch.Inputs)
		}
		if in.Required || in.Default != false {
			t.Errorf("ci.yml's %q input is required=%v default=%v, want optional and off: the release gate dispatches without it", name, in.Required, in.Default)
		}
	}
	reuse := parseReuseDoc(t, soloConfig()).stepByID(t, "changes", "reuse")
	if got := reuse.Env["NIGHTLY"]; got != "${{ github.event.inputs.nightly }}" {
		t.Errorf("the reuse step reads NIGHTLY from %q, not from the input the nightly sends", got)
	}
	if !strings.Contains(reuse.Run, `[ "${NIGHTLY:-}" = `+body.Inputs["nightly"]+` ]`) {
		t.Errorf("the reuse step does not compare NIGHTLY with %q, the value the nightly sends", body.Inputs["nightly"])
	}
}

// A ref name may hold a quote. The body is still one JSON object naming it.
func TestTheNightlyRequestSurvivesAnAwkwardRefName(t *testing.T) {
	f := quietNight(t)
	f.on("POST /repos/acme/demo/actions/workflows/ios-ci.yml/dispatches", "204", nil)
	const ref = `refs/heads/a"b,{c}`
	res := runNightlyDispatch(t, f, map[string]string{"GIT_REF": ref})
	if res.failed {
		t.Fatalf("the dispatch step failed:\n%s", res.out)
	}
	var body struct {
		Ref string `json:"ref"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(f.fields())), &body); err != nil || body.Ref != ref {
		t.Fatalf("ref = %q (err %v), want %q\n%s", body.Ref, err, ref, f.fields())
	}
}

// A night that starts nothing is red and says why. Only a 5xx or no answer is
// tried again, three times in all; a refusal is not retried.
func TestANightThatStartsNothingIsRed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   string
		env      map[string]string
		wantFail bool
		posts    int
		says     string
	}{
		{"started at once", "204", nil, false, 1, "attempt 1"},
		{"a 502, then started", "502|204", nil, false, 2, "attempt 2"},
		{"two 5xx, then started", "500|503|204", nil, false, 3, "attempt 3"},
		{"no answer in time, then started", "HANG|204", nil, false, 2, "no answer within 2s"},
		{"a connection that fails, then started", "EXIT7|204", nil, false, 2, "curl exit 7"},
		{"an empty answer, then started", "ERR:reset|204", nil, false, 2, "HTTP 000"},
		{"three 5xx", "500|500|500|204", nil, true, 3, "failed after 3 attempt(s): HTTP 500"},
		{"no ios-ci.yml on the ref", "404", nil, true, 1, "has no ios-ci.yml on refs/heads/trunk"},
		{"an ios-ci.yml without the input", "422", nil, true, 1, "does not accept the 'nightly' input"},
		{"a token that may not start workflows", "403", nil, true, 1, "HTTP 403"},
		{"a redirect is not a start", "302", nil, true, 1, "HTTP 302"},
		{"no ref to test", "204", map[string]string{"GIT_REF": ""}, true, 0, "names no ref"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := quietNight(t)
			f.on("POST /repos/acme/demo/actions/workflows/ios-ci.yml/dispatches", tc.status, map[string]any{"message": "from the API"})
			res := runNightlyDispatch(t, f, tc.env)
			if res.failed != tc.wantFail {
				t.Fatalf("failed=%v, want %v\n%s", res.failed, tc.wantFail, res.out)
			}
			if got := countCalls(f, nightlyDispatchCall); got != tc.posts {
				t.Errorf("%d dispatch attempts, want %d\n%s", got, tc.posts, res.out)
			}
			if !strings.Contains(res.out, tc.says) {
				t.Errorf("the output does not say %q:\n%s", tc.says, res.out)
			}
			if tc.wantFail && !strings.Contains(res.out, "::error title=Nightly run not started::") {
				t.Errorf("a night that started nothing must say so as an error annotation:\n%s", res.out)
			}
			if tc.wantFail && strings.Contains(res.summary, "Started") {
				t.Errorf("the summary claims a start on a failed night:\n%s", res.summary)
			}
		})
	}
}

// The nightly run has a concurrency group of its own, so nothing makes it wait
// for a push or dispatched run of the same commit. The timer does not start it
// while one is still going: that run decides, and testing the same commit
// beside it would be the repeat this workflow exists to remove. Anything the
// look cannot settle starts the nightly.
func TestTheNightlyDoesNotStartBesideARunOfTheSameCommit(t *testing.T) {
	other := "2222222222222222222222222222222222222222"
	done := iosRun(pushRunID, nightlySHA, "push", "completed", "success")
	for _, tc := range []struct {
		name   string
		status string
		runs   any
		starts bool
	}{
		{"a push run of this commit still running", "200", []any{iosRun(7, nightlySHA, "push", "in_progress", "")}, false},
		{"a dispatched run of this commit still queued", "200", []any{done, iosRun(7, nightlySHA, "workflow_dispatch", "queued", "")}, false},
		{"a run of this commit waiting on a runner", "200", []any{iosRun(7, nightlySHA, "push", "waiting", "")}, false},
		{"every run of this commit finished, green or red", "200", []any{done, iosRun(7, nightlySHA, "push", "completed", "failure")}, true},
		{"no run of this commit at all", "200", []any{}, true},
		{"only a pull request's run is going", "200", []any{iosRun(7, nightlySHA, "pull_request", "in_progress", "")}, true},
		{"a run of another commit is going", "200", []any{iosRun(7, other, "push", "in_progress", "")}, true},
		{"the list fails", "500", []any{}, true},
		{"the list is refused", "403", []any{}, true},
		{"the list does not answer", "HANG", []any{}, true},
		{"the list is not JSON", "200", "<html>", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI(t)
			if s, ok := tc.runs.(string); ok {
				f.on(nightlyRunsKey, tc.status, s)
			} else {
				f.on(nightlyRunsKey, tc.status, map[string]any{"workflow_runs": tc.runs})
			}
			f.on("POST /repos/acme/demo/actions/workflows/ios-ci.yml/dispatches", "204", nil)
			res := runNightlyDispatch(t, f, nil)
			if res.failed {
				t.Fatalf("the step failed; a night that starts nothing for a good reason is not red:\n%s", res.out)
			}
			if got := countCalls(f, nightlyDispatchCall) == 1; got != tc.starts {
				t.Fatalf("started=%v, want %v\n%s", got, tc.starts, res.out)
			}
			if !tc.starts && !strings.Contains(res.summary, "Not started tonight") {
				t.Errorf("the summary does not say why nothing was started:\n%s", res.summary)
			}
			if !tc.starts && !strings.Contains(res.out, "https://github.com/acme/demo/actions/runs/7") {
				t.Errorf("the output does not name the run that is still going:\n%s", res.out)
			}
		})
	}
}

// The nightly run must not share the default branch's concurrency group:
// GitHub keeps one pending run per group, so a merge during a long nightly
// would wait behind it and a second merge would cancel the first one's run.
// For the same reason the nightly group names the ref: a nightly run started
// by hand on another branch would otherwise replace the default branch's
// pending one.
func TestTheNightlyRunHasItsOwnConcurrencyGroup(t *testing.T) {
	var doc struct {
		Concurrency struct {
			Group  string `yaml:"group"`
			Cancel string `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
	}
	if err := yaml.Unmarshal([]byte(renderIOSCI(t, soloConfig())), &doc); err != nil {
		t.Fatal(err)
	}
	const want = "${{ github.workflow }}-${{ github.event.inputs.nightly == 'true' && format('nightly-{0}', github.ref) || github.ref }}"
	if doc.Concurrency.Group != want {
		t.Errorf("concurrency group = %q, want %q", doc.Concurrency.Group, want)
	}
	if doc.Concurrency.Cancel != "${{ github.event_name == 'pull_request' }}" {
		t.Errorf("cancel-in-progress = %q: only a pull request's superseded run may be cancelled", doc.Concurrency.Cancel)
	}
}
