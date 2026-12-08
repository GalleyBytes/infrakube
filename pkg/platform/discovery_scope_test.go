package platform

import (
	"reflect"
	"testing"
	"time"

	"github.com/galleybytes/infrakube/pkg/platform/access"
)

func TestAuthorizedScopesEnumeratesConcreteAdministrationScopes(t *testing.T) {
	server := &Server{
		Config: ExecutionConfig{
			Tenants: map[string]string{
				"ns-prod": "team-a", "ns-stage": "team-a", "ns-other": "team-b", "ns-no-destination": "team-a",
			},
			Destinations: map[string]Destination{
				"ns-prod": {Environment: "production"}, "ns-stage": {Environment: "staging"},
				"ns-other": {Environment: "production"},
			},
			Modules: map[string]CatalogModule{"redis": {}, "postgres": {}},
		},
		Authorize: func(Actor, string, Stack, ...string) bool {
			t.Fatal("administration scopes fell back to legacy callback")
			return true
		},
	}
	binding := access.Binding{
		Group: "active", Role: access.Admin, Teams: []string{"team-a"}, Namespaces: []string{"*"},
		Environments: []string{"production"}, Modules: []string{"redis"},
	}
	actor := Actor{
		Subject: "alice", Groups: []string{"active"}, ExpiresAt: time.Now().Add(time.Hour),
		authority: &AdministrationSnapshot{AdministrationSettings: AdministrationSettings{Bindings: []access.Binding{binding}}},
	}
	want := []Scope{{Namespace: "ns-prod", Team: "team-a", Environment: "production", Module: "redis"}}
	if got := server.authorizedScopes(actor, "admin"); !reflect.DeepEqual(got, want) {
		t.Fatalf("concrete scopes=%+v, want %+v", got, want)
	}
	binding.Environments, binding.Modules = nil, nil
	actor.authority.Bindings = []access.Binding{binding}
	want = []Scope{
		{Namespace: "ns-prod", Team: "team-a", Environment: "production", Module: "postgres"},
		{Namespace: "ns-prod", Team: "team-a", Environment: "production", Module: "redis"},
		{Namespace: "ns-stage", Team: "team-a", Environment: "staging", Module: "postgres"},
		{Namespace: "ns-stage", Team: "team-a", Environment: "staging", Module: "redis"},
	}
	if got := server.authorizedScopes(actor, "admin"); !reflect.DeepEqual(got, want) {
		t.Fatalf("unrestricted scopes=%+v, want bounded catalog %+v", got, want)
	}
	actor.ExpiresAt = time.Now().Add(-time.Second)
	if got := server.authorizedScopes(actor, "admin"); len(got) != 0 {
		t.Fatalf("expired administration identity received scopes: %+v", got)
	}
}

func TestAuthorizedScopesPreservesLegacyTenantCallbacks(t *testing.T) {
	server := &Server{
		Config: ExecutionConfig{
			Tenants: map[string]string{"ns-b": "team-b", "ns-a": "team-a", "ns-hidden": "hidden"},
			Destinations: map[string]Destination{
				"ns-a": {Environment: "production"}, "ns-b": {Environment: "staging"},
			},
		},
		Authorize: func(_ Actor, action string, stack Stack, _ ...string) bool {
			if action != "view" || stack.Environment != "" || stack.Module != "" {
				t.Fatalf("legacy callback received new scope dimensions: %s %+v", action, stack)
			}
			return stack.Team != "hidden"
		},
	}
	want := []Scope{{Namespace: "ns-a", Team: "team-a"}, {Namespace: "ns-b", Team: "team-b"}}
	if got := server.authorizedScopes(Actor{}, "view"); !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy scopes=%+v, want %+v", got, want)
	}
}

func TestFleetFacetsUsesOnlyAuthorizedScopeDestinations(t *testing.T) {
	server := &Server{Config: ExecutionConfig{Destinations: map[string]Destination{
		"ns-a": {Environment: "production"}, "hidden": {Environment: "secret"},
	}}}
	scopes := []Scope{
		{Namespace: "ns-a", Team: "team-a", Environment: "staging", Module: "redis"},
		{Namespace: "ns-a", Team: "team-a", Environment: "staging", Module: "postgres"},
	}
	want := &FleetFacets{Teams: []string{"team-a"}, Environments: []string{"staging"}}
	if got := server.fleetFacets(scopes, nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("facets exposed unauthorized destination environment: %+v", got)
	}
}
