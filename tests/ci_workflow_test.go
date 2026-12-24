package tests

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestReleaseWorkflowRequiresOptIn(t *testing.T) {
	data, err := os.ReadFile("../.github/workflows/ci.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Events map[string]struct {
			Branches []string `yaml:"branches"`
			Inputs   map[string]struct {
				Type    string `yaml:"type"`
				Default *bool  `yaml:"default"`
			} `yaml:"inputs"`
		} `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			Condition   string            `yaml:"if"`
			Needs       string            `yaml:"needs"`
			Permissions map[string]string `yaml:"permissions"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"pull_request", "push"} {
		if branches := workflow.Events[event].Branches; !slices.Equal(branches, []string{"main"}) {
			t.Errorf("%s CI branches = %v; want [main]", event, branches)
		}
	}
	input := workflow.Events["workflow_dispatch"].Inputs["prepare_release"]
	if input.Type != "boolean" || input.Default == nil || *input.Default {
		t.Error("prepare_release must be a boolean with default false")
	}
	const manualMainCondition = "github.event_name == 'workflow_dispatch' && github.ref == 'refs/heads/main' && inputs.prepare_release"
	release := workflow.Jobs["tagpr"]
	if release.Needs != "test" || strings.Join(strings.Fields(release.Condition), " ") != manualMainCondition {
		t.Errorf("tagpr must run only after CI passes on main with manual opt-in; got needs=%q and if=%q", release.Needs, release.Condition)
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
