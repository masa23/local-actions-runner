package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

const (
	runnerActivityCacheTTL = 30 * time.Second
	runnerActivityErrorTTL = 30 * time.Second
)

type runnerActivitySnapshot map[string]*runnerActivity

type runnerActivityRefresh struct {
	done    chan struct{}
	runners runnerActivitySnapshot
	err     error
}

// A cache belongs to one repository in one monitor generation. Its loader owns
// that generation's GitHub configuration; callers cannot supply a different
// repository or credentials when sharing a snapshot.
type runnerActivityCache struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	load    func(context.Context) (runnerActivitySnapshot, error)
	clock   func() time.Time
	refresh *runnerActivityRefresh
	runners runnerActivitySnapshot
	err     error
	expires time.Time
	closed  bool
}

func newRunnerActivityCache(ctx context.Context, load func(context.Context) (runnerActivitySnapshot, error)) *runnerActivityCache {
	ctx, cancel := context.WithCancel(ctx)
	return &runnerActivityCache{ctx: ctx, cancel: cancel, load: load, clock: time.Now}
}

func cloneRunnerActivity(runner *runnerActivity) *runnerActivity {
	if runner == nil {
		return nil
	}
	copy := *runner
	if runner.Busy != nil {
		busy := *runner.Busy
		copy.Busy = &busy
	}
	return &copy
}

func cloneRunnerActivities(runners runnerActivitySnapshot) runnerActivitySnapshot {
	copy := make(runnerActivitySnapshot, len(runners))
	for name, runner := range runners {
		copy[name] = cloneRunnerActivity(runner)
	}
	return copy
}

func (c *runnerActivityCache) lookup(ctx context.Context, name string) (*runnerActivity, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.closed || c.ctx.Err() != nil {
		c.mu.Unlock()
		return nil, context.Canceled
	}
	if c.clock().Before(c.expires) {
		runner, err := cloneRunnerActivity(c.runners[name]), c.err
		c.mu.Unlock()
		return runner, err
	}
	if c.refresh == nil {
		c.refresh = &runnerActivityRefresh{done: make(chan struct{})}
		go c.refreshSnapshot(c.refresh)
	}
	refresh := c.refresh
	c.mu.Unlock()
	// The refresh belongs to the generation, not the first worker to request
	// it. Canceling one VM neither cancels the shared request nor delays its
	// shutdown while another VM is waiting on that request.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.ctx.Done():
		return nil, c.ctx.Err()
	case <-refresh.done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := c.ctx.Err(); err != nil {
			return nil, err
		}
		return cloneRunnerActivity(refresh.runners[name]), refresh.err
	}
}

func (c *runnerActivityCache) refreshSnapshot(refresh *runnerActivityRefresh) {
	runners, err := c.load(c.ctx)
	if err == nil {
		runners = cloneRunnerActivities(runners)
	} else {
		// Never turn a failed listing into apparent missing registrations.
		runners = nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	refresh.runners, refresh.err = runners, err
	c.runners, c.err = runners, err
	ttl := runnerActivityCacheTTL
	if err != nil {
		ttl = runnerActivityErrorTTL
	}
	c.expires = c.clock().Add(ttl)
	c.refresh = nil
	close(refresh.done)
}

func (c *runnerActivityCache) close() {
	c.mu.Lock()
	c.closed = true
	c.cancel()
	refresh := c.refresh
	c.mu.Unlock()
	if refresh != nil {
		<-refresh.done
	}
}

func (s provisioner) loadRunnerActivities(ctx context.Context) (runnerActivitySnapshot, error) {
	output, err := s.config.ghOutput(ctx, "api", "--hostname", "github.com",
		fmt.Sprintf("repos/%s/actions/runners?per_page=100", s.repo), "--paginate", "--jq",
		`.runners[] | {id, name, status, busy}`)
	if err != nil {
		return nil, fmt.Errorf("check repository runner activity: %w", err)
	}
	return decodeRunnerActivities(output)
}

func decodeRunnerActivities(output string) (runnerActivitySnapshot, error) {
	runners := make(runnerActivitySnapshot)
	decoder := json.NewDecoder(strings.NewReader(output))
	for {
		var runner runnerActivity
		if err := decoder.Decode(&runner); errors.Is(err, io.EOF) {
			return runners, nil
		} else if err != nil {
			return nil, fmt.Errorf("decode repository runner activity: %w", err)
		}
		if runner.ID <= 0 || runner.Name == "" || runner.Busy == nil ||
			(runner.Status != "online" && runner.Status != "offline") {
			return nil, errors.New("GitHub returned incomplete repository runner activity")
		}
		if _, duplicate := runners[runner.Name]; duplicate {
			return nil, fmt.Errorf("GitHub returned multiple runners named %q", runner.Name)
		}
		runners[runner.Name] = &runner
	}
}
