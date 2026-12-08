package access

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func localAccess(t *testing.T) *Access {
	t.Helper()
	a, err := New(context.Background(), Config{
		Local: &LocalConfig{ListenAddress: "127.0.0.1:8080", Users: map[string][]string{"alice": {"operators"}, "bob": {"approvers"}}},
		Bindings: []Binding{
			{Group: "operators", Role: Operator, Teams: []string{"team-a"}, Namespaces: []string{"ns-a"}},
			{Group: "approvers", Role: Approver, Teams: []string{"team-a"}, Namespaces: []string{"ns-a"}},
			{Group: "admins", Role: Admin, Teams: []string{"*"}, Namespaces: []string{"*"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func testPrincipal(subject string, groups ...string) Principal {
	return Principal{Subject: subject, Groups: groups, ExpiresAt: time.Now().Add(time.Hour)}
}

func TestAuthorizationBoundaries(t *testing.T) {
	a := localAccess(t)
	tests := []struct {
		name string
		p    Principal
		r    Request
		want bool
	}{
		{"operator", testPrincipal("alice", "operators"), Request{Action: Apply, Team: "team-a", Namespace: "ns-a"}, true},
		{"team boundary", testPrincipal("alice", "operators"), Request{Action: Apply, Team: "team-b", Namespace: "ns-a"}, false},
		{"namespace boundary", testPrincipal("alice", "operators"), Request{Action: Apply, Team: "team-a", Namespace: "ns-b"}, false},
		{"exact group", testPrincipal("alice", "org:operators"), Request{Action: Apply, Team: "team-a", Namespace: "ns-a"}, false},
		{"missing subject", testPrincipal("", "admins"), Request{Action: Apply, Team: "team-a", Namespace: "ns-a"}, false},
		{"operator cannot approve", testPrincipal("alice", "operators"), Request{Action: Approve, Team: "team-a", Namespace: "ns-a", RequestedBy: "bob"}, false},
		{"approver", testPrincipal("bob", "approvers"), Request{Action: Approve, Team: "team-a", Namespace: "ns-a", RequestedBy: "alice"}, true},
		{"admin can self approve", testPrincipal("alice", "admins"), Request{Action: Approve, Team: "team-a", Namespace: "ns-a", RequestedBy: "alice"}, true},
		{"approver cannot self approve by default", testPrincipal("bob", "approvers"), Request{Action: Approve, Team: "team-a", Namespace: "ns-a", RequestedBy: "bob"}, false},
		{"unknown author", testPrincipal("bob", "admins"), Request{Action: Approve, Team: "team-a", Namespace: "ns-a"}, false},
		{"unknown action", testPrincipal("bob", "admins"), Request{Action: "superuser", Team: "team-a", Namespace: "ns-a"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := a.AuthorizeRequest(tt.p, tt.r) == nil; got != tt.want {
				t.Fatalf("allowed=%v, want %v", got, tt.want)
			}
		})
	}
}

func TestLocalAuthenticationAndMiddleware(t *testing.T) {
	a := localAccess(t)
	token, err := a.IssueLocalToken("alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.IssueLocalToken("mallory"); err == nil {
		t.Fatal("unknown user received a token")
	}
	h := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := FromContext(r.Context())
		if !ok || p.Subject != "alice" || len(p.Groups) != 1 || p.Groups[0] != "operators" {
			t.Error("missing verified identity")
		}
		w.WriteHeader(204)
	}))
	for _, tc := range []struct {
		name, authorization, remote string
		want                        int
	}{
		{"valid", "Bearer " + token, "127.0.0.1:1234", 204},
		{"missing", "", "127.0.0.1:1234", 401},
		{"forged", "Bearer " + token + "x", "127.0.0.1:1234", 401},
		{"remote", "Bearer " + token, "192.0.2.1:1234", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = tc.remote
			r.Header.Set("X-User", "admin")
			r.Header.Set("X-Groups", "admins")
			if tc.authorization != "" {
				r.Header.Set("Authorization", tc.authorization)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("status %d, want %d", w.Code, tc.want)
			}
		})
	}
	other := localAccess(t)
	if _, err := other.Verify(context.Background(), token); err == nil {
		t.Fatal("process-local token accepted by another instance")
	}
}

func TestLocalConfigurationFailsClosed(t *testing.T) {
	for _, cfg := range []LocalConfig{
		{ListenAddress: "0.0.0.0:8080"},
		{ListenAddress: "localhost:8080"},
		{ListenAddress: "127.0.0.1:8080", Production: true},
		{ListenAddress: "127.0.0.1:8080", TokenTTL: time.Hour},
	} {
		cfg.Users = map[string][]string{"alice": {"admins"}}
		if _, err := New(context.Background(), Config{Local: &cfg}); err == nil {
			t.Errorf("accepted unsafe config %+v", cfg)
		}
	}
}

type testIssuer struct {
	server *httptest.Server
	key    *rsa.PrivateKey
	nonce  string
	code   string
}

func newTestIssuer(t *testing.T) *testIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	i := &testIssuer{key: key}
	i.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			fmt.Fprintf(w, `{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q,"jwks_uri":%q,"id_token_signing_alg_values_supported":["RS256"]}`, i.server.URL, i.server.URL+"/authorize", i.server.URL+"/token", i.server.URL+"/keys")
		case "/keys":
			fmt.Fprintf(w, `{"keys":[{"kty":"RSA","use":"sig","alg":"RS256","kid":"test","n":%q,"e":%q}]}`, base64.RawURLEncoding.EncodeToString(key.N.Bytes()), base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()))
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			verifier := r.Form.Get("code_verifier")
			sum := sha256.Sum256([]byte(verifier))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != i.code {
				http.Error(w, "bad verifier", 400)
				return
			}
			raw := i.sign(t, map[string]any{"iss": i.server.URL, "aud": "client", "sub": "alice", "preferred_username": "alice-login", "exp": time.Now().Add(time.Hour).Unix(), "nonce": i.nonce, "groups": []string{"operators"}})
			json.NewEncoder(w).Encode(map[string]any{"id_token": raw, "access_token": "not-used", "token_type": "Bearer", "expires_in": 3600})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(i.server.Close)
	return i
}

func (i *testIssuer) sign(t *testing.T, claims map[string]any) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"test"}`))
	payload, _ := json.Marshal(claims)
	body := header + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(body))
	sig, err := rsa.SignPKCS1v15(rand.Reader, i.key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return body + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (i *testIssuer) access(t *testing.T) *Access {
	t.Helper()
	a, err := New(context.Background(), Config{Issuer: i.server.URL, ClientID: "client", RedirectURL: "http://127.0.0.1:8080/auth/callback", AllowInsecureLoopback: true})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestOIDCVerification(t *testing.T) {
	i := newTestIssuer(t)
	a := i.access(t)
	for _, tc := range []struct {
		name string
		edit func(map[string]any)
		ok   bool
	}{
		{"valid", func(map[string]any) {}, true},
		{"audience", func(c map[string]any) { c["aud"] = "attacker" }, false},
		{"issuer", func(c map[string]any) { c["iss"] = "https://attacker.example" }, false},
		{"expired", func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() }, false},
		{"no subject", func(c map[string]any) { delete(c, "sub") }, false},
		{"no expiration", func(c map[string]any) { delete(c, "exp") }, false},
		{"malformed groups", func(c map[string]any) { c["groups"] = "admins" }, false},
		{"wrong authorized party", func(c map[string]any) { c["azp"] = "attacker" }, false},
		{"multiple audience missing party", func(c map[string]any) { c["aud"] = []string{"client", "other"} }, false},
		{"multiple audience valid party", func(c map[string]any) { c["aud"] = []string{"client", "other"}; c["azp"] = "client" }, true},
		{"no groups", func(c map[string]any) { delete(c, "groups") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := map[string]any{"iss": i.server.URL, "aud": "client", "sub": "alice", "exp": time.Now().Add(time.Hour).Unix(), "groups": []string{"operators"}}
			tc.edit(claims)
			_, err := a.Verify(context.Background(), i.sign(t, claims))
			if (err == nil) != tc.ok {
				t.Fatalf("verified=%v, want %v", err == nil, tc.ok)
			}
		})
	}
	if _, err := a.Verify(context.Background(), "eyJhbGciOiJub25lIn0.e30."); err == nil {
		t.Fatal("unsigned token accepted")
	}
	attacker := newTestIssuer(t)
	forged := attacker.sign(t, map[string]any{"iss": i.server.URL, "aud": "client", "sub": "admin", "exp": time.Now().Add(time.Hour).Unix()})
	if _, err := a.Verify(context.Background(), forged); err == nil {
		t.Fatal("forged token accepted")
	}
	if _, err := New(context.Background(), Config{Issuer: i.server.URL, ClientID: "client"}); err == nil {
		t.Fatal("HTTP discovery accepted without development mode")
	}
}

func TestBrowserPKCEAndCookieCSRF(t *testing.T) {
	i := newTestIssuer(t)
	a := i.access(t)
	h := a.Handler()
	w := httptest.NewRecorder()
	returnTo := "/stacks/catalog-cache?run=run-123&tab=source"
	h.ServeHTTP(w, httptest.NewRequest("GET", "/auth/login?prompt=login&returnTo="+url.QueryEscape(returnTo), nil))
	if w.Code != http.StatusFound {
		t.Fatalf("login status %d", w.Code)
	}
	location, _ := url.Parse(w.Header().Get("Location"))
	q := location.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("nonce") == "" || q.Get("prompt") != "login" {
		t.Fatal("missing PKCE or nonce")
	}
	i.nonce, i.code = q.Get("nonce"), q.Get("code_challenge")
	state := w.Result().Cookies()[0]
	callback := "/auth/callback?state=" + url.QueryEscape(q.Get("state")) + "&code=test"
	wrong := httptest.NewRequest("GET", "/auth/callback?state=attacker&code=test", nil)
	wrong.AddCookie(state)
	rejected := httptest.NewRecorder()
	h.ServeHTTP(rejected, wrong)
	if rejected.Code != http.StatusUnauthorized {
		t.Fatal("callback state mismatch accepted")
	}
	r := httptest.NewRequest("GET", callback, nil)
	r.AddCookie(state)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("callback status %d: %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Location") != returnTo {
		t.Fatal("login lost the validated item/run deep link")
	}
	var cookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || strings.Contains(cookie.Value, ".") {
		t.Fatal("unsafe session cookie")
	}
	get := httptest.NewRequest("GET", "/api/v1/me", nil)
	get.AddCookie(cookie)
	p, err := a.Authenticate(get)
	if err != nil || p.Subject != "alice" || p.Username != "alice-login" {
		t.Fatal("session authentication failed", err)
	}
	csrf := a.CSRFToken(get)
	if csrf == "" {
		t.Fatal("missing CSRF token")
	}
	duplicate := get.Clone(get.Context())
	duplicate.AddCookie(cookie)
	if _, err := a.Authenticate(duplicate); err == nil {
		t.Fatal("ambiguous session cookies accepted")
	}
	for _, tc := range []struct {
		token, origin string
		ok            bool
	}{
		{"", "", false},
		{"forged", "", false},
		{csrf, "https://attacker.example", false},
		{csrf, "http://127.0.0.1:8080", true},
	} {
		req := httptest.NewRequest("POST", "/api/v1/apply", nil)
		req.AddCookie(cookie)
		req.Header.Set("X-CSRF-Token", tc.token)
		req.Header.Set("Origin", tc.origin)
		_, err := a.Authenticate(req)
		if (err == nil) != tc.ok {
			t.Errorf("CSRF accepted=%v, want %v", err == nil, tc.ok)
		}
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatal("callback replay accepted")
	}
	logout := httptest.NewRequest("POST", "/auth/logout", nil)
	logout.AddCookie(cookie)
	logout.Header.Set("X-CSRF-Token", csrf)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, logout)
	if w.Code != http.StatusNoContent {
		t.Fatalf("logout status %d", w.Code)
	}
	if _, err := a.Authenticate(get); err == nil {
		t.Fatal("logged out session accepted")
	}
}

func TestBrowserRejectsUntrustedLoginPrompts(t *testing.T) {
	i := newTestIssuer(t)
	a := i.access(t)
	for _, query := range []string{"prompt=none", "prompt=login&prompt=none", "prompt=consent"} {
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/auth/login?"+query, nil))
		if w.Code != http.StatusBadRequest || len(w.Result().Cookies()) != 0 {
			t.Fatal("unsupported or ambiguous prompt created an authentication transaction")
		}
	}
}

func TestBrowserRejectsUnsafeReturnPathsBeforeCreatingLogin(t *testing.T) {
	i := newTestIssuer(t)
	a := i.access(t)
	for _, path := range []string{
		"https://evil.example/guide", "//evil.example/guide", "/\\evil.example", "/%2f%2fevil.example", "%2fmodules",
		"/stacks/../guide", "/api/v1/stacks", "/auth/logout", "/stacks/a/b", "/stacks/cache#external",
		"/stacks/%0d%0aLocation:evil", "/?search=%zz", "/stacks/" + strings.Repeat("x", 64),
	} {
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/auth/login?returnTo="+url.QueryEscape(path), nil))
		if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" || len(w.Result().Cookies()) != 0 {
			t.Errorf("unsafe return path created a login: %q, status %d", path, w.Code)
		}
	}
	if len(a.logins) != 0 {
		t.Fatal("unsafe return paths consumed PKCE transaction state")
	}
	for _, path := range []string{"", "/", "/modules", "/modules/redis", "/admin", "/admin?section=access", "/guide", "/architecture", "/audit?stack=cache"} {
		if _, err := appReturnTo(path); err != nil {
			t.Errorf("valid application return path rejected: %q", path)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/auth/login?prompt=login&returnTo="+url.QueryEscape(path), nil))
		if w.Code != http.StatusFound || len(w.Result().Cookies()) != 1 {
			t.Fatalf("valid application page could not start login: %q, status %d", path, w.Code)
		}
		location, err := url.Parse(w.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		q := location.Query()
		i.nonce, i.code = q.Get("nonce"), q.Get("code_challenge")
		callback := httptest.NewRequest("GET", "/auth/callback?state="+url.QueryEscape(q.Get("state"))+"&code=test", nil)
		callback.AddCookie(w.Result().Cookies()[0])
		w = httptest.NewRecorder()
		a.Handler().ServeHTTP(w, callback)
		want := path
		if want == "" {
			want = "/"
		}
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != want {
			t.Fatalf("login did not restore application page %q: status %d, location %q", path, w.Code, w.Header().Get("Location"))
		}
	}
}

func TestBrowserRejectsNonceMismatch(t *testing.T) {
	i := newTestIssuer(t)
	a := i.access(t)
	h := a.Handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/auth/login", nil))
	location, _ := url.Parse(w.Header().Get("Location"))
	i.nonce = "attacker"
	i.code = location.Query().Get("code_challenge")
	r := httptest.NewRequest("GET", "/auth/callback?state="+url.QueryEscape(location.Query().Get("state"))+"&code=test", nil)
	r.AddCookie(w.Result().Cookies()[0])
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatal("OIDC nonce mismatch accepted")
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie {
			t.Fatal("session issued for nonce mismatch")
		}
	}
}
