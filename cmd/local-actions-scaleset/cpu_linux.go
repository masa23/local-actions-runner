package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func qemuPhysicalCoreCount() (int, error) {
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, err
	}
	return physicalCoreCount(string(status), "/sys/devices/system/cpu")
}

func physicalCoreCount(status, cpuDir string) (int, error) {
	var allowedList string
	for line := range strings.SplitSeq(status, "\n") {
		if value, ok := strings.CutPrefix(line, "Cpus_allowed_list:"); ok {
			allowedList = value
			break
		}
	}
	allowed, err := parseCPUList(allowedList)
	if err != nil {
		return 0, fmt.Errorf("read allowed CPUs: %w", err)
	}
	onlineList, err := os.ReadFile(filepath.Join(cpuDir, "online"))
	if err != nil {
		return 0, err
	}
	online, err := parseCPUList(string(onlineList))
	if err != nil {
		return 0, fmt.Errorf("read online CPUs: %w", err)
	}
	cores := make(map[string]struct{})
	for cpu := range allowed {
		if _, ok := online[cpu]; !ok {
			continue
		}
		topology, err := os.ReadFile(filepath.Join(cpuDir, fmt.Sprintf("cpu%d", cpu), "topology", "thread_siblings_list"))
		if err != nil {
			return 0, err
		}
		core := strings.TrimSpace(string(topology))
		if core == "" {
			return 0, fmt.Errorf("CPU %d has no physical core topology", cpu)
		}
		cores[core] = struct{}{}
	}
	if len(cores) == 0 {
		return 0, fmt.Errorf("no online physical cores in the allowed CPU list")
	}
	return len(cores), nil
}

func parseCPUList(value string) (map[int]struct{}, error) {
	cpus := make(map[int]struct{})
	for entry := range strings.SplitSeq(strings.TrimSpace(value), ",") {
		start, end, hasRange := strings.Cut(entry, "-")
		first, err := strconv.Atoi(start)
		if err != nil || first < 0 {
			return nil, fmt.Errorf("invalid CPU list %q", value)
		}
		last := first
		if hasRange {
			last, err = strconv.Atoi(end)
			if err != nil || last < first {
				return nil, fmt.Errorf("invalid CPU list %q", value)
			}
		}
		for cpu := first; ; cpu++ {
			cpus[cpu] = struct{}{}
			if cpu == last {
				break
			}
		}
	}
	return cpus, nil
}
