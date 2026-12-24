package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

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
	err := cfg.runQEMU(t.Context(), "", nil)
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
