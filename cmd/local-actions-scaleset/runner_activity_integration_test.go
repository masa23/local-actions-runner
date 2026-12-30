package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMonitorRepositoriesSharesActivityWithinRepositoryAndGeneration(t *testing.T) {
	dir := t.TempDir()
	gh := filepath.Join(dir, "fake-github-cli")
	calls := filepath.Join(dir, "calls")
	if err := os.WriteFile(gh, []byte(`#!/bin/sh
case "$*" in *--paginate*) ;; *) exit 90 ;; esac
printf '%s\n' "$4" >> "$RUNNER_ACTIVITY_TEST_CALLS"
case "$4" in
repos/owner/first/actions/runners\?per_page=100)
  printf '%s\n' '{"id":1,"name":"runner","status":"online","busy":false}' ;;
repos/owner/second/actions/runners\?per_page=100)
  printf '%s\n' '{"id":2,"name":"runner","status":"online","busy":false}' ;;
*) exit 91 ;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNNER_ACTIVITY_TEST_CALLS", calls)
	cfg := config{GHPath: gh, Repositories: []repositoryConfig{
		{Repo: "owner/first", ScaleSet: "first", ResourceProfiles: []vmResources{{VCPUs: 2, MemoryMiB: 2048}, {VCPUs: 4, MemoryMiB: 4096}}},
		{Repo: "owner/second", ScaleSet: "second"},
	}}
	type observation struct {
		repo  string
		cache *runnerActivityCache
		id    int64
		err   error
	}
	collect := func(cfg config) []observation {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		results := make(chan observation, len(cfg.runnerTargets()))
		done := make(chan struct{})
		go func() {
			defer close(done)
			monitorRepositories(ctx, cfg, &jobAdmission{}, nil, func(ctx context.Context, repo, _, _ string, s *scaler) error {
				runner, err := s.activityCache.lookup(ctx, "runner")
				result := observation{repo: repo, cache: s.activityCache, err: err}
				if runner != nil {
					result.id = runner.ID
				}
				results <- result
				<-ctx.Done()
				return ctx.Err()
			}, time.Millisecond)
		}()
		var all []observation
		for range cfg.runnerTargets() {
			select {
			case result := <-results:
				if result.err != nil {
					t.Fatalf("activity lookup for %s failed: %v", result.repo, result.err)
				}
				all = append(all, result)
			case <-ctx.Done():
				t.Fatal("monitor did not obtain its repository snapshot")
			}
		}
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("repository generation did not stop")
		}
		return all
	}
	first := collect(cfg)
	byRepo := make(map[string]*runnerActivityCache)
	for _, result := range first {
		if previous := byRepo[result.repo]; previous != nil && previous != result.cache {
			t.Fatal("resource profiles used different caches for one repository")
		}
		byRepo[result.repo] = result.cache
		want := int64(1)
		if result.repo == "owner/second" {
			want = 2
		}
		if result.id != want {
			t.Fatalf("repository %s used another repository's loader: id=%d", result.repo, result.id)
		}
	}
	if byRepo["owner/first"] == byRepo["owner/second"] {
		t.Fatal("different repositories shared one activity cache")
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(data)), "\n"); len(lines) != 2 {
		t.Fatalf("profiles did not share one request per repository: %q", data)
	}
	for _, result := range collect(cfg) {
		if byRepo[result.repo] == result.cache {
			t.Fatal("a new monitor generation reused an old activity cache")
		}
	}
	data, err = os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(data)), "\n"); len(lines) != 4 {
		t.Fatalf("new generation did not refresh each repository independently: %q", data)
	}
}

func TestDecodeRunnerActivitiesValidatesEveryPage(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		wantErr      bool
		count        int
	}{
		{name: "empty"},
		{name: "multiple pages", output: "{\"id\":1,\"name\":\"first\",\"status\":\"online\",\"busy\":false}\n{\"id\":2,\"name\":\"second\",\"status\":\"online\",\"busy\":true}", count: 2},
		{name: "duplicate name", output: "{\"id\":1,\"name\":\"runner\",\"status\":\"online\",\"busy\":false}\n{\"id\":2,\"name\":\"runner\",\"status\":\"online\",\"busy\":true}", wantErr: true},
		{name: "missing busy", output: `{"id":1,"name":"runner","status":"online"}`, wantErr: true},
		{name: "unknown status", output: `{"id":1,"name":"runner","status":"unknown","busy":false}`, wantErr: true},
		{name: "empty name", output: `{"id":1,"name":"","status":"online","busy":false}`, wantErr: true},
		{name: "invalid later page", output: "{\"id\":1,\"name\":\"runner\",\"status\":\"online\",\"busy\":false}\ninvalid", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runners, err := decodeRunnerActivities(tc.output)
			if (err != nil) != tc.wantErr || (!tc.wantErr && len(runners) != tc.count) {
				t.Fatalf("snapshot=%+v, error=%v; want count=%d, error=%t", runners, err, tc.count, tc.wantErr)
			}
		})
	}
}
