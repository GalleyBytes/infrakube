package platform

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"
)

type Actor struct {
	Subject      string        `json:"subject"`
	Username     string        `json:"username,omitempty"`
	Groups       []string      `json:"groups"`
	CSRFToken    string        `json:"csrfToken,omitempty"`
	ExpiresAt    time.Time     `json:"expiresAt"`
	Capabilities *Capabilities `json:"capabilities,omitempty"`
	authority    *AdministrationSnapshot
}

type Capabilities struct {
	Audit         bool `json:"audit"`
	AdminSettings bool `json:"adminSettings"`
}

type StackCapabilities struct {
	Operate bool `json:"operate"`
}

type RunCapabilities struct {
	RequestReview bool `json:"requestReview"`
	Approve       bool `json:"approve"`
	Deny          bool `json:"deny"`
	SelfApprove   bool `json:"selfApprove"`
}

type AnalysisRequest struct {
	Purpose string `json:"purpose"`
	RunID   string `json:"runId,omitempty"`
}

type Server struct {
	Store        *Store
	Config       ExecutionConfig
	Authenticate func(*http.Request) (Actor, error)
	Authorize    func(Actor, string, Stack, ...string) bool
	Policy       PolicyCheck
	// ApprovalContext is the current nonempty authority configuration digest,
	// including issuer, audience and role bindings, not the stack context.
	ApprovalContext string
	Administration  *Administration
	Metrics         func(context.Context, Stack) (any, error)
	Analyze         func(context.Context, Stack, AnalysisRequest) (any, error)
	RecoverySafe    func(context.Context, Run, Stack) error
	Manifest        func(context.Context, Stack) (SourceManifest, error)
	Workspace       WorkspaceInfo
	Sources         map[string]StackOrigin
	Web             http.Handler
	Auth            http.Handler
	limits          requestLimiter
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

func apiError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		apiError(w, http.StatusUnsupportedMediaType, "application/json is required")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		apiError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		apiError(w, http.StatusBadRequest, "request must contain one JSON value")
		return false
	}
	return true
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	if r.URL.Path == "/healthz" && r.Method == http.MethodGet {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.Store.db.PingContext(ctx); err != nil {
			apiError(w, http.StatusServiceUnavailable, "metadata database unavailable")
		} else {
			writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
		}
		return
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if (strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/auth/")) && !s.limits.allow("peer:"+host, 30, 120) {
		w.Header().Set("Retry-After", "1")
		apiError(w, http.StatusTooManyRequests, "request rate exceeded")
		return
	}
	if strings.HasPrefix(r.URL.Path, "/auth/") && s.Auth != nil {
		s.Auth.ServeHTTP(w, r)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		s.Web.ServeHTTP(w, r)
		return
	}
	actor, err := s.Authenticate(r)
	if err != nil || actor.Subject == "" {
		apiError(w, http.StatusUnauthorized, "valid login required")
		return
	}
	if !s.limits.allowIdentity(actor.Subject, r.Method) {
		w.Header().Set("Retry-After", "1")
		apiError(w, http.StatusTooManyRequests, "identity request rate exceeded")
		return
	}
	if s.Administration != nil {
		actor.authority, err = s.Administration.Load(r.Context())
		if err != nil {
			slog.Error("administration settings unavailable", "error", err)
			apiError(w, http.StatusServiceUnavailable, "authorization settings unavailable")
			return
		}
	}
	if r.URL.Path == "/api/v1/me" && r.Method == http.MethodGet {
		actor.Capabilities = &Capabilities{Audit: len(s.authorizedScopes(actor, "admin")) != 0,
			AdminSettings: actor.authority != nil && actor.authority.CanManage(actorPrincipal(actor))}
		writeJSON(w, http.StatusOK, actor)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/v1/") {
		apiError(w, http.StatusNotFound, "unknown API version")
		return
	}
	ctx := r.Context()
	path := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/"), "/")
	if len(path) == 2 && path[0] == "admin" && path[1] == "settings" {
		s.administration(w, r, actor)
		return
	}
	if len(path) == 1 && path[0] == "workspace" && r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, s.workspace())
		return
	}
	if len(path) == 1 && path[0] == "modules" && r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, s.Config.Catalog())
		return
	}
	if len(path) == 2 && path[0] == "modules" && r.Method == http.MethodGet {
		s.moduleDetails(w, path[1], actor)
		return
	}
	if len(path) == 3 && path[0] == "modules" && path[2] == "settings" {
		s.moduleAdministration(w, r, actor, path[1])
		return
	}
	if len(path) == 1 && path[0] == "stacks" && r.Method == http.MethodGet {
		query, paged, err := parsePage(r.URL.Query(), "search", "team", "environment")
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		if paged {
			scopes := s.authorizedScopes(actor, "view")
			out, err := s.Store.StackPage(ctx, query, scopes)
			if !s.failure(w, err) {
				out.Facets = s.fleetFacets(scopes, out.Items)
				writeJSON(w, http.StatusOK, out)
			}
			return
		}
		all, err := s.Store.Stacks(ctx)
		if s.failure(w, err) {
			return
		}
		out := []Stack{}
		for _, stack := range all {
			if s.authorize(actor, "view", stack) {
				out = append(out, stack)
			}
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	if len(path) == 1 && path[0] == "stacks" && r.Method == http.MethodPost {
		var stack Stack
		if !decodeBody(w, r, &stack) {
			return
		}
		if !s.authorize(actor, "admin", stack) {
			apiError(w, http.StatusForbidden, "administrator permission required for API-managed stacks")
			return
		}
		if stack.Ownership != "api" {
			apiError(w, http.StatusBadRequest, "Git-owned stacks must be configured through their Kubernetes manifest")
			return
		}
		if old, err := s.Store.Stack(ctx, stack.ID); err == nil && old.Ownership != "api" {
			apiError(w, http.StatusConflict, "stack is Git-owned")
			return
		} else if err != nil && !errors.Is(err, ErrNotFound) {
			s.failure(w, err)
			return
		}
		if err := s.Config.ValidateStack(stack); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		out, err := s.Store.PutStack(ctx, stack, actor.Subject)
		if !s.failure(w, err) {
			writeJSON(w, http.StatusCreated, out)
		}
		return
	}
	if path[0] == "stacks" && len(path) >= 2 {
		stack, err := s.Store.Stack(ctx, path[1])
		if s.failure(w, err) {
			return
		}
		if !s.authorize(actor, "view", stack) {
			apiError(w, http.StatusNotFound, "stack not found")
			return
		}
		if len(path) == 2 && r.Method == http.MethodGet {
			writeJSON(w, http.StatusOK, struct {
				Stack
				Capabilities StackCapabilities `json:"capabilities"`
			}{stack, StackCapabilities{Operate: s.authorize(actor, "operate", stack)}})
			return
		}
		if len(path) == 3 && path[2] == "source" && r.Method == http.MethodGet {
			out, err := s.stackSource(ctx, stack)
			if err != nil {
				slog.Error("current stack source unavailable", "stack", stack.ID, "error", err)
				apiError(w, http.StatusServiceUnavailable, "current desired manifest is unavailable; retry or contact the platform administrator")
				return
			}
			writeJSON(w, http.StatusOK, out)
			return
		}
		if len(path) == 3 && path[2] == "runs" {
			if r.Method == http.MethodGet {
				query, paged, err := parsePage(r.URL.Query(), "kind", "before")
				if err != nil {
					apiError(w, http.StatusBadRequest, err.Error())
					return
				}
				if paged {
					out, err := s.Store.RunPage(ctx, stack.ID, query)
					if !s.failure(w, err) {
						writeJSON(w, http.StatusOK, out)
					}
					return
				}
				out, err := s.Store.Runs(ctx, stack.ID)
				if !s.failure(w, err) {
					writeJSON(w, http.StatusOK, out)
				}
				return
			}
			if r.Method == http.MethodPost {
				if !s.authorize(actor, "operate", stack) {
					apiError(w, http.StatusForbidden, "operator permission required")
					return
				}
				var request CreateRunRequest
				if !decodeBody(w, r, &request) {
					return
				}
				if request.Kind == "" {
					request.Kind = "plan"
				}
				if request.Kind != "plan" && request.Kind != "drift" {
					apiError(w, http.StatusBadRequest, "kind must be plan or drift")
					return
				}
				fingerprint, err := s.Config.ContextDigest(stack)
				if s.failure(w, err) {
					return
				}
				out, err := s.Store.CreateRun(ctx, stack.ID, request.Kind, actor.Subject, fingerprint)
				if !s.failure(w, err) {
					writeJSON(w, http.StatusCreated, out)
				}
				return
			}
		}
		if len(path) == 3 && path[2] == "metrics" && r.Method == http.MethodGet {
			if s.Metrics == nil {
				writeJSON(w, http.StatusOK, map[string]any{"available": false, "reason": "no monitoring connector configured"})
				return
			}
			out, err := s.Metrics(ctx, stack)
			if err != nil {
				apiError(w, http.StatusBadGateway, "monitoring connector unavailable; utilization is unknown")
			} else {
				writeJSON(w, http.StatusOK, out)
			}
			return
		}
		if len(path) == 3 && path[2] == "analyze" && r.Method == http.MethodPost {
			if !s.authorize(actor, "operate", stack) {
				apiError(w, http.StatusForbidden, "operator permission required")
				return
			}
			apiError(w, http.StatusServiceUnavailable, "AI analysis is unavailable pending scope and context review")
			return
		}
	}
	if path[0] == "runs" && len(path) >= 2 {
		run, err := s.Store.Run(ctx, path[1])
		if s.failure(w, err) {
			return
		}
		stack, err := s.Store.Stack(ctx, run.StackID)
		if s.failure(w, err) {
			return
		}
		if !s.authorize(actor, "view", stack) {
			apiError(w, http.StatusNotFound, "run not found")
			return
		}
		if len(path) == 2 && r.Method == http.MethodGet {
			author := run.ApprovalRequester()
			if author == "" {
				author = run.RequestedBy
			}
			writeJSON(w, http.StatusOK, struct {
				Run
				Capabilities RunCapabilities `json:"capabilities"`
			}{run, RunCapabilities{
				RequestReview: s.authorize(actor, "operate", stack),
				Approve:       s.canApprove(actor, run, stack),
				Deny:          s.authorize(actor, "approve", stack, author),
				SelfApprove:   s.selfApprovalAllowed(actor, stack),
			}})
			return
		}
		if len(path) == 3 && path[2] == "plan" && r.Method == http.MethodGet {
			s.planEvidence(w, r, run)
			return
		}
		if len(path) == 3 && path[2] == "logs" && r.Method == http.MethodGet {
			events, err := s.Store.Audit(ctx, stack.ID)
			if s.failure(w, err) {
				return
			}
			lines := []string{}
			for i := len(events) - 1; i >= 0; i-- {
				a := events[i]
				if a.RunID == run.ID {
					lines = append(lines, a.Time.Format(time.RFC3339)+" "+a.Action+" "+a.Detail)
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"lines": lines, "redaction": "structured execution events; raw provider output is restricted"})
			return
		}
		if len(path) == 3 && path[2] == "request-review" && r.Method == http.MethodPost {
			s.requestReview(w, r, actor, run, stack)
			return
		}
		if len(path) == 3 && (path[2] == "approve" || path[2] == "deny") && r.Method == http.MethodPost {
			requester := run.ApprovalRequester()
			selfApproval := s.selfApprovalAllowed(actor, stack)
			if path[2] == "approve" && requester == "" && !selfApproval {
				apiError(w, http.StatusConflict, "a verified operator must request review of this exact machine-generated plan first")
				return
			}
			author := requester
			if author == "" {
				author = run.RequestedBy
			}
			if !s.authorize(actor, "approve", stack, author) {
				apiError(w, http.StatusForbidden, "approver permission required")
				return
			}
			var request DecisionRequest
			if !decodeBody(w, r, &request) {
				return
			}
			request.Reason = strings.TrimSpace(request.Reason)
			if len(request.Reason) > 1024 || request.PlanDigest == "" {
				apiError(w, http.StatusBadRequest, "exact planDigest required; optional comment must not exceed 1024 bytes")
				return
			}
			fingerprint, err := s.Config.ContextDigest(stack)
			if s.failure(w, err) {
				return
			}
			if path[2] == "approve" {
				if actor.ExpiresAt.IsZero() || !actor.ExpiresAt.After(time.Now()) || strings.TrimSpace(s.authorityContext(actor, stack.Module)) == "" {
					apiError(w, http.StatusForbidden, "verified approver lifetime and authority context are required")
					return
				}
				raw, err := s.Store.Artifact(ctx, run.ID, "plan-json")
				if s.failure(w, err) {
					return
				}
				check, err := s.Policy(ctx, stack, raw)
				if err != nil || !check.Allowed || check.Digest != run.PolicyDigest {
					apiError(w, http.StatusConflict, "policy changed, denied or unavailable; request a fresh plan")
					return
				}
			}
			revision := int64(0)
			var modules []ModuleAdministration
			if actor.authority != nil {
				revision = actor.authority.Revision
				module, ok := actor.authority.moduleSettings[stack.Module]
				if !ok {
					apiError(w, http.StatusServiceUnavailable, "module settings unavailable")
					return
				}
				modules = append(modules, module)
			}
			out, err := s.Store.updateRunWithAuthority(ctx, run.ID, actor.Subject, "run."+path[2], revision, func(current *Run, currentStack *Stack) (map[string][]byte, error) {
				now := time.Now().UTC()
				if current.Status != "AwaitingApproval" || current.Generation != currentStack.Generation ||
					current.ContextDigest != fingerprint || current.PlanDigest != request.PlanDigest ||
					current.ApprovalExpires == nil || !current.ApprovalExpires.After(now) {
					return nil, fmtConflict("plan is stale, expired or no longer awaiting this decision")
				}
				requester := current.ApprovalRequester()
				if path[2] == "approve" && requester == "" && selfApproval {
					current.ReviewRequestedBy, current.ReviewRequestedAt = actor.Subject, &now
					requester = actor.Subject
				}
				if path[2] == "approve" && requester == "" {
					return nil, fmtConflict("machine-generated plan has no verified review requester")
				}
				if (current.RequestedBy == actor.Subject || requester == actor.Subject) && (path[2] == "approve" || s.Config.SeparateApprover) && !selfApproval {
					return nil, fmtConflict("separation of duties requires a different approver")
				}
				current.Status, current.Reason = "Denied", request.Reason
				if path[2] == "approve" {
					if !actor.ExpiresAt.After(now) || strings.TrimSpace(s.authorityContext(actor, stack.Module)) == "" {
						return nil, fmtConflict("approver identity or authority context expired during review")
					}
					expiry := *current.ApprovalExpires
					if actor.ExpiresAt.Before(expiry) {
						expiry = actor.ExpiresAt
					}
					grant := ApprovalGrant{Subject: actor.Subject, Groups: append([]string(nil), actor.Groups...),
						ExpiresAt: expiry, ContextDigest: s.authorityContext(actor, stack.Module), RunID: current.ID, PlanDigest: current.PlanDigest,
						RequestedBy: requester, SelfApproval: requester == actor.Subject || current.RequestedBy == actor.Subject}
					body, err := json.Marshal(grant)
					if err != nil {
						return nil, err
					}
					current.ApprovalExpires = &expiry
					current.Status, current.ApprovedBy = "Approved", actor.Subject
					current.ApprovalMode = "independent"
					if grant.SelfApproval {
						current.ApprovalMode = "policy"
						if s.authorize(actor, "admin", *currentStack) {
							current.ApprovalMode = "administrator"
						}
					}
					return map[string][]byte{"approval-grant": body}, nil
				}
				return nil, nil
			}, modules...)
			if !s.failure(w, err) {
				writeJSON(w, http.StatusOK, out)
			}
			return
		}
		if len(path) == 3 && path[2] == "recover" && r.Method == http.MethodPost {
			s.recovery(w, r, actor, run, stack)
			return
		}
	}
	if len(path) == 1 && path[0] == "audit" && r.Method == http.MethodGet {
		query, paged, err := parsePage(r.URL.Query(), "stack", "action", "actor", "search")
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		scopes := s.authorizedScopes(actor, "admin")
		if len(scopes) == 0 {
			apiError(w, http.StatusForbidden, "administrator permission required for audit evidence")
			return
		}
		if query.StackID != "" {
			stack, err := s.Store.Stack(ctx, query.StackID)
			if s.failure(w, err) {
				return
			}
			if !s.authorize(actor, "view", stack) {
				apiError(w, http.StatusNotFound, "stack not found")
				return
			}
			if !s.authorize(actor, "admin", stack) {
				apiError(w, http.StatusForbidden, "administrator permission required for this stack's audit evidence")
				return
			}
		}
		if !paged {
			query.Limit = 500
		}
		out, err := s.Store.AuditPage(ctx, query, scopes, actor.authority != nil && actor.authority.CanManage(actorPrincipal(actor)))
		if !s.failure(w, err) {
			if paged {
				writeJSON(w, http.StatusOK, out)
			} else {
				writeJSON(w, http.StatusOK, out.Items)
			}
		}
		return
	}
	apiError(w, http.StatusNotFound, "endpoint or method not found")
}

func (s *Server) requestReview(w http.ResponseWriter, r *http.Request, actor Actor, run Run, stack Stack) {
	if !s.authorize(actor, "operate", stack) || actor.ExpiresAt.IsZero() || !actor.ExpiresAt.After(time.Now()) {
		apiError(w, http.StatusForbidden, "verified operator permission required")
		return
	}
	var request DecisionRequest
	if !decodeBody(w, r, &request) {
		return
	}
	request.Reason = strings.TrimSpace(request.Reason)
	if len(request.Reason) > 1024 || request.PlanDigest == "" {
		apiError(w, http.StatusBadRequest, "exact planDigest required; optional comment must not exceed 1024 bytes")
		return
	}
	fingerprint, err := s.Config.ContextDigest(stack)
	if s.failure(w, err) {
		return
	}
	out, err := s.Store.UpdateRun(r.Context(), run.ID, actor.Subject, "run.request-review", func(current *Run, desired *Stack) error {
		now := time.Now().UTC()
		if current.RequestedBy != ManifestRequester || current.ReviewRequestedBy != "" ||
			current.Status != "AwaitingApproval" || current.Generation != desired.Generation ||
			current.ContextDigest != fingerprint || current.PlanDigest != request.PlanDigest ||
			current.ApprovalExpires == nil || !current.ApprovalExpires.After(now) || !actor.ExpiresAt.After(now) {
			return fmtConflict("plan is stale, expired, already requested or ineligible for a machine-plan review request")
		}
		current.ReviewRequestedBy, current.ReviewRequestedAt = actor.Subject, &now
		current.Reason = request.Reason
		return nil
	})
	if !s.failure(w, err) {
		writeJSON(w, http.StatusOK, out)
	}
}

func fmtConflict(message string) error {
	return errors.Join(ErrConflict, errors.New(message))
}

func (s *Server) failure(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, ErrNotFound):
		apiError(w, http.StatusNotFound, "not found")
	case errors.Is(err, ErrConflict):
		apiError(w, http.StatusConflict, err.Error())
	default:
		slog.Error("platform operation failed", "error", err)
		apiError(w, http.StatusServiceUnavailable, "operation could not be durably completed")
	}
	return true
}

func (s *Server) recovery(w http.ResponseWriter, r *http.Request, actor Actor, run Run, stack Stack) {
	if !s.authorize(actor, "admin", stack) {
		apiError(w, http.StatusForbidden, "administrator permission required for recovery")
		return
	}
	var request struct {
		OldWriterStopped       bool   `json:"oldWriterStopped"`
		CredentialsRevoked     bool   `json:"credentialsRevoked"`
		RemoteOperationChecked bool   `json:"remoteOperationChecked"`
		StateLockChecked       bool   `json:"stateLockChecked"`
		RemainingWork          bool   `json:"remainingWork"`
		Reason                 string `json:"reason"`
	}
	if !decodeBody(w, r, &request) {
		return
	}
	if !request.OldWriterStopped || !request.CredentialsRevoked || !request.RemoteOperationChecked || !request.StateLockChecked || len(request.Reason) < 10 {
		apiError(w, http.StatusBadRequest, "explicit writer termination, credential revocation, provider outcome and state-lock attestations with reason are required")
		return
	}
	if s.RecoverySafe == nil || s.RecoverySafe(r.Context(), run, stack) != nil {
		apiError(w, http.StatusConflict, "old worker termination is not confirmed")
		return
	}
	out, err := s.Store.UpdateRun(r.Context(), run.ID, actor.Subject, "run.recovery-attested", func(current *Run, _ *Stack) error {
		if current.Status != "Blocked" {
			return ErrConflict
		}
		current.Status, current.Reason = "Reconciling", request.Reason
		if request.RemainingWork {
			current.Status = "Failed"
			current.Reason += "; operator confirmed safe release for a fresh plan and approval"
		}
		current.WorkerClaim = ""
		return nil
	})
	if !s.failure(w, err) {
		writeJSON(w, http.StatusOK, out)
	}
}
