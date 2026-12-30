package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

func TestSharedRunnerSlot(t *testing.T) {
	work := t.TempDir()
	first, err := waitForRunnerSlot(context.Background(), work, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	second, err := waitForRunnerSlot(ctx, work, 1)
	if second.File != nil {
		second.Close()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second runner acquired an occupied slot or failed unexpectedly: %v", err)
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	second, err = waitForRunnerSlot(ctx, work, 1)
	if err != nil {
		t.Fatal(err)
	}
	second.Close()
}

func TestMonitorRepositoriesRetriesIndependently(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cfg := config{Repositories: []repositoryConfig{
		{Repo: "owner/first", ScaleSet: "first-scale"},
		{Repo: "owner/second", ScaleSet: "second-scale"},
	}}
	started := make(chan string, 4)
	done := make(chan struct{})
	firstFailed := false
	go func() {
		defer close(done)
		monitorRepositories(ctx, cfg, &jobAdmission{}, nil, func(ctx context.Context, repo, name, labels string, s *scaler) error {
			started <- name
			if repo == "owner/first" && !firstFailed {
				firstFailed = true
				return errors.New("temporary error")
			}
			<-ctx.Done()
			return ctx.Err()
		}, 5*time.Millisecond)
	}()

	count := map[string]int{}
	for range 3 {
		select {
		case name := <-started:
			count[name]++
		case <-ctx.Done():
			t.Fatalf("listeners did not both start and retry independently: %v", count)
		}
	}
	if count["first-scale"] != 2 || count["second-scale"] != 1 {
		t.Fatalf("unexpected starts: %v", count)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("controller did not wait for listeners to exit")
	}
}

func TestListenerReconnectKeepsActiveRunner(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	entry := repositoryConfig{Repo: "owner/repo", ScaleSet: "test"}
	cfg := config{Repositories: []repositoryConfig{entry}}
	reconnected := make(chan error, 1)
	stopped := make(chan struct{})
	var running *worker
	var workerCtx context.Context
	go func() {
		defer close(stopped)
		monitorRepositories(ctx, cfg, &jobAdmission{}, nil, func(ctx context.Context, _, _, _ string, s *scaler) error {
			if running == nil {
				activeCtx, stop := context.WithCancel(ctx)
				workerCtx = activeCtx
				done := make(chan error, 1)
				running = &worker{name: "test-runner", cancel: stop, done: done}
				s.workers = []*worker{running}
				go func() {
					<-activeCtx.Done()
					done <- activeCtx.Err()
				}()
				return errors.New("GitHub disconnected")
			}
			if (len(s.workers) != 1 || s.workers[0] != running) || workerCtx.Err() != nil {
				reconnected <- errors.New("reconnect stopped or lost the active runner")
			} else {
				reconnected <- nil
			}
			<-ctx.Done()
			return ctx.Err()
		}, time.Millisecond)
	}()
	select {
	case err := <-reconnected:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("listener did not reconnect")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("controller did not stop its active runner during shutdown")
	}
}

func TestExistingScaleSetLabelCompatibility(t *testing.T) {
	desired := &scaleset.RunnerScaleSet{Name: "tart-scale", Labels: []scaleset.Label{
		{Name: "tart-scale"}, {Name: "arm64"},
	}}
	if err := checkScaleSetLabels(nil, desired); err != nil {
		t.Fatal(err)
	}
	existing := &scaleset.RunnerScaleSet{Labels: []scaleset.Label{{Name: "ARM64"}, {Name: "TART-SCALE"}}}
	if err := checkScaleSetLabels(existing, desired); err != nil {
		t.Fatal(err)
	}
	existing.Labels[0].Name = "linux"
	if err := checkScaleSetLabels(existing, desired); err == nil {
		t.Fatal("existing scale set with different labels was accepted")
	}
}

func TestScaleDoesNotProvisionFromAggregateStats(t *testing.T) {
	s := &scaler{provisioner: provisioner{repo: "owner/repo"}, admission: &jobAdmission{}}
	message := &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}
	if err := s.Scale(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if len(s.workers) != 0 || len(s.offers) != 0 {
		t.Fatal("aggregate statistics must not start a worker without a workflow run identity")
	}
}

func TestOffersPreferAssignmentAndDiscardTerminalRequests(t *testing.T) {
	first := scaleset.JobMessageBase{RunnerRequestID: 111, WorkflowRunID: 1001}
	second := scaleset.JobMessageBase{RunnerRequestID: 222, WorkflowRunID: 1002}
	third := scaleset.JobMessageBase{RunnerRequestID: 333, WorkflowRunID: 1003}
	s := &scaler{}
	s.updateOffers(&scaleset.RunnerScaleSetMessage{
		MessageID: 1,
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: first},
			{JobMessageBase: second},
			{JobMessageBase: third},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 444}},
		},
		JobStartedMessages: []*scaleset.JobStarted{{JobMessageBase: third}},
	})
	if len(s.offers) != 2 || !s.offers[0].acquire || !s.offers[1].acquire {
		t.Fatalf("expected the two available offers with valid identities: %+v", s.offers)
	}

	s.updateOffers(&scaleset.RunnerScaleSetMessage{
		MessageID:            2,
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: first}},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: first}},
		JobCompletedMessages: []*scaleset.JobCompleted{{JobMessageBase: second}},
	})
	if len(s.offers) != 1 || s.offers[0].acquire || s.offers[0].identity.requestID != first.RunnerRequestID {
		t.Fatalf("expected one already-assigned offer with the original identity: %+v", s.offers)
	}
}

// In scheduling tests the mock declines acquisition, so no live GitHub calls
// or VM startup can follow the acquisition request.
type decliningSession struct {
	listener.Client
	onAcquire func(context.Context, []int64) ([]int64, error)
}

func (s decliningSession) AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error) {
	return s.onAcquire(ctx, requestIDs)
}

func TestScalePollsWhileWaitingForSlotAndAcquiresUnderLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	work := t.TempDir()
	slot, err := waitForRunnerSlot(ctx, work, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Close()
	gh := filepath.Join(work, "fake-github-cli")
	if err := os.WriteFile(gh, []byte(`#!/bin/sh
case "$1" in
api)
	[ "$2" = --hostname ] && [ "$3" = github.com ] || exit 1
	case "$4" in
	*/actions/runs/*) printf '%s\n' '{"status":"queued","head_repository":{"full_name":"owner/repo"}}' ;;
	*) printf '%s\n' owner/repo ;;
	esac
	;;
auth)
	[ "$2" = token ] && [ "$3" = --hostname ] && [ "$4" = github.com ] || exit 1
	printf '%s
' local-test-token
	;;
*) exit 1 ;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	acquired := make(chan []int64, 1)
	locked := make(chan error, 1)
	s := &scaler{
		provisioner: provisioner{repo: "owner/repo", config: config{WorkDir: work, GHPath: gh}},
		admission:   &jobAdmission{},
		sessionCtx:  ctx,
		session: decliningSession{onAcquire: func(ctx context.Context, requests []int64) ([]int64, error) {
			select {
			case acquired <- requests:
			default:
			}
			lockCtx, stop := context.WithTimeout(ctx, 20*time.Millisecond)
			defer stop()
			other, err := waitForRunnerSlot(lockCtx, work, 1)
			if other.File != nil {
				other.Close()
			}
			locked <- err
			return nil, nil
		}},
	}
	msg := &scaleset.RunnerScaleSetMessage{JobAvailableMessages: []*scaleset.JobAvailable{
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 123, WorkflowRunID: 456}},
	}}
	polled := make(chan error, 1)
	go func() { polled <- s.Scale(ctx, msg) }()
	select {
	case err := <-polled:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("Scale blocked while another repository held the runner slot")
	}
	if len(s.workers) == 0 {
		t.Fatal("no worker waiting for the offered request")
	}
	defer func() {
		cancel()
		s.admission.active.Wait()
	}()
	select {
	case <-acquired:
		t.Fatal("GitHub acquisition started before the shared slot became available")
	default:
	}
	if err := slot.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case ids := <-acquired:
		if !slices.Equal(ids, []int64{123}) {
			t.Fatalf("unexpected acquisition: %v", ids)
		}
	case err := <-s.workers[0].done:
		t.Fatalf("worker stopped before trying to acquire the job: %v", err)
	case <-ctx.Done():
		t.Fatal("worker did not try to acquire the job after the slot was released")
	}
	select {
	case err := <-locked:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("worker did not retain the slot during acquisition: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("acquisition did not finish")
	}
	select {
	case err := <-s.workers[0].done:
		if !errors.Is(err, errOfferDeclined) {
			t.Fatalf("worker did not recognize the remote acquisition was declined: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("worker did not exit after the decline")
	}
}

func TestWaitingOfferIsCanceledOnReloadDisconnectOrCompletion(t *testing.T) {
	for _, reason := range []string{"reload", "disconnect", "job canceled"} {
		t.Run(reason, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			sessionCtx, disconnect := context.WithCancel(ctx)
			defer disconnect()
			work := t.TempDir()
			slot, err := waitForRunnerSlot(ctx, work, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer slot.Close()
			s := &scaler{
				provisioner: provisioner{repo: "owner/repo", config: config{WorkDir: work}},
				admission:   &jobAdmission{},
				sessionCtx:  sessionCtx,
			}
			defer func() {
				cancel()
				s.admission.active.Wait()
			}()
			job := scaleset.JobMessageBase{RunnerRequestID: 123, WorkflowRunID: 456}
			if err := s.Scale(ctx, &scaleset.RunnerScaleSetMessage{
				JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: job}},
			}); err != nil {
				t.Fatal(err)
			}
			if len(s.workers) == 0 {
				t.Fatal("no worker waiting for the offered request")
			}
			done := s.workers[0].done
			switch reason {
			case "reload":
				s.admission.close()
			case "disconnect":
				disconnect()
			case "job canceled":
				if err := s.Scale(ctx, &scaleset.RunnerScaleSetMessage{
					JobCompletedMessages: []*scaleset.JobCompleted{{JobMessageBase: job, Result: "canceled"}},
				}); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case err := <-done:
				if !errors.Is(err, errOfferInterrupted) {
					t.Fatalf("unclaimed offer failed unexpectedly: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("unclaimed offer was not canceled")
			}
			remote := &trackingMessageSession{}
			client := &messageClient{Client: remote, pending: s.messages}
			if err := client.DeleteMessage(ctx, 0); err != nil {
				t.Fatal(err)
			}
			if acked := len(remote.deleted) > 0; acked != (reason == "job canceled") {
				t.Fatalf("%s: unexpected acknowledgment state: %t", reason, acked)
			}
		})
	}
}

type trackingMessageSession struct {
	listener.Client
	deleted []int
}

func (s *trackingMessageSession) GetMessage(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
	return nil, nil
}

func (s *trackingMessageSession) DeleteMessage(ctx context.Context, id int) error {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		return errors.New("delete message has no deadline")
	}
	s.deleted = append(s.deleted, id)
	return nil
}

func TestMessageAcknowledgmentWaitsForEveryRequest(t *testing.T) {
	ctx := context.Background()
	first := scaleset.JobMessageBase{RunnerRequestID: 11, WorkflowRunID: 111}
	second := scaleset.JobMessageBase{RunnerRequestID: 22, WorkflowRunID: 222}
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID: 7,
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: first},
			{JobMessageBase: second},
		},
	}
	s := &scaler{messages: make(messageAcks)}
	s.updateOffers(msg)
	remote := &trackingMessageSession{}
	client := &messageClient{Client: remote, pending: s.messages}
	if err := client.DeleteMessage(ctx, msg.MessageID); err != nil {
		t.Fatal(err)
	}
	if len(remote.deleted) != 0 {
		t.Fatalf("unclaimed message acknowledged: %v", remote.deleted)
	}
	s.messages.resolve(identityOf(first))
	s.updateOffers(msg)
	if len(s.messages[msg.MessageID]) != 1 {
		t.Fatal("redelivery reintroduced a request already processed")
	}
	if _, err := client.GetMessage(ctx, msg.MessageID, 1); err != nil {
		t.Fatal(err)
	}
	if len(remote.deleted) != 0 {
		t.Fatalf("message acknowledged with one outstanding request: %v", remote.deleted)
	}
	s.updateOffers(&scaleset.RunnerScaleSetMessage{
		MessageID: 8,
		JobCompletedMessages: []*scaleset.JobCompleted{
			{JobMessageBase: second, Result: "canceled"},
		},
	})
	if _, err := client.GetMessage(ctx, 8, 1); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(remote.deleted, []int{msg.MessageID}) {
		t.Fatalf("message was not acknowledged after all requests ended: %v", remote.deleted)
	}
}

func TestAggregateStatisticsDoNotStopIndividualRunners(t *testing.T) {
	for _, prepared := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		s := &scaler{workers: []*worker{{
			offerID:  jobIdentity{requestID: 11},
			prepared: prepared,
			cancel:   cancel,
			done:     make(chan error),
		}}}
		for _, message := range []*scaleset.RunnerScaleSetMessage{
			{Statistics: &scaleset.RunnerScaleSetStatistic{}},
			nil,
			{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 20}},
		} {
			if err := s.Scale(ctx, message); err != nil {
				t.Fatal(err)
			}
			if ctx.Err() != nil {
				t.Fatalf("aggregate statistics canceled an individual runner (prepared=%t)", prepared)
			}
		}
		cancel()
	}
}

func TestDeclinedAcquisitionKeepsExplicitAssignment(t *testing.T) {
	job := scaleset.JobMessageBase{RunnerRequestID: 11, WorkflowRunID: 111}
	done := make(chan error, 1)
	s := &scaler{
		workers: []*worker{{offerID: identityOf(job), cancel: func() {}, done: done}},
	}
	s.updateOffers(&scaleset.RunnerScaleSetMessage{
		MessageID:           7,
		JobAssignedMessages: []*scaleset.JobAssigned{{JobMessageBase: job}},
	})
	done <- errOfferDeclined
	if err := s.observeWorkers(nil); err != nil {
		t.Fatal(err)
	}
	if len(s.workers) != 0 || len(s.offers) != 1 || s.offers[0].acquire || s.offers[0].workflowRunID != job.WorkflowRunID {
		t.Fatalf("explicit assignment was not eligible to recover after acquisition was declined: %+v", s.offers)
	}
	if len(s.messages[7]) != 1 {
		t.Fatal("unprocessed assignment was made eligible for acknowledgment")
	}
}

func TestOpaqueAssignmentsReleaseOnlyMatchingMessages(t *testing.T) {
	first := scaleset.JobMessageBase{JobID: "d1be709f-f91d-4bc1-ac28-a878d07e7ab8", WorkflowRunID: 101}
	second := scaleset.JobMessageBase{JobID: "b6883344-1848-4a24-9ef5-dcba211479eb", WorkflowRunID: 101}
	var s scaler
	s.updateOffers(&scaleset.RunnerScaleSetMessage{
		MessageID: 1,
		JobAssignedMessages: []*scaleset.JobAssigned{
			{JobMessageBase: first},
			{JobMessageBase: second},
			{JobMessageBase: scaleset.JobMessageBase{WorkflowRunID: 101}},
			{JobMessageBase: scaleset.JobMessageBase{JobID: "missing-run"}},
		},
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{JobID: "missing-request", WorkflowRunID: 101}},
		},
	})
	if len(s.offers) != 2 || s.offers[0].acquire || s.offers[1].acquire {
		t.Fatalf("expected exactly two assignments that need no acquisition: %+v", s.offers)
	}
	s.updateOffers(&scaleset.RunnerScaleSetMessage{
		MessageID:            2,
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: first}},
		JobCompletedMessages: []*scaleset.JobCompleted{{}},
	})
	if len(s.offers) != 2 || len(s.messages[1]) != 2 || len(s.messages[2]) != 1 {
		t.Fatal("a duplicate assignment or an empty completion changed unrelated requests")
	}

	s.updateOffers(&scaleset.RunnerScaleSetMessage{
		MessageID: 3,
		JobCompletedMessages: []*scaleset.JobCompleted{
			{JobMessageBase: scaleset.JobMessageBase{JobID: first.JobID}},
		},
	})
	if len(s.offers) != 1 || s.offers[0].identity.jobID != second.JobID {
		t.Fatalf("an opaque job completion removed the wrong offers: %+v", s.offers)
	}
	if len(s.messages[1]) != 1 || s.messages[1][0].jobID != second.JobID || len(s.messages[2]) != 0 {
		t.Fatalf("an opaque job completion resolved the wrong acknowledgments: %+v", s.messages)
	}
}

func TestAssignedAndAvailableEventsShareBothIdentifiers(t *testing.T) {
	assigned := scaleset.JobMessageBase{JobID: "c9879b5e-8b9e-4365-8c70-28c4f3ea767d", WorkflowRunID: 111}
	available := assigned
	available.RunnerRequestID = 22
	var s scaler
	s.updateOffers(&scaleset.RunnerScaleSetMessage{
		MessageID:           1,
		JobAssignedMessages: []*scaleset.JobAssigned{{JobMessageBase: assigned}},
	})
	s.updateOffers(&scaleset.RunnerScaleSetMessage{
		MessageID:            2,
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: available}},
	})
	if len(s.offers) != 1 || s.offers[0].acquire || s.offers[0].identity != identityOf(available) {
		t.Fatalf("the same job should remain one explicit assignment with both IDs: %+v", s.offers)
	}
	s.updateOffers(&scaleset.RunnerScaleSetMessage{
		MessageID:          3,
		JobStartedMessages: []*scaleset.JobStarted{{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 22}}},
	})
	if len(s.offers) != 0 || len(s.messages[1]) != 0 || len(s.messages[2]) != 0 {
		t.Fatalf("the numeric start event should resolve both representations: offers=%+v messages=%+v", s.offers, s.messages)
	}
}

func TestWaitingOpaqueAssignmentIgnoresOtherJobs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	work := t.TempDir()
	slot, err := waitForRunnerSlot(ctx, work, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Close()
	s := &scaler{
		provisioner: provisioner{repo: "owner/repo", config: config{WorkDir: work}},
		admission:   &jobAdmission{},
		sessionCtx:  ctx,
	}
	defer func() {
		cancel()
		s.admission.active.Wait()
	}()
	jobID := "11a8fd0d-3e7e-4f87-a43a-2e4fe8833b76"
	if err := s.Scale(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID: 1,
		JobAssignedMessages: []*scaleset.JobAssigned{
			{JobMessageBase: scaleset.JobMessageBase{JobID: jobID, WorkflowRunID: 123}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if len(s.workers) == 0 || s.workers[0].offerID.jobID != jobID {
		t.Fatal("the opaque assignment did not start a worker waiting for the slot")
	}
	done := s.workers[0].done
	stopWorker := s.workers[0].cancel
	canceled := false
	s.workers[0].cancel = func() {
		canceled = true
		stopWorker()
	}
	if err := s.Scale(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID: 2,
		JobCompletedMessages: []*scaleset.JobCompleted{
			{JobMessageBase: scaleset.JobMessageBase{JobID: "different-job"}},
			{},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if len(s.messages[1]) != 1 {
		t.Fatal("unrelated completion released the assignment acknowledgment")
	}
	if canceled {
		t.Fatal("unrelated completion canceled the assignment")
	}
	if err := s.Scale(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID: 3,
		JobCompletedMessages: []*scaleset.JobCompleted{
			{JobMessageBase: scaleset.JobMessageBase{JobID: jobID}, Result: "canceled"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, errOfferInterrupted) {
			t.Fatalf("matching completion ended with unexpected error: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("matching completion did not cancel the waiting assignment")
	}
	if len(s.messages[1]) != 0 {
		t.Fatal("matching completion did not release the assignment acknowledgment")
	}
}

func TestOfferRemainsUnacknowledgedAfterVMStartupFailure(t *testing.T) {
	const messageID = 31
	jobID := jobIdentity{jobID: "c6a391e1-cc22-404e-9959-455ea901a5e4"}
	jitReady := make(chan struct{})
	done := make(chan error, 1)
	s := &scaler{
		workers:  []*worker{{offerID: jobID, jitReady: jitReady, done: done, cancel: func() {}}},
		messages: messageAcks{messageID: {jobID}},
	}
	remote := &trackingMessageSession{}
	client := &messageClient{Client: remote, pending: s.messages}

	close(jitReady)
	if err := s.observeWorkers(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetMessage(context.Background(), messageID, 1); err != nil {
		t.Fatal(err)
	}
	if len(remote.deleted) != 0 || !s.workers[0].prepared {
		t.Fatal("issuing the JIT configuration should never acknowledge the offer")
	}

	bootErr := errors.New("VM startup failed")
	done <- bootErr
	if err := s.observeWorkers(nil); !errors.Is(err, bootErr) {
		t.Fatalf("startup failure did not restart the listener: %v", err)
	}
	if err := client.DeleteMessage(context.Background(), messageID); err != nil {
		t.Fatal(err)
	}
	if len(remote.deleted) != 0 {
		t.Fatal("startup failure acknowledged an offer needed for retry")
	}
}

func TestJobStartAcknowledgesPreparedOffer(t *testing.T) {
	const messageID = 31
	jobID := jobIdentity{jobID: "53e8756d-0c63-4d2a-905c-77fe8fd3c40c"}
	s := &scaler{
		workers:  []*worker{{name: "runner", offerID: jobID, prepared: true}},
		messages: messageAcks{messageID: {jobID}},
	}
	if err := s.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{
		MessageID: 32,
		JobStartedMessages: []*scaleset.JobStarted{
			{RunnerName: "runner", JobMessageBase: scaleset.JobMessageBase{JobID: jobID.jobID}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	remote := &trackingMessageSession{}
	client := &messageClient{Client: remote, pending: s.messages}
	if _, err := client.GetMessage(context.Background(), 32, 1); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(remote.deleted, []int{messageID}) {
		t.Fatalf("the observed job start did not acknowledge its offer: %v", remote.deleted)
	}
}

func TestBridgingEventRemovesDuplicateWaitingAssignment(t *testing.T) {
	byRequest := scaleset.JobMessageBase{RunnerRequestID: 22, WorkflowRunID: 111}
	byJobID := scaleset.JobMessageBase{JobID: "643ba0fc-d8c7-4984-85a3-c53406cf6715", WorkflowRunID: 111}
	both := byRequest
	both.JobID = byJobID.JobID
	for _, active := range []bool{false, true} {
		s := &scaler{}
		if active {
			s.workers = []*worker{{offerID: identityOf(byRequest)}}
		}
		s.updateOffers(&scaleset.RunnerScaleSetMessage{
			MessageID:            1,
			JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: byRequest}},
			JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: byJobID}},
		})
		s.updateOffers(&scaleset.RunnerScaleSetMessage{
			MessageID:            2,
			JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: both}},
		})
		if active {
			if len(s.offers) != 0 || s.workers[0].offerID != identityOf(both) || s.workers[0].assignment == nil {
				t.Fatalf("linked job still depended on a duplicate queued assignment: worker=%+v queue=%+v", s.workers, s.offers)
			}
		} else if len(s.offers) != 1 || s.offers[0].acquire || s.offers[0].identity != identityOf(both) {
			t.Fatalf("linked IDs should result in one assigned offer: %+v", s.offers)
		}
		s.updateOffers(&scaleset.RunnerScaleSetMessage{
			MessageID:            3,
			JobCompletedMessages: []*scaleset.JobCompleted{{JobMessageBase: byRequest}},
		})
		if len(s.offers) != 0 || len(s.messages[1]) != 0 || len(s.messages[2]) != 0 {
			t.Fatalf("completion did not resolve all linked copies: queue=%+v messages=%+v", s.offers, s.messages)
		}
	}
}

func TestRedeliveredOfferRecoversPreviouslyAcquiredRequest(t *testing.T) {
	for _, stage := range []string{"JIT configuration", "VM startup"} {
		t.Run(stage, func(t *testing.T) {
			job := scaleset.JobMessageBase{RunnerRequestID: 123, WorkflowRunID: 456}
			other := scaleset.JobMessageBase{RunnerRequestID: 321, WorkflowRunID: 654}
			acquired := make(chan struct{})
			close(acquired)
			jitReady := make(chan struct{})
			if stage == "VM startup" {
				close(jitReady)
			}
			done := make(chan error, 1)
			failure := errors.New(stage + " failed")
			done <- failure
			s := &scaler{
				workers: []*worker{{offerID: identityOf(job), acquired: acquired, jitReady: jitReady, done: done, cancel: func() {}}},
			}
			if err := s.observeWorkers(nil); !errors.Is(err, failure) {
				t.Fatalf("unexpected worker exit: %v", err)
			}
			s.updateOffers(&scaleset.RunnerScaleSetMessage{
				MessageID: 1,
				JobAvailableMessages: []*scaleset.JobAvailable{
					{JobMessageBase: job},
					{JobMessageBase: other},
				},
			})
			if len(s.offers) != 2 || s.offers[0].acquire || !s.offers[1].acquire {
				t.Fatalf("only the exact previously acquired request may skip acquisition: %+v", s.offers)
			}
			s.updateOffers(&scaleset.RunnerScaleSetMessage{
				MessageID:            2,
				JobCompletedMessages: []*scaleset.JobCompleted{{JobMessageBase: job}},
			})
			if len(s.acquiredOffers) != 0 {
				t.Fatalf("completion did not clear the previous acquisition: %+v", s.acquiredOffers)
			}
		})
	}
}

func TestWorkerExitRecordsAcquisitionAfterAnEarlierEmptyRead(t *testing.T) {
	job := scaleset.JobMessageBase{RunnerRequestID: 123, WorkflowRunID: 456}
	id := identityOf(job)
	acquired := make(chan struct{})
	done := make(chan error, 1)
	w := &worker{offerID: id, acquired: acquired, done: done, cancel: func() {}}
	s := &scaler{workers: []*worker{w}, messages: messageAcks{1: {id}}}
	if err := s.observeWorkers(nil); err != nil || len(s.acquiredOffers) != 0 {
		t.Fatalf("worker should still be waiting for the acquisition: %v, %+v", err, s.acquiredOffers)
	}

	// AcquireJobs and the failing JIT request finish after the observer's
	// first nonblocking read, before it receives the worker result.
	close(acquired)
	jitErr := errors.New("JIT request failed")
	done <- jitErr
	if err := s.finishWorker(w, <-done); !errors.Is(err, jitErr) {
		t.Fatalf("unexpected worker exit: %v", err)
	}
	if len(s.workers) != 0 || s.acquiredOffers[id.requestID] != id || len(s.messages[1]) != 1 {
		t.Fatalf("exit lost the acquisition or acknowledged the offer: acquired=%+v pending=%+v", s.acquiredOffers, s.messages)
	}
	s.updateOffers(&scaleset.RunnerScaleSetMessage{
		MessageID:            2,
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: job}},
	})
	if len(s.offers) != 1 || s.offers[0].acquire {
		t.Fatalf("a redelivered, already acquired request should be eligible without another AcquireJobs call: %+v", s.offers)
	}
}

func TestSuccessfulVMExitWithoutMatchingJobKeepsOffer(t *testing.T) {
	const messageID = 31
	const runner = "ephemeral"
	offered := jobIdentity{requestID: 123, jobID: "offered-job"}
	another := scaleset.JobMessageBase{RunnerRequestID: 321, JobID: "different-job"}
	cases := map[string]*scaleset.RunnerScaleSetMessage{
		"no lifecycle event": nil,
		"different job started": {
			JobStartedMessages: []*scaleset.JobStarted{{RunnerName: runner, JobMessageBase: another}},
		},
		"different job completed": {
			JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: runner, JobMessageBase: another}},
		},
	}
	for name, message := range cases {
		t.Run(name, func(t *testing.T) {
			acquired := make(chan struct{})
			close(acquired)
			done := make(chan error, 1)
			done <- nil
			s := &scaler{
				workers: []*worker{{
					name: runner, acquired: acquired, done: done, offerID: offered, prepared: true, cancel: func() {},
				}},
				messages: messageAcks{messageID: {offered}},
			}
			if err := s.Scale(t.Context(), message); !errors.Is(err, errOfferUnconfirmed) {
				t.Fatalf("expected a reconnect to recover the unconfirmed offer: %v", err)
			}
			remote := &trackingMessageSession{}
			client := &messageClient{Client: remote, pending: s.messages}
			if err := client.DeleteMessage(t.Context(), messageID); err != nil {
				t.Fatal(err)
			}
			if len(remote.deleted) != 0 || len(s.workers) != 0 || s.acquiredOffers[offered.requestID] != offered {
				t.Fatalf("successful VM exit discarded the outstanding offer: deleted=%v acquired=%+v", remote.deleted, s.acquiredOffers)
			}
		})
	}
}

func TestCancelingVMForDifferentCompletedJobKeepsOffer(t *testing.T) {
	const offerMessageID = 31
	const runner = "ephemeral"
	offered := jobIdentity{requestID: 123, jobID: "offered-job"}
	completed := scaleset.JobMessageBase{RunnerRequestID: 321, JobID: "different-job"}
	done := make(chan error, 1)
	w := &worker{
		name: runner, prepared: true, offerID: offered, done: done,
		cancel: func() { done <- context.Canceled },
	}
	s := &scaler{workers: []*worker{w}, messages: messageAcks{offerMessageID: {offered}}}
	if err := s.Scale(t.Context(), &scaleset.RunnerScaleSetMessage{
		MessageID:            32,
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: runner, JobMessageBase: completed}},
	}); err != nil {
		t.Fatal(err)
	}
	if w.finishTimer == nil {
		t.Fatal("completion on this runner did not schedule VM shutdown")
	}
	w.finishTimer.Stop()
	w.cancel() // Simulate expiry of the cleanup timer without waiting 25 seconds.
	if err := s.Scale(t.Context(), nil); !errors.Is(err, errOfferUnconfirmed) {
		t.Fatalf("expected a reconnect to recover the unconfirmed offer: %v", err)
	}
	remote := &trackingMessageSession{}
	client := &messageClient{Client: remote, pending: s.messages}
	if err := client.DeleteMessage(t.Context(), offerMessageID); err != nil {
		t.Fatal(err)
	}
	if len(remote.deleted) != 0 || len(s.workers) != 0 {
		t.Fatalf("VM shutdown released the wrong offer: deleted=%v active=%v", remote.deleted, len(s.workers) != 0)
	}
}

func TestInterruptedOfferCanDrainWithoutForcingReconnect(t *testing.T) {
	const offerMessageID = 31
	offered := jobIdentity{requestID: 123}
	done := make(chan error, 1)
	done <- errOfferInterrupted
	s := &scaler{
		workers:  []*worker{{offerID: offered, done: done, cancel: func() {}}},
		messages: messageAcks{offerMessageID: {offered}},
	}
	if err := s.Scale(t.Context(), nil); err != nil {
		t.Fatalf("interrupting an unclaimed offer should permit the listener to drain: %v", err)
	}
	if len(s.workers) != 0 || len(s.messages[offerMessageID]) != 1 {
		t.Fatalf("interrupting an unclaimed offer should keep it queued for redelivery: %+v", s.messages)
	}
}

func TestReplayArrivingWithPreviousSessionWorkerExitIsRetried(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	work := t.TempDir()
	slot, err := waitForRunnerSlot(ctx, work, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Close()

	job := scaleset.JobMessageBase{RunnerRequestID: 123, WorkflowRunID: 456}
	offer := &scaleset.RunnerScaleSetMessage{
		MessageID:            31,
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: job}},
	}
	oldSession, endOldSession := context.WithCancel(ctx)
	endOldSession()
	done := make(chan error, 1)
	cancelOldWorker := func() {
		select {
		case done <- errOfferInterrupted:
		default:
		}
	}
	s := &scaler{
		provisioner: provisioner{repo: "owner/repo", config: config{WorkDir: work}},
		workers:     []*worker{{sessionCtx: oldSession, offerID: identityOf(job), done: done, cancel: cancelOldWorker}},
		admission:   &jobAdmission{},
	}
	defer s.stopWorkers()

	acknowledged := make(chan int, 1)
	runSession := func(poll func(context.Context) (*scaleset.RunnerScaleSetMessage, error)) error {
		sessionCtx, closeSession := context.WithCancel(ctx)
		defer closeSession()
		s.sessionCtx = sessionCtx
		s.messages = make(messageAcks)
		s.offers = nil
		remote := reloadTestClient{poll: poll, acknowledged: acknowledged}
		s.session = remote
		l, err := listener.New(&messageClient{Client: remote, pending: s.messages}, listener.Config{ScaleSetID: 1, MaxRunners: 1})
		if err != nil {
			return err
		}
		return l.Run(sessionCtx, s)
	}

	polled := false
	if err := runSession(func(context.Context) (*scaleset.RunnerScaleSetMessage, error) {
		if polled {
			return nil, errors.New("listener continued polling after retaining the offer in a finished worker")
		}
		polled = true
		// The SDK has already delivered its synthetic initial statistics.
		// Now the first redelivery and the old worker's exit arrive together.
		done <- errOfferInterrupted
		return offer, nil
	}); !errors.Is(err, errOfferUnconfirmed) {
		t.Fatalf("expected the replacement session to preserve the offer by reconnecting: %v", err)
	}

	finished := errors.New("test session finished")
	polled = false
	if err := runSession(func(context.Context) (*scaleset.RunnerScaleSetMessage, error) {
		if polled {
			return nil, finished
		}
		polled = true
		// The message is still available because the previous SDK run did not
		// delete it. Replay its original message ID on the fresh session.
		return offer, nil
	}); !errors.Is(err, finished) {
		t.Fatalf("unexpected retry result: %v", err)
	}
	if len(s.workers) == 0 || s.workers[0].offerID != identityOf(job) || len(acknowledged) != 0 {
		t.Fatal("the replayed job did not get a new worker waiting for the slot without an acknowledgment")
	}
}

func TestFinishedWorkerFromPreviousSessionDoesNotInterruptFirstPoll(t *testing.T) {
	ctx := t.Context()
	oldSession, endOldSession := context.WithCancel(ctx)
	endOldSession()
	done := make(chan error, 1)
	done <- errOfferInterrupted
	s := &scaler{
		workers:    []*worker{{sessionCtx: oldSession, done: done, offerID: jobIdentity{requestID: 123}, cancel: func() {}}},
		admission:  &jobAdmission{},
		sessionCtx: ctx,
		messages:   make(messageAcks),
	}
	polled := errors.New("first poll was reached")
	remote := reloadTestClient{poll: func(context.Context) (*scaleset.RunnerScaleSetMessage, error) {
		return nil, polled
	}}
	l, err := listener.New(&messageClient{Client: remote, pending: s.messages}, listener.Config{ScaleSetID: 1, MaxRunners: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Run(ctx, s); !errors.Is(err, polled) || len(s.workers) != 0 {
		t.Fatalf("a worker that finished before any redelivery should not restart the session: %v", err)
	}
}

func TestMatchingCompletionAndWorkerExitAllowNextJob(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	work := t.TempDir()
	slot, err := waitForRunnerSlot(ctx, work, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Close()

	first := scaleset.JobMessageBase{JobID: "first-opaque-job", WorkflowRunID: 456}
	second := scaleset.JobMessageBase{JobID: "second-opaque-job", WorkflowRunID: 789}
	done := make(chan error, 1)
	done <- nil
	s := &scaler{
		provisioner: provisioner{repo: "owner/repo", config: config{WorkDir: work}},
		workers:     []*worker{{name: "first-runner", offerID: identityOf(first), done: done, prepared: true, cancel: func() {}}},
		admission:   &jobAdmission{},
		sessionCtx:  ctx,
		messages:    messageAcks{1: {identityOf(first)}},
	}
	defer s.stopWorkers()
	if err := s.Scale(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:            2,
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: "first-runner", JobMessageBase: first}},
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: second}},
	}); err != nil {
		t.Fatalf("the matching completion arrived in time to handle the worker exit: %v", err)
	}
	if len(s.workers) == 0 || s.workers[0].offerID != identityOf(second) {
		t.Fatal("the second job did not start waiting for the shared slot")
	}
	if len(s.messages[1]) != 0 || !slices.Equal(s.messages[2], []jobIdentity{identityOf(second)}) {
		t.Fatalf("completion resolved the wrong job offers: %+v", s.messages)
	}
}
