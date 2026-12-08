package main

import (
	"encoding/hex"
	"strings"

	"github.com/galleybytes/infrakube/pkg/platform"
)

func validPlanDigest(value string) bool {
	raw, err := hex.DecodeString(strings.TrimPrefix(value, "sha256:"))
	return err == nil && len(raw) == 32
}

func reviewRequestEligible(run *platform.Run) bool {
	return run != nil && run.Status == "AwaitingApproval" &&
		(run.Capabilities == nil || run.Capabilities.RequestReview) &&
		run.RequestedBy == "kubernetes-manifest" && run.ReviewRequestedBy == "" &&
		run.PlanDigest != ""
}

func approvalEligible(run *platform.Run, subject string) bool {
	if run == nil || subject == "" || run.Status != "AwaitingApproval" || run.PlanDigest == "" {
		return false
	}
	if run.Capabilities != nil {
		return run.Capabilities.Approve
	}
	requester := run.RequestedBy
	if requester == "kubernetes-manifest" {
		requester = run.ReviewRequestedBy
	}
	return requester != "" && requester != subject
}
