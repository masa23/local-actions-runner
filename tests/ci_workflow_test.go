package tests

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

type releaseWorkflow struct {
	Events map[string]struct {
		Branches []string                  `yaml:"branches"`
		Inputs   map[string]map[string]any `yaml:"inputs"`
	} `yaml:"on"`
	Permissions map[string]string             `yaml:"permissions"`
	Jobs        map[string]releaseWorkflowJob `yaml:"jobs"`
}

type releaseWorkflowJob struct {
	Condition   string            `yaml:"if"`
	Needs       string            `yaml:"needs"`
	Permissions map[string]string `yaml:"permissions"`
	Concurrency struct {
		Group string `yaml:"group"`
		Queue string `yaml:"queue"`
	} `yaml:"concurrency"`
	Steps []releaseWorkflowStep `yaml:"steps"`
}

type releaseWorkflowStep struct {
	ID        string `yaml:"id"`
	Condition string `yaml:"if"`
	Uses      string `yaml:"uses"`
	Shell     string `yaml:"shell"`
	Run       string `yaml:"run"`
}

func readReleaseWorkflow(t *testing.T) releaseWorkflow {
	t.Helper()
	data, err := os.ReadFile("../.github/workflows/ci.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow releaseWorkflow
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	return workflow
}

func TestReleaseWorkflowRunsAfterMainPushCI(t *testing.T) {
	workflow := readReleaseWorkflow(t)
	for _, event := range []string{"pull_request", "push"} {
		if branches := workflow.Events[event].Branches; !slices.Equal(branches, []string{"main"}) {
			t.Errorf("%s CI branches = %v; want [main]", event, branches)
		}
	}
	manual, ok := workflow.Events["workflow_dispatch"]
	if !ok || len(manual.Inputs) != 0 {
		t.Error("workflow_dispatch must remain CI-only without release opt-in inputs")
	}
	if test, ok := workflow.Jobs["test"]; !ok || strings.TrimSpace(test.Condition) != "" {
		t.Error("the test job must run for push, pull_request and workflow_dispatch")
	}
	const mainPushCondition = "github.event_name == 'push' && github.ref == 'refs/heads/main'"
	release := workflow.Jobs["tagpr"]
	if release.Needs != "test" || strings.Join(strings.Fields(release.Condition), " ") != mainPushCondition {
		t.Errorf("tagpr must run only after CI passes on a main push; got needs=%q and if=%q", release.Needs, release.Condition)
	}
	if release.Concurrency.Group != "tagpr-main" || release.Concurrency.Queue != "max" {
		t.Errorf("release concurrency = %+v; want group tagpr-main and queue max", release.Concurrency)
	}
	readOnly := map[string]string{"contents": "read"}
	if !maps.Equal(workflow.Permissions, readOnly) {
		t.Errorf("workflow permissions = %v; want %v", workflow.Permissions, readOnly)
	}
	releasePermissions := map[string]string{"contents": "write", "issues": "read", "pull-requests": "write"}
	if !maps.Equal(release.Permissions, releasePermissions) {
		t.Errorf("tagpr permissions = %v; want %v", release.Permissions, releasePermissions)
	}
	for name, job := range workflow.Jobs {
		if name != "tagpr" && len(job.Permissions) > 0 && !maps.Equal(job.Permissions, readOnly) {
			t.Errorf("%s permissions = %v; want read-only permissions", name, job.Permissions)
		}
	}
}

func releaseSteps(t *testing.T) (releaseWorkflowStep, releaseWorkflowStep) {
	t.Helper()
	workflow := readReleaseWorkflow(t)
	var guard, tagpr releaseWorkflowStep
	guardIndex, tagprIndex := -1, -1
	for index, step := range workflow.Jobs["tagpr"].Steps {
		switch step.ID {
		case "release_head":
			if guardIndex != -1 {
				t.Fatal("release_head must identify exactly one release gate")
			}
			guard, guardIndex = step, index
		case "tagpr":
			if tagprIndex != -1 {
				t.Fatal("tagpr must identify exactly one publishing step")
			}
			tagpr, tagprIndex = step, index
		}
	}
	if guardIndex < 0 || tagprIndex <= guardIndex {
		t.Fatal("the release_head gate must precede the tagpr publishing step")
	}
	return guard, tagpr
}

func TestTagprRequiresCurrentMainHead(t *testing.T) {
	guard, tagpr := releaseSteps(t)
	if guard.Shell != "bash" || strings.TrimSpace(guard.Run) == "" || strings.TrimSpace(guard.Condition) != "" {
		t.Fatal("release_head must run an unconditional bash guard in the release job")
	}
	if strings.Join(strings.Fields(tagpr.Condition), " ") != "steps.release_head.outputs.current == 'true'" {
		t.Errorf("tagpr condition = %q; want a successful current-main-head check", tagpr.Condition)
	}
	const pinnedTagpr = "Songmu/tagpr@047aec4b6c0ce166f52958b5a97f5a3d927fd65b"
	if tagpr.Uses != pinnedTagpr {
		t.Errorf("tagpr action = %q; want pinned action %q", tagpr.Uses, pinnedTagpr)
	}
}

func TestReleaseHeadGuardSkipsSupersededPushAndFailsClosed(t *testing.T) {
	guard, _ := releaseSteps(t)
	current := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, remote, wantOutput string
		gitFails                 bool
	}{
		{name: "validated head is current", remote: current, wantOutput: "current=true"},
		{name: "main advanced during CI", remote: strings.Repeat("b", 40), wantOutput: "current=false"},
		{name: "remote head lookup fails", gitFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			git := filepath.Join(dir, "git")
			if err := os.WriteFile(git, []byte(`#!/bin/sh
printf '%s\n' "$@" > "$RELEASE_HEAD_GIT_ARGS"
if [ "$RELEASE_HEAD_GIT_FAILS" = true ]; then
  printf '%s\n' 'remote unavailable' >&2
  exit 17
fi
printf '%s\trefs/heads/main\n' "$RELEASE_HEAD_REMOTE_SHA"
`), 0700); err != nil {
				t.Fatal(err)
			}
			outputPath := filepath.Join(dir, "github-output")
			argsPath := filepath.Join(dir, "git-args")
			if err := os.WriteFile(outputPath, nil, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			// Match GitHub's bash invocation: a failing git command must fail
			// the gate, while an obsolete push succeeds with current=false.
			cmd := exec.CommandContext(ctx, "bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", guard.Run)
			gitFails := "false"
			if tc.gitFails {
				gitFails = "true"
			}
			cmd.Env = append(os.Environ(),
				"PATH="+dir+string(filepath.ListSeparator)+os.Getenv("PATH"),
				"GITHUB_SHA="+current,
				"GITHUB_OUTPUT="+outputPath,
				"RELEASE_HEAD_REMOTE_SHA="+tc.remote,
				"RELEASE_HEAD_GIT_FAILS="+gitFails,
				"RELEASE_HEAD_GIT_ARGS="+argsPath,
			)
			log, err := cmd.CombinedOutput()
			if (err != nil) != tc.gitFails {
				t.Fatalf("guard error = %v, want failure %t; output: %s", err, tc.gitFails, log)
			}
			output, readErr := os.ReadFile(outputPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if strings.TrimSpace(string(output)) != tc.wantOutput {
				t.Fatalf("release gate output = %q, want %q; log: %s", output, tc.wantOutput, log)
			}
			args, readErr := os.ReadFile(argsPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			wantArgs := []string{"ls-remote", "--exit-code", "origin", "refs/heads/main"}
			if actual := strings.Split(strings.TrimSpace(string(args)), "\n"); !slices.Equal(actual, wantArgs) {
				t.Fatalf("guard inspected %v; want the remote main head via %v", actual, wantArgs)
			}
		})
	}
}
