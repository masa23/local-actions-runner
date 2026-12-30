package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
	"time"
)

const (
	runnerWatchInterval = 30 * time.Second
	runnerIdleTimeout   = 5 * time.Minute
)

type runnerActivity struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Busy   *bool  `json:"busy"`
}

// runnerActivity only examines this worker's unique JIT runner. A successful
// paginated lookup with no matching runner is distinct from a failed API call.
func (s provisioner) runnerActivity(ctx context.Context, name string) (*runnerActivity, error) {
	output, err := s.config.ghOutput(ctx, "api", "--hostname", "github.com",
		fmt.Sprintf("repos/%s/actions/runners?per_page=100", s.repo), "--paginate", "--jq",
		fmt.Sprintf(`.runners[] | select(.name == %s) | {id, name, status, busy}`, strconv.Quote(name)))
	if err != nil {
		return nil, fmt.Errorf("check runner activity: %w", err)
	}
	return decodeRunnerActivity(output, name)
}

func decodeRunnerActivity(output, name string) (*runnerActivity, error) {
	decoder := json.NewDecoder(strings.NewReader(output))
	var found *runnerActivity
	for {
		var runner runnerActivity
		if err := decoder.Decode(&runner); errors.Is(err, io.EOF) {
			return found, nil
		} else if err != nil {
			return nil, fmt.Errorf("decode runner activity: %w", err)
		}
		if runner.ID <= 0 || runner.Name != name || runner.Busy == nil ||
			(runner.Status != "online" && runner.Status != "offline") {
			return nil, errors.New("GitHub returned incomplete or mismatched runner activity")
		}
		if found != nil {
			return nil, fmt.Errorf("GitHub returned multiple runners named %q", name)
		}
		found = &runner
	}
}

// Only online, explicitly non-busy runners and confirmed missing registrations
// are eligible. An offline runner may still be executing a job during an outage.
func inactiveRunner(runner *runnerActivity) bool {
	return runner == nil || (runner.Status == "online" && runner.Busy != nil && !*runner.Busy)
}

func sameInactiveRunner(a, b *runnerActivity) bool {
	if !inactiveRunner(a) || !inactiveRunner(b) {
		return false
	}
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.ID == b.ID && a.Name == b.Name
}

type runnerInactivity struct {
	since    time.Time
	previous *runnerActivity
	samples  int
}

func (s *runnerInactivity) observe(now time.Time, runner *runnerActivity, err error, timeout time.Duration) bool {
	if err != nil || !inactiveRunner(runner) {
		*s = runnerInactivity{}
		return false
	}
	if s.samples == 0 || !sameInactiveRunner(s.previous, runner) {
		s.since, s.samples = now, 0
	}
	s.previous = runner
	s.samples++
	return s.samples >= 2 && now.Sub(s.since) >= timeout
}

// watchRunnerActivity is independent of Scale Set statistics and polling
// sessions. Every retirement requires continuous successful observations plus
// another fresh lookup immediately before retiring the exact registration.
func watchRunnerActivity(ctx context.Context, ticks <-chan time.Time, timeout time.Duration, clock func() time.Time,
	lookup func(context.Context) (*runnerActivity, error),
	confirm func(context.Context) (*runnerActivity, error),
	retire func(context.Context, *runnerActivity) error,
) {
	var inactivity runnerInactivity
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok {
				return
			}
			runner, err := lookup(ctx)
			if ctx.Err() != nil {
				return
			}
			// API calls and paginated job inspection can leave an old tick
			// buffered. Start grace periods at observation time, not tick time.
			if !inactivity.observe(clock(), runner, err, timeout) {
				continue
			}
			latest, err := confirm(ctx)
			if ctx.Err() != nil {
				return
			}
			if err == nil && sameInactiveRunner(runner, latest) {
				if err := retire(ctx, latest); err == nil {
					return
				}
			}
			// A failed check or retirement gives the runner a fresh grace period.
			inactivity = runnerInactivity{}
		}
	}
}

// Check the job records as well as the runner's busy flag. In particular, a
// transiently idle flag must not stop a job that already names this runner.
func (s provisioner) runnerHasActiveJob(ctx context.Context, name string) (bool, error) {
	// Read queued first: a run that starts between the two queries will then
	// also appear in the in-progress query rather than falling between them.
	for _, status := range []string{"queued", "in_progress"} {
		output, err := s.config.ghOutput(ctx, "api", "--hostname", "github.com",
			fmt.Sprintf("repos/%s/actions/runs?status=%s&per_page=100", s.repo, status), "--paginate", "--jq",
			`.workflow_runs[] | {id, status}`)
		if err != nil {
			return false, fmt.Errorf("check active workflow runs: %w", err)
		}
		runs := json.NewDecoder(strings.NewReader(output))
		for {
			var run struct {
				ID     int64  `json:"id"`
				Status string `json:"status"`
			}
			if err := runs.Decode(&run); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return false, fmt.Errorf("decode active workflow run: %w", err)
			}
			if run.ID <= 0 || run.Status == "" {
				return false, errors.New("GitHub returned incomplete workflow run activity")
			}
			if run.Status == "completed" {
				continue
			}
			// Reinspect repeated runs: one seen queued can start or acquire this
			// runner before the in-progress query returns. Its earlier jobs
			// response is not evidence that the runner is still unassigned.
			jobs, err := s.config.ghOutput(ctx, "api", "--hostname", "github.com",
				fmt.Sprintf("repos/%s/actions/runs/%d/jobs?per_page=100", s.repo, run.ID), "--paginate", "--jq",
				`.jobs[] | {id, status, runner_name}`)
			if err != nil {
				return false, fmt.Errorf("check active runner jobs: %w", err)
			}
			found, err := hasActiveRunnerJob(jobs, name)
			if err != nil || found {
				return found, err
			}
		}
	}
	return false, nil
}

func hasActiveRunnerJob(output, name string) (bool, error) {
	jobs := json.NewDecoder(strings.NewReader(output))
	for {
		var job struct {
			ID         int64   `json:"id"`
			Status     string  `json:"status"`
			RunnerName *string `json:"runner_name"`
		}
		if err := jobs.Decode(&job); errors.Is(err, io.EOF) {
			return false, nil
		} else if err != nil {
			return false, fmt.Errorf("decode active runner job: %w", err)
		}
		if job.ID <= 0 || job.Status == "" {
			return false, errors.New("GitHub returned incomplete runner job activity")
		}
		if job.RunnerName != nil && *job.RunnerName == name && job.Status != "completed" {
			return true, nil
		}
	}
}

func retireInactiveRunner(ctx context.Context, name string, runner *runnerActivity,
	hasActiveJob func(context.Context, string) (bool, error),
	lookup func(context.Context) (*runnerActivity, error),
	remove func(context.Context, *runnerActivity) error,
	stopVM context.CancelFunc,
) error {
	active, err := hasActiveJob(ctx, name)
	if err != nil {
		return err
	}
	if active {
		return errors.New("runner still has an assigned job")
	}
	// Job inspection may take several paginated requests. Recheck the runner
	// after it, so activity observed during that interval retains the VM.
	latest, err := lookup(ctx)
	if err != nil {
		return err
	}
	if !sameInactiveRunner(runner, latest) || (latest != nil && (latest.Name != name || latest.ID <= 0)) {
		return errors.New("runner activity changed before retirement")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if latest != nil {
		if err := remove(ctx, latest); err != nil {
			return err
		}
	}
	stopVM()
	return nil
}

func (s provisioner) watchRunner(ctx context.Context, name string, stopVM context.CancelFunc) {
	ticker := time.NewTicker(runnerWatchInterval)
	defer ticker.Stop()
	lookup := func(ctx context.Context) (*runnerActivity, error) {
		var runner *runnerActivity
		var err error
		if s.activityCache != nil {
			runner, err = s.activityCache.lookup(ctx, name)
		} else {
			runner, err = s.runnerActivity(ctx, name)
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("%s: retain runner %s because activity is unknown: %v", s.repo, name, err)
		}
		return runner, err
	}
	// Retirement confirmations must never reuse the monitoring snapshot.
	freshLookup := func(ctx context.Context) (*runnerActivity, error) {
		return s.runnerActivity(ctx, name)
	}
	remove := func(ctx context.Context, runner *runnerActivity) error {
		// Remove the exact, freshly rechecked registration before stopping
		// its VM, so it can no longer receive new job assignments. A failed
		// removal retains the VM rather than assuming it is safe to stop.
		if runner.Name != name || runner.ID <= 0 {
			return errors.New("refuse to retire a different runner")
		}
		_, err := s.config.ghOutput(ctx, "api", "--hostname", "github.com", "--method", "DELETE",
			fmt.Sprintf("repos/%s/actions/runners/%d", s.repo, runner.ID))
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("%s: retain runner %s because registration removal failed: %v", s.repo, name, err)
			}
			return err
		}
		return nil
	}
	retire := func(ctx context.Context, runner *runnerActivity) error {
		err := retireInactiveRunner(ctx, name, runner, s.runnerHasActiveJob, freshLookup, remove, stopVM)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("%s: retain runner %s because retirement was not confirmed safe: %v", s.repo, name, err)
			}
			return err
		}
		log.Printf("%s: retiring runner %s after %s without an active job or registration", s.repo, name, runnerIdleTimeout)
		return nil
	}
	watchRunnerActivity(ctx, ticker.C, runnerIdleTimeout, time.Now, lookup, freshLookup, retire)
}
