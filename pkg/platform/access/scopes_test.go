package access

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

func TestBindingJSONCompatibility(t *testing.T) {
	binding := Binding{
		Group: "active", Role: Admin, Teams: []string{"team-a"}, Namespaces: []string{"ns-a"},
		Environments: []string{"production"}, Modules: []string{"redis"},
	}
	raw, err := json.Marshal(binding)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"group", "role", "teams", "namespaces", "environments", "modules"} {
		if _, ok := fields[field]; !ok {
			t.Fatalf("missing lowerCamel JSON field %q in %s", field, raw)
		}
	}
	if len(fields) != 6 {
		t.Fatalf("unexpected binding fields: %s", raw)
	}
	var legacy Binding
	if err := json.Unmarshal([]byte(`{"Group":"active","Role":"admin","Teams":["team-a"],"Namespaces":["ns-a"]}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Group != binding.Group || legacy.Role != Admin || !reflect.DeepEqual(legacy.Teams, binding.Teams) || !reflect.DeepEqual(legacy.Namespaces, binding.Namespaces) {
		t.Fatalf("legacy binding lost values: %+v", legacy)
	}
	raw, err = json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	fields = nil
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["environments"]; ok {
		t.Fatal("omitted environment scopes were serialized")
	}
	if _, ok := fields["modules"]; ok {
		t.Fatal("omitted module scopes were serialized")
	}
}

func TestNewClonesEveryBindingScope(t *testing.T) {
	bindings := []Binding{{
		Group: "active", Role: Admin, Teams: []string{"team-a"}, Namespaces: []string{"ns-a"},
		Environments: []string{"production"}, Modules: []string{"redis"},
	}}
	a, err := New(context.Background(), Config{
		Local:    &LocalConfig{ListenAddress: "127.0.0.1:8080", Users: map[string][]string{"alice": {"active"}}},
		Bindings: bindings,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := Request{Action: Approve, Team: "team-a", Namespace: "ns-a", Environment: "production", Module: "redis", RequestedBy: "alice"}
	bindings[0].Teams[0] = "team-b"
	bindings[0].Namespaces[0] = "ns-b"
	bindings[0].Environments[0] = "staging"
	bindings[0].Modules[0] = "postgres"
	bindings[0].Role = Viewer
	if err := a.AuthorizeRequest(testPrincipal("alice", "active"), want); err != nil {
		t.Fatalf("caller mutations changed instance grants: %v", err)
	}
}
