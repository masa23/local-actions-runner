package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testRunnerActivity(id int64, status string, busy bool) *runnerActivity {
	return &runnerActivity{ID: id, Name: "runner", Status: status, Busy: &busy}
}

func TestDecodeRunnerActivityRequiresCompleteUniqueIdentity(t *testing.T) {
	for _, test := range []struct {
		name    string
		output  string
		missing bool
		wantErr bool
	}{
		{name: "missing", missing: true},
		{name: "idle", output: `{"id":1,"name":"runner","status":"online","busy":false}`},
		{name: "busy", output: `{"id":1,"name":"runner","status":"online","busy":true}`},
		{name: "offline", output: `{"id":1,"name":"runner","status":"offline","busy":false}`},
		{name: "missing busy flag", output: `{"id":1,"name":"runner","status":"online"}`, wantErr: true},
		{name: "null busy flag", output: `{"id":1,"name":"runner","status":"online","busy":null}`, wantErr: true},
		{name: "unknown status", output: `{"id":1,"name":"runner","status":"unknown","busy":false}`, wantErr: true},
		{name: "wrong identity", output: `{"id":1,"name":"different","status":"online","busy":false}`, wantErr: true},
		{name: "missing id", output: `{"name":"runner","status":"online","busy":false}`, wantErr: true},
		{name: "partial response", output: `{"id":1,"name":"runner","status":"online","busy":false`, wantErr: true},
		{name: "duplicate name", output: "{\"id\":1,\"name\":\"runner\",\"status\":\"online\",\"busy\":false}\n{\"id\":2,\"name\":\"runner\",\"status\":\"online\",\"busy\":false}", wantErr: true},
		{name: "valid record followed by invalid data", output: "{\"id\":1,\"name\":\"runner\",\"status\":\"online\",\"busy\":false}\nbad", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := decodeRunnerActivity(test.output, "runner")
			if (err != nil) != test.wantErr {
				t.Fatalf("decode error = %v, want error %t", err, test.wantErr)
			}
			if !test.wantErr && (got == nil) != test.missing {
				t.Fatalf("runner = %+v, want missing %t", got, test.missing)
			}
		})
	}
}

func TestRunnerActivityLookupPaginatesAndQuotesExactName(t *testing.T) {
	dir := t.TempDir()
	argsPath := filepath.Join(dir, "args")
	gh := filepath.Join(dir, "fake-github-cli")
	if err := os.WriteFile(gh, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$RUNNER_WATCH_ARGS\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNNER_WATCH_ARGS", argsPath)
	s := provisioner{repo: "owner/repo", config: config{GHPath: gh}}
	name := "runner-\"quoted\""
	got, err := s.runnerActivity(context.Background(), name)
	if err != nil || got != nil {
		t.Fatalf("empty successful lookup = %+v, %v", got, err)
	}
	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	arguments := strings.Split(strings.TrimSpace(string(args)), "\n")
	if !slices.Contains(arguments, "--paginate") || !slices.Contains(arguments, "repos/owner/repo/actions/runners?per_page=100") ||
		!strings.Contains(string(args), "select(.name == "+strconv.Quote(name)+")") {
		t.Fatalf("lookup did not paginate and select the exact name: %q", args)
	}
}

func TestWatchRunnerRequiresContinuousConfirmedInactivity(t *testing.T) {
	idle := testRunnerActivity(1, "online", false)
	busy := testRunnerActivity(1, "online", true)
	offline := testRunnerActivity(1, "offline", false)
	type response struct {
		runner *runnerActivity
		err    error
	}
	for _, test := range []struct {
		name      string
		minutes   []int
		responses []response
		wantStop  bool
	}{
		{name: "idle grace", minutes: []int{0, 4}, responses: []response{{runner: idle}, {runner: idle}}},
		{name: "idle timeout", minutes: []int{0, 5}, responses: []response{{runner: idle}, {runner: idle}, {runner: idle}}, wantStop: true},
		{name: "missing grace", minutes: []int{0, 4}, responses: []response{{}, {}}},
		{name: "missing timeout", minutes: []int{0, 5}, responses: []response{{}, {}, {}}, wantStop: true},
		{name: "busy forever", minutes: []int{0, 30}, responses: []response{{runner: busy}, {runner: busy}}},
		{name: "offline preserves potentially active VM", minutes: []int{0, 30}, responses: []response{{runner: offline}, {runner: offline}}},
		{name: "busy resets idle grace", minutes: []int{0, 4, 5, 9}, responses: []response{{runner: idle}, {runner: busy}, {runner: idle}, {runner: idle}}},
		{name: "API failure resets idle grace", minutes: []int{0, 4, 5, 9}, responses: []response{{runner: idle}, {err: errors.New("API unavailable")}, {runner: idle}, {runner: idle}}},
		{name: "missing to registered resets grace", minutes: []int{0, 4, 5}, responses: []response{{}, {}, {runner: idle}}},
		{name: "changed registration resets grace", minutes: []int{0, 5}, responses: []response{{runner: idle}, {runner: testRunnerActivity(2, "online", false)}}},
		{name: "job starts before final check", minutes: []int{0, 5}, responses: []response{{runner: idle}, {runner: idle}, {runner: busy}}},
		{name: "final check fails", minutes: []int{0, 5}, responses: []response{{runner: idle}, {runner: idle}, {err: errors.New("API unavailable")}}},
		{name: "runner reappears before missing cleanup", minutes: []int{0, 5}, responses: []response{{}, {}, {runner: idle}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ticks := make(chan time.Time, len(test.minutes))
			for _, minute := range test.minutes {
				ticks <- time.Unix(0, 0).Add(time.Duration(minute) * time.Minute)
			}
			close(ticks)
			calls := 0
			lookup := func(context.Context) (*runnerActivity, error) {
				if calls >= len(test.responses) {
					t.Fatal("unexpected extra activity lookup")
				}
				result := test.responses[calls]
				calls++
				return result.runner, result.err
			}
			stopped := false
			clock := func() time.Time {
				minute := test.minutes[min(calls-1, len(test.minutes)-1)]
				return time.Unix(0, 0).Add(time.Duration(minute) * time.Minute)
			}
			watchRunnerActivity(context.Background(), ticks, 5*time.Minute, clock, lookup, lookup,
				func(context.Context, *runnerActivity) error { stopped = true; return nil })
			if stopped != test.wantStop || calls != len(test.responses) {
				t.Fatalf("stopped = %t, calls = %d; want stopped %t, calls %d", stopped, calls, test.wantStop, len(test.responses))
			}
		})
	}
}

func TestFailedRunnerRetirementReceivesNewGracePeriod(t *testing.T) {
	ticks := make(chan time.Time, 3)
	for _, minute := range []int{0, 5, 6} {
		ticks <- time.Unix(0, 0).Add(time.Duration(minute) * time.Minute)
	}
	close(ticks)
	retirements := 0
	lookups := 0
	clock := func() time.Time {
		minute := []int{0, 5, 5, 6}[lookups-1]
		return time.Unix(0, 0).Add(time.Duration(minute) * time.Minute)
	}
	lookup := func(context.Context) (*runnerActivity, error) {
		lookups++
		return testRunnerActivity(1, "online", false), nil
	}
	watchRunnerActivity(context.Background(), ticks, 5*time.Minute, clock, lookup, lookup,
		func(context.Context, *runnerActivity) error { retirements++; return errors.New("remove denied") })
	if retirements != 1 {
		t.Fatalf("failed retirement retried without a new grace period: %d attempts", retirements)
	}
}

func TestWatchRunnerUsesObservationTimeInsteadOfBufferedTickTime(t *testing.T) {
	ticks := make(chan time.Time, 2)
	ticks <- time.Unix(0, 0)
	ticks <- time.Unix(0, 0)
	close(ticks)
	lookups, retirements := 0, 0
	clock := func() time.Time {
		return time.Unix(0, 0).Add(time.Duration(lookups-1) * 5 * time.Minute)
	}
	lookup := func(context.Context) (*runnerActivity, error) {
		lookups++
		return testRunnerActivity(1, "online", false), nil
	}
	watchRunnerActivity(context.Background(), ticks, 5*time.Minute, clock, lookup, lookup,
		func(context.Context, *runnerActivity) error { retirements++; return nil })
	if retirements != 1 {
		t.Fatalf("buffered tick timestamps replaced observation time: %d retirements", retirements)
	}
}

func TestRetireInactiveRunnerProtectsJobsAndRechecksIdentity(t *testing.T) {
	idle := testRunnerActivity(1, "online", false)
	for _, test := range []struct {
		name       string
		candidate  *runnerActivity
		latest     *runnerActivity
		activeJob  bool
		jobErr     error
		lookupErr  error
		removeErr  error
		wantStop   bool
		wantRemove bool
	}{
		{name: "idle exact runner", candidate: idle, latest: idle, wantStop: true, wantRemove: true},
		{name: "missing runner", wantStop: true},
		{name: "active job despite idle flag", candidate: idle, latest: idle, activeJob: true},
		{name: "active job despite missing registration", activeJob: true},
		{name: "job API failure", candidate: idle, latest: idle, jobErr: errors.New("job API failed")},
		{name: "final runner API failure", candidate: idle, latest: idle, lookupErr: errors.New("runner API failed")},
		{name: "job starts during job inspection", candidate: idle, latest: testRunnerActivity(1, "online", true)},
		{name: "runner disconnects during job inspection", candidate: idle, latest: testRunnerActivity(1, "offline", false)},
		{name: "registration ID changed", candidate: idle, latest: testRunnerActivity(2, "online", false)},
		{name: "runner reappeared", latest: idle},
		{name: "registration disappeared", candidate: idle},
		{name: "remove fails", candidate: idle, latest: idle, removeErr: errors.New("remove rejected"), wantRemove: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			removed, stopped := false, false
			err := retireInactiveRunner(context.Background(), "runner", test.candidate,
				func(_ context.Context, name string) (bool, error) {
					if name != "runner" {
						t.Fatalf("inspected a different runner: %q", name)
					}
					return test.activeJob, test.jobErr
				},
				func(context.Context) (*runnerActivity, error) { return test.latest, test.lookupErr },
				func(_ context.Context, runner *runnerActivity) error {
					if runner.ID != 1 || runner.Name != "runner" {
						t.Fatalf("attempted to remove a different runner: %+v", runner)
					}
					removed = true
					return test.removeErr
				},
				func() {
					if test.latest != nil && !removed {
						t.Fatal("VM stopped before registration removal")
					}
					stopped = true
				})
			if stopped != test.wantStop || removed != test.wantRemove || (err == nil) != test.wantStop {
				t.Fatalf("stopped = %t, removed = %t, error = %v; want stopped %t, removed %t", stopped, removed, err, test.wantStop, test.wantRemove)
			}
		})
	}
}

func TestRunnerJobInspectionPaginatesAndProtectsAssignedJobs(t *testing.T) {
	dir := t.TempDir()
	gh := filepath.Join(dir, "fake-github-cli")
	script := `#!/bin/sh
case "$*" in *--paginate*) ;; *) exit 2 ;; esac
case "$4" in
repos/owner/repo/actions/runs\?status=in_progress\&per_page=100)
  printf '%s\n' "$WATCHDOG_IN_PROGRESS_RUNS" ;;
repos/owner/repo/actions/runs\?status=queued\&per_page=100)
  printf '%s\n' "$WATCHDOG_QUEUED_RUNS" ;;
repos/owner/repo/actions/runs/41/jobs\?per_page=100)
  [ "$WATCHDOG_JOBS_ERROR" != 1 ] || exit 1
  printf '%s\n' "$WATCHDOG_JOBS" ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(gh, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	s := provisioner{repo: "owner/repo", config: config{GHPath: gh}}
	for _, test := range []struct {
		name        string
		runs        string
		queuedRuns  string
		jobs        string
		jobAPIFails bool
		wantActive  bool
		wantErr     bool
	}{
		{name: "no workflow runs"},
		{name: "running job", runs: `{"id":41,"status":"in_progress"}`, jobs: `{"id":1,"status":"in_progress","runner_name":"runner"}`, wantActive: true},
		{name: "assigned queued job", queuedRuns: `{"id":41,"status":"queued"}`, jobs: `{"id":1,"status":"queued","runner_name":"runner"}`, wantActive: true},
		{name: "job assigned to another runner", runs: `{"id":41,"status":"in_progress"}`, jobs: `{"id":1,"status":"in_progress","runner_name":"different"}`},
		{name: "completed job on target runner", runs: `{"id":41,"status":"in_progress"}`, jobs: `{"id":1,"status":"completed","runner_name":"runner"}`},
		{name: "unassigned job", queuedRuns: `{"id":41,"status":"queued"}`, jobs: `{"id":1,"status":"queued","runner_name":null}`},
		{name: "missing run status", runs: `{"id":41}`, wantErr: true},
		{name: "missing job status", runs: `{"id":41,"status":"in_progress"}`, jobs: `{"id":1,"runner_name":"runner"}`, wantErr: true},
		{name: "job API failure", runs: `{"id":41,"status":"in_progress"}`, jobAPIFails: true, wantErr: true},
		{name: "later page job protects runner", runs: `{"id":41,"status":"in_progress"}`, jobs: "{\"id\":1,\"status\":\"completed\",\"runner_name\":\"different\"}\n{\"id\":2,\"status\":\"in_progress\",\"runner_name\":\"runner\"}", wantActive: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("WATCHDOG_IN_PROGRESS_RUNS", test.runs)
			t.Setenv("WATCHDOG_QUEUED_RUNS", test.queuedRuns)
			t.Setenv("WATCHDOG_JOBS", test.jobs)
			if test.jobAPIFails {
				t.Setenv("WATCHDOG_JOBS_ERROR", "1")
			} else {
				t.Setenv("WATCHDOG_JOBS_ERROR", "0")
			}
			active, err := s.runnerHasActiveJob(context.Background(), "runner")
			if active != test.wantActive || (err != nil) != test.wantErr {
				t.Fatalf("active = %t, error = %v; want active %t, error %t", active, err, test.wantActive, test.wantErr)
			}
		})
	}
}

func TestCachedInactivityRequiresUncachedRetirementConfirmation(t *testing.T) {
	dir := t.TempDir()
	gh := filepath.Join(dir, "fake-github-cli")
	if err := os.WriteFile(gh, []byte(`#!/bin/sh
printf '%s\n' '{"id":1,"name":"runner","status":"online","busy":true}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	s := provisioner{repo: "owner/repo", config: config{GHPath: gh}}
	loads := 0
	cache := newRunnerActivityCache(t.Context(), func(context.Context) (runnerActivitySnapshot, error) {
		loads++
		return runnerActivitySnapshot{"runner": testRunnerActivity(1, "online", false)}, nil
	})
	defer cache.close()
	// Keep the monitoring snapshot valid while advancing the inactivity clock.
	// A retirement confirmation must see the fresh busy response, not this idle
	// snapshot, even when every ordinary observation reuses the same cache entry.
	cache.clock = func() time.Time { return time.Unix(0, 0) }
	ticks := make(chan time.Time, 2)
	ticks <- time.Time{}
	ticks <- time.Time{}
	close(ticks)
	observations, confirmations := 0, 0
	lookup := func(ctx context.Context) (*runnerActivity, error) {
		observations++
		return cache.lookup(ctx, "runner")
	}
	clock := func() time.Time { return time.Unix(0, 0).Add(time.Duration(observations-1) * runnerIdleTimeout) }
	retired := false
	watchRunnerActivity(t.Context(), ticks, runnerIdleTimeout, clock, lookup,
		func(ctx context.Context) (*runnerActivity, error) {
			confirmations++
			return s.runnerActivity(ctx, "runner")
		},
		func(context.Context, *runnerActivity) error { retired = true; return nil })
	if retired || loads != 1 || confirmations != 1 {
		t.Fatalf("retired=%t, shared loads=%d, fresh confirmations=%d", retired, loads, confirmations)
	}
}

func TestRunnerJobInspectionRechecksRunWhenItStarts(t *testing.T) {
	dir := t.TempDir()
	gh := filepath.Join(dir, "fake-github-cli")
	if err := os.WriteFile(gh, []byte(`#!/bin/sh
printf '%s\n' "$4" >> "${0%/*}/calls"
case "$4" in
repos/owner/repo/actions/runs\?status=queued\&per_page=100)
  printf '%s\n' '{"id":41,"status":"queued"}' ;;
repos/owner/repo/actions/runs\?status=in_progress\&per_page=100)
  printf '%s\n' '{"id":41,"status":"in_progress"}' ;;
repos/owner/repo/actions/runs/41/jobs\?per_page=100)
  if [ -f "${0%/*}/job-was-unassigned" ]; then
    printf '%s\n' '{"id":1,"status":"in_progress","runner_name":"runner"}'
  else
    touch "${0%/*}/job-was-unassigned"
    printf '%s\n' '{"id":1,"status":"queued","runner_name":null}'
  fi ;;
*) exit 90 ;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	s := provisioner{repo: "owner/repo", config: config{GHPath: gh}}
	active, err := s.runnerHasActiveJob(t.Context(), "runner")
	if err != nil || !active {
		t.Fatalf("job assigned between queued and in-progress inspection was missed: active=%t, error=%v", active, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	if checks := strings.Count(string(data), "repos/owner/repo/actions/runs/41/jobs?per_page=100"); checks != 2 {
		t.Fatalf("run was not freshly inspected in both states: %d job checks", checks)
	}
}
