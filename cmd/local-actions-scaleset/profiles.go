package main

import (
	"fmt"
	"strings"
)

const sizedRunnerLabel = "local-linux-sized"

func (limits resourceLimits) checkSize(size vmResources) error {
	if size.VCPUs < 1 || size.MemoryMiB < 1 {
		return fmt.Errorf("vcpus and memory_mib must be positive")
	}
	if limits.MaxVCPUsPerVM > 0 && int(size.VCPUs) > limits.MaxVCPUsPerVM {
		return fmt.Errorf("%d vCPUs exceeds resource_limits.max_vcpus_per_vm (%d)", size.VCPUs, limits.MaxVCPUsPerVM)
	}
	if int(size.MemoryMiB) > limits.MemoryMiB {
		return fmt.Errorf("%d MiB exceeds resource_limits.memory_mib (%d)", size.MemoryMiB, limits.MemoryMiB)
	}
	return nil
}

func (cfg *config) applyQEMUCoreLimit(cores int) error {
	if cores < 1 {
		return fmt.Errorf("no physical CPU cores available to QEMU")
	}
	limit := cfg.ResourceLimits.MaxVCPUsPerVM
	if limit > cores {
		return fmt.Errorf("resource_limits.max_vcpus_per_vm (%d) exceeds the %d available physical cores", limit, cores)
	}
	if limit == 0 {
		cfg.ResourceLimits.MaxVCPUsPerVM = cores
	}
	for _, target := range cfg.runnerTargets() {
		if err := cfg.ResourceLimits.checkSize(target.Resources); err != nil {
			return fmt.Errorf("%s/%s: %w", target.Repo, target.ScaleSet, err)
		}
	}
	if len(cfg.Repositories) == 0 {
		return cfg.ResourceLimits.checkSize(cfg.Resources)
	}
	return nil
}

type runnerTarget struct {
	Repo      string
	ScaleSet  string
	Labels    []string
	Resources vmResources
}

func (entry repositoryConfig) profileTarget(size vmResources) runnerTarget {
	memory := fmt.Sprintf("%dm", size.MemoryMiB)
	if size.MemoryMiB%1024 == 0 {
		memory = fmt.Sprintf("%dg", size.MemoryMiB/1024)
	}
	return runnerTarget{
		Repo:      entry.Repo,
		ScaleSet:  fmt.Sprintf("%s-%dc-%s", entry.ScaleSet, size.VCPUs, memory),
		Labels:    []string{sizedRunnerLabel, fmt.Sprintf("cpu-%d", size.VCPUs), "ram-" + memory},
		Resources: size,
	}
}

func (cfg config) runnerTargets() []runnerTarget {
	targets := make([]runnerTarget, 0, len(cfg.Repositories))
	for _, entry := range cfg.Repositories {
		targets = append(targets, runnerTarget{entry.Repo, entry.ScaleSet, entry.Labels, cfg.Resources})
		for _, size := range entry.ResourceProfiles {
			targets = append(targets, entry.profileTarget(size))
		}
	}
	return targets
}

func (cfg config) validateProfiles(entry repositoryConfig, labels map[string]struct{}) error {
	if len(entry.ResourceProfiles) == 0 {
		return nil
	}
	if cfg.Backend != "qemu" {
		return fmt.Errorf("%s: resource_profiles is only supported for QEMU", entry.Repo)
	}
	if _, exists := labels[sizedRunnerLabel]; exists {
		return fmt.Errorf("%s: label %q is reserved for resource_profiles", entry.Repo, sizedRunnerLabel)
	}
	for i, size := range entry.ResourceProfiles {
		if err := cfg.ResourceLimits.checkSize(size); err != nil {
			return fmt.Errorf("%s: resource_profiles[%d]: %w", entry.Repo, i, err)
		}
		name := strings.ToLower(entry.profileTarget(size).ScaleSet)
		if _, exists := labels[name]; exists {
			return fmt.Errorf("%s: duplicate resource profile or conflicting scale set label %q", entry.Repo, name)
		}
		labels[name] = struct{}{}
	}
	return nil
}
