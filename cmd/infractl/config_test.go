package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDefaultClientPathsUseXDGOnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows retains its native AppData directory")
	}
	home, err := filepath.Abs(projectTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	for _, tc := range []struct {
		name, xdg, directory string
	}{
		{"home", "", filepath.Join(home, ".config", "infrakube")},
		{"xdg", filepath.Join(home, "custom settings"), filepath.Join(home, "custom settings", "infrakube")},
		{"relative rejected", "relative-config", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", tc.xdg)
			for name, resolve := range map[string]func() (string, error){"config.json": clientConfigPath, "token": defaultConfig} {
				path, err := resolve()
				if tc.directory == "" {
					if err == nil || !strings.Contains(err.Error(), "absolute") {
						t.Fatalf("relative XDG_CONFIG_HOME accepted for %s", name)
					}
				} else if err != nil || path != filepath.Join(tc.directory, name) {
					t.Fatalf("%s path = %q, error = %v", name, path, err)
				}
			}
		})
	}
}

func TestDefaultDirectoryKeepsSettingsAndTokenTogether(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix default configuration directory")
	}
	home, err := filepath.Abs(projectTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	for _, name := range []string{"XDG_CONFIG_HOME", "INFRAKUBE_CLIENT_CONFIG", "INFRAKUBE_URL", "INFRAKUBE_TOKEN", "INFRAKUBE_ISSUER", "INFRAKUBE_CLIENT_ID", "CLIENT_ID"} {
		t.Setenv(name, "")
	}
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/api/v1/stacks" || r.Header.Get("Authorization") != "Bearer synthetic-default-token" {
			t.Error("default settings or separate token were not used")
		}
		fmt.Fprint(w, "[]")
	}))
	defer server.Close()
	var out bytes.Buffer
	if err := run(context.Background(), []string{"configure", "--url", server.URL, "--allow-http"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(home, ".config", "infrakube", "config.json")
	target := filepath.Join(home, ".config", "infrakube", "token")
	if err := saveToken(target, "synthetic-default-token"); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"stacks", "list", "--json"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", "invalid-relative-path")
	if err := run(context.Background(), []string{"--client-config", settings, "--config", target, "stacks", "list", "--json"}, nil, &out); err != nil {
		t.Fatal("explicit file paths must remain independent of defaults", err)
	}
	if calls != 2 || strings.Contains(out.String(), "synthetic-default-token") {
		t.Fatal("default configuration was not reused safely")
	}
}

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Synthetic CLI test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func privateTLSServer(t *testing.T, ca testCA, hostname string, expires time.Time, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: time.Now().Add(-time.Hour), NotAfter: expires,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(hostname); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{hostname}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{
		Certificate: [][]byte{der, ca.cert.Raw}, PrivateKey: key,
	}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func TestConfigurePersistsIndependentAPIAndOIDCTrust(t *testing.T) {
	apiCA, issuerCA := newTestCA(t), newTestCA(t)
	var issuer, token string
	apiCalls, oidcCalls := 0, 0
	api := privateTLSServer(t, apiCA, "127.0.0.1", time.Now().Add(time.Hour), func(w http.ResponseWriter, r *http.Request) {
		apiCalls++
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("API did not receive the issued bearer token")
		}
		fmt.Fprint(w, `{"subject":"reviewer"}`)
	})
	idp := privateTLSServer(t, issuerCA, "127.0.0.1", time.Now().Add(time.Hour), func(w http.ResponseWriter, r *http.Request) {
		oidcCalls++
		if r.Header.Get("Authorization") != "" {
			t.Error("API bearer token leaked to the issuer")
		}
		switch r.URL.Path {
		case "/realm/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(discoveryDocument{Issuer: issuer, DeviceAuthorizationEndpoint: issuer + "/device", TokenEndpoint: issuer + "/token"})
		case "/realm/device":
			_ = r.ParseForm()
			if r.Form.Get("client_id") != "private-ca-client" || r.Form.Get("code_challenge_method") != "S256" {
				t.Error("saved OIDC client or PKCE was not used")
			}
			_ = json.NewEncoder(w).Encode(deviceAuthorization{DeviceCode: "fixture-code", UserCode: "PUBLIC", VerificationURI: issuer + "/verify", ExpiresIn: 60, Interval: 1})
		case "/realm/token":
			_ = json.NewEncoder(w).Encode(deviceTokens{IDToken: token})
		default:
			t.Errorf("unexpected issuer request %s", r.URL.Path)
		}
	})
	issuer = idp.URL + "/realm"
	token = testIDToken(issuer, "private-ca-client")
	dir := projectTestDir(t)
	settings, apiFile, issuerFile := filepath.Join(dir, "client", "config.json"), filepath.Join(dir, "api-ca.pem"), filepath.Join(dir, "issuer-ca.pem")
	for file, data := range map[string][]byte{apiFile: apiCA.pem, issuerFile: issuerCA.pem} {
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"INFRAKUBE_CLIENT_CONFIG", "INFRAKUBE_URL", "INFRAKUBE_ISSUER", "INFRAKUBE_CLIENT_ID", "CLIENT_ID", "INFRAKUBE_TOKEN"} {
		t.Setenv(name, "")
	}
	var out bytes.Buffer
	if err := run(context.Background(), []string{
		"configure", "--client-config", settings, "--url", api.URL, "--issuer", issuer, "--client-id", "private-ca-client",
		"--certificate-authority", apiFile, "--issuer-certificate-authority", issuerFile,
	}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if apiCalls != 0 || oidcCalls != 0 {
		t.Fatal("setup contacted an unverified endpoint instead of using the administrator-provided CA")
	}
	raw, err := readPrivateFile(settings, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	var saved clientSettings
	if err := json.Unmarshal(raw, &saved); err != nil || !bytes.Equal(saved.CertificateAuthority, apiCA.pem) || !bytes.Equal(saved.IssuerCertificateAuthority, issuerCA.pem) {
		t.Fatal("CA bundles were not embedded in portable client settings")
	}
	for _, file := range []string{apiFile, issuerFile} {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("INFRAKUBE_CLIENT_CONFIG", settings)
	target := filepath.Join(dir, "tokens", "token")
	if err := run(context.Background(), []string{"--config", target, "login", "--json"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if got, err := readToken(target); err != nil || got != token || apiCalls != 1 || oidcCalls != 3 {
		t.Fatal("saved endpoint and separate CA settings did not complete verified device login")
	}
	out.Reset()
	if err := run(context.Background(), []string{"--config", target, "stacks", "list", "--json"}, nil, &out); err != nil || apiCalls != 2 {
		t.Fatalf("saved API trust did not apply to subsequent commands: %v", err)
	}
	if bytes.Contains(out.Bytes(), []byte(token)) {
		t.Fatal("credential was printed")
	}
	if err := run(context.Background(), []string{"configure"}, nil, &out); err == nil {
		t.Fatal("configuration silently overwrote existing trust settings")
	}
	unchanged, _ := os.ReadFile(settings)
	if !bytes.Equal(unchanged, raw) {
		t.Fatal("existing configuration changed after refused overwrite")
	}
}

func TestCustomCADoesNotBypassCertificateVerification(t *testing.T) {
	ca, unrelated := newTestCA(t), newTestCA(t)
	for _, tt := range []struct {
		name, host string
		trust      []byte
		expiry     time.Time
		accepted   bool
	}{
		{"trusted", "127.0.0.1", ca.pem, time.Now().Add(time.Hour), true},
		{"untrusted", "127.0.0.1", nil, time.Now().Add(time.Hour), false},
		{"wrong CA", "127.0.0.1", unrelated.pem, time.Now().Add(time.Hour), false},
		{"wrong hostname", "wrong.example.org", ca.pem, time.Now().Add(time.Hour), false},
		{"expired", "127.0.0.1", ca.pem, time.Now().Add(-time.Minute), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			server := privateTLSServer(t, ca, tt.host, tt.expiry, func(w http.ResponseWriter, r *http.Request) {
				calls++
				fmt.Fprint(w, `{}`)
			})
			client, err := newClient(server.URL, "private-fixture-token", false)
			if err != nil {
				t.Fatal(err)
			}
			if err := client.trustCA(tt.trust); err != nil {
				t.Fatal(err)
			}
			_, err = client.request(context.Background(), http.MethodGet, "/api/v1/me", nil)
			if (err == nil) != tt.accepted || (!tt.accepted && calls != 0) {
				t.Fatalf("certificate verification failed: accepted=%v calls=%d error=%v", tt.accepted, calls, err)
			}
			if err != nil && (strings.Contains(err.Error(), "private-fixture-token") || !strings.Contains(err.Error(), "certificate")) {
				t.Fatalf("TLS setup diagnostic is missing or unsafe: %v", err)
			}
		})
	}
	server := privateTLSServer(t, unrelated, "127.0.0.1", time.Now().Add(time.Hour), func(w http.ResponseWriter, r *http.Request) {
		t.Error("OIDC request reached an untrusted server")
	})
	client, _, err := issuerClient(server.URL, false, ca.pem)
	if err != nil {
		t.Fatal(err)
	}
	_, err = oauthJSON(context.Background(), client, "GET", server.URL, nil, new(any))
	if err == nil || !strings.Contains(err.Error(), "--issuer-certificate-authority") {
		t.Fatalf("OIDC did not independently verify the certificate or provide setup guidance: %v", err)
	}
}

func TestClientSettingsRejectUnsafeOrMalformedFiles(t *testing.T) {
	dir := projectTestDir(t)
	ca := newTestCA(t)
	for _, raw := range []string{
		`{"url":"https://platform.example","insecureSkipTLSVerify":true}`,
		`{"url":"https://platform.example"} {}`,
		`{"url":42}`,
		`{"certificateAuthorityData":"not base64"}`,
	} {
		path := filepath.Join(dir, "invalid.json")
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadClientOptions(options{clientConfig: path}, false); err == nil {
			t.Fatal("malformed or unsupported configuration was accepted")
		}
	}
	for _, raw := range [][]byte{nil, []byte("not PEM"), []byte("-----BEGIN PRIVATE KEY-----\nsecret\n-----END PRIVATE KEY-----"), append(append([]byte{}, ca.pem...), []byte("trailing junk")...)} {
		if _, err := caCertificates(raw); err == nil {
			t.Fatal("invalid CA input was accepted")
		}
	}
	path := filepath.Join(dir, "public.json")
	if err := os.WriteFile(path, []byte(`{"url":"https://platform.example"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadClientOptions(options{clientConfig: path}, false); err == nil {
		t.Fatal("world-readable trust settings were accepted")
	}
	missing := filepath.Join(dir, "missing.json")
	if _, err := loadClientOptions(options{clientConfig: missing}, false); err == nil {
		t.Fatal("explicit missing settings silently fell back to defaults")
	}
	if _, err := loadClientOptions(options{clientConfig: missing}, true); err != nil {
		t.Fatal("setup could not create a new explicit settings file")
	}
}
