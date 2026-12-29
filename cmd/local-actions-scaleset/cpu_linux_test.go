package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestPhysicalCoreCountUsesOnlineAllowedCPUsAndDeduplicatesSMT(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "online"), []byte("0-5\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for cpu, siblings := range map[int]string{1: "1,3", 2: "0,2", 3: "1,3", 5: "4-5"} {
		dir := filepath.Join(root, fmt.Sprintf("cpu%d", cpu), "topology")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "thread_siblings_list"), []byte(siblings+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := physicalCoreCount("Name:\trunner\nCpus_allowed_list:\t1-3,5,7\n", root)
	if err != nil || got != 3 {
		t.Fatalf("physical core count = %d, %v; want 3", got, err)
	}
	if _, err := physicalCoreCount("Cpus_allowed_list:\t7\n", root); err == nil {
		t.Fatal("expected an error when there are no allowed online CPUs")
	}
}
