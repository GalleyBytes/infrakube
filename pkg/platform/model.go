package platform

import (
	"encoding/json"
	"time"
)

type Stack struct {
	ID                 string                        `json:"id"`
	Name               string                        `json:"name"`
	Namespace          string                        `json:"namespace"`
	Team               string                        `json:"team"`
	Environment        string                        `json:"environment"`
	Account            string                        `json:"account"`
	Region             string                        `json:"region"`
	Engine             string                        `json:"engine"`
	Module             string                        `json:"module"`
	Release            string                        `json:"release"`
	Inputs             map[string]string             `json:"inputs"`
	SecretInputs       map[string]SecretKeyReference `json:"secretInputs,omitempty"`
	Generation         int64                         `json:"generation"`
	ObservedGeneration int64                         `json:"observedGeneration"`
	Status             string                        `json:"status"`
	LatestRun          string                        `json:"latestRun,omitempty"`
	Ownership          string                        `json:"ownership"`
	UpdatedAt          time.Time                     `json:"updatedAt"`
}

type SecretKeyReference struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

type Change struct {
	Address string          `json:"address"`
	Actions []string        `json:"actions"`
	Before  json.RawMessage `json:"before,omitempty"`
	After   json.RawMessage `json:"after,omitempty"`
}

const ManifestRequester = "kubernetes-manifest"

type Run struct {
	ID                string           `json:"id"`
	StackID           string           `json:"stackId"`
	Kind              string           `json:"kind"`
	Status            string           `json:"status"`
	Generation        int64            `json:"generation"`
	ContextDigest     string           `json:"contextDigest"`
	PlanDigest        string           `json:"planDigest,omitempty"`
	PolicyDigest      string           `json:"policyDigest,omitempty"`
	PolicyFindings    []string         `json:"policyFindings,omitempty"`
	Changes           []Change         `json:"changes"`
	RequestedBy       string           `json:"requestedBy"`
	ReviewRequestedBy string           `json:"reviewRequestedBy,omitempty"`
	ReviewRequestedAt *time.Time       `json:"reviewRequestedAt,omitempty"`
	ApprovedBy        string           `json:"approvedBy,omitempty"`
	ApprovalMode      string           `json:"approvalMode,omitempty"`
	Reason            string           `json:"reason,omitempty"`
	CreatedAt         time.Time        `json:"createdAt"`
	UpdatedAt         time.Time        `json:"updatedAt"`
	ApprovalExpires   *time.Time       `json:"approvalExpires,omitempty"`
	JobName           string           `json:"jobName,omitempty"`
	WorkerClaim       string           `json:"workerClaim,omitempty"`
	FailureCategory   string           `json:"failureCategory,omitempty"`
	Capabilities      *RunCapabilities `json:"capabilities,omitempty"`
}

func (r Run) ApprovalRequester() string {
	if r.RequestedBy == ManifestRequester {
		return r.ReviewRequestedBy
	}
	return r.RequestedBy
}

// ApprovalGrant is the verified approver identity sealed with the Approved
// transition. ContextDigest identifies authority configuration (issuer,
// audience and bindings), not the stack's execution ContextDigest.
type ApprovalGrant struct {
	Subject       string    `json:"subject"`
	Groups        []string  `json:"groups"`
	ExpiresAt     time.Time `json:"expiresAt"`
	ContextDigest string    `json:"contextDigest"`
	RunID         string    `json:"runId"`
	PlanDigest    string    `json:"planDigest"`
	RequestedBy   string    `json:"requestedBy"`
	SelfApproval  bool      `json:"selfApproval,omitempty"`
}

type Audit struct {
	Sequence int64     `json:"sequence"`
	Time     time.Time `json:"time"`
	Actor    string    `json:"actor"`
	Action   string    `json:"action"`
	StackID  string    `json:"stackId"`
	RunID    string    `json:"runId,omitempty"`
	Digest   string    `json:"digest,omitempty"`
	Detail   string    `json:"detail"`
}

type Module struct {
	Name          string            `json:"name"`
	Release       string            `json:"release"`
	Directory     string            `json:"-"`
	Inputs        map[string]string `json:"inputs"`
	Engines       []string          `json:"engines"`
	Description   string            `json:"description"`
	Source        *SourceLocation   `json:"source,omitempty"`
	Documentation string            `json:"documentation,omitempty"`
}

type CreateRunRequest struct {
	Kind string `json:"kind"`
}

type DecisionRequest struct {
	PlanDigest string `json:"planDigest"`
	Reason     string `json:"reason"`
}
