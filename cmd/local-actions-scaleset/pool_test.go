package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func testPoolConfig(t *testing.T, jobs, memory int) config {
	t.Helper()
	return config{
		Backend: "qemu", WorkDir: t.TempDir(), MaxConcurrentJobs: jobs,
		ResourceLimits: resourceLimits{MaxVCPUsPerVM: 16, MemoryMiB: memory},
	}
}

func joinTestPool(t *testing.T, cfg config) *qemuPool {
	t.Helper()
	pool, err := cfg.joinPool(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.close)
	return pool
}

func TestQEMUPoolSharesMemoryAndAllowsCPUOvercommit(t *testing.T) {
	cfg := testPoolConfig(t, 3, 16384)
	pool, other := joinTestPool(t, cfg), joinTestPool(t, cfg)

	first, err := pool.reserve(t.Context(), vmResources{16, 8192}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := other.reserve(t.Context(), vmResources{16, 8192}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if first.index == second.index || second.usedSlots != 2 || second.usedMemoryMiB != 16384 {
		t.Fatalf("shared accounting is incorrect: %+v, %+v", first, second)
	}
	if _, err := pool.reserve(t.Context(), vmResources{17, 4096}, nil); err == nil {
		t.Fatal("accepted a VM size exceeding the per-VM CPU limit")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	var reason string
	if _, err := pool.reserve(ctx, vmResources{8, 4096}, func(wait string) { reason = wait }); !errors.Is(err, context.DeadlineExceeded) ||
		!strings.Contains(reason, "memory limit") {
		t.Fatalf("free slot should wait for memory: reason=%q, err=%v", reason, err)
	}
	waiting := make(chan struct{})
	result := make(chan runnerSlot, 1)
	fail := make(chan error, 1)
	waitCtx, stopWaiting := context.WithTimeout(t.Context(), 3*time.Second)
	defer stopWaiting()
	go func() {
		slot, err := pool.reserve(waitCtx, vmResources{8, 4096}, func(string) { close(waiting) })
		if err != nil {
			fail <- err
			return
		}
		result <- slot
	}()
	select {
	case <-waiting:
	case <-waitCtx.Done():
		t.Fatal("request never waited for memory")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case slot := <-result:
		defer slot.Close()
		if slot.index != first.index || slot.usedMemoryMiB != 12288 {
			t.Fatalf("free slot was not reused with the correct budget: %+v", slot)
		}
	case err := <-fail:
		t.Fatal(err)
	case <-waitCtx.Done():
		t.Fatal("request did not proceed after memory was released")
	}
	third, err := other.reserve(t.Context(), vmResources{1, 1024}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer third.Close()
	if slot, reason, err := pool.tryReserve(t.Context(), 1024); slot.File != nil || err != nil || !strings.Contains(reason, "slots") {
		t.Fatalf("should wait for a slot with memory available: slot=%+v reason=%q err=%v", slot, reason, err)
	}
}

func TestQEMUPoolSerializesConcurrentReservations(t *testing.T) {
	cfg := testPoolConfig(t, 10, 30)
	pools := []*qemuPool{joinTestPool(t, cfg), joinTestPool(t, cfg)}
	start := make(chan struct{})
	slots := make(chan runnerSlot, 10)
	var workers sync.WaitGroup
	for i := range 10 {
		workers.Go(func() {
			<-start
			slot, reason, err := pools[i%len(pools)].tryReserve(t.Context(), 10)
			if err != nil {
				t.Error(err)
				return
			}
			if slot.File != nil {
				slots <- slot
			} else if reason == "" {
				t.Error("refused a reservation without a reason")
			}
		})
	}
	close(start)
	workers.Wait()
	close(slots)
	reserved := make(map[int]bool)
	for slot := range slots {
		defer slot.Close()
		if reserved[slot.index] {
			t.Errorf("slot %d was reserved twice", slot.index)
		}
		reserved[slot.index] = true
	}
	if len(reserved) != 3 {
		t.Fatalf("three reservations fit, got %d", len(reserved))
	}
}

func TestQEMUPoolKeepsAnInheritedReservationAcrossControllerExit(t *testing.T) {
	cfg := testPoolConfig(t, 2, 8192)
	pool := joinTestPool(t, cfg)
	slot, err := pool.reserve(t.Context(), vmResources{8, 8192}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Close()
	changed := cfg
	changed.ResourceLimits.MemoryMiB = 4096
	if p, err := changed.joinPool(t.Context()); err == nil {
		p.close()
		t.Fatal("accepted a different policy while a controller is attached")
	}

	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	defer write.Close()
	child := exec.CommandContext(t.Context(), "/bin/sh", "-c", "read -r release")
	child.Stdin = read
	child.ExtraFiles = []*os.File{slot.File, slot.reservation}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	}()
	slot.Close()
	pool.close()

	if p, err := changed.joinPool(t.Context()); err == nil {
		p.close()
		t.Fatal("changed policy while a child still held a slot")
	}
	replacement := joinTestPool(t, cfg)
	if next, reason, err := replacement.tryReserve(t.Context(), 4096); next.File != nil || err != nil || !strings.Contains(reason, "memory limit") {
		t.Fatalf("controller restart lost the reservation: slot=%+v reason=%q err=%v", next, reason, err)
	}
	if _, err := write.WriteString("release\n"); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	replacement.close()
	newPool := joinTestPool(t, changed)
	next, err := newPool.reserve(t.Context(), vmResources{8, 4096}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if next.index != slot.index || next.usedMemoryMiB != 4096 {
		t.Fatalf("stale reservation was not replaced: %+v", next)
	}
}

func TestQEMUPoolRejectsAnOccupiedSlotWithoutAReservation(t *testing.T) {
	cfg := testPoolConfig(t, 2, 8192)
	pool := joinTestPool(t, cfg)
	foreign, err := waitForRunnerSlot(t.Context(), cfg.WorkDir, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer foreign.Close()
	if _, _, err := pool.tryReserve(t.Context(), 4096); err == nil || !strings.Contains(err.Error(), "read occupied QEMU slot") {
		t.Fatalf("expected occupied slot without metadata to block admission, got %v", err)
	}
}

func TestQEMUPoolRejectsAStaleReservationOnAnOccupiedSlot(t *testing.T) {
	cfg := testPoolConfig(t, 2, 8192)
	pool := joinTestPool(t, cfg)
	old, err := pool.reserve(t.Context(), vmResources{8, 4096}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	// A bare slot lock does not renew the previous VM's memory reservation.
	foreign, err := waitForRunnerSlot(t.Context(), cfg.WorkDir, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer foreign.Close()
	if foreign.index != old.index {
		t.Fatal("expected to reuse the same slot")
	}
	next, _, err := pool.tryReserve(t.Context(), 4096)
	if next.File != nil {
		next.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "no live memory reservation") {
		t.Fatalf("stale record should block admission, got %v", err)
	}
}

func TestQEMUPoolRejectedPolicyChangeKeepsItsLease(t *testing.T) {
	cfg := testPoolConfig(t, 2, 8192)
	pool := joinTestPool(t, cfg)
	peer := joinTestPool(t, cfg)
	changed := cfg
	changed.ResourceLimits.MemoryMiB = 12288
	if err := pool.updatePolicy(t.Context(), changed.poolPolicy()); err == nil {
		t.Fatal("a peer on the existing policy should prevent the change")
	}
	peer.close()
	if unexpected, err := changed.joinPool(t.Context()); err == nil {
		unexpected.close()
		t.Fatal("a failed change must keep the current controller's shared lease")
	}
}
