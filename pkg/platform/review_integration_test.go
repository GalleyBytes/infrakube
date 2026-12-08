package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDecisionCommentsAreOptionalAndBounded(t *testing.T) {
	for _, action := range []string{"request-review", "approve", "deny"} {
		t.Run(action, func(t *testing.T) {
			store := testStore(t)
			executor, stack := fixtureExecutor(t, store)
			run := planFixture(t, executor, stack)
			if action == "request-review" {
				var err error
				run, err = store.UpdateRun(context.Background(), run.ID, "test", "test.manifest-source", func(r *Run, _ *Stack) error {
					r.RequestedBy = ManifestRequester
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			server := fixtureApprovalServer(executor, Actor{Subject: "bob", ExpiresAt: time.Now().Add(time.Hour)})
			post := func(comment *string, digest string) *httptest.ResponseRecorder {
				request := map[string]string{"planDigest": digest}
				if comment != nil {
					request["reason"] = *comment
				}
				body, _ := json.Marshal(request)
				req := httptest.NewRequest(http.MethodPost, "/api/v1/runs/"+run.ID+"/"+action, bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				server.ServeHTTP(response, req)
				return response
			}
			long := strings.Repeat("x", 1025)
			if response := post(&long, run.PlanDigest); response.Code != http.StatusBadRequest {
				t.Fatal("oversized optional comment accepted", response.Code)
			}
			if response := post(nil, "wrong-digest"); response.Code != http.StatusConflict {
				t.Fatal("optional comment bypassed exact plan binding", response.Code)
			}
			if response := post(nil, run.PlanDigest); response.Code != http.StatusOK {
				t.Fatal("omitted comment was rejected", response.Code, response.Body.String())
			}
			current, err := store.Run(context.Background(), run.ID)
			if err != nil || current.Reason != "" {
				t.Fatal("omitted comment was fabricated or did not persist", err)
			}
		})
	}
}

func TestManifestPlanRequiresTwoVerifiedHumanParticipants(t *testing.T) {
	store := testStore(t)
	executor, stack := fixtureExecutor(t, store)
	run := planFixture(t, executor, stack)
	var err error
	run, err = store.UpdateRun(context.Background(), run.ID, "test", "test.manifest-source", func(r *Run, _ *Stack) error {
		r.RequestedBy = ManifestRequester
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	alice := Actor{Subject: "alice", ExpiresAt: time.Now().Add(time.Hour)}
	bob := Actor{Subject: "bob", Groups: []string{"reviewers"}, ExpiresAt: time.Now().Add(time.Hour)}
	aliceServer, bobServer := fixtureApprovalServer(executor, alice), fixtureApprovalServer(executor, bob)
	if response := decideFixture(bobServer, run, "approve", run.PlanDigest); response.Code != http.StatusConflict {
		t.Fatal("machine identity substituted for a verified human requester", response.Code)
	}
	if response := decideFixture(aliceServer, run, "request-review", "different-plan"); response.Code != http.StatusConflict {
		t.Fatal("review request accepted a different saved plan", response.Code)
	}
	expired := fixtureApprovalServer(executor, Actor{Subject: "alice"})
	if response := decideFixture(expired, run, "request-review", run.PlanDigest); response.Code != http.StatusForbidden {
		t.Fatal("review request accepted an unverified identity lifetime", response.Code)
	}
	response := decideFixture(aliceServer, run, "request-review", run.PlanDigest)
	if response.Code != http.StatusOK {
		t.Fatal("authorized review request failed", response.Code, response.Body.String())
	}
	if err := json.Unmarshal(response.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	if run.ReviewRequestedBy != "alice" || run.ReviewRequestedAt == nil || run.Status != "AwaitingApproval" {
		t.Fatal("review request did not durably bind the human without approving")
	}
	if response := decideFixture(bobServer, run, "request-review", run.PlanDigest); response.Code != http.StatusConflict {
		t.Fatal("another user overwrote the review requester", response.Code)
	}
	if response := decideFixture(aliceServer, run, "approve", run.PlanDigest); response.Code != http.StatusConflict {
		t.Fatal("even an administrator must not approve their own review request", response.Code)
	}
	run = approveFixture(t, executor, run, bob)
	body, err := store.Artifact(context.Background(), run.ID, "approval-grant")
	if err != nil {
		t.Fatal(err)
	}
	var grant ApprovalGrant
	if err := json.Unmarshal(body, &grant); err != nil || grant.RequestedBy != "alice" {
		t.Fatal("immutable grant did not bind the verified human requester", err)
	}
	run = dispatchApplyFixture(t, store, run)
	if err := executor.Execute(context.Background(), run.ID, "apply"); err != nil {
		t.Fatal("independent reviewed exact-plan apply failed", err)
	}
}
