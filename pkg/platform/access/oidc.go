package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type oidcVerifier struct {
	verifier *oidc.IDTokenVerifier
	oauth    oauth2.Config
	groups   string
	client   *http.Client
}

func validateURL(raw string, development bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return errors.New("invalid OIDC URL")
	}
	if u.Scheme == "https" {
		return nil
	}
	ip := net.ParseIP(u.Hostname())
	if development && u.Scheme == "http" && (u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()) {
		return nil
	}
	return errors.New("OIDC URLs require HTTPS (HTTP requires explicit loopback development mode)")
}

func discover(ctx context.Context, cfg Config) (*oidcVerifier, error) {
	if err := validateURL(cfg.Issuer, cfg.AllowInsecureLoopback); err != nil {
		return nil, err
	}
	issuer, _ := url.Parse(cfg.Issuer)
	if issuer.RawQuery != "" {
		return nil, errors.New("issuer must not contain a query")
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	// Copy the client so discovery, refresh and token exchange all have a bounded
	// timeout and never follow a redirect to an insecure or unexpected endpoint.
	copyClient := *client
	if copyClient.Timeout == 0 || copyClient.Timeout > 30*time.Second {
		copyClient.Timeout = 10 * time.Second
	}
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("OIDC HTTP redirects are not permitted")
	}
	client = &copyClient
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, client), cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("OIDC discovery: %w", err)
	}
	var discovery struct {
		JWKS string `json:"jwks_uri"`
	}
	if err := provider.Claims(&discovery); err != nil {
		return nil, err
	}
	endpoint := provider.Endpoint()
	for _, raw := range []string{discovery.JWKS, endpoint.AuthURL, endpoint.TokenURL} {
		if err := validateURL(raw, cfg.AllowInsecureLoopback); err != nil {
			return nil, err
		}
	}
	if cfg.RedirectURL != "" {
		if err := validateURL(cfg.RedirectURL, cfg.AllowInsecureLoopback); err != nil {
			return nil, err
		}
		redirect, _ := url.Parse(cfg.RedirectURL)
		if redirect.RawQuery != "" || redirect.Path == "" || redirect.Path == "/" || redirect.Path == "/auth/login" || redirect.Path == "/auth/logout" || strings.ContainsAny(redirect.Path, " \t\r\n{}") {
			return nil, errors.New("redirect URL requires a path and no query")
		}
	}
	return &oidcVerifier{
		verifier: provider.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		oauth: oauth2.Config{ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret,
			Endpoint: endpoint, RedirectURL: cfg.RedirectURL, Scopes: []string{oidc.ScopeOpenID, "profile", "groups"}},
		groups: cfg.GroupsClaim,
		client: client,
	}, nil
}

func (v *oidcVerifier) identity(ctx context.Context, raw string) (Principal, *oidc.IDToken, error) {
	token, err := v.verifier.Verify(oidc.ClientContext(ctx, v.client), raw)
	if err != nil || strings.TrimSpace(token.Subject) == "" || token.Expiry.IsZero() || !token.Expiry.After(time.Now()) {
		return Principal{}, nil, ErrUnauthenticated
	}
	var claims map[string]json.RawMessage
	if token.Claims(&claims) != nil {
		return Principal{}, nil, ErrUnauthenticated
	}
	var authorizedParty string
	if raw, present := claims["azp"]; present {
		if json.Unmarshal(raw, &authorizedParty) != nil || authorizedParty != v.oauth.ClientID {
			return Principal{}, nil, ErrUnauthenticated
		}
	}
	if len(token.Audience) > 1 && authorizedParty == "" {
		return Principal{}, nil, ErrUnauthenticated
	}
	var groups []string
	if rawGroups, present := claims[v.groups]; present {
		if string(rawGroups) == "null" || json.Unmarshal(rawGroups, &groups) != nil {
			return Principal{}, nil, ErrUnauthenticated
		}
		for _, group := range groups {
			if group == "" {
				return Principal{}, nil, ErrUnauthenticated
			}
		}
	}
	var username string
	if raw, present := claims["preferred_username"]; present {
		if json.Unmarshal(raw, &username) != nil {
			return Principal{}, nil, ErrUnauthenticated
		}
	}
	return Principal{Subject: token.Subject, Username: username, Groups: groups, ExpiresAt: token.Expiry.UTC()}, token, nil
}

func (v *oidcVerifier) verify(ctx context.Context, raw string) (Principal, error) {
	p, _, err := v.identity(ctx, raw)
	return p, err
}
