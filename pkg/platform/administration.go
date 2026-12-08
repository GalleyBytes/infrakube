package platform

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/galleybytes/infrakube/pkg/platform/access"
	"github.com/galleybytes/infrakube/pkg/platform/policy"
)

type ApprovalRule struct {
	Name         string   `json:"name"`
	Groups       []string `json:"groups"`
	Modules      []string `json:"modules"`
	Environments []string `json:"environments"`
	Teams        []string `json:"teams"`
	Namespaces   []string `json:"namespaces"`
}

type AdministrationSettings struct {
	Revision      int64            `json:"revision"`
	Bindings      []access.Binding `json:"bindings"`
	ApprovalRules []ApprovalRule   `json:"approvalRules"`
	PlanPolicy    policy.Config    `json:"planPolicy"`
}

type AdministrationSnapshot struct {
	AdministrationSettings
	UpdatedAt    time.Time `json:"updatedAt"`
	UpdatedBy    string    `json:"updatedBy"`
	Modules      []Module  `json:"modules"`
	Environments []string  `json:"environments"`
	Tenants      []struct {
		Team      string `json:"team"`
		Namespace string `json:"namespace"`
	} `json:"tenants"`
	BootstrapAdminGroups  []string `json:"bootstrapAdminGroups"`
	ExternalPolicyEnabled bool     `json:"externalPolicyEnabled"`
	contextDigest         string
	moduleSettings        map[string]ModuleAdministration
}

type Administration struct {
	Store      *Store
	Config     ExecutionConfig
	Bindings   []access.Binding
	PlanPolicy policy.Config
	Authority  string
}

func actorPrincipal(actor Actor) access.Principal {
	return access.Principal{Subject: actor.Subject, Groups: actor.Groups, ExpiresAt: actor.ExpiresAt}
}

func scopeMember(values []string, value string, wildcard bool) bool {
	for _, entry := range values {
		if entry == value || wildcard && entry == "*" {
			return true
		}
	}
	return false
}

func globalAdmin(binding access.Binding) bool {
	return binding.Role == access.Admin && scopeMember(binding.Teams, "*", false) &&
		scopeMember(binding.Namespaces, "*", false) &&
		(len(binding.Environments) == 0 || scopeMember(binding.Environments, "*", false)) &&
		(len(binding.Modules) == 0 || scopeMember(binding.Modules, "*", false))
}

func (d *AdministrationSnapshot) CanManage(p access.Principal) bool {
	return access.AuthorizeBindingsRequest(d.Bindings, p, access.Request{Action: access.Manage,
		Team: "*", Namespace: "*", Environment: "*", Module: "*"}) == nil
}

func (d *AdministrationSnapshot) selfApprovalRule(p access.Principal, stack Stack) bool {
	for _, rule := range d.ApprovalRules {
		group := false
		for _, name := range rule.Groups {
			group = group || scopeMember(p.Groups, name, false)
		}
		if group && scopeMember(rule.Modules, stack.Module, false) &&
			scopeMember(rule.Environments, stack.Environment, false) &&
			scopeMember(rule.Teams, stack.Team, true) && scopeMember(rule.Namespaces, stack.Namespace, true) {
			return true
		}
	}
	return false
}

func (d *AdministrationSnapshot) Authorize(p access.Principal, action string, stack Stack, requestedBy ...string) bool {
	actions := map[string]access.Action{"view": access.Read, "operate": access.Plan, "approve": access.Approve, "admin": access.Manage}
	permission, ok := actions[action]
	if !ok || len(requestedBy) > 1 {
		return false
	}
	request := access.Request{Action: permission, Team: stack.Team, Namespace: stack.Namespace,
		Environment: stack.Environment, Module: stack.Module, AllowSelfApproval: d.selfApprovalRule(p, stack)}
	if len(requestedBy) == 1 {
		request.RequestedBy = requestedBy[0]
	}
	return access.AuthorizeBindingsRequest(d.Bindings, p, request) == nil
}

func (d *AdministrationSnapshot) CanSelfApprove(p access.Principal, stack Stack) bool {
	return d.Authorize(p, "approve", stack, p.Subject)
}

func (s *Server) authorize(actor Actor, action string, stack Stack, requestedBy ...string) bool {
	if actor.authority != nil {
		return actor.authority.Authorize(actorPrincipal(actor), action, stack, requestedBy...)
	}
	return s.Authorize != nil && s.Authorize(actor, action, stack, requestedBy...)
}

func (s *Server) selfApprovalAllowed(actor Actor, stack Stack) bool {
	return actor.authority != nil && actor.authority.CanSelfApprove(actorPrincipal(actor), stack)
}

func (s *Server) canApprove(actor Actor, run Run, stack Stack) bool {
	if run.Status != "AwaitingApproval" || run.PlanDigest == "" {
		return false
	}
	requester := run.ApprovalRequester()
	if requester == "" {
		return s.selfApprovalAllowed(actor, stack)
	}
	return s.authorize(actor, "approve", stack, requester) &&
		((run.RequestedBy != actor.Subject && requester != actor.Subject) || s.selfApprovalAllowed(actor, stack))
}

func (s *Server) authorityContext(actor Actor, module string) string {
	if actor.authority != nil {
		return actor.authority.moduleContext(module)
	}
	return s.ApprovalContext
}

func (a *Administration) Initialize(ctx context.Context) error {
	settings := AdministrationSettings{Revision: 1, Bindings: a.Bindings, ApprovalRules: []ApprovalRule{}, PlanPolicy: a.PlanPolicy}
	settings.PlanPolicy.OPA = nil
	if err := a.validate(settings); err != nil {
		return err
	}
	document := AdministrationSnapshot{AdministrationSettings: settings, UpdatedAt: time.Now().UTC(), UpdatedBy: "bootstrap"}
	raw, err := json.Marshal(document)
	if err != nil {
		return err
	}
	tx, err := a.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO platform_administration(id,revision,document) VALUES(true,1,$1) ON CONFLICT(id) DO NOTHING`, raw); err != nil {
		return err
	}
	for name := range a.Config.Modules {
		module := ModuleAdministration{ModuleSettings: ModuleSettings{OwnerGroups: []string{}, EditorGroups: []string{}}, Module: name,
			UpdatedAt: time.Now().UTC(), UpdatedBy: "bootstrap"}
		body, err := json.Marshal(module)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO platform_module_administration(module,revision,document) VALUES($1,0,$2) ON CONFLICT(module) DO NOTHING`, name, body); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (a *Administration) Load(ctx context.Context) (*AdministrationSnapshot, error) {
	var raw []byte
	if err := a.Store.db.QueryRowContext(ctx, `SELECT document FROM platform_administration WHERE id=true`).Scan(&raw); err != nil {
		return nil, err
	}
	document, err := a.snapshot(raw)
	if err != nil {
		return nil, err
	}
	if err := a.loadModules(ctx, document); err != nil {
		return nil, err
	}
	return document, nil
}

func (a *Administration) snapshot(raw []byte) (*AdministrationSnapshot, error) {
	var document AdministrationSnapshot
	if err := json.Unmarshal(raw, &document); err != nil {
		return nil, err
	}
	if err := a.validate(document.AdministrationSettings); err != nil {
		return nil, fmt.Errorf("invalid persisted administration settings: %w", err)
	}
	authority, err := json.Marshal(struct {
		Authority string
		Settings  AdministrationSettings
	}{a.Authority, document.AdministrationSettings})
	if err != nil {
		return nil, err
	}
	document.contextDigest = digest(authority)
	document.Modules = a.Config.Catalog()
	document.Environments = a.environments()
	document.Tenants = nil
	for namespace, team := range a.Config.Tenants {
		document.Tenants = append(document.Tenants, struct {
			Team      string `json:"team"`
			Namespace string `json:"namespace"`
		}{team, namespace})
	}
	sort.Slice(document.Tenants, func(i, j int) bool { return document.Tenants[i].Namespace < document.Tenants[j].Namespace })
	document.BootstrapAdminGroups = []string{}
	for _, binding := range a.Bindings {
		if globalAdmin(binding) {
			document.BootstrapAdminGroups = append(document.BootstrapAdminGroups, binding.Group)
		}
	}
	sort.Strings(document.BootstrapAdminGroups)
	document.ExternalPolicyEnabled = a.PlanPolicy.OPA != nil
	return &document, nil
}

func (a *Administration) environments() []string {
	out := []string{}
	for _, destination := range a.Config.Destinations {
		if destination.Environment != "" && !scopeMember(out, destination.Environment, false) {
			out = append(out, destination.Environment)
		}
	}
	sort.Strings(out)
	return out
}

func (a *Administration) validate(settings AdministrationSettings) error {
	if strings.TrimSpace(a.Authority) == "" {
		return errors.New("deployment approval authority is required")
	}
	if settings.Revision < 1 || len(settings.Bindings) > 200 || len(settings.ApprovalRules) > 200 {
		return errors.New("positive revision and at most 200 bindings and approval rules are required")
	}
	if err := access.ValidateBindings(settings.Bindings); err != nil {
		return err
	}
	for _, bootstrap := range a.Bindings {
		if !globalAdmin(bootstrap) {
			continue
		}
		found := false
		for _, binding := range settings.Bindings {
			found = found || binding.Group == bootstrap.Group && globalAdmin(binding)
		}
		if !found {
			return errors.New("bootstrap platform-administrator groups must retain unrestricted administrator access")
		}
	}
	environments := a.environments()
	validList := func(values []string, wildcard bool, known func(string) bool) bool {
		if len(values) == 0 || len(values) > 100 {
			return false
		}
		for _, value := range values {
			if value == "" || value != strings.TrimSpace(value) || len(value) > 200 || strings.ContainsAny(value, "\x00\r\n") ||
				value == "*" && !wildcard || value != "*" && known != nil && !known(value) {
				return false
			}
		}
		return true
	}
	moduleKnown := func(value string) bool { _, ok := a.Config.Modules[value]; return ok }
	environmentKnown := func(value string) bool { return scopeMember(environments, value, false) }
	teamKnown := func(value string) bool {
		for _, team := range a.Config.Tenants {
			if value == team {
				return true
			}
		}
		return false
	}
	namespaceKnown := func(value string) bool { _, ok := a.Config.Tenants[value]; return ok }
	for _, binding := range settings.Bindings {
		for _, scope := range []struct {
			values []string
			known  func(string) bool
		}{{binding.Teams, teamKnown}, {binding.Namespaces, namespaceKnown}, {binding.Environments, environmentKnown}, {binding.Modules, moduleKnown}} {
			if len(scope.values) != 0 && !validList(scope.values, true, scope.known) {
				return errors.New("access bindings must use configured teams, namespaces, environments and modules, or explicit *")
			}
		}
	}
	names := map[string]bool{}
	for _, rule := range settings.ApprovalRules {
		if !safeName.MatchString(rule.Name) || names[rule.Name] ||
			!validList(rule.Groups, false, nil) || !validList(rule.Modules, false, moduleKnown) ||
			!validList(rule.Environments, false, environmentKnown) || !validList(rule.Teams, true, teamKnown) ||
			!validList(rule.Namespaces, true, namespaceKnown) {
			return errors.New("approval rules require unique names and explicit groups, registered modules, environments and tenant scopes")
		}
		names[rule.Name] = true
	}
	if settings.PlanPolicy.OPA != nil {
		return errors.New("external policy endpoints are deployment-managed and cannot be changed here")
	}
	if settings.PlanPolicy.MaxChanges > 100000 || !validList(settings.PlanPolicy.AllowedModules, false, moduleKnown) ||
		!validList(settings.PlanPolicy.AllowedEngines, false, func(value string) bool { return value == "terraform" || value == "tofu" }) {
		return errors.New("plan safeguards require registered modules, supported engines and a change limit of 0..100000")
	}
	_, err := policy.New(settings.PlanPolicy)
	return err
}

func (a *Administration) Update(ctx context.Context, p access.Principal, settings AdministrationSettings) (*AdministrationSnapshot, error) {
	if err := a.validate(settings); err != nil {
		return nil, err
	}
	tx, err := a.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT document FROM platform_administration WHERE id=true FOR UPDATE`).Scan(&raw); err != nil {
		return nil, err
	}
	current, err := a.snapshot(raw)
	if err != nil {
		return nil, err
	}
	if !current.CanManage(p) {
		return nil, access.ErrForbidden
	}
	if current.Revision != settings.Revision {
		return nil, fmtConflict("administration settings changed; reload before saving")
	}
	settings.Revision++
	document := AdministrationSnapshot{AdministrationSettings: settings, UpdatedAt: time.Now().UTC(), UpdatedBy: p.Subject}
	raw, err = json.Marshal(document)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE platform_administration SET revision=$1,document=$2 WHERE id=true`, settings.Revision, raw); err != nil {
		return nil, err
	}
	updated, err := a.snapshot(raw)
	if err != nil {
		return nil, err
	}
	detail, err := json.Marshal(map[string]any{"revision": updated.Revision, "previousRevision": current.Revision,
		"previousDigest": current.contextDigest, "digest": updated.contextDigest,
		"bindings": settings.Bindings, "approvalRules": settings.ApprovalRules, "planPolicy": settings.PlanPolicy})
	if err != nil {
		return nil, err
	}
	if err := appendAudit(ctx, tx, Audit{Actor: p.Subject, Action: "administration.configure", Digest: updated.contextDigest, Detail: string(detail)}); err != nil {
		return nil, err
	}
	return updated, tx.Commit()
}

func (a *Administration) Evaluator(document *AdministrationSnapshot) (*policy.Evaluator, error) {
	config := document.PlanPolicy
	config.OPA = a.PlanPolicy.OPA
	return policy.New(config)
}

func (a *Administration) Check(ctx context.Context, stack Stack, raw json.RawMessage) (PolicyResult, error) {
	document, err := a.Load(ctx)
	if err != nil {
		return PolicyResult{}, err
	}
	evaluator, err := a.Evaluator(document)
	if err != nil {
		return PolicyResult{}, err
	}
	result, err := evaluator.Evaluate(ctx, policy.Input{Plan: raw, Engine: stack.Engine, Module: stack.Module,
		Team: stack.Team, Namespace: stack.Namespace, Subject: "infrakube-worker"})
	if err != nil {
		return PolicyResult{}, err
	}
	digest, err := a.PolicyDigest(document, stack.Module)
	if err != nil {
		return PolicyResult{}, err
	}
	if settings := document.moduleSettings[stack.Module]; settings.PlanPolicy != nil {
		local, err := policy.New(*settings.PlanPolicy)
		if err != nil {
			return PolicyResult{}, err
		}
		check, err := local.Evaluate(ctx, policy.Input{Plan: raw, Engine: stack.Engine, Module: stack.Module,
			Team: stack.Team, Namespace: stack.Namespace, Subject: "infrakube-worker"})
		if err != nil {
			return PolicyResult{}, err
		}
		result.Allowed = result.Allowed && check.Allowed
		for _, reason := range check.Reasons {
			result.Reasons = append(result.Reasons, "Module policy: "+reason)
		}
	}
	return PolicyResult{Allowed: result.Allowed, Digest: digest, Findings: result.Reasons}, nil
}

func (a *Administration) AuthorizeApproval(ctx context.Context, grant ApprovalGrant, run Run, stack Stack) error {
	document, err := a.Load(ctx)
	if err != nil {
		return err
	}
	if grant.ContextDigest != document.moduleContext(stack.Module) {
		return errors.New("approval authority changed; request a fresh approval")
	}
	p := access.Principal{Subject: grant.Subject, Groups: grant.Groups, ExpiresAt: grant.ExpiresAt}
	if !document.Authorize(p, "approve", stack, run.ApprovalRequester()) ||
		grant.SelfApproval && !document.CanSelfApprove(p, stack) {
		return access.ErrForbidden
	}
	return nil
}

func (s *Server) administration(w http.ResponseWriter, r *http.Request, actor Actor) {
	if actor.authority == nil || !actor.authority.CanManage(actorPrincipal(actor)) {
		apiError(w, http.StatusForbidden, "platform-administrator permission required")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, actor.authority)
	case http.MethodPut:
		var settings AdministrationSettings
		if !decodeBody(w, r, &settings) {
			return
		}
		if err := s.Administration.validate(settings); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		out, err := s.Administration.Update(r.Context(), actorPrincipal(actor), settings)
		if errors.Is(err, access.ErrForbidden) {
			apiError(w, http.StatusForbidden, "platform-administrator permission required")
		} else if !s.failure(w, err) {
			writeJSON(w, http.StatusOK, out)
		}
	default:
		w.Header().Set("Allow", "GET, PUT")
		apiError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func checkAdministrationRevision(ctx context.Context, tx *sql.Tx, revision int64) error {
	if revision == 0 {
		return nil
	}
	var current int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM platform_administration WHERE id=true FOR SHARE`).Scan(&current); err != nil {
		return err
	}
	if current != revision {
		return fmtConflict("authorization settings changed; reload before deciding")
	}
	return nil
}
