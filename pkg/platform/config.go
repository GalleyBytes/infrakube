package platform

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var safeName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

type CatalogModule struct {
	Module            `json:",inline" yaml:",inline"`
	Directory         string            `json:"directory" yaml:"directory"`
	PublicAttributes  []string          `json:"publicAttributes" yaml:"publicAttributes"`
	SecretVariables   []string          `json:"secretVariables" yaml:"secretVariables"`
	LockFiles         map[string]string `json:"lockFiles,omitempty" yaml:"lockFiles,omitempty"`
	PublicSourceFiles []string          `json:"publicSourceFiles,omitempty" yaml:"publicSourceFiles,omitempty"`
}

func (m CatalogModule) lockFile(engine string) string {
	if name := m.LockFiles[engine]; name != "" {
		return name
	}
	return ".terraform.lock.hcl"
}

type ExecutionConfig struct {
	Namespace           string                   `json:"namespace"`
	Image               string                   `json:"image"`
	ServiceAccount      string                   `json:"serviceAccount"`
	VolumeClaim         string                   `json:"volumeClaim"`
	ConfigMap           string                   `json:"configMap"`
	Secret              string                   `json:"secret"`
	DataDirectory       string                   `json:"dataDirectory"`
	Modules             map[string]CatalogModule `json:"modules"`
	EnginePaths         map[string]string        `json:"enginePaths"`
	EngineVersions      map[string]string        `json:"engineVersions"`
	TimeoutSeconds      int                      `json:"timeoutSeconds"`
	ApprovalTTLMinutes  int                      `json:"approvalTTLMinutes"`
	SeparateApprover    bool                     `json:"separateApprover"`
	Tenants             map[string]string        `json:"tenants"`
	MaxConcurrentRuns   int                      `json:"maxConcurrentRuns"`
	AllowedSecrets      map[string][]string      `json:"allowedSecrets"`
	Destinations        map[string]Destination   `json:"destinations"`
	NodeSelector        map[string]string        `json:"nodeSelector,omitempty"`
	WorkerDatabaseRoles map[string]string        `json:"workerDatabaseRoles,omitempty"`
}

type Destination struct {
	Environment string `json:"environment"`
	Account     string `json:"account"`
	Region      string `json:"region"`
}

func (c ExecutionConfig) Validate() error {
	if !filepath.IsAbs(c.DataDirectory) || c.TimeoutSeconds < 30 || c.TimeoutSeconds > 7200 {
		return errors.New("absolute dataDirectory and bounded timeoutSeconds (30..7200) required")
	}
	if c.ApprovalTTLMinutes < 1 || c.ApprovalTTLMinutes > 1440 {
		return errors.New("approvalTTLMinutes must be between 1 and 1440")
	}
	if c.MaxConcurrentRuns < 1 || c.MaxConcurrentRuns > 32 {
		return errors.New("maxConcurrentRuns must be between 1 and 32")
	}
	for name, m := range c.Modules {
		if !safeName.MatchString(name) || !filepath.IsAbs(m.Directory) || m.Release == "" {
			return fmt.Errorf("invalid catalog module %q", name)
		}
		if m.Source != nil {
			if err := validateSourceLocations([]SourceLocation{*m.Source}); err != nil {
				return fmt.Errorf("module %s: %w", name, err)
			}
		}
		for _, engine := range m.Engines {
			lockFile := m.lockFile(engine)
			if filepath.Base(lockFile) != lockFile || !strings.HasSuffix(lockFile, ".lock.hcl") {
				return fmt.Errorf("module %s requires a root-level provider lockfile", name)
			}
			if _, err := moduleDigest(m.Directory, lockFile); err != nil {
				return fmt.Errorf("module %s: %w", name, err)
			}
		}
		for _, variable := range m.SecretVariables {
			if m.Inputs[variable] != "" {
				return fmt.Errorf("module %s contains an inline secret default", name)
			}
			if _, err := publicModuleFiles(m); err != nil {
				return fmt.Errorf("module %s source publication: %w", name, err)
			}
		}
	}
	for _, name := range []string{"terraform", "tofu"} {
		if p := c.EnginePaths[name]; p != "" && (!filepath.IsAbs(p) || c.EngineVersions[name] == "") {
			return fmt.Errorf("engine %s requires an absolute path and pinned version", name)
		}
	}
	return nil
}

func (c ExecutionConfig) ValidateStack(s Stack) error {
	if !safeName.MatchString(s.ID) || !safeName.MatchString(s.Name) || !safeName.MatchString(s.Namespace) || !safeName.MatchString(s.Team) {
		return errors.New("stack id, name, namespace and team must be lowercase DNS labels")
	}
	m, ok := c.Modules[s.Module]
	if !ok || s.Release != m.Release {
		return errors.New("module release is not in the administrator-approved catalog")
	}
	if s.Engine != "terraform" && s.Engine != "tofu" {
		return errors.New("engine must be terraform or tofu")
	}
	allowed := false
	for _, engine := range m.Engines {
		allowed = allowed || engine == s.Engine
	}
	if !allowed || c.EnginePaths[s.Engine] == "" {
		return errors.New("engine is not enabled for this module")
	}
	if s.Ownership != "git" && s.Ownership != "api" {
		return errors.New("ownership must be git or api")
	}
	for key, value := range s.Inputs {
		for _, secret := range m.SecretVariables {
			if key == secret {
				return fmt.Errorf("secret input %q must use a namespace-local Secret reference", key)
			}
		}
		if key == "stack_name" || key == "namespace" || key == "team" || key == "environment" || key == "account" || key == "region" {
			return fmt.Errorf("input %q is assigned by the platform", key)
		}
		if _, ok := m.Inputs[key]; !ok || len(value) > 4096 {
			return fmt.Errorf("input %q is not approved or exceeds size limit", key)
		}
	}
	for variable, reference := range s.SecretInputs {
		approvedVariable, approvedSecret := false, false
		for _, name := range m.SecretVariables {
			approvedVariable = approvedVariable || variable == name
		}
		for _, name := range c.AllowedSecrets[s.Namespace] {
			approvedSecret = approvedSecret || reference.Name == name
		}
		if !approvedVariable || !approvedSecret || reference.Key == "" || len(reference.Key) > 253 {
			return fmt.Errorf("secret input %q is not approved for this module and namespace", variable)
		}
	}
	if s.Environment == "" || s.Account == "" || s.Region == "" {
		return errors.New("environment, account and region are required")
	}
	if c.Tenants[s.Namespace] != s.Team {
		return errors.New("namespace is not assigned to this team by the administrator")
	}
	if destination, ok := c.Destinations[s.Namespace]; ok &&
		(destination.Environment != s.Environment || destination.Account != s.Account || destination.Region != s.Region) {
		return errors.New("environment, account and region do not match the administrator-owned destination")
	}
	return nil
}

type moduleFile struct {
	name, path string
}

func moduleFiles(directory, lockFile string) ([]moduleFile, error) {
	root, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	files := []moduleFile{}
	foundLock := false
	for _, entry := range entries {
		if entry.IsDir() {
			if entry.Name() == ".terraform" || entry.Name() == ".git" || strings.HasPrefix(entry.Name(), "..") {
				continue
			}
			return nil, errors.New("catalog modules must be self-contained root modules")
		}
		if !strings.HasSuffix(entry.Name(), ".tf") && entry.Name() != lockFile {
			continue
		}
		path, err := filepath.EvalSymlinks(filepath.Join(root, entry.Name()))
		if err != nil {
			return nil, err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil || filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return nil, errors.New("module catalog link escapes its approved directory")
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("module catalog requires regular source files")
		}
		// Projected ConfigMaps use in-directory atomic symlinks.
		name := entry.Name()
		if name == lockFile {
			name, foundLock = ".terraform.lock.hcl", true
		}
		files = append(files, moduleFile{name: name, path: path})
	}
	if !foundLock {
		return nil, errors.New("approved module is missing its engine-specific provider lockfile")
	}
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })
	return files, nil
}

func moduleDigest(directory, lockFile string) (string, error) {
	files, err := moduleFiles(directory, lockFile)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, file := range files {
		content, err := os.ReadFile(file.path)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%d:%s:%d:", len(file.name), file.name, len(content))
		h.Write(content)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (c ExecutionConfig) ContextDigest(s Stack) (string, error) {
	module, ok := c.Modules[s.Module]
	if !ok {
		return "", errors.New("module removed from catalog")
	}
	source, err := moduleDigest(module.Directory, module.lockFile(s.Engine))
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(struct {
		Stack            Stack
		Source, Engine   string
		Defaults         map[string]string
		SecretVariables  []string
		PublicAttributes []string
	}{Stack: Stack{ID: s.ID, Namespace: s.Namespace, Team: s.Team, Environment: s.Environment,
		Account: s.Account, Region: s.Region, Engine: s.Engine, Module: s.Module, Release: s.Release,
		Inputs: s.Inputs, SecretInputs: s.SecretInputs, Generation: s.Generation, Ownership: s.Ownership},
		Source: source, Engine: c.EngineVersions[s.Engine], Defaults: module.Inputs,
		SecretVariables: module.SecretVariables, PublicAttributes: module.PublicAttributes})
	return digest(body), err
}

func (c ExecutionConfig) Catalog() []Module {
	names := make([]string, 0, len(c.Modules))
	for name := range c.Modules {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Module, 0, len(names))
	for _, name := range names {
		m := c.Modules[name].Module
		m.Name = name
		out = append(out, m)
	}
	return out
}

func (c ExecutionConfig) Timeout() time.Duration {
	return time.Duration(c.TimeoutSeconds) * time.Second
}
