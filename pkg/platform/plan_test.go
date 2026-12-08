package platform

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPlanInventoryOmitsProviderPayloads(t *testing.T) {
	raw := []byte(`{"format_version":"1.2","variables":{"secret":{"value":"private-value"}},"resource_changes":[
		{"address":"redis.cache","change":{"actions":["no-op"],"before":{"password":"private-value"}}},
		{"address":"redis.config","change":{"actions":["update"],"after":{"password":"private-value"}}}]}`)
	plan, err := savedPlan(raw, nil)
	if err != nil || len(plan.Resources) != 2 || plan.Resources[0].Address != "redis.cache" || plan.Resources[0].Change.Actions[0] != "no-op" {
		t.Fatal("saved plan resource inventory was not preserved", err)
	}
	body, err := json.Marshal(plan)
	if err != nil || strings.Contains(string(body), "private-value") || strings.Contains(string(body), "password") {
		t.Fatal("plan inventory published raw provider attributes or variables", err)
	}
	if _, err := savedPlan([]byte(`{"error":"missing plan"}`), nil); err == nil {
		t.Fatal("invalid plan produced a successful inventory")
	}
}

func TestSavedPlanUsesOnlyTheRunsCapturedPublicValues(t *testing.T) {
	raw := []byte(`{"format_version":"1.2","variables":{"secret":{"value":"private-variable"}},
	"output_changes":{"private":{"after":"private-output"}},
	"resource_changes":[
	  {"address":"module.deep.cache.example","mode":"managed","type":"cache","name":"example","change":{"actions":["delete","create"],"before":{"size":"small","password":"private-before"},"after":{"size":"large","credential":"private-after"}}},
	  {"address":"cache.unchanged","change":{"actions":["no-op"],"before":{"credential":"private-unchanged"},"after":{"credential":"private-unchanged"}}}
	]}`)
	changes := []Change{{Address: "module.deep.cache.example", Actions: []string{"delete", "create"},
		Before: json.RawMessage(`{"size":"small"}`), After: json.RawMessage(`{"size":"large"}`)}}
	plan, err := savedPlan(raw, changes)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"private-", "password", "credential", "variables", "output_changes"} {
		if strings.Contains(string(body), private) {
			t.Fatalf("restricted engine data escaped: %s", private)
		}
	}
	resource := plan.Resources[0]
	if resource.Address != changes[0].Address || resource.Type != "cache" || resource.Name != "example" ||
		resource.Change.Actions[0] != "delete" || string(resource.Change.Before) != `{"size":"small"}` || string(resource.Change.After) != `{"size":"large"}` {
		t.Fatal("published raw resource lost its identity, replacement ordering or captured values")
	}
	if plan.Resources[1].Change.Before != nil || plan.Resources[1].Change.After != nil {
		t.Fatal("unchanged resource exposed values not captured in the public run")
	}
}
