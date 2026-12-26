package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

func TestTenRunnerSlotsShareOneHostLimit(t *testing.T) {
	const capacity = 10
	work := t.TempDir()
	slots := make([]runnerSlot, 0, capacity)
	for index := range capacity {
		slot, err := waitForRunnerSlot(t.Context(), work, capacity)
		if err != nil {
			t.Fatal(err)
		}
		defer slot.Close()
		if slot.index != index {
			t.Fatalf("slot index = %d, want %d", slot.index, index)
		}
		slots = append(slots, slot)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if slot, err := waitForRunnerSlot(ctx, work, capacity); !errors.Is(err, context.DeadlineExceeded) {
		if slot.File != nil {
			slot.Close()
		}
		t.Fatalf("eleventh acquisition returned %v while all ten slots were held", err)
	}
	if err := slots[2].Close(); err != nil {
		t.Fatal(err)
	}
	slot, err := waitForRunnerSlot(t.Context(), work, capacity)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Close()
	if slot.index != 2 {
		t.Fatalf("reused slot index = %d, want 2", slot.index)
	}
}

func TestScaleStartsTenWorkersAndQueuesTheEleventh(t *testing.T) {
	const capacity = 10
	work := t.TempDir()
	for range capacity {
		slot, err := waitForRunnerSlot(t.Context(), work, capacity)
		if err != nil {
			t.Fatal(err)
		}
		defer slot.Close()
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &scaler{
		provisioner: provisioner{repo: "owner/repo", config: config{Backend: "qemu", MaxConcurrentJobs: capacity, WorkDir: work}},
		admission:   &jobAdmission{},
		sessionCtx:  ctx,
	}
	defer s.stopWorkers()
	message := &scaleset.RunnerScaleSetMessage{MessageID: 1}
	for index := range capacity + 1 {
		message.JobAvailableMessages = append(message.JobAvailableMessages, &scaleset.JobAvailable{
			JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: int64(index + 1), WorkflowRunID: 1},
		})
	}
	if err := s.Scale(ctx, message); err != nil {
		t.Fatal(err)
	}
	if err := s.Scale(ctx, message); err != nil {
		t.Fatal(err)
	}
	if len(s.workers) != capacity || len(s.offers) != 1 || len(s.messages[1]) != capacity+1 {
		t.Fatalf("workers=%d offers=%d unacknowledged=%d", len(s.workers), len(s.offers), len(s.messages[1]))
	}
	if s.offers[0].identity.requestID != 11 {
		t.Fatalf("expected the eleventh request to remain queued, got %+v", s.offers[0])
	}
	s.workers[0].cancel()
	deadline, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for len(s.offers) != 0 {
		select {
		case <-deadline.Done():
			t.Fatal("the eleventh request was still queued after a worker stopped")
		case <-ticker.C:
			if err := s.Scale(ctx, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(s.workers) != capacity || s.workerFor(jobIdentity{requestID: 11}) == nil {
		t.Fatalf("expected the eleventh request to take the freed worker slot, workers=%d", len(s.workers))
	}
}

func TestParallelWorkerExitKeepsOtherWorkers(t *testing.T) {
	first := jobIdentity{requestID: 1, jobID: "first"}
	second := jobIdentity{requestID: 2, jobID: "second"}
	done := make(chan error, 1)
	done <- nil
	other := &worker{offerID: second, cancel: func() { t.Error("unrelated worker was canceled") }}
	s := scaler{
		workers:        []*worker{{offerID: first, handled: true, cancel: func() {}, done: done}, other},
		acquiredOffers: map[int64]jobIdentity{1: first, 2: second},
		messages:       messageAcks{1: {first, second}},
	}
	s.confirmOffer(first)
	if err := s.observeWorkers(nil); err != nil {
		t.Fatal(err)
	}
	if len(s.workers) != 1 || s.workers[0] != other || s.acquiredOffers[2] != second ||
		len(s.messages[1]) != 1 || s.messages[1][0] != second {
		t.Fatalf("completion did not preserve the other worker: workers=%v acquisitions=%v pending=%v",
			s.workers, s.acquiredOffers, s.messages)
	}
}

func TestParallelOffersWaitForAmbiguousJobIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		first  string
		second string
	}{
		{"same poll", "both", ""},
		{"available first", "available", "assigned"},
		{"assigned first", "assigned", "available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := blockedParallelScaler(t)
			byRequest := scaleset.JobMessageBase{RunnerRequestID: 22, WorkflowRunID: 11}
			byJobID := scaleset.JobMessageBase{JobID: "job-one", WorkflowRunID: 11}
			poll := func(messageID int, offers string) {
				t.Helper()
				message := &scaleset.RunnerScaleSetMessage{MessageID: messageID}
				if offers == "both" || offers == "available" {
					message.JobAvailableMessages = []*scaleset.JobAvailable{{JobMessageBase: byRequest}}
				}
				if offers == "both" || offers == "assigned" {
					message.JobAssignedMessages = []*scaleset.JobAssigned{{JobMessageBase: byJobID}}
				}
				if err := s.Scale(t.Context(), message); err != nil {
					t.Fatal(err)
				}
			}
			poll(1, tc.first)
			if tc.second != "" {
				poll(2, tc.second)
			}
			if len(s.workers) != 1 || len(s.offers) != 1 {
				t.Fatalf("workers=%d queued=%d, want one worker and one ambiguous offer", len(s.workers), len(s.offers))
			}
			bridge := byRequest
			bridge.JobID = byJobID.JobID
			message := &scaleset.RunnerScaleSetMessage{MessageID: 3,
				JobAssignedMessages: []*scaleset.JobAssigned{{JobMessageBase: bridge}}}
			if err := s.Scale(t.Context(), message); err != nil {
				t.Fatal(err)
			}
			if len(s.workers) != 1 || len(s.offers) != 0 || s.workers[0].offerID != identityOf(bridge) {
				t.Fatalf("linked offer was not folded into the existing worker: workers=%v queued=%v", s.workers, s.offers)
			}
		})
	}
}

func TestParallelOffersProceedWhenJobsAreDistinguished(t *testing.T) {
	s := blockedParallelScaler(t)
	byRequest := scaleset.JobMessageBase{RunnerRequestID: 22, WorkflowRunID: 11}
	other := scaleset.JobMessageBase{JobID: "job-two", WorkflowRunID: 11}
	message := &scaleset.RunnerScaleSetMessage{MessageID: 1,
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: byRequest}},
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: other}}}
	if err := s.Scale(t.Context(), message); err != nil {
		t.Fatal(err)
	}
	if len(s.workers) != 1 || len(s.offers) != 1 {
		t.Fatalf("workers=%d queued=%d before identity confirmation", len(s.workers), len(s.offers))
	}
	byRequest.JobID = "job-one"
	confirmed := &scaleset.RunnerScaleSetMessage{MessageID: 2,
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: s.workers[0].name, JobMessageBase: byRequest}}}
	if err := s.Scale(t.Context(), confirmed); err != nil {
		t.Fatal(err)
	}
	if len(s.workers) != 2 || len(s.offers) != 0 || s.workers[1].offerID != identityOf(other) {
		t.Fatalf("different jobs did not provision in parallel: workers=%v queued=%v", s.workers, s.offers)
	}
}

func blockedParallelScaler(t *testing.T) *scaler {
	t.Helper()
	work := t.TempDir()
	for range 2 {
		slot, err := waitForRunnerSlot(t.Context(), work, 2)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { slot.Close() })
	}
	s := &scaler{
		provisioner: provisioner{repo: "owner/repo", config: config{Backend: "qemu", MaxConcurrentJobs: 2, WorkDir: work}},
		admission:   &jobAdmission{},
		sessionCtx:  t.Context(),
	}
	t.Cleanup(s.stopWorkers)
	return s
}
