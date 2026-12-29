package main

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

type reloadTestClient struct {
	listener.Client
	poll         func(context.Context) (*scaleset.RunnerScaleSetMessage, error)
	acknowledged chan<- int
}

func (c reloadTestClient) Session() scaleset.RunnerScaleSetSession {
	return scaleset.RunnerScaleSetSession{
		SessionID:  [16]byte{1},
		Statistics: &scaleset.RunnerScaleSetStatistic{},
	}
}

func (c reloadTestClient) GetMessage(ctx context.Context, _, _ int) (*scaleset.RunnerScaleSetMessage, error) {
	return c.poll(ctx)
}

func (c reloadTestClient) DeleteMessage(ctx context.Context, id int) error {
	if c.acknowledged != nil {
		select {
		case c.acknowledged <- id:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestReloadDrainsAdmittedRunner(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	old := config{Repositories: []repositoryConfig{{Repo: "owner/old"}}}
	next := config{Repositories: []repositoryConfig{{Repo: "owner/new"}}}
	reload := make(chan os.Signal, 1)
	started := make(chan *jobAdmission, 1)
	applied := make(chan struct{})
	release := make(chan struct{})
	interrupted := make(chan struct{}, 1)
	done := make(chan struct{})

	go func() {
		defer close(done)
		runReloadable(ctx, old, reload, func() (config, error) { return next, nil },
			func(ctx context.Context, repo, name, labels string, s *scaler) error {
				admission := s.admission
				if repo == "owner/new" {
					if err := s.reloadSessions.readyAfterPoll(ctx); err != nil {
						return err
					}
					close(applied)
					<-ctx.Done()
					return ctx.Err()
				}
				if !admission.begin() {
					return nil
				}
				started <- admission
				select {
				case <-release:
				case <-ctx.Done():
					admission.active.Done()
					interrupted <- struct{}{}
					return ctx.Err()
				}
				admission.active.Done()
				<-ctx.Done()
				return ctx.Err()
			}, time.Second)
	}()
	var admission *jobAdmission
	select {
	case admission = <-started:
	case <-ctx.Done():
		t.Fatal("initial listener did not start")
	}
	reload <- syscall.SIGHUP
	for {
		admission.mu.Lock()
		closed := admission.closed
		admission.mu.Unlock()
		if closed {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("reload did not close admissions")
		case <-time.After(time.Millisecond):
		}
	}
	select {
	case <-applied:
		t.Fatal("reload was applied while a job was active")
	case <-interrupted:
		t.Fatal("reload interrupted the existing runner")
	default:
	}
	if admission.begin() {
		admission.active.Done()
		t.Fatal("new job admitted during reload")
	}
	close(release)
	select {
	case <-applied:
	case <-ctx.Done():
		t.Fatal("reload did not start the new listener after the job exited")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("reload controller did not stop")
	}
}

func TestReloadActivatesOnlyAfterEveryFirstPoll(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	old := testPoolConfig(t, 1, 4096)
	old.Resources = vmResources{8, 4096}
	old.Repositories = []repositoryConfig{{Repo: "owner/old"}}
	next := old
	next.ResourceLimits.MemoryMiB = 8192
	next.Repositories = []repositoryConfig{{
		Repo: "owner/new", ScaleSet: "standard",
		ResourceProfiles: []vmResources{{12, 8192}},
	}}
	reload := make(chan os.Signal, 1)
	oldListening := make(chan struct{})
	oldStopped := make(chan struct{})
	firstPollReturned := make(chan *reloadSessions, 1)
	releaseSecond := make(chan struct{})
	active := make(chan string, 2)
	acknowledged := make(chan int, 1)
	done := make(chan struct{})

	go func() {
		defer close(done)
		runReloadable(ctx, old, reload, func() (config, error) { return next, nil },
			func(ctx context.Context, repo, name, _ string, s *scaler) error {
				if repo == "owner/old" {
					defer close(oldStopped)
					close(oldListening)
					<-ctx.Done()
					return ctx.Err()
				}
				select {
				case <-oldStopped:
				default:
					t.Error("candidate polled before the previous generation stopped")
				}
				if s.pool == nil {
					t.Error("the candidate listener has no shared pool")
				}
				first := true
				s.setID = 1
				s.session = reloadTestClient{
					poll: func(ctx context.Context) (*scaleset.RunnerScaleSetMessage, error) {
						if !first {
							active <- name
							<-ctx.Done()
							return nil, ctx.Err()
						}
						first = false
						if name == "standard" {
							firstPollReturned <- s.reloadSessions
							return &scaleset.RunnerScaleSetMessage{MessageID: 21}, nil
						}
						select {
						case <-releaseSecond:
							// A successful long poll may have no message.
							return nil, nil
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					},
					acknowledged: acknowledged,
				}
				return s.poll(ctx, "test")
			}, time.Second)
	}()
	select {
	case <-oldListening:
	case <-ctx.Done():
		t.Fatal("initial generation did not start")
	}
	reload <- syscall.SIGHUP
	select {
	case sessions := <-firstPollReturned:
		if sessions == nil || sessions.active() {
			t.Fatal("first session had already activated without the second")
		}
	case <-ctx.Done():
		t.Fatal("first candidate poll did not return")
	}
	select {
	case name := <-active:
		t.Fatalf("%s started another poll before the profile scale set's first poll returned", name)
	case id := <-acknowledged:
		t.Fatalf("message %d was acknowledged before the candidate generation activated", id)
	case <-time.After(30 * time.Millisecond):
	}
	close(releaseSecond)
	for range next.runnerTargets() {
		select {
		case <-active:
		case <-ctx.Done():
			t.Fatal("candidate generation did not activate")
		}
	}
	peer, err := next.joinPool(ctx)
	if err != nil {
		t.Fatalf("new pool policy was not published after activation: %v", err)
	}
	peer.close()
	select {
	case id := <-acknowledged:
		if id != 21 {
			t.Errorf("acknowledged message %d, want 21", id)
		}
	case <-ctx.Done():
		t.Fatal("the first poll response was lost on activation")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("controller did not stop after a successful reload")
	}
}

func TestReloadRestartsPreviousGenerationAfterFirstPollFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	old := testPoolConfig(t, 1, 4096)
	old.Repositories = []repositoryConfig{{Repo: "owner/old"}}
	next := old
	next.ResourceLimits.MemoryMiB = 8192
	next.Repositories = []repositoryConfig{{Repo: "owner/one"}, {Repo: "owner/two"}}
	reload := make(chan os.Signal, 1)
	oldListening := make(chan struct{}, 2)
	firstCandidate := make(chan struct{})
	firstStopped := make(chan struct{})
	acknowledged := make(chan int, 1)
	done := make(chan struct{})

	go func() {
		defer close(done)
		runReloadable(ctx, old, reload, func() (config, error) { return next, nil },
			func(ctx context.Context, repo, _, _ string, s *scaler) error {
				switch repo {
				case "owner/old":
					oldListening <- struct{}{}
				case "owner/one":
					defer close(firstStopped)
					s.setID = 1
					s.session = reloadTestClient{
						poll: func(ctx context.Context) (*scaleset.RunnerScaleSetMessage, error) {
							select {
							case <-firstCandidate:
								t.Error("candidate polled twice despite the other repository's first poll failing")
								<-ctx.Done()
								return nil, ctx.Err()
							default:
								close(firstCandidate)
								return &scaleset.RunnerScaleSetMessage{MessageID: 21}, nil
							}
						},
						acknowledged: acknowledged,
					}
					return s.poll(ctx, "test-one")
				case "owner/two":
					s.setID = 2
					s.session = reloadTestClient{poll: func(ctx context.Context) (*scaleset.RunnerScaleSetMessage, error) {
						select {
						case <-firstCandidate:
							if peer, err := next.joinPool(ctx); err == nil {
								peer.close()
								t.Error("a peer joined the candidate policy before activation")
							}
							return nil, errors.New("candidate message queue unavailable")
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}}
					return s.poll(ctx, "test-two")
				}
				<-ctx.Done()
				return ctx.Err()
			}, time.Second)
	}()
	select {
	case <-oldListening:
	case <-ctx.Done():
		t.Fatal("initial generation did not start")
	}
	reload <- syscall.SIGHUP
	select {
	case <-oldListening:
		select {
		case <-firstStopped:
		default:
			t.Fatal("previous configuration restarted before all candidate sessions closed")
		}
	case <-ctx.Done():
		t.Fatal("controller did not restart the previous configuration")
	}
	select {
	case id := <-acknowledged:
		t.Fatalf("message %d was acknowledged by a candidate that never activated", id)
	default:
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("controller did not stop after restoring the previous configuration")
	}
}
