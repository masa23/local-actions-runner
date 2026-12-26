package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTartVMTimeout(t *testing.T) {
	const timeoutMessage = "Tart VM exceeded timeout 300ms"
	for _, tc := range []struct {
		name, preflight, wantMessage string
	}{
		{"while running the VM", ":", timeoutMessage},
		{"while checking capabilities", "/bin/sleep 1 >/dev/null 2>&1", timeoutMessage + " while checking provisioner capabilities"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config{Backend: "tart", WorkDir: t.TempDir()}
			cfg.Tart.VMTimeout = 300 * time.Millisecond
			cfg.Tart.ScriptPath = filepath.Join(cfg.WorkDir, "provisioner.sh")
			script := `case "$1" in
    capabilities)
        ` + tc.preflight + `
        printf '%s\n' 'local-actions-tart-provisioner-v1'
        ;;
    jit-v1) exec /bin/sleep 10 ;;
    *) exit 1 ;;
esac
`
			if err := os.WriteFile(cfg.Tart.ScriptPath, []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			slot, err := waitForRunnerSlot(t.Context(), cfg.WorkDir, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer slot.Close()
			err = cfg.runVM(t.Context(), "owner/repo", "test-config", slot)
			if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), tc.wantMessage+":") {
				t.Fatalf("expected %q wrapping a deadline error, got %v", tc.wantMessage, err)
			}
		})
	}
}

func TestTartVMRequiresVersionedEntryPoint(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response string
		policy   bool
		wantRun  bool
	}{
		{name: "legacy helper with default settings"},
		{name: "legacy helper with token and policy", policy: true},
		{name: "versioned helper with token and policy", response: "local-actions-tart-provisioner-v1", policy: true, wantRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config{Backend: "tart", WorkDir: t.TempDir()}
			cfg.Tart.VMTimeout = 5 * time.Second
			cfg.Tart.ScriptPath = filepath.Join(cfg.WorkDir, "provisioner.sh")
			if tc.policy {
				cfg.Tart.BlockedIPv4CIDRs = []string{"203.0.113.0/24"}
				cfg.GHTokenFile = filepath.Join(cfg.WorkDir, "github-token")
				if err := os.WriteFile(cfg.GHTokenFile, []byte("fixture-token\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			startup := filepath.Join(cfg.WorkDir, "bash-env")
			marker := filepath.Join(cfg.WorkDir, "loaded-startup")
			if err := os.WriteFile(startup, []byte("touch \"$LOCAL_ACTIONS_TEST_STARTUP_MARKER\"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("LOCAL_ACTIONS_TEST_STARTUP_MARKER", marker)
			t.Setenv("BASH_ENV", startup)
			t.Setenv("SHELLOPTS", "xtrace")
			script := `set -eu
case "$1" in
    capabilities)
        test -z "${GH_TOKEN:-}${GITHUB_TOKEN:-}"
        printf '%s\n' '` + tc.response + `'
        ;;
    jit-v1)
        [[ $- != *x* ]]
        test "$GH_TOKEN" = fixture-token
        test "$LOCAL_ACTIONS_TART_BLOCK_IPV4_CIDRS" = '203.0.113.0/24'
        test "$2" = owner/repo
        IFS= read -r jit
        test "$jit" = test-config
        touch "$LOCAL_ACTIONS_RUNNER_WORK_DIR/launched"
        ;;
    *) exit 1 ;;
esac
`
			if err := os.WriteFile(cfg.Tart.ScriptPath, []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			slot, err := waitForRunnerSlot(t.Context(), cfg.WorkDir, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer slot.Close()
			err = cfg.runVM(t.Context(), "owner/repo", "test-config", slot)
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Bash startup file was loaded: %v", err)
			}
			_, ran := os.Stat(filepath.Join(cfg.WorkDir, "launched"))
			if tc.wantRun {
				if err != nil || ran != nil {
					t.Fatalf("versioned job did not run: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "unexpected capabilities response") || !errors.Is(ran, os.ErrNotExist) {
				t.Fatalf("legacy job was not rejected before launch: %v", err)
			}
		})
	}
}
