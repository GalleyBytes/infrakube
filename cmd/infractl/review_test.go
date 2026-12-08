package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/galleybytes/infrakube/pkg/platform"
)

func TestRequestReviewRoutesOnlyExactEligibleMachineRun(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, tt := range []struct {
		name, status, requester, reviewRequester, actualDigest string
		eligible                                               bool
	}{
		{"unclaimed machine plan", "AwaitingApproval", "kubernetes-manifest", "", digest, true},
		{"human plan", "AwaitingApproval", "alice", "", digest, false},
		{"not awaiting approval", "Planning", "kubernetes-manifest", "", digest, false},
		{"already claimed", "AwaitingApproval", "kubernetes-manifest", "admin", digest, false},
		{"different plan", "AwaitingApproval", "kubernetes-manifest", "", strings.Repeat("b", 64), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			posts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test-reviewer" {
					t.Error("review action did not use the verified bearer identity")
				}
				run := platform.Run{
					ID: "machine-run", StackID: "s", Status: tt.status, RequestedBy: tt.requester,
					ReviewRequestedBy: tt.reviewRequester, PlanDigest: tt.actualDigest,
				}
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/runs/machine-run":
					_ = json.NewEncoder(w).Encode(run)
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs/machine-run/request-review":
					posts++
					var body platform.DecisionRequest
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body.PlanDigest != digest || body.Reason != "Review the exact GitOps plan" {
						t.Errorf("incorrect review request: %#v", body)
					}
					run.ReviewRequestedBy = "admin"
					_ = json.NewEncoder(w).Encode(run)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			t.Setenv("INFRAKUBE_TOKEN", "test-reviewer")
			var out bytes.Buffer
			err := run(context.Background(), []string{
				"--url", server.URL, "--allow-http", "--json", "request-review", "machine-run",
				"--digest", digest, "--reason", "Review the exact GitOps plan",
			}, nil, &out)
			if (err == nil) != tt.eligible {
				t.Fatalf("eligibility=%v, error=%v", tt.eligible, err)
			}
			if tt.eligible {
				var updated platform.Run
				if err := json.Unmarshal(out.Bytes(), &updated); err != nil || updated.ReviewRequestedBy != "admin" || posts != 1 {
					t.Fatalf("review request did not return the bound run: %s", &out)
				}
			} else if posts != 0 {
				t.Fatal("an ineligible run was mutated")
			}
		})
	}
}

func TestApprovalEligibilityUsesServerCapabilities(t *testing.T) {
	run := &platform.Run{Status: "AwaitingApproval", RequestedBy: "alice", PlanDigest: strings.Repeat("a", 64),
		Capabilities: &platform.RunCapabilities{Approve: true, SelfApprove: true}}
	if !approvalEligible(run, "alice") {
		t.Fatal("administrator or policy-authorized self approval was hidden")
	}
	run.RequestedBy = platform.ManifestRequester
	if !approvalEligible(run, "alice") {
		t.Fatal("authorized direct review of a machine plan was hidden")
	}
	run.Capabilities.Approve = false
	run.ReviewRequestedBy = "bob"
	if approvalEligible(run, "alice") {
		t.Fatal("local requester checks overrode a server denial")
	}
	run.Capabilities.Approve = true
	run.Status = "Succeeded"
	if approvalEligible(run, "alice") {
		t.Fatal("completed run exposed approval")
	}
}

func TestReviewAndApprovalEligibilityStaySeparate(t *testing.T) {
	run := &platform.Run{
		Status: "AwaitingApproval", RequestedBy: "kubernetes-manifest", PlanDigest: strings.Repeat("a", 64),
	}
	if !reviewRequestEligible(run) || approvalEligible(run, "bob") {
		t.Fatal("machine plan must need an explicit human requester before approval")
	}
	run.ReviewRequestedBy = "admin"
	if reviewRequestEligible(run) || approvalEligible(run, "admin") || !approvalEligible(run, "bob") {
		t.Fatal("review binding must be immutable and require a different approver")
	}
	run.Status = "Succeeded"
	if reviewRequestEligible(run) || approvalEligible(run, "bob") {
		t.Fatal("completed plans must not expose review or approval")
	}
	run.Status, run.RequestedBy, run.ReviewRequestedBy = "AwaitingApproval", "alice", ""
	if reviewRequestEligible(run) || approvalEligible(run, "alice") || !approvalEligible(run, "bob") {
		t.Fatal("human-requested plans must not use machine-review claiming")
	}
}
