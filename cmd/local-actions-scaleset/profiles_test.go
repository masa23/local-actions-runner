package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRunnerResourceProfiles(t *testing.T) {
	const qemu = "backend: qemu\nwork_dir: /var/lib/runner\nmax_concurrent_jobs: 4\nqemu:\n  base_image: /images/base.qcow2\n"
	const profiles = "repositories:\n  - repo: owner/project\n    resource_profiles:\n      - {vcpus: 12, memory_mib: 8192}\n"
	for _, tc := range []struct {
		name, input, wantError string
	}{
		{"default memory limit", qemu, ""},
		{"explicit resources remain in effect", qemu + "resources: {memory_mib: 6144}\n", ""},
		{"valid profiles", qemu + "resource_limits: {max_vcpus_per_vm: 16, memory_mib: 32768}\n" + profiles, ""},
		{"profile requires explicit budget", qemu + profiles, "resource_limits.memory_mib must be set"},
		{"profile exceeds budget", qemu + "resource_limits: {memory_mib: 4096}\n" + profiles, "exceeds resource_limits.memory_mib"},
		{"standard exceeds budget", qemu + "resource_limits: {memory_mib: 2048}\n", "exceeds resource_limits.memory_mib"},
		{"profile exceeds CPU limit", qemu + "resource_limits: {max_vcpus_per_vm: 8, memory_mib: 32768}\n" + profiles, "exceeds resource_limits.max_vcpus_per_vm"},
		{"reject explicit zero CPU", qemu + "resource_limits: {max_vcpus_per_vm: 0}\n", "must be positive"},
		{"reject explicit zero memory", qemu + "resource_limits: {memory_mib: 0}\n", "must be positive"},
		{"reject fractional memory", qemu + "resource_limits: {memory_mib: 8192.5}\n", "expected an integer"},
		{"reject fractional vCPUs", qemu + "resource_limits: {memory_mib: 32768}\n" + strings.Replace(profiles, "vcpus: 12", "vcpus: 12.5", 1), "expected an integer"},
		{"reject unknown limit key", qemu + "resource_limits: {vcpus: 8}\n", "field vcpus not found"},
		{"reject unknown profile key", qemu + "resource_limits: {memory_mib: 32768}\n" + strings.Replace(profiles, "vcpus:", "cpu:", 1), "field cpu not found"},
		{"reject repeated profile", qemu + "resource_limits: {memory_mib: 32768}\n" + profiles + "      - {vcpus: 12, memory_mib: 8192}\n", "duplicate resource profile"},
		{"reject ambiguous standard label", qemu + "resource_limits: {memory_mib: 32768}\n" + profiles + "    labels: [LOCAL-LINUX-SIZED]\n", "reserved for resource_profiles"},
		{"Tart rejects profile", "work_dir: /var/lib/runner\n" + profiles, "only supported for QEMU"},
		{"Tart rejects pool limits", "work_dir: /var/lib/runner\nresource_limits: {memory_mib: 32768}\n", "only supported for QEMU"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runner.yaml")
			if err := os.WriteFile(path, []byte(tc.input), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := loadConfig(path, "")
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("wanted %q, got %v", tc.wantError, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "default memory limit":
				if cfg.ResourceLimits.MemoryMiB != 16384 {
					t.Fatalf("unexpected default memory limit: %+v", cfg.ResourceLimits)
				}
			case "explicit resources remain in effect":
				if cfg.Resources != (vmResources{8, 6144}) || cfg.ResourceLimits.MemoryMiB != 24576 {
					t.Fatalf("unexpected default size or memory limit: %+v, %+v", cfg.Resources, cfg.ResourceLimits)
				}
			case "valid profiles":
				if err := cfg.applyQEMUCoreLimit(16); err != nil {
					t.Fatal(err)
				}
				if err := cfg.applyQEMUCoreLimit(15); err == nil {
					t.Fatal("configured CPU limit exceeded the host but was accepted")
				}
				targets := cfg.runnerTargets()
				if len(targets) != 2 || targets[0].ScaleSet != "local-linux-scale" || targets[0].Resources != (vmResources{8, 4096}) ||
					targets[1].ScaleSet != "local-linux-scale-12c-8g" || targets[1].Resources != (vmResources{12, 8192}) ||
					!slices.Equal(targets[1].Labels, []string{"local-linux-sized", "cpu-12", "ram-8g"}) {
					t.Fatalf("unexpected runner targets: %+v", targets)
				}
			}
		})
	}
}

func TestMonitorUsesResourcesAndLabelsFromEachScaleSet(t *testing.T) {
	cfg := config{
		Resources: vmResources{8, 4096},
		Repositories: []repositoryConfig{{
			Repo: "owner/project", ScaleSet: "ci",
			ResourceProfiles: []vmResources{{12, 8192}, {12, 1536}},
		}},
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	targets := make(chan runnerTarget, 3)
	go monitorRepositories(ctx, cfg, &jobAdmission{}, nil, func(ctx context.Context, repo, name, labels string, s *scaler) error {
		targets <- runnerTarget{repo, name, strings.FieldsFunc(labels, func(r rune) bool { return r == ',' }), s.config.Resources}
		<-ctx.Done()
		return ctx.Err()
	}, time.Second)
	received := make(map[string]runnerTarget)
	for range 3 {
		select {
		case entry := <-targets:
			received[entry.ScaleSet] = entry
		case <-ctx.Done():
			t.Fatal("each configured size should receive its own listener")
		}
	}
	for _, want := range cfg.runnerTargets() {
		got := received[want.ScaleSet]
		if got.Repo != want.Repo || got.Resources != want.Resources || !slices.Equal(got.Labels, want.Labels) {
			t.Fatalf("listener received %+v, want %+v", got, want)
		}
	}
}
