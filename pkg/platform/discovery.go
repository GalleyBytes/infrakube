package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Source locations are deliberately published by the administrator, never
// inferred from private execution directories or arbitrary requested paths.
type SourceLocation struct {
	Label       string `json:"label,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Location    string `json:"location"`
	Revision    string `json:"revision,omitempty"`
	URL         string `json:"url,omitempty"`
	Description string `json:"description,omitempty"`
}

type ClientCommand struct {
	Label       string `json:"label"`
	Command     string `json:"command"`
	Description string `json:"description,omitempty"`
}

type WorkflowStep struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

type WorkspaceInfo struct {
	Title           string           `json:"title"`
	Mode            string           `json:"mode"`
	Description     string           `json:"description"`
	Locations       []SourceLocation `json:"locations"`
	Workflow        []WorkflowStep   `json:"workflow"`
	Clients         WorkspaceClients `json:"clients"`
	Limitations     []string         `json:"limitations"`
	ArchitectureURL string           `json:"architectureURL"`
}

type WorkspaceClients struct {
	Binary   string          `json:"binary"`
	Commands []ClientCommand `json:"commands"`
}

type StackOrigin struct {
	Summary    string           `json:"summary"`
	Repository *SourceLocation  `json:"repository,omitempty"`
	Locations  []SourceLocation `json:"locations"`
	Actions    []ClientCommand  `json:"actions"`
}

type SourceManifest struct {
	Language string `json:"language"`
	Content  string `json:"content"`
}

type StackSource struct {
	StackOrigin
	Ownership string         `json:"ownership"`
	Manifest  SourceManifest `json:"manifest"`
	Module    struct {
		Name    string `json:"name"`
		Release string `json:"release"`
	} `json:"module"`
}

type ModuleSourceFile struct {
	Name     string `json:"name"`
	Language string `json:"language"`
	Content  string `json:"content"`
	Digest   string `json:"digest"`
}

type ModuleDetails struct {
	Module
	Files        []ModuleSourceFile `json:"files"`
	Capabilities ModuleCapabilities `json:"capabilities"`
}

func publicModuleFiles(module CatalogModule) ([]ModuleSourceFile, error) {
	out := []ModuleSourceFile{}
	if len(module.PublicSourceFiles) == 0 {
		return out, nil
	}
	if len(module.PublicSourceFiles) > 16 || len(module.Engines) == 0 {
		return nil, errors.New("publication requires an enabled engine and at most 16 source files")
	}
	files, err := moduleFiles(module.Directory, module.lockFile(module.Engines[0]))
	if err != nil {
		return nil, err
	}
	approved := make(map[string]string, len(files))
	for _, file := range files {
		approved[file.name] = file.path
	}
	total := 0
	for _, name := range module.PublicSourceFiles {
		if filepath.Base(name) != name || !strings.HasSuffix(name, ".tf") || approved[name] == "" {
			return nil, errors.New("only explicitly approved root .tf files may be published")
		}
		file, err := os.Open(approved[name])
		if err != nil {
			return nil, err
		}
		content, readErr := io.ReadAll(io.LimitReader(file, (128<<10)+1))
		closeErr := file.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		total += len(content)
		if len(content) > 128<<10 || total > 512<<10 {
			return nil, errors.New("published source exceeds its size limit")
		}
		out = append(out, ModuleSourceFile{Name: name, Language: "hcl", Content: string(content), Digest: digest(content)})
		delete(approved, name)
	}
	return out, nil
}

func validateSourceLocations(locations []SourceLocation) error {
	for _, source := range locations {
		if source.URL == "" {
			continue
		}
		u, err := url.Parse(source.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("published source URLs must use HTTPS without credentials, queries or fragments")
		}
	}
	return nil
}

func ValidateDiscovery(workspace WorkspaceInfo, sources map[string]StackOrigin) error {
	if err := validateSourceLocations(workspace.Locations); err != nil {
		return err
	}
	for id, source := range sources {
		if !safeName.MatchString(id) {
			return errors.New("published stack source requires a valid stack identifier")
		}
		if err := validateSourceLocations(source.Locations); err != nil {
			return err
		}
		if source.Repository != nil {
			if err := validateSourceLocations([]SourceLocation{*source.Repository}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) workspace() WorkspaceInfo {
	if s.Workspace.Title != "" {
		out := s.Workspace
		out.ArchitectureURL = "/diagram/index.html"
		return out
	}
	return WorkspaceInfo{
		Title: "Infrakube workspace", Mode: "configured",
		Description: "Review infrastructure by team and environment. Open a stack to inspect its current run, desired manifest, module and safe next actions.",
		Locations:   []SourceLocation{},
		Workflow: []WorkflowStep{
			{Title: "Choose a stack", Description: "Filter the fleet by team or environment, then open a dedicated stack page."},
			{Title: "Inspect the source", Description: "The Manifest tab identifies the declared owner, current desired configuration and any administrator-published source locations."},
			{Title: "Review an exact plan", Description: "A plan evaluates the approved module and policy. A machine-generated plan needs a human review requester and a different approver before application."},
			{Title: "Verify the result", Description: "Track the selected run and execution logs. Metrics require a configured monitoring source; optional AI remains advisory."},
		},
		ArchitectureURL: "/diagram/index.html",
	}
}

func (s *Server) moduleDetails(w http.ResponseWriter, name string, actor Actor) {
	module, ok := s.Config.Modules[name]
	if !ok {
		apiError(w, http.StatusNotFound, "module not found")
		return
	}
	files, err := publicModuleFiles(module)
	if s.failure(w, err) {
		return
	}
	out := ModuleDetails{Module: module.Module, Files: files}
	if actor.authority != nil {
		out.Capabilities = actor.authority.moduleCapabilities(actorPrincipal(actor), name)
	}
	out.Name = name
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) stackSource(ctx context.Context, stack Stack) (StackSource, error) {
	origin, published := s.Sources[stack.ID]
	if !published {
		origin = StackOrigin{Locations: []SourceLocation{}, Actions: []ClientCommand{}}
		if stack.Ownership == "git" {
			origin.Summary = "Kubernetes-manifest managed. The live desired spec below omits status and controller annotations. No repository or workstation source location has been published by the administrator; Kubernetes does not record where a YAML file was stored."
		} else {
			origin.Summary = "API-managed. The authoritative desired configuration is stored in platform metadata, not in an implied local file or Git repository."
		}
	}
	out := StackSource{StackOrigin: origin, Ownership: stack.Ownership}
	out.Module.Name, out.Module.Release = stack.Module, stack.Release
	if stack.Ownership == "git" {
		if s.Manifest == nil {
			return out, errors.New("live Kubernetes manifest access is not configured")
		}
		manifest, err := s.Manifest(ctx, stack)
		if err != nil {
			return out, fmt.Errorf("read current desired manifest: %w", err)
		}
		out.Manifest = manifest
	} else {
		body, err := json.MarshalIndent(stack, "", "  ")
		if err != nil {
			return out, err
		}
		out.Manifest = SourceManifest{Language: "json", Content: string(body)}
	}
	return out, nil
}

func (s *Server) authorizedScopes(actor Actor, action string) []Scope {
	out := []Scope{}
	modules := make([]string, 0, len(s.Config.Modules))
	if actor.authority != nil {
		for name := range s.Config.Modules {
			modules = append(modules, name)
		}
		sort.Strings(modules)
	}
	for namespace, team := range s.Config.Tenants {
		if actor.authority == nil {
			if s.authorize(actor, action, Stack{Namespace: namespace, Team: team}) {
				out = append(out, Scope{Namespace: namespace, Team: team})
			}
			continue
		}
		destination, ok := s.Config.Destinations[namespace]
		if !ok || destination.Environment == "" {
			continue
		}
		for _, module := range modules {
			stack := Stack{Namespace: namespace, Team: team, Environment: destination.Environment, Module: module}
			if s.authorize(actor, action, stack) {
				out = append(out, Scope{Namespace: namespace, Team: team, Environment: stack.Environment, Module: module})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Module < out[j].Module
	})
	return out
}

func (s *Server) fleetFacets(scopes []Scope, stacks []Stack) *FleetFacets {
	teams, environments := map[string]bool{}, map[string]bool{}
	for _, scope := range scopes {
		teams[scope.Team] = true
		value := scope.Environment
		if value == "" {
			value = s.Config.Destinations[scope.Namespace].Environment
		}
		if value != "" {
			environments[value] = true
		}
	}
	for _, stack := range stacks {
		environments[stack.Environment] = true
	}
	out := &FleetFacets{Teams: []string{}, Environments: []string{}}
	for value := range teams {
		out.Teams = append(out.Teams, value)
	}
	for value := range environments {
		out.Environments = append(out.Environments, value)
	}
	sort.Strings(out.Teams)
	sort.Strings(out.Environments)
	return out
}
