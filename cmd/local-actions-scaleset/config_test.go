package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadRunnerConfig(t *testing.T) {
	dir := t.TempDir()
	cfg, err := loadConfig("", dir)
	if err != nil || cfg.Backend != "tart" || cfg.MaxConcurrentJobs != 1 || cfg.Resources.VCPUs != 0 {
		t.Fatalf("legacy Tart configuration changed: %+v, %v", cfg, err)
	}
	file := filepath.Join(dir, "runner.yaml")
	for _, tc := range []struct {
		name, text, backend, wantError string
		jobs                           int
	}{
		{name: "Tart", backend: "tart", text: "backend: tart\n"},
		{name: "QEMU", backend: "qemu", text: "backend: qemu\nqemu:\n  base_image: /images/base.qcow2\n"},
		{name: "QEMU with 5 jobs", backend: "qemu", jobs: 5, text: "backend: qemu\nmax_concurrent_jobs: 5\nqemu:\n  base_image: /images/base.qcow2\n"},
		{name: "QEMU with 10 jobs", backend: "qemu", jobs: 10, text: "backend: qemu\nmax_concurrent_jobs: 10\nqemu:\n  base_image: /images/base.qcow2\n"},
		{name: "QEMU with more than 10 jobs", backend: "qemu", jobs: 16, text: "backend: qemu\nmax_concurrent_jobs: 16\nqemu:\n  base_image: /images/base.qcow2\n"},
		{name: "QEMU with non-positive slots", text: "backend: qemu\nmax_concurrent_jobs: 0\n", wantError: "must be positive"},
		{name: "Unknown network override", text: "allow_lan: true\n", wantError: "field allow_lan not found"},
		{name: "Relative GitHub token path", text: "gh_token_file: github-token\n", wantError: "gh_token_file must be an absolute path"},
		{name: "Additional routed IPv4 network", backend: "tart", text: "tart:\n  blocked_ipv4_cidrs: [203.0.113.0/24]\n"},
		{name: "Reject IPv4 host bits", text: "tart:\n  blocked_ipv4_cidrs: [203.0.113.1/24]\n", wantError: "canonical IPv4"},
		{name: "Reject IPv6 prefix", text: "tart:\n  blocked_ipv4_cidrs: ['2001:db8::/32']\n", wantError: "canonical IPv4"},
		{name: "Unsupported slot count", text: "max_concurrent_jobs: 2\n", wantError: "must be 1"},
		{name: "Missing QEMU base", text: "backend: qemu\n", wantError: "qemu.base_image"},
		{name: "Invalid QEMU timeout", text: "backend: qemu\nqemu:\n  base_image: /images/base.qcow2\n  job_timeout: 0s\n", wantError: "qemu.job_timeout"},
		{name: "Invalid Tart timeout", text: "tart:\n  vm_timeout: 0s\n", wantError: "tart.vm_timeout"},
		{name: "Missing Runner digest", text: "tart:\n  runner_version: 2.340.0\n", wantError: "tart.runner_sha256"},
		{name: "Invalid Runner digest", text: "tart:\n  runner_version: 2.340.0\n  runner_sha256: bad-digest\n", wantError: "tart.runner_sha256"},
		{name: "Runner override", backend: "tart", text: "tart:\n  runner_version: 2.340.0\n  runner_sha256: " + strings.Repeat("a", 64) + "\n"},
		{name: "Multiple documents", text: "---\nbackend: qemu\n", wantError: "one YAML document"},
		{name: "Duplicate repositories", text: "repositories:\n  - repo: owner/project\n  - repo: OWNER/Project\n", wantError: "duplicate repository"},
		{name: "Invalid repository", text: "repositories:\n  - repo: missing-owner\n", wantError: "must be owner/name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(file, []byte("work_dir: /var/lib/runner\n"+tc.text), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := loadConfig(file, "")
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("wanted %q, got %v", tc.wantError, err)
				}
				return
			}
			wantSize := vmResources{VCPUs: 12, MemoryMiB: 8192}
			if tc.backend == "qemu" {
				wantSize = vmResources{VCPUs: 8, MemoryMiB: 4096}
			}
			if err != nil || cfg.Backend != tc.backend || cfg.MaxConcurrentJobs != max(1, tc.jobs) || cfg.Resources != wantSize {
				t.Fatalf("unexpected config: %+v, %v", cfg, err)
			}
		})
	}
}

func TestRejectLongQEMUSocketPath(t *testing.T) {
	file := filepath.Join(t.TempDir(), "runner.yaml")
	yaml := "backend: qemu\nwork_dir: /" + strings.Repeat("w", 94) + "\nqemu:\n  base_image: /images/base.qcow2\n"
	if err := os.WriteFile(file, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(file, ""); err == nil || !strings.Contains(err.Error(), "too long for QEMU Unix sockets") {
		t.Fatalf("expected a socket length error, got %v", err)
	}
}

func TestRuntimePathsRejectInvalidTartReload(t *testing.T) {
	cfg := config{Backend: "tart", WorkDir: t.TempDir()}
	if err := os.Chmod(cfg.WorkDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.checkRuntimePaths(); err == nil || !strings.Contains(err.Error(), "must be private") {
		t.Fatalf("expected an insecure-work-dir error, got %v", err)
	}
	if err := os.Chmod(cfg.WorkDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.checkRuntimePaths(); err == nil || !strings.Contains(err.Error(), "Tart provisioner") {
		t.Fatalf("expected a missing-script error, got %v", err)
	}
	if err := os.WriteFile(cfg.tartScript(), []byte("#!/bin/bash\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.checkRuntimePaths(); err != nil {
		t.Fatal(err)
	}
	cfg.WorkDir = filepath.Join(cfg.WorkDir, "missing")
	if err := cfg.checkRuntimePaths(); err == nil || !strings.Contains(err.Error(), "work_dir") {
		t.Fatalf("expected a missing-work-dir error, got %v", err)
	}
}

func TestTartProvisionerCapabilities(t *testing.T) {
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_CONFIG_DIR"} {
		t.Setenv(key, "capability-secret-fixture")
	}
	cfg := config{Backend: "tart", WorkDir: t.TempDir()}
	cfg.Tart.BlockedIPv4CIDRs = []string{"203.0.113.0/24"}
	for _, tc := range []struct {
		name, script string
		wantOK       bool
	}{
		{
			name: "current",
			script: `[[ "$#" == 1 && "$1" == capabilities ]] || exit 42
if env | grep -Eq '^(GH_|GITHUB_|HOME=|LOCAL_ACTIONS_)'; then exit 43; fi
printf '%s\n' local-actions-tart-provisioner-v1
`,
			wantOK: true,
		},
		{
			name:   "legacy check success",
			script: `[[ "$1" == check ]]`,
		},
		{
			name:   "empty response",
			script: "exit 0\n",
		},
		{
			name:   "different version",
			script: "printf '%s\\n' local-actions-tart-provisioner-v2\n",
		},
		{
			name:   "additional output",
			script: "printf '%s\\n\\n' local-actions-tart-provisioner-v1\n",
		},
		{
			name:   "missing newline",
			script: "printf '%s' local-actions-tart-provisioner-v1\n",
		},
		{
			name:   "nonzero status with expected output",
			script: "printf '%s\\n' local-actions-tart-provisioner-v1\nexit 1\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(cfg.tartScript(), []byte(tc.script), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.name == "legacy check success" {
				if err := exec.Command("/bin/bash", cfg.tartScript(), "check").Run(); err != nil {
					t.Fatalf("legacy preflight should exit successfully: %v", err)
				}
			}
			err := cfg.checkTartProvisionerCapabilities(t.Context())
			if tc.wantOK && err != nil {
				t.Fatalf("expected capability check to succeed, got %v", err)
			}
			if !tc.wantOK && (err == nil || !strings.Contains(err.Error(), "update mac-runner.sh")) {
				t.Fatalf("expected an upgrade instruction, got %v", err)
			}
		})
	}
}

func TestDefaultTartProvisionerRequiresCapabilities(t *testing.T) {
	credentialVars := []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}
	for _, key := range credentialVars {
		t.Setenv(key, "")
	}
	cfg := config{Backend: "tart", WorkDir: t.TempDir()}
	if err := os.WriteFile(cfg.tartScript(), []byte("exit 0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.checkTartProvisionerCapabilities(t.Context()); err == nil || !strings.Contains(err.Error(), "update mac-runner.sh") {
		t.Fatalf("expected the default configuration to reject a silent legacy script, got %v", err)
	}
}

func TestTartProvisionerCapabilitiesHonorsDeadline(t *testing.T) {
	cfg := config{Backend: "tart", WorkDir: t.TempDir()}
	if err := os.WriteFile(cfg.tartScript(), []byte("exec /bin/sleep 30\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err := cfg.checkTartProvisionerCapabilities(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "check Tart provisioner capabilities:") {
		t.Fatalf("expected the capability check deadline diagnostic, got %v", err)
	}
}

func TestLoadMultipleRepositories(t *testing.T) {
	file := filepath.Join(t.TempDir(), "runner.yaml")
	content := `backend: qemu
work_dir: /var/lib/runner
qemu:
  base_image: /images/base.qcow2
repositories:
  - repo: owner/first
    labels: [linux, X64, Linux]
  - repo: owner/second
    scale_set: local-smoke
`
	if err := os.WriteFile(file, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(file, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repositories) != 2 || cfg.MaxConcurrentJobs != 1 {
		t.Fatalf("unexpected repository count or limit: %+v", cfg)
	}
	first, second := cfg.Repositories[0], cfg.Repositories[1]
	if first.ScaleSet != "local-linux-scale" || strings.Join(first.Labels, ",") != "linux,X64" || second.ScaleSet != "local-smoke" {
		t.Fatalf("unexpected scale sets: %+v", cfg.Repositories)
	}
}
