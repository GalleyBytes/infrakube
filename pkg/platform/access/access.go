// Package access verifies identities and applies explicit, scoped role bindings.
package access

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"
)

type Principal struct {
	Subject   string    `json:"sub"`
	Username  string    `json:"username,omitempty"`
	Groups    []string  `json:"groups,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type Role string

const (
	Viewer   Role = "viewer"
	Operator Role = "operator"
	Approver Role = "approver"
	Admin    Role = "admin"
)

type Action string

const (
	Read    Action = "read"
	Plan    Action = "plan"
	Apply   Action = "apply"
	Cancel  Action = "cancel"
	Approve Action = "approve"
	Manage  Action = "manage"
)

// Binding requires an exact group match. "*" is an explicit scope wildcard,
// never a group wildcard. Empty team or namespace scopes grant no access;
// omitted environment or module scopes preserve unrestricted legacy access.
type Binding struct {
	Group        string   `json:"group"`
	Role         Role     `json:"role"`
	Teams        []string `json:"teams"`
	Namespaces   []string `json:"namespaces"`
	Environments []string `json:"environments,omitempty"`
	Modules      []string `json:"modules,omitempty"`
}

type Request struct {
	Action      Action
	Team        string
	Namespace   string
	Environment string
	Module      string
	// RequestedBy must be the persisted plan author's verified subject, not a
	// request parameter. It is mandatory for approval, including for admins.
	RequestedBy string
	// AllowSelfApproval is trusted server/worker policy evidence, never client
	// input. It permits approvers, but not operators or viewers, to self approve.
	AllowSelfApproval bool
}

type Config struct {
	Issuer, ClientID, ClientSecret, RedirectURL, GroupsClaim string
	Bindings                                                 []Binding
	HTTPClient                                               *http.Client
	Local                                                    *LocalConfig
	// AllowInsecureLoopback permits HTTP only for loopback OIDC URLs.
	// It must never be enabled in production.
	AllowInsecureLoopback bool
}

// LocalConfig is exclusively for non-production, loopback-bound demos.
// Users and group membership are administrator configured. No HTTP endpoint
// issues tokens; trusted application code must choose the authenticated user.
type LocalConfig struct {
	ListenAddress string
	Production    bool
	Users         map[string][]string
	TokenTTL      time.Duration
}

type Access struct {
	config   Config
	oidc     *oidcVerifier
	localKey []byte
	localTTL time.Duration
	mu       sync.Mutex
	sessions map[string]session
	logins   map[string]login
}

var (
	ErrUnauthenticated = errors.New("unauthenticated")
	ErrForbidden       = errors.New("forbidden")
)

func New(ctx context.Context, cfg Config) (*Access, error) {
	if cfg.GroupsClaim == "" {
		cfg.GroupsClaim = "groups"
	}
	if err := ValidateBindings(cfg.Bindings); err != nil {
		return nil, err
	}
	cfg.Bindings = append([]Binding(nil), cfg.Bindings...)
	for i, b := range cfg.Bindings {
		cfg.Bindings[i].Teams = append([]string(nil), b.Teams...)
		cfg.Bindings[i].Namespaces = append([]string(nil), b.Namespaces...)
		cfg.Bindings[i].Environments = append([]string(nil), b.Environments...)
		cfg.Bindings[i].Modules = append([]string(nil), b.Modules...)
	}
	a := &Access{config: cfg, sessions: make(map[string]session), logins: make(map[string]login)}
	if cfg.Local != nil {
		if cfg.Issuer != "" || cfg.ClientID != "" {
			return nil, errors.New("local and OIDC identity modes are mutually exclusive")
		}
		if err := a.initLocal(*cfg.Local); err != nil {
			return nil, err
		}
	} else {
		if cfg.Issuer == "" || cfg.ClientID == "" {
			return nil, errors.New("OIDC issuer and client ID are required")
		}
		v, err := discover(ctx, cfg)
		if err != nil {
			return nil, err
		}
		a.oidc = v
	}
	return a, nil
}

func validRole(r Role) bool {
	return r == Viewer || r == Operator || r == Approver || r == Admin
}

func contains(values []string, value string, wildcard bool) bool {
	for _, v := range values {
		if v == value || wildcard && v == "*" {
			return true
		}
	}
	return false
}

// Authorize always denies unknown actions and applies scoped role grants.
// Callers must supply a verified, unexpired
// principal, including its nonzero token or session expiration.
func (a *Access) Authorize(p Principal, action Action, team, namespace string, requestedBy ...string) error {
	return AuthorizeBindings(a.config.Bindings, p, action, team, namespace, requestedBy...)
}

func (a *Access) AuthorizeRequest(p Principal, r Request) error {
	return AuthorizeBindingsRequest(a.config.Bindings, p, r)
}

func (a *Access) Verify(ctx context.Context, token string) (Principal, error) {
	if token == "" || len(token) > 65536 {
		return Principal{}, ErrUnauthenticated
	}
	if a.oidc != nil {
		return a.oidc.verify(ctx, token)
	}
	return a.verifyLocal(token)
}

type principalKey struct{}

func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	p.Groups = append([]string(nil), p.Groups...)
	return p, ok
}

// Middleware verifies Bearer or browser session credentials. Identity and group
// headers are never trusted; cookie-authenticated mutations require CSRF.
func (a *Access) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := a.Authenticate(r)
		if err != nil {
			if errors.Is(err, ErrForbidden) {
				w.Header().Set("Cache-Control", "no-store")
				http.Error(w, "forbidden", http.StatusForbidden)
			} else {
				unauthorized(w)
			}
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

func loopbackRemote(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
