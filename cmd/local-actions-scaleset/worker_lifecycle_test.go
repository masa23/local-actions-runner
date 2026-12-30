package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunWorkerRejectsCompletedOfferBeforeAcquisitionAndJIT(t *testing.T) {
	for _, acquire := range []bool{false, true} {
		name := "recovered assignment"
		if acquire {
			name = "available offer"
		}
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			gh := filepath.Join(work, "fake-github")
			if err := os.WriteFile(gh, []byte(`#!/bin/sh
[ "$1" = api ] && [ "$2" = --hostname ] && [ "$3" = github.com ] || exit 90
case "$4" in
repos/owner/repo) printf '%s\n' owner/repo ;;
repos/owner/repo/actions/runs/456) printf '%s\n' '{"status":"completed","head_repository":{"full_name":"owner/repo"}}' ;;
*) exit 91 ;;
esac
`), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			p := provisioner{repo: "owner/repo", config: config{WorkDir: work, GHPath: gh, MaxConcurrentJobs: 1}}
			acquired, ready := make(chan struct{}), make(chan struct{})
			session := decliningSession{onAcquire: func(context.Context, []int64) ([]int64, error) {
				t.Error("completed offer reached acquisition")
				return nil, nil
			}}
			err := p.runWorker(ctx, ctx, "unused-runner", jobOffer{
				identity: jobIdentity{requestID: 123}, workflowRunID: 456, acquire: acquire,
			}, session, acquired, ready)
			if !errors.Is(err, errOfferUnavailable) {
				t.Fatalf("completed offer was not rejected before JIT/VM creation: %v", err)
			}
			for _, signal := range []<-chan struct{}{acquired, ready} {
				select {
				case <-signal:
					t.Fatal("completed offer acquired a job or prepared a runner")
				default:
				}
			}
			// Rejected stale work must return its host-wide slot immediately.
			slot, err := p.reserveSlot(ctx, 789)
			if err != nil {
				t.Fatalf("completed offer retained its VM slot: %v", err)
			}
			slot.Close()
		})
	}
}
