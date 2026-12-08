package main

import (
	"strings"
	"testing"

	"github.com/galleybytes/infrakube/pkg/platform"
	"github.com/galleybytes/infrakube/pkg/platform/access"
)

func TestDeploymentDoesNotExposeDevelopmentAuthentication(t *testing.T) {
	for _, listen := range []string{"0.0.0.0:8080", ":8080", "localhost:8080"} {
		if err := validateDeployment(config{Development: true, Listen: listen}, ""); err == nil {
			t.Fatalf("unsafe development listener accepted: %s", listen)
		}
	}
	cfg := config{Listen: "0.0.0.0:8443", TLSCert: "cert.pem", TLSKey: "key.pem",
		Execution: platform.ExecutionConfig{Image: "infrakube@sha256:" + strings.Repeat("a", 64)}}
	if err := validateDeployment(cfg, "postgres://db/platform?sslmode=disable"); err == nil {
		t.Fatal("plaintext production metadata accepted")
	}
	if err := validateDeployment(cfg, "postgres://db/platform?sslmode=verify-full"); err != nil {
		t.Fatal(err)
	}
	cfg.Execution.Image = "infrakube:latest"
	if err := validateDeployment(cfg, "postgres://db/platform?sslmode=verify-full"); err == nil {
		t.Fatal("mutable production worker image accepted")
	}
}

func TestApprovalContextBindsIssuerClientAndGroupsConfiguration(t *testing.T) {
	cfg := access.Config{Issuer: "https://identity.example", ClientID: "platform", GroupsClaim: "groups",
		Bindings: []access.Binding{{Group: "reviewers", Role: "approver", Teams: []string{"catalog"}, Namespaces: []string{"prod"}}}}
	before, err := approvalContext(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"issuer", "client", "groups", "bindings"} {
		changed := cfg
		switch field {
		case "issuer":
			changed.Issuer = "https://other.example"
		case "client":
			changed.ClientID = "other"
		case "groups":
			changed.GroupsClaim = "other"
		case "bindings":
			changed.Bindings = nil
		}
		after, err := approvalContext(changed)
		if err != nil || before == after {
			t.Fatalf("%s change did not invalidate authority: %v", field, err)
		}
	}
}
