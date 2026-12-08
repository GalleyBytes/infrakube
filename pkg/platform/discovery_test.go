package platform

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPublishedModuleSourceIsExplicitBoundedAndConfined(t *testing.T) {
	directory := t.TempDir()
	for name, content := range map[string]string{
		"main.tf": "variable \"node_size\" { type = string }\n", "unpublished.tf": "# not published",
		".terraform.lock.hcl": "# pinned providers", "private.tfvars": `password = "fixture-only"`,
	} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	module := CatalogModule{Module: Module{Engines: []string{"tofu"}}, Directory: directory}
	files, err := publicModuleFiles(module)
	if err != nil || len(files) != 0 {
		t.Fatal("source must not be published implicitly", err)
	}
	module.PublicSourceFiles = []string{"main.tf"}
	files, err = publicModuleFiles(module)
	if err != nil || len(files) != 1 || files[0].Name != "main.tf" || files[0].Digest != digest([]byte(files[0].Content)) {
		t.Fatal("explicit source was not published with its content digest", err)
	}
	body, err := json.Marshal(ModuleDetails{Module: module.Module, Files: files})
	if err != nil || strings.Contains(string(body), directory) || strings.Contains(string(body), "fixture-only") || strings.Contains(string(body), "unpublished") {
		t.Fatal("private execution directory or unpublished content exposed", err)
	}
	for _, name := range []string{"../outside.tf", "/outside.tf", "private.tfvars", ".terraform.lock.hcl", "absent.tf"} {
		module.PublicSourceFiles = []string{name}
		if _, err := publicModuleFiles(module); err == nil {
			t.Errorf("unsafe source publication accepted: %s", name)
		}
	}
	module.PublicSourceFiles = []string{"main.tf"}
	if err := os.WriteFile(filepath.Join(directory, "main.tf"), []byte(strings.Repeat("x", (128<<10)+1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := publicModuleFiles(module); err == nil {
		t.Fatal("oversized source accepted")
	}
	if err := os.Remove(filepath.Join(directory, "main.tf")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.tf")
	if err := os.WriteFile(outside, []byte("# outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(directory, "main.tf")); err != nil {
		t.Fatal(err)
	}
	if _, err := publicModuleFiles(module); err == nil {
		t.Fatal("escaping source symlink accepted")
	}
}

func TestAuditCapabilityAndEndpointRequireActualAdministratorScope(t *testing.T) {
	for _, role := range []string{"viewer", "operator", "approver", "admin"} {
		t.Run(role, func(t *testing.T) {
			server := &Server{Config: ExecutionConfig{Tenants: map[string]string{"catalog-ns": "catalog"}},
				Authenticate: func(*http.Request) (Actor, error) {
					return Actor{Subject: role, ExpiresAt: time.Now().Add(time.Hour), Capabilities: &Capabilities{Audit: true}}, nil
				},
				Authorize: func(_ Actor, action string, _ Stack, _ ...string) bool {
					return action == "view" || (role == "admin" && action == "admin")
				}}
			me := httptest.NewRecorder()
			server.ServeHTTP(me, httptest.NewRequest(http.MethodGet, "/api/v1/me", nil))
			var actor Actor
			if err := json.Unmarshal(me.Body.Bytes(), &actor); err != nil {
				t.Fatal(err)
			}
			if actor.Capabilities == nil || actor.Capabilities.Audit != (role == "admin") {
				t.Fatalf("audit capability was not derived from administrator authority: %s", me.Body.String())
			}
			if role != "admin" {
				for _, path := range []string{"/api/v1/audit", "/api/v1/audit?limit=25&offset=0", "/api/v1/audit?stack=known"} {
					response := httptest.NewRecorder()
					server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
					if response.Code != http.StatusForbidden {
						t.Errorf("%s unexpectedly allowed audit: %d", path, response.Code)
					}
				}
			}
		})
	}
}

func TestPageQueryRejectsUnboundedOrAmbiguousRequests(t *testing.T) {
	for _, query := range []string{
		"limit=0", "limit=-1", "limit=101", "limit=500", "limit=no", "limit=",
		"offset=-1", "offset=1000001", "limit=1&limit=2", "unknown=value", "search=%00", "search=" + strings.Repeat("x", 201),
	} {
		values, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := parsePage(values, "search"); err == nil {
			t.Errorf("invalid page accepted: %s", query)
		}
	}
	values, _ := url.ParseQuery("limit=25&offset=50&search=cache")
	query, paged, err := parsePage(values, "search")
	if err != nil || !paged || query.Limit != 25 || query.Offset != 50 || query.Search != "cache" {
		t.Fatal("valid page rejected", err)
	}
	if _, paged, err := parsePage(url.Values{"stack": {"cache"}}, "stack"); err != nil || paged {
		t.Fatal("legacy stack-scoped audit response changed shape", err)
	}
}

func TestPublishedSourceURLsCannotContainCredentialsOrActiveSchemes(t *testing.T) {
	for _, link := range []string{"javascript:alert(1)", "file:///etc/passwd", "https://token@example.com/module", "https://example.com/?token=private", "https://example.com/#private", "//example.com/module"} {
		if err := ValidateDiscovery(WorkspaceInfo{Locations: []SourceLocation{{URL: link}}}, nil); err == nil {
			t.Errorf("unsafe published source URL accepted: %s", link)
		}
	}
	if err := ValidateDiscovery(WorkspaceInfo{Locations: []SourceLocation{{URL: "https://example.com/modules/cache"}}}, nil); err != nil {
		t.Fatal(err)
	}
}
