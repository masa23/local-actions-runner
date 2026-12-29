package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"
)

func TestQEMUUsesTheNetworkOfItsLockedSlot(t *testing.T) {
	for _, tc := range []struct {
		slot int
		mac  string
	}{
		{0, "52:54:00:47:48:41"},
		{3, "52:54:00:47:48:44"},
		{9, "52:54:00:47:48:4a"},
		{10, "52:54:00:47:48:4b"},
		{191, "52:54:00:47:49:00"},
		{16383, "52:54:00:47:88:40"},
	} {
		args := (config{}).qemuArgs("q35", "job.qcow2", "jit.sock", "monitor.sock", tc.slot)
		tap := fmt.Sprintf("tap,id=runner-net,ifname=gha-qemu%d,script=no,downscript=no", tc.slot)
		device := "virtio-net-pci,netdev=runner-net,mac=" + tc.mac
		if !slices.Contains(args, tap) || !slices.Contains(args, device) {
			t.Fatalf("slot %d missing its TAP or MAC: %v", tc.slot, args)
		}
	}
}

func TestQEMUUsesTheScaleSetResources(t *testing.T) {
	cfg := config{Resources: vmResources{12, 8192}}
	args := cfg.qemuArgs("q35", "job.qcow2", "jit.sock", "monitor.sock", 0)
	for flag, want := range map[string]string{"-smp": "12", "-m": "8192"} {
		index := slices.Index(args, flag)
		if index < 0 || index+1 == len(args) || args[index+1] != want {
			t.Fatalf("expected %s %s, got %v", flag, want, args)
		}
	}
}

func TestQEMUImageFailureRemovesJobDirectory(t *testing.T) {
	if _, _, err := qemuMachine(runtime.GOARCH); err != nil {
		t.Skip(err)
	}
	binDir := t.TempDir()
	fakeImageCommand := "#!/bin/sh\n" +
		"if [ -n \"$GH_TOKEN$GITHUB_TOKEN$GH_ENTERPRISE_TOKEN$GITHUB_ENTERPRISE_TOKEN$GH_CONFIG_DIR\" ]; then exit 91; fi\n" +
		"exit 42\n"
	if err := os.WriteFile(filepath.Join(binDir, "qemu-img"), []byte(fakeImageCommand), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_CONFIG_DIR"} {
		t.Setenv(key, "test-fixture")
	}

	cfg := config{WorkDir: t.TempDir()}
	err := cfg.runQEMU(t.Context(), "", runnerSlot{})
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("expected the image fixture to reject creation without GitHub credentials, got %v", err)
	}
	entries, err := os.ReadDir(cfg.WorkDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("job directory remained after image creation failed: %v", entries)
	}
}

func TestQEMUReapsProcessWithBlockedConsole(t *testing.T) {
	work := t.TempDir()
	slot, err := waitForRunnerSlot(t.Context(), work, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Close()
	consoleRead, consoleWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer consoleRead.Close()
	defer consoleWrite.Close()
	fd := int(consoleWrite.Fd())
	if err := syscall.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	fill := make([]byte, 4096)
	for {
		if _, err := syscall.Write(fd, fill); errors.Is(err, syscall.EAGAIN) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}

	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readyRead.Close()
	defer readyWrite.Close()
	cmd := qemuVMCommand("/bin/sh", "-c", "printf R >&4; printf output")
	if cmd.Stdout != os.Stdout || cmd.Stderr != os.Stderr {
		t.Fatal("the VM console must use direct file descriptors")
	}
	cmd.Stdout = consoleWrite
	cmd.ExtraFiles = []*os.File{slot.File, readyWrite}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	if err := readyRead.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(readyRead, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if err := slot.Close(); err != nil {
		t.Fatal(err)
	}
	assertCtx, cancelAssert := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancelAssert()
	if next, err := waitForRunnerSlot(assertCtx, work, 1); !errors.Is(err, context.DeadlineExceeded) {
		if next.File != nil {
			next.Close()
		}
		t.Fatalf("expected the VM process to keep the slot, got %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("expected the VM process to be reaped after SIGKILL, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reaping waited for the blocked console")
	}
	reuseCtx, cancelReuse := context.WithTimeout(t.Context(), time.Second)
	defer cancelReuse()
	next, err := waitForRunnerSlot(reuseCtx, work, 1)
	if err != nil {
		t.Fatalf("slot was not reusable after the process was reaped: %v", err)
	}
	next.Close()
}

func TestQEMUNetworkReportRequiresIngressGuardForMultipleSlots(t *testing.T) {
	for _, tc := range []struct {
		output   string
		required int
		valid    bool
	}{
		{"", 1, true},
		{"1\n", 1, true},
		{"4\n", 1, false},
		{"4\n", 4, false},
		{"4 ingress-v1\n", 4, true},
		{"4 ingress-v1\n", 2, true},
		{"2 ingress-v1\n", 4, false},
		{"5 ingress-v1\n", 4, true},
		{"10 ingress-v1\n", 10, true},
		{"10 ingress-v1\n", 11, false},
		{"11 ingress-v1\n", 11, true},
		{"4 unknown\n", 4, false},
	} {
		if err := validateQEMUNetworkReport(tc.output, tc.required); (err == nil) != tc.valid {
			t.Errorf("report %q for %d slots returned %v, valid should be %t", tc.output, tc.required, err, tc.valid)
		}
	}
}
