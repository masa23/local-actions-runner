package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
)

// checkOffer revalidates demand against GitHub rather than trusting a retained
// acquisition from an earlier message session. Do not cache completed run IDs:
// rerunning a workflow can make the same run ID eligible again.
func (s provisioner) checkOffer(ctx context.Context, offer jobOffer) error {
	if offer.workflowRunID <= 0 {
		return fmt.Errorf("check workflow offer: workflow run ID must be positive")
	}
	output, err := s.config.ghOutput(ctx, "api", "--hostname", "github.com",
		fmt.Sprintf("repos/%s/actions/runs/%d", s.repo, offer.workflowRunID),
		"--jq", "{status, head_repository: {full_name: .head_repository.full_name}}")
	if err != nil {
		// An unavailable response, including 404, does not prove completion.
		return fmt.Errorf("check workflow run %d: %w", offer.workflowRunID, err)
	}
	var run struct {
		Status         string `json:"status"`
		HeadRepository struct {
			FullName string `json:"full_name"`
		} `json:"head_repository"`
	}
	if err := json.Unmarshal([]byte(output), &run); err != nil {
		return fmt.Errorf("decode workflow run %d: %w", offer.workflowRunID, err)
	}
	switch run.Status {
	case "completed", "queued", "in_progress", "waiting", "requested", "pending":
	default:
		return fmt.Errorf("workflow run %d has unknown status %q", offer.workflowRunID, run.Status)
	}
	if run.Status == "completed" {
		log.Printf("%s: skipping completed run %d", s.repo, offer.workflowRunID)
		return errOfferUnavailable
	}
	if !repositoryName.MatchString(run.HeadRepository.FullName) {
		return fmt.Errorf("workflow run %d has an invalid head repository", offer.workflowRunID)
	}
	if !strings.EqualFold(run.HeadRepository.FullName, s.repo) {
		log.Printf("%s: skipping run %d from a different repository", s.repo, offer.workflowRunID)
		return errOfferUnavailable
	}
	return nil
}
