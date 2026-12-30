package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
)

const (
	scaleSetSessionStartTimeout = 45 * time.Second
	reloadActivationTimeout     = scaleSetSessionStartTimeout + scaleset.MessagePollTimeout + 15*time.Second
)

type jobAdmission struct {
	pool          *qemuPool
	mu            sync.Mutex
	closed        bool
	pending       context.Context
	cancelPending context.CancelFunc
	active        sync.WaitGroup
}

func (a *jobAdmission) begin() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return false
	}
	a.active.Add(1)
	return true
}

func (a *jobAdmission) close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	if a.cancelPending != nil {
		a.cancelPending()
	}
}

func (a *jobAdmission) pendingContext() context.Context {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pending == nil {
		a.pending, a.cancelPending = context.WithCancel(context.Background())
		if a.closed {
			a.cancelPending()
		}
	}
	return a.pending
}

type repositoryMonitor func(context.Context, string, string, string, *scaler) error

// reloadSessions holds each candidate listener at its first successful queue
// response until every repository can poll.
type reloadSessions struct {
	connected chan struct{}
	failed    chan error
	activate  chan struct{}
}

func newReloadSessions(repositories int) *reloadSessions {
	return &reloadSessions{
		connected: make(chan struct{}, repositories),
		failed:    make(chan error, repositories),
		activate:  make(chan struct{}),
	}
}

func (r *reloadSessions) readyAfterPoll(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r == nil || r.active() {
		return nil
	}
	select {
	case r.connected <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-r.activate:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *reloadSessions) active() bool {
	select {
	case <-r.activate:
		return true
	default:
		return false
	}
}

func (r *reloadSessions) wait(ctx context.Context, repositories int) error {
	ctx, cancel := context.WithTimeout(ctx, reloadActivationTimeout)
	defer cancel()
	for range repositories {
		select {
		case <-r.connected:
		case err := <-r.failed:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return ctx.Err()
}

func monitorRepositories(ctx context.Context, cfg config, admission *jobAdmission, sessions *reloadSessions,
	monitor repositoryMonitor, retryDelay time.Duration,
) {
	var listeners sync.WaitGroup
	activityCaches := make(map[string]*runnerActivityCache)
	defer func() {
		for _, cache := range activityCaches {
			cache.close()
		}
	}()
	for _, entry := range cfg.runnerTargets() {
		key := strings.ToLower(entry.Repo)
		cache := activityCaches[key]
		if cache == nil {
			loader := provisioner{repo: entry.Repo, config: cfg}
			cache = newRunnerActivityCache(ctx, loader.loadRunnerActivities)
			activityCaches[key] = cache
		}
		listeners.Go(func() {
			// The scale set owns its runners until shutdown, across listener sessions.
			targetConfig := cfg
			targetConfig.Resources = entry.Resources
			s := &scaler{
				provisioner:    provisioner{repo: entry.Repo, config: targetConfig, pool: admission.pool, activityCache: cache},
				admission:      admission,
				reloadSessions: sessions,
			}
			defer s.stopWorkers()
			for ctx.Err() == nil {
				err := monitor(ctx, entry.Repo, entry.ScaleSet, strings.Join(entry.Labels, ","), s)
				if ctx.Err() != nil {
					return
				}
				if sessions != nil && !sessions.active() {
					if err == nil {
						err = fmt.Errorf("listener disconnected before activation")
					}
					sessions.failed <- fmt.Errorf("%s: %w", entry.Repo, err)
					return
				}
				if err != nil {
					log.Printf("%s: listener stopped: %v; retrying in %s", entry.Repo, err, retryDelay)
				} else {
					log.Printf("%s: listener disconnected; retrying in %s", entry.Repo, retryDelay)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(retryDelay):
				}
			}
		})
	}
	listeners.Wait()
}

type repositoryGeneration struct {
	admission *jobAdmission
	cancel    context.CancelFunc
	stopped   <-chan struct{}
}

func startRepositoryGeneration(ctx context.Context, cfg config, pool *qemuPool, sessions *reloadSessions,
	monitor repositoryMonitor, retryDelay time.Duration,
) repositoryGeneration {
	ctx, cancel := context.WithCancel(ctx)
	admission := &jobAdmission{pool: pool}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		monitorRepositories(ctx, cfg, admission, sessions, monitor, retryDelay)
	}()
	return repositoryGeneration{admission, cancel, stopped}
}

func (g repositoryGeneration) stop() {
	g.cancel()
	<-g.stopped
}

func (g repositoryGeneration) drain(ctx context.Context) {
	g.admission.close()
	drained := make(chan struct{})
	go func() {
		g.admission.active.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-ctx.Done():
	}
}

func runReloadable(ctx context.Context, cfg config, reload <-chan os.Signal,
	readConfig func() (config, error), monitor repositoryMonitor, retryDelay time.Duration,
) error {
	pool, err := cfg.joinPool(ctx)
	if err != nil {
		return err
	}
	defer func() { pool.close() }()
	current := startRepositoryGeneration(ctx, cfg, pool, nil, monitor, retryDelay)
	defer func() { current.stop() }()
	for ctx.Err() == nil {
		next, changed := waitForConfigChange(ctx, cfg, reload, readConfig)
		if !changed {
			return nil
		}

		log.Print("configuration reload requested; waiting for admitted jobs to finish")
		current.drain(ctx)
		current.stop()
		if ctx.Err() != nil {
			return nil
		}

		targetCount := len(next.runnerTargets())
		sessions := newReloadSessions(targetCount)
		candidatePool := pool
		reusePool := pool.matchesDirectory(next)
		var err error
		if !reusePool {
			candidatePool, err = next.joinPool(ctx)
		}
		var candidate repositoryGeneration
		if err == nil {
			candidate = startRepositoryGeneration(ctx, next, candidatePool, sessions, monitor, retryDelay)
			err = sessions.wait(ctx, targetCount)
			if err == nil && reusePool {
				// Candidate listeners are waiting for activation. Keep the
				// old policy published until every listener is ready.
				err = pool.updatePolicy(ctx, next.poolPolicy())
			}
			if err != nil {
				candidate.stop()
			}
		}
		if err != nil {
			if !reusePool {
				candidatePool.close()
			}
			if ctx.Err() != nil {
				return nil
			}
			log.Printf("configuration reload failed: %v; restarting the previous configuration", err)
			current = startRepositoryGeneration(ctx, cfg, pool, nil, monitor, retryDelay)
			continue
		}

		if !reusePool {
			pool.close()
			pool = candidatePool
		}
		cfg = next
		current = candidate
		close(sessions.activate)
		log.Printf("configuration reloaded (%d repositories connected)", len(cfg.Repositories))
	}
	return nil
}

func waitForConfigChange(ctx context.Context, current config, reload <-chan os.Signal,
	readConfig func() (config, error),
) (config, bool) {
	for {
		select {
		case <-ctx.Done():
			return config{}, false
		case <-reload:
			next, err := readConfig()
			if err != nil {
				log.Printf("configuration reload rejected: %v", err)
				continue
			}
			if reflect.DeepEqual(next, current) {
				log.Print("configuration unchanged")
				continue
			}
			return next, true
		}
	}
}
