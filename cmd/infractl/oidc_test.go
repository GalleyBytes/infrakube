package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testIDToken(issuer, audience string) string {
	payload, _ := json.Marshal(map[string]any{
		"iss": issuer, "aud": audience, "sub": "reviewer", "groups": []string{"team-platform"},
		"exp": time.Now().Add(5 * time.Minute).Unix(),
	})
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(payload) + ".test-signature"
}

func TestDeviceAuthorizationAndPrivatePersistence(t *testing.T) {
	var issuer, token string
	var challenge string
	polls := 0
	var delays []time.Duration
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" && r.URL.Path != "/api/v1/me" {
			t.Error("API bearer token leaked to OIDC endpoint")
		}
		switch r.URL.Path {
		case "/realms/infrakube/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(discoveryDocument{
				Issuer: issuer, DeviceAuthorizationEndpoint: issuer + "/device", TokenEndpoint: issuer + "/token",
			})
		case "/realms/infrakube/device":
			if r.Method != "POST" {
				t.Error("device request must be POST")
			}
			_ = r.ParseForm()
			if r.Form.Get("scope") != "openid profile email groups" || r.Form.Get("client_id") != "infrakube" || r.Form.Get("audience") != "infrakube" {
				t.Errorf("incorrect device authorization form: %v", r.Form)
			}
			challenge = r.Form.Get("code_challenge")
			if r.Form.Get("code_challenge_method") != "S256" || len(challenge) != 43 {
				t.Error("device authorization must use S256 PKCE")
			}
			if r.Form.Get("password") != "" || r.Form.Get("client_secret") != "" {
				t.Error("public device client attempted password/secret authentication")
			}
			_ = json.NewEncoder(w).Encode(deviceAuthorization{
				DeviceCode: "private-device-code", UserCode: "PUBLIC-CODE", VerificationURI: issuer + "/verify",
				ExpiresIn: 600, Interval: 1,
			})
		case "/realms/infrakube/token":
			polls++
			_ = r.ParseForm()
			if r.Method != "POST" || r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" || r.Form.Get("device_code") != "private-device-code" || r.Form.Get("client_id") != "infrakube" || r.URL.RawQuery != "" {
				t.Errorf("incorrect device polling request")
			}
			verifier := r.Form.Get("code_verifier")
			sum := sha256.Sum256([]byte(verifier))
			if len(verifier) != 43 || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
				t.Error("device token polling must prove the original PKCE challenge")
			}
			if polls == 1 {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"error":"authorization_pending","error_description":"private-device-code"}`)
			} else if polls == 2 {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"error":"slow_down"}`)
			} else {
				_ = json.NewEncoder(w).Encode(map[string]string{"id_token": token, "access_token": "not-the-id-token", "refresh_token": "not-saved"})
			}
		case "/api/v1/me":
			if r.Header.Get("Authorization") != "Bearer "+token {
				t.Error("ID token was not validated by platform before persistence")
			}
			fmt.Fprint(w, `{"subject":"reviewer","groups":["team-platform"]}`)
		default:
			t.Errorf("unexpected OIDC endpoint %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	issuer = server.URL + "/realms/infrakube"
	token = testIDToken(issuer, "infrakube")
	var instructions bytes.Buffer
	got, err := deviceLogin(context.Background(), issuer, "infrakube", true, nil, func(uri, code string, expires int) {
		deviceInstructions(&instructions, true, uri, code, expires)
	}, func(_ context.Context, d time.Duration) error {
		delays = append(delays, d)
		return nil
	})
	if err != nil || got != token {
		t.Fatalf("device login failed: %v", err)
	}
	if fmt.Sprint(delays) != "[1s 1s 6s]" {
		t.Fatalf("poll intervals did not honor slow_down: %v", delays)
	}
	if strings.Contains(instructions.String(), "private-device-code") || strings.Contains(instructions.String(), token) || !strings.Contains(instructions.String(), "PUBLIC-CODE") {
		t.Fatalf("device instructions leaked credentials or omitted public code: %s", &instructions)
	}
	c, _ := newClient(server.URL, "", true)
	target := filepath.Join(projectTestDir(t), "config", "token")
	var output bytes.Buffer
	if err := persistLogin(context.Background(), c, options{config: target, json: true}, got, &output); err != nil {
		t.Fatal(err)
	}
	saved, err := readToken(target)
	if err != nil || saved != token {
		t.Fatal("ID token was not privately persisted")
	}
	if strings.Contains(output.String(), token) || strings.Contains(output.String(), "not-the-id-token") {
		t.Fatal("tokens leaked through final login output")
	}
}

func TestDevicePollingFailuresAndCancellation(t *testing.T) {
	for _, code := range []string{"access_denied", "expired_token", "invalid_client", "private-device-code"} {
		t.Run(code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": "secret-credential"})
			}))
			defer server.Close()
			c, _ := newClient(server.URL, "", true)
			_, err := pollDevice(context.Background(), c, server.URL, "infrakube", deviceAuthorization{DeviceCode: "private-device-code", ExpiresIn: 60}, func(context.Context, time.Duration) error { return nil })
			if err == nil || strings.Contains(err.Error(), "secret-credential") || strings.Contains(err.Error(), "private-device-code") {
				t.Fatalf("unsafe polling error: %v", err)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitContext(ctx, time.Hour); err == nil {
		t.Fatal("device authorization did not cancel promptly")
	}
	c, _ := newClient("http://127.0.0.1:1", "", true)
	if _, err := pollDevice(ctx, c, "http://127.0.0.1:1/token", "infrakube", deviceAuthorization{ExpiresIn: 60}, waitContext); err == nil {
		t.Fatal("canceled device authorization accepted")
	}
}

func TestDeviceIssuerEndpointsAndClaims(t *testing.T) {
	if _, _, err := issuerClient("http://127.0.0.1:15556/realms/infrakube", false, nil); err == nil {
		t.Fatal("issuer HTTP accepted without explicit opt-in")
	}
	if _, _, err := issuerClient("http://example.org/realms/infrakube", true, nil); err == nil {
		t.Fatal("non-loopback issuer HTTP accepted")
	}
	c, issuer, err := issuerClient("https://id.example.org/realms/infrakube/", false, nil)
	if err != nil || issuer != "https://id.example.org/realms/infrakube" {
		t.Fatal("valid realm issuer rejected")
	}
	for _, endpoint := range []string{"http://id.example.org/token", "https://other.example.org/token", "https://user:pass@id.example.org/token", "/relative"} {
		if err := oidcEndpoint(c, endpoint); err == nil {
			t.Errorf("unsafe endpoint accepted: %s", endpoint)
		}
	}
	good := testIDToken(issuer, "infrakube")
	if err := checkIDTokenClaims(good, issuer, "infrakube"); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"malformed", testIDToken("https://wrong.example.org", "infrakube"), testIDToken(issuer, "different-client")} {
		if err := checkIDTokenClaims(token, issuer, "infrakube"); err == nil {
			t.Error("invalid ID token claims accepted")
		}
	}
}

func TestCLIDeviceLoginFlags(t *testing.T) {
	base := projectTestDir(t)
	var issuer, token string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/realms/infrakube/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(discoveryDocument{Issuer: issuer, DeviceAuthorizationEndpoint: issuer + "/device", TokenEndpoint: issuer + "/token"})
		case "/realms/infrakube/device":
			_ = r.ParseForm()
			if r.Form.Get("client_id") != "infrakube" {
				t.Error("client ID flag not respected")
			}
			_ = json.NewEncoder(w).Encode(deviceAuthorization{DeviceCode: "hidden-code", UserCode: "CODE", VerificationURI: issuer + "/verify", ExpiresIn: 60, Interval: 1})
		case "/realms/infrakube/token":
			_ = json.NewEncoder(w).Encode(deviceTokens{IDToken: token})
		case "/api/v1/me":
			fmt.Fprint(w, `{"subject":"reviewer","groups":["team-platform"]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	issuer = server.URL + "/realms/infrakube"
	token = testIDToken(issuer, "infrakube")
	t.Setenv("INFRAKUBE_ISSUER", "https://wrong.example.org")
	t.Setenv("INFRAKUBE_TOKEN", "")
	target := filepath.Join(base, "config", "token")
	var out bytes.Buffer
	err := run(context.Background(), []string{
		"--url", server.URL, "--config", target, "--allow-http", "login",
		"--issuer", issuer, "--client-id", "infrakube", "--json",
	}, nil, &out)
	if err != nil || !json.Valid(out.Bytes()) || strings.Contains(out.String(), token) {
		t.Fatalf("CLI device login failed: %v, %s", err, &out)
	}
	saved, err := os.ReadFile(target)
	if err != nil || strings.TrimSpace(string(saved)) != token {
		t.Fatal("CLI device login did not save its ID token")
	}
}

func TestOIDCRedirectsAreNotFollowed(t *testing.T) {
	reached := false
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached = true }))
	defer destination.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	c, _ := newClient(server.URL, "", true)
	var response deviceTokens
	_, err := oauthJSON(context.Background(), c, "POST", server.URL, url.Values{"device_code": {"never-forward"}}, &response)
	if err == nil || reached {
		t.Fatal("OIDC redirect forwarded a device credential")
	}
}
