package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	poolAdmissionLock = "runner-pool-admission.lock"
	poolPolicyLock    = "runner-pool-policy.lock"
	poolPolicyFile    = "runner-pool-policy.json"
	poolPolicyVersion = 1
)

var runnerSlotFile = regexp.MustCompile(`^runner-slot(-[1-9][0-9]*)?\.lock$`)

type poolPolicy struct {
	Version           int `json:"version"`
	MaxConcurrentJobs int `json:"max_concurrent_jobs"`
	MaxVCPUsPerVM     int `json:"max_vcpus_per_vm"`
	MemoryMiB         int `json:"memory_mib"`
}

func (cfg config) poolPolicy() poolPolicy {
	return poolPolicy{
		Version:           poolPolicyVersion,
		MaxConcurrentJobs: cfg.MaxConcurrentJobs,
		MaxVCPUsPerVM:     cfg.ResourceLimits.MaxVCPUsPerVM,
		MemoryMiB:         cfg.ResourceLimits.MemoryMiB,
	}
}

type qemuPool struct {
	work   string
	policy poolPolicy
	lease  *os.File
}

func (cfg config) joinPool(ctx context.Context) (*qemuPool, error) {
	if cfg.Backend != "qemu" {
		return nil, nil
	}
	policy := cfg.poolPolicy()
	if policy.MaxConcurrentJobs < 1 || policy.MaxVCPUsPerVM < 1 || policy.MemoryMiB < 1 {
		return nil, errors.New("QEMU pool limits must be resolved before joining")
	}
	admission, err := lockAdmission(ctx, cfg.WorkDir)
	if err != nil {
		return nil, fmt.Errorf("lock QEMU pool admission: %w", err)
	}
	defer admission.Close()

	lease, err := openPoolLock(cfg.WorkDir, poolPolicyLock)
	if err != nil {
		return nil, err
	}
	joined := false
	defer func() {
		if !joined {
			lease.Close()
		}
	}()

	// Current controllers share this lease. Only the first controller can
	// change policy, and it has to check for VMs left by a previous controller.
	exclusive, err := tryFlock(lease, syscall.LOCK_EX)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(cfg.WorkDir, poolPolicyFile)
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read QEMU pool policy: %w", err)
	}
	var existing poolPolicy
	if err == nil {
		if err := json.Unmarshal(data, &existing); err != nil {
			return nil, fmt.Errorf("decode QEMU pool policy: %w", err)
		}
	}
	if existing != policy {
		if !exclusive {
			return nil, fmt.Errorf("QEMU pool policy differs from other controllers (current %+v, requested %+v)", existing, policy)
		}
		if err := checkPoolIdle(cfg.WorkDir); err != nil {
			return nil, err
		}
		if err := writePoolPolicy(cfg.WorkDir, policy); err != nil {
			return nil, err
		}
	}
	// All lease acquisition and conversion is serialized by the admission lock.
	if err := holdSharedPolicy(lease); err != nil {
		return nil, err
	}
	joined = true
	return &qemuPool{work: cfg.WorkDir, policy: policy, lease: lease}, nil
}

func (p *qemuPool) matchesDirectory(cfg config) bool {
	if p == nil || cfg.Backend != "qemu" {
		return false
	}
	current, err := os.Stat(p.work)
	if err != nil {
		return false
	}
	next, err := os.Stat(cfg.WorkDir)
	return err == nil && os.SameFile(current, next)
}

func (p *qemuPool) updatePolicy(ctx context.Context, next poolPolicy) error {
	if next == p.policy {
		return nil
	}
	admission, err := lockAdmission(ctx, p.work)
	if err != nil {
		return err
	}
	defer admission.Close()

	exclusive, err := tryFlock(p.lease, syscall.LOCK_EX)
	// A failed conversion may also release the old shared lock. Restore
	// it before allowing other controllers to join or change policy.
	if sharedErr := holdSharedPolicy(p.lease); sharedErr != nil {
		return errors.Join(err, sharedErr)
	}
	if err != nil {
		return err
	}
	if !exclusive {
		return errors.New("cannot change QEMU pool policy while other controllers are attached")
	}
	if err := checkPoolIdle(p.work); err != nil {
		return err
	}
	if err := writePoolPolicy(p.work, next); err != nil {
		return err
	}
	p.policy = next
	return nil
}

func holdSharedPolicy(lease *os.File) error {
	shared, err := tryFlock(lease, syscall.LOCK_SH)
	if err != nil {
		return err
	}
	if !shared {
		return errors.New("could not hold QEMU pool policy lease")
	}
	return nil
}

func writePoolPolicy(work string, policy poolPolicy) error {
	data, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	if err := writePoolFile(filepath.Join(work, poolPolicyFile), data); err != nil {
		return fmt.Errorf("write QEMU pool policy: %w", err)
	}
	return nil
}

func (p *qemuPool) close() {
	if p != nil {
		p.lease.Close()
	}
}

func checkPoolIdle(work string) error {
	entries, err := os.ReadDir(work)
	if err != nil {
		return err
	}
	// Scan existing lock files, including slot indices above the new limit.
	for _, entry := range entries {
		if !runnerSlotFile.MatchString(entry.Name()) {
			continue
		}
		file, err := openPoolLock(work, entry.Name())
		if err != nil {
			return err
		}
		free, err := tryFlock(file, syscall.LOCK_EX)
		file.Close()
		if err != nil {
			return err
		}
		if !free {
			return fmt.Errorf("cannot change QEMU pool policy while %s is in use", entry.Name())
		}
	}
	return nil
}

func (p *qemuPool) reserve(ctx context.Context, size vmResources, onWait func(string)) (runnerSlot, error) {
	limits := resourceLimits{MaxVCPUsPerVM: p.policy.MaxVCPUsPerVM, MemoryMiB: p.policy.MemoryMiB}
	if err := limits.checkSize(size); err != nil {
		return runnerSlot{}, err
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		slot, reason, err := p.tryReserve(ctx, int(size.MemoryMiB))
		if err != nil || slot.File != nil {
			return slot, err
		}
		if onWait != nil {
			onWait(reason)
			onWait = nil
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return runnerSlot{}, ctx.Err()
}

func (p *qemuPool) tryReserve(ctx context.Context, memoryMiB int) (runnerSlot, string, error) {
	lock, err := lockAdmission(ctx, p.work)
	if err != nil {
		return runnerSlot{}, "", err
	}
	defer lock.Close()

	var free runnerSlot
	defer func() {
		if free.File != nil {
			free.Close()
		}
	}()
	var usedMemory, usedSlots int
	for index := range p.policy.MaxConcurrentJobs {
		file, err := openPoolLock(p.work, slotLockName(index))
		if err != nil {
			return runnerSlot{}, "", err
		}
		available, err := tryFlock(file, syscall.LOCK_EX)
		if err != nil {
			file.Close()
			return runnerSlot{}, "", err
		}
		if !available {
			reserved, reservationErr := p.reservedMemory(index)
			if reservationErr == nil {
				file.Close()
				if reserved > p.policy.MemoryMiB-usedMemory {
					return runnerSlot{}, "", errors.New("active QEMU reservations exceed the pool memory limit")
				}
				usedMemory += reserved
				usedSlots++
				continue
			}
			// The VM can release the slot while its reservation is checked.
			available, err = tryFlock(file, syscall.LOCK_EX)
			if err != nil || !available {
				file.Close()
				return runnerSlot{}, "", errors.Join(reservationErr, err)
			}
		}
		if free.File == nil {
			free = runnerSlot{File: file, index: index}
		} else {
			file.Close()
		}
	}
	if free.File == nil {
		return runnerSlot{}, "all VM slots are occupied", nil
	}
	if memoryMiB > p.policy.MemoryMiB-usedMemory {
		return runnerSlot{}, "the shared memory limit would be exceeded", nil
	}
	if err := ctx.Err(); err != nil {
		return runnerSlot{}, "", err
	}
	reservation, err := p.lockReservation(free.index, memoryMiB)
	if err != nil {
		return runnerSlot{}, "", err
	}
	slot := free
	slot.reservation = reservation
	slot.usedMemoryMiB = usedMemory + memoryMiB
	slot.usedSlots = usedSlots + 1
	free = runnerSlot{}
	return slot, "", nil
}

func (p *qemuPool) reservationPath(index int) string {
	return filepath.Join(p.work, slotLockName(index)+".memory")
}

func (p *qemuPool) lockReservation(index, memoryMiB int) (*os.File, error) {
	path := p.reservationPath(index)
	if err := writePoolFile(path, []byte(strconv.Itoa(memoryMiB))); err != nil {
		return nil, fmt.Errorf("record QEMU slot %d memory reservation: %w", index, err)
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open QEMU slot %d memory reservation: %w", index, err)
	}
	locked, err := tryFlock(file, syscall.LOCK_EX)
	if err != nil {
		file.Close()
		return nil, err
	}
	if !locked {
		file.Close()
		return nil, fmt.Errorf("could not lock QEMU slot %d memory reservation", index)
	}
	return file, nil
}

func (p *qemuPool) reservedMemory(index int) (int, error) {
	file, err := os.Open(p.reservationPath(index))
	if err != nil {
		return 0, fmt.Errorf("read occupied QEMU slot %d memory reservation: %w", index, err)
	}
	defer file.Close()
	free, err := tryFlock(file, syscall.LOCK_SH)
	if err != nil {
		return 0, err
	}
	if free {
		return 0, fmt.Errorf("occupied QEMU slot %d has no live memory reservation", index)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return 0, fmt.Errorf("read occupied QEMU slot %d memory reservation: %w", index, err)
	}
	memory, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || memory < 1 {
		return 0, fmt.Errorf("occupied QEMU slot %d has an invalid memory reservation", index)
	}
	return memory, nil
}

func slotLockName(index int) string {
	if index == 0 {
		return "runner-slot.lock"
	}
	return fmt.Sprintf("runner-slot-%d.lock", index)
}

func openPoolLock(work, name string) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(work, name), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open shared runner lock %s: %w", name, err)
	}
	return file, nil
}

func tryFlock(file *os.File, mode int) (bool, error) {
	for {
		err := syscall.Flock(int(file.Fd()), mode|syscall.LOCK_NB)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, syscall.EWOULDBLOCK):
			return false, nil
		case !errors.Is(err, syscall.EINTR):
			return false, fmt.Errorf("lock %s: %w", file.Name(), err)
		}
	}
}

func lockAdmission(ctx context.Context, work string) (*os.File, error) {
	file, err := openPoolLock(work, poolAdmissionLock)
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		locked, err := tryFlock(file, syscall.LOCK_EX)
		if locked {
			return file, nil
		}
		if err != nil {
			file.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	file.Close()
	return nil, ctx.Err()
}

func writePoolFile(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".runner-pool-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
