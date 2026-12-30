package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type runnerCacheTestClock struct{ nanos atomic.Int64 }

func newRunnerCacheTestClock() *runnerCacheTestClock {
	clock := &runnerCacheTestClock{}
	clock.nanos.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	return clock
}

func (c *runnerCacheTestClock) now() time.Time          { return time.Unix(0, c.nanos.Load()) }
func (c *runnerCacheTestClock) advance(d time.Duration) { c.nanos.Add(int64(d)) }

func cacheTestRunner(name string, id int64, busy bool) *runnerActivity {
	return &runnerActivity{ID: id, Name: name, Status: "online", Busy: &busy}
}

type runnerCacheTestResult struct {
	runner *runnerActivity
	err    error
}

func receiveRunnerCacheResult(t *testing.T, results <-chan runnerCacheTestResult) runnerCacheTestResult {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(3 * time.Second):
		t.Fatal("runner activity lookup did not finish")
		return runnerCacheTestResult{}
	}
}

func TestRunnerActivityCacheSharesSnapshotAcrossRunners(t *testing.T) {
	var calls atomic.Int32
	snapshot := make(runnerActivitySnapshot)
	for i := range 20 {
		name := fmt.Sprintf("runner-%d", i)
		snapshot[name] = cacheTestRunner(name, int64(i+1), i%2 == 0)
	}
	cache := newRunnerActivityCache(t.Context(), func(context.Context) (runnerActivitySnapshot, error) {
		calls.Add(1)
		return snapshot, nil
	})
	defer cache.close()
	clock := newRunnerCacheTestClock()
	cache.clock = clock.now
	for i := range 20 {
		name := fmt.Sprintf("runner-%d", i)
		runner, err := cache.lookup(t.Context(), name)
		if err != nil || runner == nil || runner.ID != int64(i+1) || runner.Busy == nil || *runner.Busy != (i%2 == 0) {
			t.Fatalf("lookup %s = %+v, %v", name, runner, err)
		}
	}
	if runner, err := cache.lookup(t.Context(), "missing-runner"); err != nil || runner != nil {
		t.Fatalf("missing runner should use the same successful snapshot: %+v, %v", runner, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("20 runners caused %d list requests, want one shared snapshot", got)
	}
}

func TestRunnerActivityCacheCoalescesConcurrentRefresh(t *testing.T) {
	const count = 20
	var calls atomic.Int32
	loadStarted := make(chan struct{}, count)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	cache := newRunnerActivityCache(t.Context(), func(ctx context.Context) (runnerActivitySnapshot, error) {
		calls.Add(1)
		loadStarted <- struct{}{}
		select {
		case <-release:
			return runnerActivitySnapshot{"runner": cacheTestRunner("runner", 1, false)}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	defer cache.close()
	clock := newRunnerCacheTestClock()
	cache.clock = clock.now
	start := make(chan struct{})
	entered := make(chan struct{}, count)
	results := make(chan runnerCacheTestResult, count)
	for range count {
		go func() {
			<-start
			entered <- struct{}{}
			runner, err := cache.lookup(t.Context(), "runner")
			results <- runnerCacheTestResult{runner, err}
		}()
	}
	close(start)
	for range count {
		<-entered
	}
	select {
	case <-loadStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("shared refresh did not start")
	}
	releaseOnce.Do(func() { close(release) })
	for range count {
		result := receiveRunnerCacheResult(t, results)
		if result.err != nil || result.runner == nil || result.runner.ID != 1 {
			t.Fatalf("concurrent lookup = %+v, %v", result.runner, result.err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent lookups started %d refreshes, want one", got)
	}
}

func TestRunnerActivityCacheExpiresFromRefreshCompletion(t *testing.T) {
	clock := newRunnerCacheTestClock()
	var calls atomic.Int32
	cache := newRunnerActivityCache(t.Context(), func(context.Context) (runnerActivitySnapshot, error) {
		call := calls.Add(1)
		if call == 1 {
			// A slow paginated request must get its full TTL after completion.
			clock.advance(runnerActivityCacheTTL + time.Second)
		}
		return runnerActivitySnapshot{"runner": cacheTestRunner("runner", int64(call), false)}, nil
	})
	defer cache.close()
	cache.clock = clock.now
	check := func(wantID int64) {
		t.Helper()
		runner, err := cache.lookup(t.Context(), "runner")
		if err != nil || runner == nil || runner.ID != wantID {
			t.Fatalf("lookup = %+v, %v, want id %d", runner, err, wantID)
		}
	}
	check(1)
	check(1)
	clock.advance(runnerActivityCacheTTL - time.Nanosecond)
	check(1)
	clock.advance(time.Nanosecond)
	check(2)
	if got := calls.Load(); got != 2 {
		t.Fatalf("TTL expiry caused %d loads, want two", got)
	}
}

func TestRunnerActivityCacheBacksOffAPIErrorForAllRunners(t *testing.T) {
	clock := newRunnerCacheTestClock()
	apiErr := errors.New("GitHub API unavailable")
	var calls atomic.Int32
	cache := newRunnerActivityCache(t.Context(), func(context.Context) (runnerActivitySnapshot, error) {
		if calls.Add(1) == 1 {
			return nil, apiErr
		}
		return runnerActivitySnapshot{"runner": cacheTestRunner("runner", 1, true)}, nil
	})
	defer cache.close()
	cache.clock = clock.now
	for i := range 20 {
		runner, err := cache.lookup(t.Context(), fmt.Sprintf("runner-%d", i))
		if runner != nil || !errors.Is(err, apiErr) {
			t.Fatalf("failed snapshot was treated as missing or successful: %+v, %v", runner, err)
		}
	}
	clock.advance(runnerActivityErrorTTL - time.Nanosecond)
	if _, err := cache.lookup(t.Context(), "runner"); !errors.Is(err, apiErr) {
		t.Fatalf("API failure backoff ended early: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("API failure caused %d requests within the backoff window", got)
	}
	clock.advance(time.Nanosecond)
	runner, err := cache.lookup(t.Context(), "runner")
	if err != nil || runner == nil || runner.Busy == nil || !*runner.Busy || calls.Load() != 2 {
		t.Fatalf("refresh did not recover after the error TTL: %+v, %v, calls=%d", runner, err, calls.Load())
	}
}

func TestRunnerActivityCacheDoesNotServeExpiredStateAfterFailure(t *testing.T) {
	clock := newRunnerCacheTestClock()
	apiErr := errors.New("temporary API error")
	var calls atomic.Int32
	cache := newRunnerActivityCache(t.Context(), func(context.Context) (runnerActivitySnapshot, error) {
		switch calls.Add(1) {
		case 1:
			return runnerActivitySnapshot{"runner": cacheTestRunner("runner", 1, false)}, nil
		case 2:
			return nil, apiErr
		default:
			return runnerActivitySnapshot{"runner": cacheTestRunner("runner", 1, true)}, nil
		}
	})
	defer cache.close()
	cache.clock = clock.now
	if _, err := cache.lookup(t.Context(), "runner"); err != nil {
		t.Fatal(err)
	}
	clock.advance(runnerActivityCacheTTL)
	for range 2 {
		runner, err := cache.lookup(t.Context(), "runner")
		if runner != nil || !errors.Is(err, apiErr) {
			t.Fatalf("stale idle state was returned after an API failure: %+v, %v", runner, err)
		}
	}
	clock.advance(runnerActivityErrorTTL)
	runner, err := cache.lookup(t.Context(), "runner")
	if err != nil || runner == nil || runner.Busy == nil || !*runner.Busy {
		t.Fatalf("fresh busy state was not returned after recovery: %+v, %v", runner, err)
	}
}

func TestRunnerActivityCacheCanceledWaiterDoesNotCancelOtherWaiters(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	cache := newRunnerActivityCache(t.Context(), func(ctx context.Context) (runnerActivitySnapshot, error) {
		calls.Add(1)
		close(started)
		select {
		case <-release:
			return runnerActivitySnapshot{"runner": cacheTestRunner("runner", 1, false)}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	defer cache.close()
	clock := newRunnerCacheTestClock()
	cache.clock = clock.now
	firstCtx, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()
	first := make(chan runnerCacheTestResult, 1)
	second := make(chan runnerCacheTestResult, 1)
	go func() {
		runner, err := cache.lookup(firstCtx, "runner")
		first <- runnerCacheTestResult{runner, err}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("refresh did not start")
	}
	go func() {
		runner, err := cache.lookup(t.Context(), "runner")
		second <- runnerCacheTestResult{runner, err}
	}()
	cancelFirst()
	if result := receiveRunnerCacheResult(t, first); result.runner != nil || !errors.Is(result.err, context.Canceled) {
		t.Fatalf("canceled waiter did not return promptly: %+v, %v", result.runner, result.err)
	}
	releaseOnce.Do(func() { close(release) })
	if result := receiveRunnerCacheResult(t, second); result.err != nil || result.runner == nil || result.runner.ID != 1 {
		t.Fatalf("another waiter's cancellation aborted the shared refresh: %+v, %v", result.runner, result.err)
	}
	if calls.Load() != 1 {
		t.Fatalf("canceling one waiter caused %d loads, want one", calls.Load())
	}
}

func TestRunnerActivityCacheGenerationCancellationAndClose(t *testing.T) {
	for _, operation := range []string{"cancel generation", "close cache"} {
		t.Run(operation, func(t *testing.T) {
			generation, cancelGeneration := context.WithCancel(t.Context())
			defer cancelGeneration()
			started := make(chan struct{})
			finished := make(chan struct{})
			var calls atomic.Int32
			cache := newRunnerActivityCache(generation, func(ctx context.Context) (runnerActivitySnapshot, error) {
				calls.Add(1)
				close(started)
				defer close(finished)
				<-ctx.Done()
				return nil, ctx.Err()
			})
			defer cache.close()
			clock := newRunnerCacheTestClock()
			cache.clock = clock.now
			result := make(chan runnerCacheTestResult, 1)
			go func() {
				runner, err := cache.lookup(t.Context(), "runner")
				result <- runnerCacheTestResult{runner, err}
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("refresh did not start")
			}
			if operation == "cancel generation" {
				cancelGeneration()
			} else {
				cache.close()
			}
			if got := receiveRunnerCacheResult(t, result); got.runner != nil || got.err == nil {
				t.Fatalf("stopped cache returned successful state: %+v, %v", got.runner, got.err)
			}
			select {
			case <-finished:
			case <-time.After(3 * time.Second):
				t.Fatal("generation cancellation did not stop the shared refresh")
			}
			if runner, err := cache.lookup(t.Context(), "runner"); runner != nil || err == nil {
				t.Fatalf("stopped cache accepted a new lookup: %+v, %v", runner, err)
			}
			if calls.Load() != 1 {
				t.Fatalf("stopped cache restarted its loader %d times", calls.Load())
			}
		})
	}
}

func TestRunnerActivityCacheClonesSnapshotsAndReturnedActivity(t *testing.T) {
	sourceRunner := cacheTestRunner("runner", 1, false)
	source := runnerActivitySnapshot{"runner": sourceRunner}
	cache := newRunnerActivityCache(t.Context(), func(context.Context) (runnerActivitySnapshot, error) {
		return source, nil
	})
	defer cache.close()
	clock := newRunnerCacheTestClock()
	cache.clock = clock.now
	first, err := cache.lookup(t.Context(), "runner")
	if err != nil || first == nil {
		t.Fatalf("initial lookup = %+v, %v", first, err)
	}
	first.ID, first.Name, first.Status = 99, "changed", "offline"
	*first.Busy = true
	sourceRunner.ID = 123
	*sourceRunner.Busy = true
	delete(source, "runner")
	source["new-runner"] = cacheTestRunner("new-runner", 2, false)
	for range 2 {
		runner, err := cache.lookup(t.Context(), "runner")
		if err != nil || runner == nil || runner.ID != 1 || runner.Name != "runner" || runner.Status != "online" || runner.Busy == nil || *runner.Busy {
			t.Fatalf("caller mutation escaped into shared state: %+v, %v", runner, err)
		}
		runner.ID = 456
		*runner.Busy = true
	}
	if runner, err := cache.lookup(t.Context(), "new-runner"); err != nil || runner != nil {
		t.Fatalf("loader-owned map mutation escaped into snapshot: %+v, %v", runner, err)
	}
}

func TestLoadRunnerActivitiesFetchesWholeRepositoryWithPagination(t *testing.T) {
	dir := t.TempDir()
	argsPath := filepath.Join(dir, "args")
	program := filepath.Join(dir, "fake-github")
	if err := os.WriteFile(program, []byte(`#!/bin/sh
printf '%s\n' "$@" > "${0%/*}/args"
printf '%s\n' '{"id":1,"name":"first","status":"online","busy":false}' '{"id":2,"name":"second","status":"online","busy":true}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	s := provisioner{repo: "owner/repo", config: config{GHPath: program}}
	runners, err := s.loadRunnerActivities(t.Context())
	if err != nil || len(runners) != 2 || runners["first"].ID != 1 || runners["second"].ID != 2 {
		t.Fatalf("repository runner snapshot = %+v, %v", runners, err)
	}
	data, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(string(data)), "\n")
	if !slices.Contains(args, "--paginate") || !slices.Contains(args, "repos/owner/repo/actions/runners?per_page=100") || strings.Contains(string(data), "select(") {
		t.Fatalf("shared loader did not fetch the unfiltered paginated list: %q", data)
	}
}
