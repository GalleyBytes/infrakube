package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/galleybytes/infrakube/pkg/platform"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "infractl-test-config-")
	if err != nil {
		panic(err)
	}
	for name, value := range map[string]string{
		"XDG_CONFIG_HOME": dir, "APPDATA": dir, "INFRAKUBE_CLIENT_CONFIG": "",
	} {
		if err := os.Setenv(name, value); err != nil {
			_ = os.RemoveAll(dir)
			panic(err)
		}
	}
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintln(os.Stderr, "cannot remove test config directory:", err)
		code = 1
	}
	os.Exit(code)
}

func TestCommandsUseScopedAPI(t *testing.T) {
	digest := strings.Repeat("a", 64)
	tests := []struct {
		args   []string
		method string
		path   string
		body   string
	}{
		{[]string{"stacks", "list"}, "GET", "/api/v1/stacks", ""},
		{[]string{"stacks", "get", "stack-1"}, "GET", "/api/v1/stacks/stack-1", ""},
		{[]string{"runs", "create", "--stack", "stack-1", "--kind", "plan"}, "POST", "/api/v1/stacks/stack-1/runs", `{"kind":"plan"}`},
		{[]string{"runs", "create", "--kind", "drift", "--stack", "stack-1"}, "POST", "/api/v1/stacks/stack-1/runs", `{"kind":"drift"}`},
		{[]string{"runs", "get", "run-1"}, "GET", "/api/v1/runs/run-1", ""},
		{[]string{"approve", "run-1", "--digest", digest, "--reason", "reviewed exact plan"}, "POST", "/api/v1/runs/run-1/approve", fmt.Sprintf(`{"planDigest":%q,"reason":"reviewed exact plan"}`, digest)},
		{[]string{"deny", "--digest", digest, "run-1", "--reason", "unsafe change"}, "POST", "/api/v1/runs/run-1/deny", fmt.Sprintf(`{"planDigest":%q,"reason":"unsafe change"}`, digest)},
		{[]string{"approve", "run-1", "--digest", digest}, "POST", "/api/v1/runs/run-1/approve", fmt.Sprintf(`{"planDigest":%q,"reason":""}`, digest)},
		{[]string{"deny", "run-1", "--digest", digest, "--reason", " "}, "POST", "/api/v1/runs/run-1/deny", fmt.Sprintf(`{"planDigest":%q,"reason":""}`, digest)},
		{[]string{"logs", "run-1"}, "GET", "/api/v1/runs/run-1/logs", ""},
		{[]string{"audit", "--stack", "a & b"}, "GET", "/api/v1/audit?stack=a+%26+b", ""},
		{[]string{"modules"}, "GET", "/api/v1/modules", ""},
		{[]string{"metrics", "--stack", "stack-1"}, "GET", "/api/v1/stacks/stack-1/metrics", ""},
		{[]string{"analyze", "--stack", "stack-1", "--purpose", "sizing"}, "POST", "/api/v1/stacks/stack-1/analyze", `{"purpose":"sizing"}`},
		{[]string{"analyze", "--stack", "stack-1", "--purpose", "plan-review", "--run", "run-1"}, "POST", "/api/v1/stacks/stack-1/analyze", `{"purpose":"plan-review","runId":"run-1"}`},
		{[]string{"analyze", "--stack", "stack-1", "--purpose", "troubleshooting"}, "POST", "/api/v1/stacks/stack-1/analyze", `{"purpose":"troubleshooting"}`},
	}
	t.Setenv("INFRAKUBE_TOKEN", "test-bearer-secret")
	for _, tt := range tests {
		t.Run(strings.Join(tt.args[:min(2, len(tt.args))], "_"), func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != tt.method || r.URL.RequestURI() != tt.path {
					t.Errorf("got %s %s, want %s %s", r.Method, r.URL.RequestURI(), tt.method, tt.path)
				}
				if r.Header.Get("Authorization") != "Bearer test-bearer-secret" {
					t.Error("missing bearer token")
				}
				if r.Header.Get("X-Actor") != "" || r.Header.Get("X-Infrakube-Actor") != "" || r.Header.Get("Cookie") != "" {
					t.Error("client attempted actor or cookie authentication")
				}
				if tt.body != "" {
					var got any
					if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
						t.Error(err)
					}
					var want any
					_ = json.Unmarshal([]byte(tt.body), &want)
					gb, _ := json.Marshal(got)
					wb, _ := json.Marshal(want)
					if !bytes.Equal(gb, wb) {
						t.Errorf("body %s, want %s", gb, wb)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"result":"from-api","source":{"fresh":false}}`)
			}))
			defer server.Close()
			var out bytes.Buffer
			args := append([]string{"--url", server.URL, "--allow-http"}, tt.args...)
			args = append(args, "--json")
			if err := run(context.Background(), args, nil, &out); err != nil {
				t.Fatal(err)
			}
			if calls != 1 || !json.Valid(out.Bytes()) || !strings.Contains(out.String(), `"from-api"`) {
				t.Fatalf("calls=%d, output=%s", calls, &out)
			}
		})
	}
}

func TestValidationBeforeRequests(t *testing.T) {
	for _, args := range [][]string{
		{"runs", "create", "--stack", "a", "--kind", "apply"},
		{"runs", "create", "--kind", "plan"},
		{"approve", "r", "--digest", "abc", "--reason", "reviewed"},
		{"approve", "r"},
		{"request-review", "r", "--digest", "bad", "--reason", "Review this plan"},
		{"request-review", "r", "--digest", strings.Repeat("a", 64), "--reason", strings.Repeat("x", 1025)},
		{"analyze", "--stack", "a", "--purpose", "execute"},
		{"stacks", "get", "../admin"},
		{"runs", "get", "a%2fb"},
		{"modules", "extra"},
		{"modules", "--actor", "administrator"},
		{"stacks", "delete", "a"},
	} {
		if _, _, _, err := command(args); err == nil {
			t.Errorf("accepted invalid command %v", args)
		}
	}
}

func TestTransportSecurity(t *testing.T) {
	for _, raw := range []string{
		"http://example.org", "http://127.0.0.1.evil.example", "http://192.168.1.1",
		"https://user:pass@example.org", "https://example.org/path",
		"https://example.org?token=something", "file:///etc/passwd",
	} {
		if _, err := newClient(raw, "", true); err == nil {
			t.Errorf("accepted unsafe origin %s", raw)
		}
	}
	if _, err := newClient("http://127.0.0.1:8080", "", false); err == nil {
		t.Error("HTTP accepted without opt-in")
	}
	for _, raw := range []string{"http://127.0.0.1:8080", "http://[::1]:8080", "http://localhost:8080"} {
		if _, err := newClient(raw, "", true); err != nil {
			t.Error(err)
		}
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{}`) }))
	defer server.Close()
	c, err := newClient(server.URL, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.request(context.Background(), "GET", "/api/v1/me", nil); err == nil {
		t.Error("untrusted TLS certificate was accepted")
	}
}

func TestRedirectAndErrorRedaction(t *testing.T) {
	reached := false
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		fmt.Fprint(w, `{}`)
	}))
	defer destination.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":"secret-bearer\u001b[31m denied"}`)
	}))
	defer server.Close()
	c, _ := newClient(server.URL, "secret-bearer", true)
	if _, err := c.request(context.Background(), "GET", "/redirect", nil); err == nil || reached {
		t.Fatal("redirect followed")
	}
	_, err := c.request(context.Background(), "GET", "/failure", nil)
	if err == nil || strings.Contains(err.Error(), "secret-bearer") || strings.ContainsRune(err.Error(), '\x1b') || !strings.Contains(err.Error(), "403") {
		t.Fatalf("unsafe or missing error: %v", err)
	}
}

func projectTestDir(t *testing.T) string {
	t.Helper()
	path := filepath.Join(".test-artifacts", t.Name())
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(path)
		_ = os.Remove(".test-artifacts")
	})
	return path
}

func TestProtectedTokenAndLogin(t *testing.T) {
	base := projectTestDir(t)
	source := filepath.Join(base, "source-token")
	if err := os.WriteFile(source, []byte("issued-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(source, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readToken(source); err == nil {
		t.Fatal("accepted world-readable token")
	}
	_ = os.Chmod(source, 0600)
	symlink := filepath.Join(base, "symlink")
	if err := os.Symlink("source-token", symlink); err != nil {
		t.Fatal(err)
	}
	if _, err := readToken(symlink); err == nil {
		t.Fatal("accepted symlink")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/me" || r.Header.Get("Authorization") != "Bearer issued-token" {
			t.Error("login must validate imported token using /me")
		}
		fmt.Fprint(w, `{"subject":"alice","groups":["platform-reviewers"]}`)
	}))
	defer server.Close()
	t.Setenv("INFRAKUBE_TOKEN", "")
	t.Setenv("INFRAKUBE_ISSUER", "")
	target := filepath.Join(base, "config", "token")
	var out bytes.Buffer
	err := run(context.Background(), []string{"--url", server.URL, "--allow-http", "--config", target, "login", "--token-file", source, "--json"}, nil, &out)
	if err != nil {
		t.Fatal(err)
	}
	token, err := readToken(target)
	if err != nil || token != "issued-token" {
		t.Fatalf("token not persistently saved: %v", err)
	}
	info, _ := os.Stat(target)
	if info.Mode().Perm() != 0600 || strings.Contains(out.String(), token) || !strings.Contains(out.String(), "alice") {
		t.Fatalf("unsafe login output or mode: %s, %v", &out, info.Mode())
	}
	if err := saveToken(target, "replacement"); err == nil {
		t.Error("silently overwrote existing token")
	}
	out.Reset()
	err = run(context.Background(), []string{"--url", server.URL, "--allow-http", "--config", target, "login", "--json"}, nil, &out)
	if err != nil || !strings.Contains(out.String(), `"authenticated":false`) {
		t.Fatalf("browser login claimed CLI authentication: %v, %s", err, &out)
	}
}

func TestFailedLoginDoesNotSaveToken(t *testing.T) {
	base := projectTestDir(t)
	source, target := filepath.Join(base, "source"), filepath.Join(base, "config", "token")
	_ = os.WriteFile(source, []byte("expired-token"), 0600)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":"expired"}`)
	}))
	defer server.Close()
	t.Setenv("INFRAKUBE_TOKEN", "")
	var out bytes.Buffer
	err := run(context.Background(), []string{"--url", server.URL, "--allow-http", "--config", target, "login", "--token-file", source}, nil, &out)
	if err == nil {
		t.Fatal("expired token accepted")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("failed login saved a token")
	}
}

func TestTUIReadsRealScopedData(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/me":
			fmt.Fprint(w, `{"subject":"alice"}`)
		case "/api/v1/stacks":
			fmt.Fprint(w, `[{"id":"s","name":"redis","team":"payments","environment":"prod"}]`)
		case "/api/v1/stacks/s":
			fmt.Fprint(w, `{"id":"s","name":"redis","team":"payments","environment":"prod"}`)
		case "/api/v1/stacks/s/runs":
			fmt.Fprint(w, `[{"id":"old","createdAt":"2026-01-01T00:00:00Z"},{"id":"new","createdAt":"2026-12-01T00:00:00Z"}]`)
		case "/api/v1/runs/new":
			fmt.Fprint(w, `{"id":"new","stackId":"s","status":"awaiting_approval","changes":[{"address":"redis.cache","actions":["update"]}]}`)
		case "/api/v1/runs/new/logs":
			fmt.Fprint(w, `{"lines":["actual worker output"]}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c, _ := newClient(server.URL, "token", true)
	u := &terminalUI{c: c, team: "payment", environment: "prod", text: "redis"}
	if err := u.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(u.filtered()) != 1 {
		t.Fatal("matching stack filtered out")
	}
	u.text = "missing"
	if len(u.filtered()) != 0 {
		t.Fatal("text filter ignored")
	}
	u.stack = &platform.Stack{ID: "s"}
	u.tab = "logs"
	if err := u.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if u.run == nil || u.run.ID != "new" || len(u.run.Changes) != 1 || len(u.lines) != 1 || u.lines[0] != "actual worker output" {
		t.Fatalf("TUI did not load selected run and logs: %#v", u)
	}
	input, err := os.Open("main_test.go")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if err := runTUI(context.Background(), c, options{}, input, input); err == nil {
		t.Fatal("non-TTY accepted")
	}
}

func TestTerminalSafety(t *testing.T) {
	if got := terminalText("\x1b[2J\x00hello"); strings.ContainsAny(got, "\x1b\x00") {
		t.Fatal("terminal control sequence not escaped")
	}
}

func TestJSONPreservesUnicodeWithASCIIEscapes(t *testing.T) {
	value := map[string]string{"value": "\u00e9\U0001f600"}
	var out bytes.Buffer
	if err := writeJSON(&out, value); err != nil {
		t.Fatal(err)
	}
	for _, b := range out.Bytes() {
		if b > 127 {
			t.Fatal("JSON output contains non-ASCII bytes")
		}
	}
	var decoded map[string]string
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil || decoded["value"] != value["value"] {
		t.Fatal("ASCII escaping changed JSON values")
	}
}
