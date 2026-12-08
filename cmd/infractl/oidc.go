package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type discoveryDocument struct {
	Issuer                      string `json:"issuer"`
	DeviceAuthorizationEndpoint string `json:"device_authorization_endpoint"`
	TokenEndpoint               string `json:"token_endpoint"`
}

type deviceAuthorization struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
	Verifier        string `json:"-"`
	Error           string `json:"error,omitempty"`
}

type deviceTokens struct {
	IDToken string `json:"id_token"`
	Error   string `json:"error"`
}

func issuerClient(raw string, allowHTTP bool, caData []byte) (*client, string, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, "", errors.New("OIDC issuer must be an absolute HTTPS URL without credentials, query, or fragment")
	}
	c, err := newClient(u.Scheme+"://"+u.Host, "", allowHTTP)
	if err != nil {
		return nil, "", err
	}
	if err := c.trustCA(caData); err != nil {
		return nil, "", err
	}
	return c, u.String(), nil
}

func oidcEndpoint(c *client, endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.User != nil || u.Fragment != "" || u.Scheme != c.base.Scheme || u.Host != c.base.Host {
		return errors.New("OIDC endpoints and verification URL must use the configured issuer origin")
	}
	return nil
}

// OAuth errors and response bodies may contain credentials, so diagnostic
// messages deliberately exclude transport details and provider descriptions.
func oauthJSON(ctx context.Context, c *client, method, endpoint string, form url.Values, dest any) (int, error) {
	if err := oidcEndpoint(c, endpoint); err != nil {
		return 0, err
	}
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return 0, errors.New("cannot construct OIDC request")
	}
	req.Header.Set("Accept", "application/json")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, errors.New("OIDC authorization canceled or expired")
		}
		if setup := tlsSetupError(err, true); setup != nil {
			return 0, setup
		}
		return 0, errors.New("OIDC request failed; check the issuer URL, trusted TLS certificate, and connectivity")
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if err != nil || len(b) > 1<<20 {
		return res.StatusCode, errors.New("could not read OIDC response")
	}
	if err := json.Unmarshal(b, dest); err != nil {
		return res.StatusCode, errors.New("OIDC provider returned invalid JSON")
	}
	return res.StatusCode, nil
}

func deviceLogin(ctx context.Context, issuer, clientID string, allowHTTP bool, caData []byte, display func(string, string, int), wait func(context.Context, time.Duration) error) (string, error) {
	if strings.TrimSpace(clientID) == "" || strings.ContainsAny(clientID, " \r\n\t") {
		return "", errors.New("a nonempty OIDC client ID without whitespace is required")
	}
	c, normalized, err := issuerClient(issuer, allowHTTP, caData)
	if err != nil {
		return "", err
	}
	var discovery discoveryDocument
	status, err := oauthJSON(ctx, c, http.MethodGet, normalized+"/.well-known/openid-configuration", nil, &discovery)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK || discovery.Issuer != normalized || discovery.DeviceAuthorizationEndpoint == "" || discovery.TokenEndpoint == "" {
		return "", errors.New("OIDC discovery failed: issuer must match and device authorization and token endpoints must be advertised")
	}
	if err := oidcEndpoint(c, discovery.DeviceAuthorizationEndpoint); err != nil {
		return "", err
	}
	if err := oidcEndpoint(c, discovery.TokenEndpoint); err != nil {
		return "", err
	}
	var device deviceAuthorization
	entropy := make([]byte, 32)
	if _, err := rand.Read(entropy); err != nil {
		return "", errors.New("cannot generate a secure OIDC PKCE verifier")
	}
	verifier := base64.RawURLEncoding.EncodeToString(entropy)
	challenge := sha256.Sum256([]byte(verifier))
	status, err = oauthJSON(ctx, c, http.MethodPost, discovery.DeviceAuthorizationEndpoint, url.Values{
		"client_id": {clientID}, "scope": {"openid profile email groups"}, "audience": {clientID},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
	}, &device)
	if err != nil {
		return "", err
	}
	if status == http.StatusBadRequest && device.Error == "invalid_scope" {
		return "", errors.New("OIDC client rejected scopes: assign openid profile email groups to the public client")
	}
	if status != http.StatusOK || device.DeviceCode == "" || device.UserCode == "" || device.ExpiresIn <= 0 || device.ExpiresIn > 86400 || device.Interval < 0 || device.Interval > 86400 {
		return "", errors.New("device authorization failed; enable device authorization on the public OIDC client and permit the requested scopes")
	}
	if err := oidcEndpoint(c, device.VerificationURI); err != nil {
		return "", err
	}
	device.Verifier = verifier
	// Only the public verification URL and user code are displayed. The device
	// code, ID token, and access/refresh tokens never enter diagnostic output.
	display(device.VerificationURI, device.UserCode, device.ExpiresIn)
	token, err := pollDevice(ctx, c, discovery.TokenEndpoint, clientID, device, wait)
	if err != nil {
		return "", err
	}
	if err := checkIDTokenClaims(token, normalized, clientID); err != nil {
		return "", err
	}
	return token, nil
}

func pollDevice(ctx context.Context, c *client, endpoint, clientID string, device deviceAuthorization, wait func(context.Context, time.Duration) error) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(device.ExpiresIn)*time.Second)
	defer cancel()
	interval := time.Duration(device.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	for {
		if err := wait(ctx, interval); err != nil {
			return "", errors.New("OIDC authorization canceled or expired; run login again")
		}
		var result deviceTokens
		form := url.Values{
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
			"device_code": {device.DeviceCode},
			"client_id":   {clientID},
		}
		if device.Verifier != "" {
			form.Set("code_verifier", device.Verifier)
		}
		status, err := oauthJSON(ctx, c, http.MethodPost, endpoint, form, &result)
		if err != nil {
			return "", err
		}
		if status == http.StatusOK && result.Error == "" {
			if result.IDToken == "" || strings.ContainsAny(result.IDToken, " \r\n\t") {
				return "", errors.New("OIDC provider did not return an ID token; ensure openid scope is enabled")
			}
			return result.IDToken, nil
		}
		if status != http.StatusBadRequest && status != http.StatusTooManyRequests {
			return "", errors.New("OIDC token endpoint rejected device authorization")
		}
		switch result.Error {
		case "authorization_pending":
			continue
		case "slow_down":
			interval += 5 * time.Second
		case "access_denied":
			return "", errors.New("OIDC device authorization was denied; no token saved")
		case "expired_token":
			return "", errors.New("OIDC device code expired; run login again")
		default:
			return "", errors.New("OIDC token polling failed; check public client device-authorization settings")
		}
	}
}

// This is a fail-fast claims check, not signature verification. The platform
// verifies the complete signed token at /api/v1/me before it can be persisted.
func checkIDTokenClaims(token, issuer, clientID string) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return errors.New("OIDC provider returned a malformed ID token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return errors.New("OIDC provider returned a malformed ID token")
	}
	var claims struct {
		Issuer   string          `json:"iss"`
		Subject  string          `json:"sub"`
		Audience json.RawMessage `json:"aud"`
		Expires  int64           `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Issuer != issuer || claims.Subject == "" || claims.Expires <= time.Now().Unix() {
		return errors.New("OIDC ID token has an invalid issuer, subject, or expiration")
	}
	var single string
	var multiple []string
	if json.Unmarshal(claims.Audience, &single) == nil {
		multiple = []string{single}
	} else if json.Unmarshal(claims.Audience, &multiple) != nil {
		return errors.New("OIDC ID token does not target this client")
	}
	for _, audience := range multiple {
		if audience == clientID {
			return nil
		}
	}
	return errors.New("OIDC ID token does not target this client")
}

func waitContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func deviceInstructions(out io.Writer, asJSON bool, verificationURI, userCode string, expires int) {
	if asJSON {
		_ = writeJSON(out, map[string]any{
			"status": "authorization_pending", "verificationUri": verificationURI,
			"userCode": userCode, "expiresIn": expires,
		})
		return
	}
	fmt.Fprintf(out, "Open %s\nEnter code: %s\nWaiting for browser authorization (expires in %d seconds)...\n", terminalText(verificationURI), terminalText(userCode), expires)
}
