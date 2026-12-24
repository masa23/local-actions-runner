package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGitHubTokenFileOverridesEnvironment(t *testing.T) {
	t.Setenv("GH_TOKEN", "inherited-cli-token")
	t.Setenv("GITHUB_TOKEN", "inherited-actions-token")
	t.Setenv("GH_ENTERPRISE_TOKEN", "inherited-enterprise-token")
	t.Setenv("GITHUB_ENTERPRISE_TOKEN", "inherited-enterprise-actions-token")
	t.Setenv("GH_HOST", "fixture.example")

	cfg := config{GHTokenFile: filepath.Join(t.TempDir(), "github-token")}
	if err := os.WriteFile(cfg.GHTokenFile, []byte("fixture-limited-token\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env, err := cfg.githubEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(env, "GH_TOKEN=fixture-limited-token") || !slices.Contains(env, "GH_HOST=fixture.example") ||
		slices.ContainsFunc(env, func(entry string) bool { return strings.Contains(entry, "inherited-") }) {
		t.Fatal("the explicit token did not replace inherited GitHub credentials")
	}
}

func TestGitHubTokenFileRejectsUnsafeContentsOrPermissions(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		mode os.FileMode
	}{
		{name: "group readable", data: "fixture", mode: 0640},
		{name: "two tokens", data: "first\nsecond\n", mode: 0600},
		{name: "empty", data: "\n", mode: 0600},
		{name: "too large", data: strings.Repeat("x", 4097), mode: 0600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config{GHTokenFile: filepath.Join(t.TempDir(), "github-token")}
			if err := os.WriteFile(cfg.GHTokenFile, []byte(tc.data), tc.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(cfg.GHTokenFile, tc.mode); err != nil {
				t.Fatal(err)
			}
			if _, err := cfg.readGitHubToken(); err == nil {
				t.Fatal("unsafe token file was accepted")
			}
		})
	}
}
