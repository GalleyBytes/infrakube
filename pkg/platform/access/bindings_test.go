package access

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestAuthorizeBindingsRevalidatesStoredApproval(t *testing.T) {
	binding := Binding{Group: "approvers", Role: Approver, Teams: []string{"team-a"}, Namespaces: []string{"ns-a"}}
	grant := testPrincipal("bob", "approvers")
	encoded, err := json.Marshal(grant)
	if err != nil {
		t.Fatal(err)
	}
	var stored Principal
	if err := json.Unmarshal(encoded, &stored); err != nil {
		t.Fatal(err)
	}
	if !stored.ExpiresAt.Equal(grant.ExpiresAt) {
		t.Fatal("stored principal lost verified expiration")
	}
	for _, tt := range []struct {
		name   string
		change func(*Binding, *Principal)
		allow  bool
	}{
		{"unchanged", nil, true},
		{"membership no longer bound", func(b *Binding, _ *Principal) { b.Group = "new-approvers" }, false},
		{"role revoked", func(b *Binding, _ *Principal) { b.Role = Viewer }, false},
		{"team revoked", func(b *Binding, _ *Principal) { b.Teams = []string{"team-b"} }, false},
		{"namespace revoked", func(b *Binding, _ *Principal) { b.Namespaces = []string{"ns-b"} }, false},
		{"expired", func(_ *Binding, p *Principal) { p.ExpiresAt = time.Now().Add(-time.Second) }, false},
		{"zero expiration", func(_ *Binding, p *Principal) { p.ExpiresAt = time.Time{} }, false},
		{"admin self approval", func(b *Binding, p *Principal) { b.Role = Admin; p.Subject = "alice" }, true},
		{"approver self approval", func(_ *Binding, p *Principal) { p.Subject = "alice" }, false},
		{"invalid role", func(b *Binding, _ *Principal) { b.Role = "superuser" }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, p := binding, stored
			if tt.change != nil {
				tt.change(&b, &p)
			}
			err := AuthorizeBindings([]Binding{b}, p, Approve, "team-a", "ns-a", "alice")
			if (err == nil) != tt.allow {
				t.Fatalf("allowed=%v, want %v: %v", err == nil, tt.allow, err)
			}
		})
	}
	if err := AuthorizeBindings(nil, stored, Approve, "team-a", "ns-a", "alice"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("removed bindings did not revoke approval: %v", err)
	}
	if err := AuthorizeBindings([]Binding{binding}, stored, Approve, "team-a", "ns-a"); !errors.Is(err, ErrForbidden) {
		t.Fatal("missing author accepted")
	}
	if err := AuthorizeBindings([]Binding{binding}, stored, Approve, "team-a", "ns-a", "alice", "other"); !errors.Is(err, ErrForbidden) {
		t.Fatal("ambiguous authors accepted")
	}
}

func TestAuthorizeBindingsUsesInstanceRulesAndValidatesAllBindings(t *testing.T) {
	a := localAccess(t)
	for _, action := range []Action{Read, Plan, Apply, Cancel, Approve, Manage, "unknown"} {
		for _, principal := range []Principal{
			testPrincipal("alice", "operators"),
			testPrincipal("bob", "approvers"),
			testPrincipal("carol", "admins"),
			testPrincipal("outsider"),
			{Subject: "expired", Groups: []string{"admins"}, ExpiresAt: time.Now().Add(-time.Hour)},
			{Subject: "missing-expiry", Groups: []string{"admins"}},
		} {
			instanceErr := a.Authorize(principal, action, "team-a", "ns-a", "alice")
			bindingsErr := AuthorizeBindings(a.config.Bindings, principal, action, "team-a", "ns-a", "alice")
			if (instanceErr == nil) != (bindingsErr == nil) {
				t.Fatalf("authorization rules diverged for %s / %s", principal.Subject, action)
			}
		}
	}
	invalid := append([]Binding{}, a.config.Bindings...)
	invalid = append(invalid, Binding{Group: "bad", Role: "unknown"})
	if err := AuthorizeBindings(invalid, testPrincipal("alice", "operators"), Read, "team-a", "ns-a"); err == nil {
		t.Fatal("valid early grant bypassed invalid configuration")
	}
}

func TestBindingsDigestCanonicalAndImmutable(t *testing.T) {
	bindings := []Binding{
		{Group: "operators", Role: Operator, Teams: []string{"b", "a"}, Namespaces: []string{"prod", "dev"}},
		{Group: "approvers", Role: Approver, Teams: []string{"a"}, Namespaces: []string{"prod"}},
	}
	before, _ := json.Marshal(bindings)
	digest, err := BindingsDigest(bindings)
	if err != nil {
		t.Fatal(err)
	}
	reordered := []Binding{
		bindings[1],
		{Group: "operators", Role: Operator, Teams: []string{"a", "b", "a"}, Namespaces: []string{"dev", "prod"}},
		bindings[1],
	}
	equivalent, err := BindingsDigest(reordered)
	if err != nil || digest != equivalent {
		t.Fatalf("equivalent bindings changed digest: %s vs %s (%v)", digest, equivalent, err)
	}
	after, _ := json.Marshal(bindings)
	if string(before) != string(after) {
		t.Fatal("digest mutated caller configuration")
	}
	for _, change := range []func(*Binding){
		func(b *Binding) { b.Group = "new-operators" },
		func(b *Binding) { b.Role = Viewer },
		func(b *Binding) { b.Teams = []string{"other"} },
		func(b *Binding) { b.Namespaces = []string{"other"} },
		func(b *Binding) { b.Environments = []string{"production"} },
		func(b *Binding) { b.Modules = []string{"redis"} },
	} {
		changed := append([]Binding{}, bindings...)
		change(&changed[0])
		got, err := BindingsDigest(changed)
		if err != nil || got == digest {
			t.Fatalf("binding change did not invalidate digest: %v", err)
		}
	}
	removed, err := BindingsDigest(bindings[1:])
	if err != nil || removed == digest {
		t.Fatal("binding removal did not change digest")
	}
	nilDigest, _ := BindingsDigest(nil)
	emptyDigest, _ := BindingsDigest([]Binding{})
	if nilDigest != emptyDigest {
		t.Fatal("nil and empty bindings have different digests")
	}
	nilScopes, _ := BindingsDigest([]Binding{{Group: "a", Role: Viewer}})
	emptyScopes, _ := BindingsDigest([]Binding{{Group: "a", Role: Viewer, Teams: []string{}, Namespaces: []string{}}})
	if nilScopes != emptyScopes {
		t.Fatal("nil and empty scopes have different digests")
	}
}

func TestBindingValidationSharedByDigestAndAuthorization(t *testing.T) {
	for _, binding := range []Binding{
		{Group: "", Role: Viewer},
		{Group: "valid", Role: "invalid"},
		{Group: "valid", Role: Viewer, Teams: []string{""}},
		{Group: "valid", Role: Viewer, Namespaces: []string{" "}},
		{Group: "*", Role: Admin},
		{Group: strings.Repeat("x", 1025), Role: Viewer},
		{Group: "valid", Role: Viewer, Environments: []string{"\t"}},
		{Group: "valid", Role: Viewer, Modules: []string{strings.Repeat("x", 1025)}},
		{Group: "valid", Role: Viewer, Teams: []string{"team\x00a"}},
	} {
		if err := ValidateBindings([]Binding{binding}); err == nil {
			t.Fatal("invalid binding passed public validation")
		}
		if digest, err := BindingsDigest([]Binding{binding}); err == nil || digest != "" {
			t.Fatal("invalid binding was digested")
		}
		if err := AuthorizeBindings([]Binding{binding}, testPrincipal("alice", "valid"), Read, "team-a", "ns-a"); err == nil {
			t.Fatal("invalid binding was authorized")
		}
	}
}

func TestAuthorizeBindingsRequestScopedApproval(t *testing.T) {
	binding := Binding{
		Group: "active", Role: Admin, Teams: []string{"team-a"}, Namespaces: []string{"ns-a"},
		Environments: []string{"production"}, Modules: []string{"redis"},
	}
	principal := testPrincipal("alice", "active")
	request := Request{Action: Approve, Team: "team-a", Namespace: "ns-a", Environment: "production", Module: "redis", RequestedBy: "alice"}
	for _, tt := range []struct {
		name   string
		change func(*Binding, *Principal, *Request)
		allow  bool
	}{
		{"scoped admin self approval", nil, true},
		{"other team", func(_ *Binding, _ *Principal, r *Request) { r.Team = "team-b" }, false},
		{"other namespace", func(_ *Binding, _ *Principal, r *Request) { r.Namespace = "ns-b" }, false},
		{"other environment", func(_ *Binding, _ *Principal, r *Request) { r.Environment = "staging" }, false},
		{"other module", func(_ *Binding, _ *Principal, r *Request) { r.Module = "postgres" }, false},
		{"empty environment", func(_ *Binding, _ *Principal, r *Request) { r.Environment = "" }, false},
		{"empty module", func(_ *Binding, _ *Principal, r *Request) { r.Module = "" }, false},
		{"blank environment", func(_ *Binding, _ *Principal, r *Request) { r.Environment = " \t" }, false},
		{"oversized module", func(_ *Binding, _ *Principal, r *Request) { r.Module = strings.Repeat("x", 1025) }, false},
		{"missing author", func(_ *Binding, _ *Principal, r *Request) { r.RequestedBy = "" }, false},
		{"blank author", func(_ *Binding, _ *Principal, r *Request) { r.RequestedBy = " \t" }, false},
		{"oversized author", func(_ *Binding, _ *Principal, r *Request) { r.RequestedBy = strings.Repeat("x", 1025) }, false},
		{"missing subject", func(_ *Binding, p *Principal, _ *Request) { p.Subject = "" }, false},
		{"blank subject", func(_ *Binding, p *Principal, _ *Request) { p.Subject = " \t" }, false},
		{"oversized subject", func(_ *Binding, p *Principal, _ *Request) { p.Subject = strings.Repeat("x", 1025) }, false},
		{"expired identity", func(_ *Binding, p *Principal, _ *Request) { p.ExpiresAt = time.Now().Add(-time.Second) }, false},
		{"missing lifetime", func(_ *Binding, p *Principal, _ *Request) { p.ExpiresAt = time.Time{} }, false},
		{"wrong identity group", func(_ *Binding, p *Principal, _ *Request) { p.Groups = []string{"other"} }, false},
		{"approver self approval denied", func(b *Binding, _ *Principal, _ *Request) { b.Role = Approver }, false},
		{"approver distinct author", func(b *Binding, _ *Principal, r *Request) { b.Role = Approver; r.RequestedBy = "bob" }, true},
		{"trusted approver self approval", func(b *Binding, _ *Principal, r *Request) { b.Role = Approver; r.AllowSelfApproval = true }, true},
		{"trusted approver cannot cross module", func(b *Binding, _ *Principal, r *Request) {
			b.Role = Approver
			r.AllowSelfApproval = true
			r.Module = "postgres"
		}, false},
		{"policy still requires author", func(b *Binding, _ *Principal, r *Request) {
			b.Role = Approver
			r.AllowSelfApproval = true
			r.RequestedBy = ""
		}, false},
		{"policy cannot grant operator approval", func(b *Binding, _ *Principal, r *Request) { b.Role = Operator; r.AllowSelfApproval = true }, false},
		{"policy cannot grant viewer approval", func(b *Binding, _ *Principal, r *Request) { b.Role = Viewer; r.AllowSelfApproval = true }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, p, r := binding, principal, request
			if tt.change != nil {
				tt.change(&b, &p, &r)
			}
			if err := AuthorizeBindingsRequest([]Binding{b}, p, r); (err == nil) != tt.allow {
				t.Fatalf("allowed=%v, want %v: %v", err == nil, tt.allow, err)
			}
		})
	}
	if err := AuthorizeBindings([]Binding{binding}, principal, Approve, "team-a", "ns-a", "alice"); err == nil {
		t.Fatal("legacy API bypassed scopes absent from request")
	}
}

func TestOptionalBindingScopesRequireConcreteExactRequests(t *testing.T) {
	for _, scopes := range [][]string{nil, {}, {"*"}, {"production"}, {"prod*"}} {
		for _, value := range []string{"", "production", "staging"} {
			binding := Binding{Group: "active", Role: Viewer, Teams: []string{"*"}, Namespaces: []string{"*"}}
			for _, dimension := range []string{"environment", "module"} {
				request := Request{Action: Read, Team: "team-a", Namespace: "ns-a"}
				if dimension == "environment" {
					binding.Environments, request.Environment = scopes, value
				} else {
					binding.Environments = nil
					binding.Modules, request.Module = scopes, value
				}
				want := len(scopes) == 0 || value != "" && (scopes[0] == "*" || scopes[0] == value)
				if err := AuthorizeBindingsRequest([]Binding{binding}, testPrincipal("alice", "active"), request); (err == nil) != want {
					t.Fatalf("%s scopes=%q value=%q: %v, want allowed=%v", dimension, scopes, value, err, want)
				}
			}
		}
	}
}

func TestBindingsDigestCanonicalOptionalScopes(t *testing.T) {
	first := []Binding{{Group: "active", Role: Approver, Teams: []string{"a"}, Namespaces: []string{"a"},
		Environments: []string{"production", "staging"}, Modules: []string{"redis", "postgres"}}}
	second := []Binding{{Group: "active", Role: Approver, Teams: []string{"a"}, Namespaces: []string{"a"},
		Environments: []string{"staging", "production", "staging"}, Modules: []string{"postgres", "redis", "redis"}}}
	want, err := BindingsDigest(first)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := BindingsDigest(second); err != nil || got != want {
		t.Fatalf("reordered optional scopes changed digest: %s (%v)", got, err)
	}
	first[0].Environments, first[0].Modules = nil, nil
	second[0].Environments, second[0].Modules = []string{}, []string{}
	want, _ = BindingsDigest(first)
	if got, _ := BindingsDigest(second); got != want {
		t.Fatal("nil and empty optional scopes changed digest")
	}
	second[0].Modules = []string{"*"}
	if got, _ := BindingsDigest(second); got == want {
		t.Fatal("explicit wildcard and omitted scopes must differ: empty requests are denied only by wildcard")
	}
}
func TestAuthenticatedPrincipalsExposeBoundedExpiry(t *testing.T) {
	a := localAccess(t)
	token, err := a.IssueLocalToken("alice")
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("Authorization", "Bearer "+token)
	p, err := a.Authenticate(r)
	if err != nil || !p.ExpiresAt.After(time.Now()) || p.ExpiresAt.After(time.Now().Add(5*time.Minute)) {
		t.Fatalf("invalid local token lifetime: %v (%v)", p.ExpiresAt, err)
	}
	issuer := newTestIssuer(t)
	oidcAccess := issuer.access(t)
	expiry := time.Now().Add(30 * time.Minute).Truncate(time.Second)
	raw := issuer.sign(t, map[string]any{"iss": issuer.server.URL, "aud": "client", "sub": "bob", "exp": expiry.Unix(), "groups": []string{"approvers"}})
	r.Header.Set("Authorization", "Bearer "+raw)
	verified, err := oidcAccess.Authenticate(r)
	if err != nil || !verified.ExpiresAt.Equal(expiry) {
		t.Fatalf("OIDC token expiry was not propagated: %v (%v)", verified.ExpiresAt, err)
	}
}

func TestCookiePrincipalExpiryCannotOutliveSessionOrToken(t *testing.T) {
	a := localAccess(t)
	p := testPrincipal("alice", "operators")
	cap := time.Now().Add(time.Minute)
	a.sessions["session"] = session{principal: p, expires: cap, csrf: "csrf"}
	r := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "session"})
	got, err := a.Authenticate(r)
	if err != nil || !got.ExpiresAt.Equal(cap) {
		t.Fatalf("principal outlived session cap: %v (%v)", got.ExpiresAt, err)
	}
	if !reflect.DeepEqual(got.Groups, p.Groups) {
		t.Fatal("session authentication changed verified groups")
	}
	p.ExpiresAt = time.Now().Add(-time.Second)
	a.sessions["session"] = session{principal: p, expires: cap, csrf: "csrf"}
	if _, err := a.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("session outlived verified token expiry")
	}
	p.ExpiresAt = time.Time{}
	a.sessions["session"] = session{principal: p, expires: cap, csrf: "csrf"}
	if _, err := a.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("session accepted missing verified token expiry")
	}
}
