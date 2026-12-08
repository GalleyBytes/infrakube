package platform

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/galleybytes/infrakube/pkg/platform/access"
	"github.com/galleybytes/infrakube/pkg/platform/policy"
)

type ModuleSettings struct {
	Revision     int64          `json:"revision"`
	OwnerGroups  []string       `json:"ownerGroups"`
	EditorGroups []string       `json:"editorGroups"`
	PlanPolicy   *policy.Config `json:"planPolicy"`
}

type ModuleAdministration struct {
	ModuleSettings
	Module    string    `json:"module"`
	UpdatedAt time.Time `json:"updatedAt"`
	UpdatedBy string    `json:"updatedBy"`
}

type ModuleCapabilities struct {
	ConfigurePolicy   bool `json:"configurePolicy"`
	ManagePermissions bool `json:"managePermissions"`
}

type ModuleAdministrationView struct {
	ModuleAdministration
	GlobalRevision        int64              `json:"globalRevision"`
	GlobalPolicy          policy.Config      `json:"globalPolicy"`
	Capabilities          ModuleCapabilities `json:"capabilities"`
	Engines               []string           `json:"engines"`
	ExternalPolicyEnabled bool               `json:"externalPolicyEnabled"`
}

func (d *AdministrationSnapshot) moduleCapabilities(p access.Principal, name string) ModuleCapabilities {
	if p.Subject == "" || p.ExpiresAt.IsZero() || !p.ExpiresAt.After(time.Now()) {
		return ModuleCapabilities{}
	}
	settings, ok := d.moduleSettings[name]
	if !ok {
		return ModuleCapabilities{}
	}
	owner := d.CanManage(p)
	editor := false
	for _, group := range p.Groups {
		owner = owner || scopeMember(settings.OwnerGroups, group, false)
		editor = editor || scopeMember(settings.EditorGroups, group, false)
	}
	return ModuleCapabilities{ConfigurePolicy: owner || editor, ManagePermissions: owner}
}

func (d *AdministrationSnapshot) moduleContext(name string) string {
	settings, ok := d.moduleSettings[name]
	if !ok {
		return ""
	}
	if settings.Revision == 0 {
		return d.contextDigest
	}
	raw, _ := json.Marshal(struct {
		Global   string
		Module   string
		Revision int64
	}{d.contextDigest, name, settings.Revision})
	return digest(raw)
}

func (a *Administration) validateModule(name string, settings ModuleSettings) error {
	module, ok := a.Config.Modules[name]
	if !ok {
		return ErrNotFound
	}
	if settings.Revision < 0 {
		return errors.New("module revision must be nonnegative")
	}
	for _, groups := range [][]string{settings.OwnerGroups, settings.EditorGroups} {
		if len(groups) > 100 {
			return errors.New("at most 100 exact owner and editor groups are permitted")
		}
		seen := map[string]bool{}
		for _, group := range groups {
			if group == "" || group == "*" || strings.TrimSpace(group) != group || len(group) > 200 ||
				strings.ContainsAny(group, "\x00\r\n") || seen[group] {
				return errors.New("owner and editor groups must be unique, exact group names, not wildcards")
			}
			seen[group] = true
		}
	}
	if settings.PlanPolicy == nil {
		return nil
	}
	cfg := *settings.PlanPolicy
	if cfg.OPA != nil || len(cfg.AllowedModules) != 1 || cfg.AllowedModules[0] != name || cfg.MaxChanges > 100000 {
		return errors.New("module safeguards must target only this module; external policy is deployment-managed")
	}
	for _, engine := range cfg.AllowedEngines {
		if !scopeMember(module.Engines, engine, false) {
			return errors.New("module safeguards must use engines supported by this module")
		}
	}
	_, err := policy.New(cfg)
	return err
}

func (a *Administration) loadModules(ctx context.Context, document *AdministrationSnapshot) error {
	rows, err := a.Store.db.QueryContext(ctx, `SELECT module,revision,document FROM platform_module_administration`)
	if err != nil {
		return err
	}
	defer rows.Close()
	document.moduleSettings = map[string]ModuleAdministration{}
	for rows.Next() {
		var name string
		var revision int64
		var raw []byte
		if err := rows.Scan(&name, &revision, &raw); err != nil {
			return err
		}
		if _, ok := a.Config.Modules[name]; !ok {
			continue
		}
		var settings ModuleAdministration
		if err := json.Unmarshal(raw, &settings); err != nil {
			return err
		}
		if settings.Module != name || settings.Revision != revision {
			return errors.New("persisted module policy identity or revision does not match")
		}
		if err := a.validateModule(name, settings.ModuleSettings); err != nil {
			return err
		}
		document.moduleSettings[name] = settings
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(document.moduleSettings) != len(a.Config.Modules) {
		return errors.New("module administration is not initialized; run migrations")
	}
	return nil
}

func (a *Administration) moduleView(document *AdministrationSnapshot, p access.Principal, name string) ModuleAdministrationView {
	return ModuleAdministrationView{ModuleAdministration: document.moduleSettings[name],
		GlobalRevision: document.Revision, GlobalPolicy: document.PlanPolicy,
		Capabilities: document.moduleCapabilities(p, name), Engines: a.Config.Modules[name].Engines,
		ExternalPolicyEnabled: document.ExternalPolicyEnabled}
}

func (a *Administration) UpdateModule(ctx context.Context, p access.Principal, name string, globalRevision int64, settings ModuleSettings) (*ModuleAdministrationView, error) {
	if err := a.validateModule(name, settings); err != nil {
		return nil, err
	}
	tx, err := a.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT document FROM platform_administration WHERE id=true FOR SHARE`).Scan(&raw); err != nil {
		return nil, err
	}
	document, err := a.snapshot(raw)
	if err != nil {
		return nil, err
	}
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision,document FROM platform_module_administration WHERE module=$1 FOR UPDATE`, name).Scan(&revision, &raw); err != nil {
		return nil, err
	}
	var current ModuleAdministration
	if err := json.Unmarshal(raw, &current); err != nil {
		return nil, err
	}
	if current.Module != name || current.Revision != revision {
		return nil, errors.New("persisted module policy identity or revision does not match")
	}
	if err := a.validateModule(name, current.ModuleSettings); err != nil {
		return nil, err
	}
	document.moduleSettings = map[string]ModuleAdministration{name: current}
	permissions := document.moduleCapabilities(p, name)
	if !permissions.ConfigurePolicy {
		return nil, access.ErrForbidden
	}
	if document.Revision != globalRevision || current.Revision != settings.Revision {
		return nil, fmtConflict("module or global settings changed; reload before saving")
	}
	sort.Strings(settings.OwnerGroups)
	sort.Strings(settings.EditorGroups)
	oldOwners, oldEditors := append([]string{}, current.OwnerGroups...), append([]string{}, current.EditorGroups...)
	sort.Strings(oldOwners)
	sort.Strings(oldEditors)
	if !permissions.ManagePermissions && (!reflect.DeepEqual(oldOwners, append([]string{}, settings.OwnerGroups...)) ||
		!reflect.DeepEqual(oldEditors, append([]string{}, settings.EditorGroups...))) {
		return nil, access.ErrForbidden
	}
	settings.Revision++
	updated := ModuleAdministration{ModuleSettings: settings, Module: name, UpdatedAt: time.Now().UTC(), UpdatedBy: p.Subject}
	raw, err = json.Marshal(updated)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE platform_module_administration SET revision=$1,document=$2 WHERE module=$3`, settings.Revision, raw, name); err != nil {
		return nil, err
	}
	detail, err := json.Marshal(map[string]any{"module": name, "previousRevision": current.Revision, "settings": updated})
	if err != nil {
		return nil, err
	}
	document.moduleSettings[name] = updated
	if err := appendAudit(ctx, tx, Audit{Actor: p.Subject, Action: "module.configure",
		Digest: document.moduleContext(name), Detail: string(detail)}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	out := a.moduleView(document, p, name)
	return &out, nil
}

func (s *Server) moduleAdministration(w http.ResponseWriter, r *http.Request, actor Actor, name string) {
	if _, ok := s.Config.Modules[name]; !ok {
		apiError(w, http.StatusNotFound, "module not found")
		return
	}
	if actor.authority == nil || !actor.authority.moduleCapabilities(actorPrincipal(actor), name).ConfigurePolicy {
		apiError(w, http.StatusForbidden, "module policy editor permission required")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.Administration.moduleView(actor.authority, actorPrincipal(actor), name))
	case http.MethodPut:
		var request struct {
			ModuleSettings
			GlobalRevision int64 `json:"globalRevision"`
		}
		if !decodeBody(w, r, &request) {
			return
		}
		if err := s.Administration.validateModule(name, request.ModuleSettings); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		out, err := s.Administration.UpdateModule(r.Context(), actorPrincipal(actor), name, request.GlobalRevision, request.ModuleSettings)
		if errors.Is(err, access.ErrForbidden) {
			apiError(w, http.StatusForbidden, "current module editor permission is required; changing access requires an owner")
		} else if !s.failure(w, err) {
			writeJSON(w, http.StatusOK, out)
		}
	default:
		w.Header().Set("Allow", "GET, PUT")
		apiError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func checkModuleRevision(ctx context.Context, tx *sql.Tx, expected ModuleAdministration) error {
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM platform_module_administration WHERE module=$1 FOR SHARE`, expected.Module).Scan(&revision); err != nil {
		return err
	}
	if revision != expected.Revision {
		return fmtConflict("module policy or permissions changed; reload before deciding")
	}
	return nil
}

func (a *Administration) PolicyDigest(document *AdministrationSnapshot, module string) (string, error) {
	global, err := a.Evaluator(document)
	if err != nil {
		return "", err
	}
	settings, ok := document.moduleSettings[module]
	if !ok {
		return "", errors.New("module policy settings unavailable")
	}
	if settings.PlanPolicy == nil {
		return global.Digest(), nil
	}
	local, err := policy.New(*settings.PlanPolicy)
	if err != nil {
		return "", err
	}
	return digest([]byte(global.Digest() + ":" + local.Digest())), nil
}
