package platform

import (
	"testing"

	"github.com/galleybytes/infrakube/pkg/platform/policy"
)

func TestModuleSettingsRejectUnscopedDelegationAndPolicyOverrides(t *testing.T) {
	a := Administration{Config: ExecutionConfig{Modules: map[string]CatalogModule{
		"cache": {Module: Module{Engines: []string{"tofu"}}},
	}}}
	for _, test := range []struct {
		name   string
		module string
		change func(*ModuleSettings)
	}{
		{"wildcard owner", "cache", func(s *ModuleSettings) { s.OwnerGroups = []string{"*"} }},
		{"wildcard editor", "cache", func(s *ModuleSettings) { s.EditorGroups = []string{"*"} }},
		{"duplicate owner", "cache", func(s *ModuleSettings) { s.OwnerGroups = []string{"owners", "owners"} }},
		{"blank group", "cache", func(s *ModuleSettings) { s.OwnerGroups = []string{" "} }},
		{"control group", "cache", func(s *ModuleSettings) { s.OwnerGroups = []string{"owners\nadmin"} }},
		{"other module", "cache", func(s *ModuleSettings) { s.PlanPolicy.AllowedModules = []string{"queue"} }},
		{"unsupported engine", "cache", func(s *ModuleSettings) { s.PlanPolicy.AllowedEngines = []string{"terraform"} }},
		{"external policy", "cache", func(s *ModuleSettings) { s.PlanPolicy.OPA = &policy.OPAConfig{} }},
		{"unbounded changes", "cache", func(s *ModuleSettings) { s.PlanPolicy.MaxChanges = 100001 }},
		{"negative changes", "cache", func(s *ModuleSettings) { s.PlanPolicy.MaxChanges = -1 }},
		{"unknown module", "missing", func(*ModuleSettings) {}},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings := ModuleSettings{PlanPolicy: &policy.Config{
				AllowedEngines: []string{"tofu"}, AllowedModules: []string{"cache"}, MaxChanges: 10,
			}}
			test.change(&settings)
			if err := a.validateModule(test.module, settings); err == nil {
				t.Fatal("invalid module settings were accepted")
			}
		})
	}
}
