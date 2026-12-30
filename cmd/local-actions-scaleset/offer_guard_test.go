package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func offerGuardGitHub(t *testing.T, response string, exitCode int) (string, string) {
	t.Helper()
	dir := t.TempDir()
	responsePath := filepath.Join(dir, "response.json")
	if err := os.WriteFile(responsePath, []byte(response), 0600); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(dir, "fake-github")
	script := `#!/bin/sh
[ "$#" -eq 6 ] && [ "$1" = api ] && [ "$2" = --hostname ] && [ "$3" = github.com ] && [ "$4" = repos/owner/repo/actions/runs/456 ] && [ "$5" = --jq ] || exit 90
[ "$6" = '{status, head_repository: {full_name: .head_repository.full_name}}' ] || exit 91
cat "${0%/*}/response.json"
`
	if exitCode != 0 {
		script += "exit 1\n"
	}
	if err := os.WriteFile(program, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return program, responsePath
}

func TestCheckOfferRunState(t *testing.T) {
	for _, tc := range []struct {
		name, response, errorText string
		exitCode                  int
		unavailable               bool
	}{
		{name: "queued", response: `{"status":"queued","head_repository":{"full_name":"owner/repo"}}`},
		{name: "running", response: `{"status":"in_progress","head_repository":{"full_name":"owner/repo"}}`},
		{name: "waiting", response: `{"status":"waiting","head_repository":{"full_name":"owner/repo"}}`},
		{name: "requested", response: `{"status":"requested","head_repository":{"full_name":"owner/repo"}}`},
		{name: "pending", response: `{"status":"pending","head_repository":{"full_name":"owner/repo"}}`},
		{name: "repository case", response: `{"status":"queued","head_repository":{"full_name":"Owner/Repo"}}`},
		{name: "completed", response: `{"status":"completed","head_repository":{"full_name":"owner/repo"}}`, unavailable: true},
		{name: "completed with deleted repository", response: `{"status":"completed","head_repository":null}`, unavailable: true},
		{name: "completed with missing repository", response: `{"status":"completed"}`, unavailable: true},
		{name: "different repository", response: `{"status":"queued","head_repository":{"full_name":"another/repo"}}`, unavailable: true},
		{name: "unknown status", response: `{"status":"new_status","head_repository":{"full_name":"owner/repo"}}`, errorText: "unknown status"},
		{name: "missing status", response: `{"head_repository":{"full_name":"owner/repo"}}`, errorText: "unknown status"},
		{name: "missing repository", response: `{"status":"queued"}`, errorText: "invalid head repository"},
		{name: "null repository", response: `{"status":"queued","head_repository":null}`, errorText: "invalid head repository"},
		{name: "malformed repository", response: `{"status":"queued","head_repository":{"full_name":"invalid"}}`, errorText: "invalid head repository"},
		{name: "invalid JSON", response: `{"status":`, errorText: "decode workflow run"},
		{name: "invalid status type", response: `{"status":42,"head_repository":{"full_name":"owner/repo"}}`, errorText: "decode workflow run"},
		{name: "API failure", response: `{"status":"completed","head_repository":{"full_name":"owner/repo"}}`, exitCode: 1, errorText: "check workflow run"},
		{name: "deleted run", response: `{"message":"Not Found","status":"404"}`, exitCode: 1, errorText: "check workflow run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			program, _ := offerGuardGitHub(t, tc.response, tc.exitCode)
			s := provisioner{repo: "owner/repo", config: config{GHPath: program}}
			err := s.checkOffer(t.Context(), jobOffer{workflowRunID: 456})
			if errors.Is(err, errOfferUnavailable) != tc.unavailable {
				t.Fatalf("unexpected availability decision: %v", err)
			}
			if tc.errorText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errorText) {
					t.Fatalf("expected an error containing %q, got %v", tc.errorText, err)
				}
			} else if !tc.unavailable && err != nil {
				t.Fatalf("eligible run was rejected: %v", err)
			}
		})
	}
}

func TestCheckOfferDoesNotCacheCompletedRun(t *testing.T) {
	program, responsePath := offerGuardGitHub(t, `{"status":"completed","head_repository":{"full_name":"owner/repo"}}`, 0)
	s := provisioner{repo: "owner/repo", config: config{GHPath: program}}
	offer := jobOffer{workflowRunID: 456}
	if err := s.checkOffer(t.Context(), offer); !errors.Is(err, errOfferUnavailable) {
		t.Fatalf("completed run was not rejected: %v", err)
	}
	if err := os.WriteFile(responsePath, []byte(`{"status":"queued","head_repository":{"full_name":"owner/repo"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.checkOffer(t.Context(), offer); err != nil {
		t.Fatalf("a new attempt of the same run was rejected: %v", err)
	}
}

func TestCheckOfferInvalidRunAndCancellation(t *testing.T) {
	program, _ := offerGuardGitHub(t, `{"status":"queued","head_repository":{"full_name":"owner/repo"}}`, 0)
	s := provisioner{repo: "owner/repo", config: config{GHPath: program}}
	if err := s.checkOffer(t.Context(), jobOffer{}); err == nil || errors.Is(err, errOfferUnavailable) {
		t.Fatalf("invalid run ID should retain the offer: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.checkOffer(ctx, jobOffer{workflowRunID: 456}); !errors.Is(err, context.Canceled) || errors.Is(err, errOfferUnavailable) {
		t.Fatalf("cancellation should retain the offer: %v", err)
	}
}

func TestCheckOfferAfterRunCompletesWhileWaitingForSlot(t *testing.T) {
	program, responsePath := offerGuardGitHub(t, `{"status":"queued","head_repository":{"full_name":"owner/repo"}}`, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	s := provisioner{repo: "owner/repo", config: config{GHPath: program, WorkDir: t.TempDir(), MaxConcurrentJobs: 1}}
	offer := jobOffer{workflowRunID: 456}
	if err := s.checkOffer(ctx, offer); err != nil {
		t.Fatalf("initially queued run was rejected: %v", err)
	}
	held, err := s.reserveSlot(ctx, offer.workflowRunID)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	result := make(chan error, 1)
	waiting := make(chan struct{})
	go func() {
		close(waiting)
		slot, err := s.reserveSlot(ctx, offer.workflowRunID)
		if err != nil {
			result <- err
			return
		}
		defer slot.Close()
		result <- s.checkOffer(ctx, offer)
	}()
	<-waiting
	if err := os.WriteFile(responsePath, []byte(`{"status":"completed","head_repository":{"full_name":"owner/repo"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, errOfferUnavailable) {
			t.Fatalf("run completed while waiting, but the post-reservation check did not reject it: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("slot waiter did not finish")
	}
}

func TestCompletedOfferReleasesOnlyItsAcquisitionAndMessages(t *testing.T) {
	program, _ := offerGuardGitHub(t, `{"status":"completed","head_repository":{"full_name":"owner/repo"}}`, 0)
	completed := jobIdentity{requestID: 11, jobID: "completed-job"}
	other := jobIdentity{requestID: 22, jobID: "another-job"}
	offer := jobOffer{identity: completed, workflowRunID: 456}
	w := &worker{offerID: completed, runID: 456, cancel: func() {}}
	s := &scaler{
		provisioner:    provisioner{repo: "owner/repo", config: config{GHPath: program}},
		workers:        []*worker{w},
		acquiredOffers: map[int64]jobIdentity{11: completed, 22: other},
		messages:       messageAcks{31: {completed, other}, 32: {completed}},
		offers:         []jobOffer{offer, {identity: other, workflowRunID: 456}},
	}
	err := s.provisioner.checkOffer(t.Context(), offer)
	if !errors.Is(err, errOfferUnavailable) {
		t.Fatalf("completed offer was not rejected: %v", err)
	}
	if err := s.finishWorker(w, err); err != nil {
		t.Fatalf("completed offer should finish without reconnecting: %v", err)
	}
	if len(s.workers) != 0 || len(s.acquiredOffers) != 1 || s.acquiredOffers[22] != other {
		t.Fatalf("completion did not release only its acquisition: workers=%v acquired=%v", s.workers, s.acquiredOffers)
	}
	if len(s.messages[31]) != 1 || s.messages[31][0] != other || len(s.messages[32]) != 0 {
		t.Fatalf("completion did not release only its pending messages: %v", s.messages)
	}
	if len(s.offers) != 1 || s.offers[0].identity != other {
		t.Fatalf("completion discarded another job from the same run: %v", s.offers)
	}
	remote := &trackingMessageSession{}
	client := &messageClient{Client: remote, pending: s.messages}
	if err := client.DeleteMessage(t.Context(), 31); err != nil {
		t.Fatal(err)
	}
	if err := client.DeleteMessage(t.Context(), 32); err != nil {
		t.Fatal(err)
	}
	if len(remote.deleted) != 1 || remote.deleted[0] != 32 {
		t.Fatalf("unexpected message acknowledgments: %v", remote.deleted)
	}
}
