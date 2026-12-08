package access

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	sessionCookie = "infrakube_session"
	stateCookie   = "infrakube_login"
)

type session struct {
	principal Principal
	csrf      string
	expires   time.Time
}

type login struct {
	verifier string
	nonce    string
	expires  time.Time
	returnTo string
}

func appReturnTo(raw string) (string, error) {
	if raw == "" {
		return "/", nil
	}
	if len(raw) > 2048 || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\\\r\n") {
		return "", errors.New("invalid application return path")
	}
	u, err := url.Parse(raw)
	if err != nil || u.IsAbs() || u.Host != "" || u.User != nil || u.Opaque != "" || u.Fragment != "" {
		return "", errors.New("invalid application return path")
	}
	if _, err := url.ParseQuery(u.RawQuery); err != nil {
		return "", errors.New("invalid application return query")
	}
	switch u.Path {
	case "/", "/modules", "/admin", "/audit", "/guide", "/architecture":
		return u.String(), nil
	}
	parts := strings.Split(u.Path, "/")
	if len(parts) != 3 || parts[0] != "" || (parts[1] != "stacks" && parts[1] != "modules") || len(parts[2]) < 1 || len(parts[2]) > 63 {
		return "", errors.New("return path is not a supported application page")
	}
	for index, char := range []byte(parts[2]) {
		if !(char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || index > 0 && char == '-') {
			return "", errors.New("invalid application item identifier")
		}
	}
	return u.String(), nil
}

func randomValue() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func (a *Access) Authenticate(r *http.Request) (Principal, error) {
	headers := r.Header.Values("Authorization")
	if len(headers) != 0 {
		if len(headers) != 1 || a.localKey != nil && !loopbackRemote(r.RemoteAddr) {
			return Principal{}, ErrUnauthenticated
		}
		parts := strings.Fields(headers[0])
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			return Principal{}, ErrUnauthenticated
		}
		return a.Verify(r.Context(), parts[1])
	}
	s, ok := a.sessionFor(r)
	if !ok {
		return Principal{}, ErrUnauthenticated
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
	default:
		csrf := r.Header.Values("X-CSRF-Token")
		if len(csrf) != 1 || subtle.ConstantTimeCompare([]byte(csrf[0]), []byte(s.csrf)) != 1 || !a.sameOrigin(r) {
			return Principal{}, ErrForbidden
		}
	}
	s.principal.Groups = append([]string(nil), s.principal.Groups...)
	if s.principal.ExpiresAt.After(s.expires) {
		s.principal.ExpiresAt = s.expires
	}
	return s.principal, nil
}

func (a *Access) sessionFor(r *http.Request) (session, bool) {
	var value string
	count := 0
	for _, c := range r.Cookies() {
		if c.Name == sessionCookie {
			value = c.Value
			count++
		}
	}
	if count != 1 || value == "" {
		return session{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[value]
	now := time.Now()
	if ok && (!s.expires.After(now) || s.principal.ExpiresAt.IsZero() || !s.principal.ExpiresAt.After(now)) {
		delete(a.sessions, value)
		return session{}, false
	}
	return s, ok
}

// CSRFToken is for an authenticated same-origin /me response. Bearer-only
// clients do not need CSRF tokens. Do not expose this response through CORS.
func (a *Access) CSRFToken(r *http.Request) string {
	if len(r.Header.Values("Authorization")) != 0 {
		return ""
	}
	s, ok := a.sessionFor(r)
	if !ok {
		return ""
	}
	return s.csrf
}

func (a *Access) sameOrigin(r *http.Request) bool {
	if a.config.RedirectURL == "" {
		return false
	}
	u, _ := url.Parse(a.config.RedirectURL)
	origin := r.Header.Get("Origin")
	if origin != "" && origin != u.Scheme+"://"+u.Host {
		return false
	}
	return r.Header.Get("Sec-Fetch-Site") != "cross-site"
}

func (a *Access) cookie(name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, Path: "/", HttpOnly: true,
		Secure:   !strings.HasPrefix(a.config.RedirectURL, "http://"),
		SameSite: http.SameSiteLaxMode, MaxAge: maxAge}
}

// Handler serves GET /auth/login, GET at RedirectURL's path, and POST
// /auth/logout. Browser sessions contain no tokens; the cookie is an opaque
// random ID. Session and PKCE transaction state are deliberately process-local.
func (a *Access) Handler() http.Handler {
	mux := http.NewServeMux()
	if a.oidc == nil || a.config.RedirectURL == "" {
		return mux
	}
	redirect, _ := url.Parse(a.config.RedirectURL)
	mux.HandleFunc("GET /auth/login", a.login)
	mux.HandleFunc("GET "+redirect.Path, a.callback)
	mux.HandleFunc("POST /auth/logout", a.logout)
	return mux
}

func (a *Access) pruneLocked() {
	now := time.Now()
	for key, s := range a.sessions {
		if !s.expires.After(now) {
			delete(a.sessions, key)
		}
	}
	for key, s := range a.logins {
		if !s.expires.After(now) {
			delete(a.logins, key)
		}
	}
}

func (a *Access) login(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !a.sameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(values["returnTo"]) > 1 || len(values["prompt"]) > 1 || values.Get("prompt") != "" && values.Get("prompt") != "login" {
		http.Error(w, "invalid application return path", http.StatusBadRequest)
		return
	}
	returnTo, err := appReturnTo(values.Get("returnTo"))
	if err != nil {
		http.Error(w, "invalid application return path", http.StatusBadRequest)
		return
	}
	state := randomValue()
	l := login{verifier: oauth2.GenerateVerifier(), nonce: randomValue(), expires: time.Now().Add(5 * time.Minute), returnTo: returnTo}
	a.mu.Lock()
	a.pruneLocked()
	if len(a.logins) >= 4096 {
		a.mu.Unlock()
		http.Error(w, "too many logins", http.StatusServiceUnavailable)
		return
	}
	a.logins[state] = l
	a.mu.Unlock()
	http.SetCookie(w, a.cookie(stateCookie, state, 300))
	options := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(l.verifier), oidc.Nonce(l.nonce)}
	if values.Get("prompt") == "login" {
		options = append(options, oauth2.SetAuthURLParam("prompt", "login"))
	}
	http.Redirect(w, r, a.oidc.oauth.AuthCodeURL(state, options...), http.StatusFound)
}

func (a *Access) callback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	cookie, err := r.Cookie(stateCookie)
	state := r.URL.Query().Get("state")
	if err != nil || state == "" || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(state)) != 1 {
		unauthorized(w)
		return
	}
	a.mu.Lock()
	l, ok := a.logins[state]
	delete(a.logins, state)
	a.mu.Unlock()
	http.SetCookie(w, a.cookie(stateCookie, "", -1))
	if !ok || !l.expires.After(time.Now()) || r.URL.Query().Get("error") != "" || r.URL.Query().Get("code") == "" {
		unauthorized(w)
		return
	}
	token, err := a.oidc.oauth.Exchange(oidc.ClientContext(r.Context(), a.oidc.client), r.URL.Query().Get("code"), oauth2.VerifierOption(l.verifier))
	if err != nil {
		unauthorized(w)
		return
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok {
		unauthorized(w)
		return
	}
	p, id, err := a.oidc.identity(r.Context(), raw)
	if err != nil || id.Nonce != l.nonce {
		unauthorized(w)
		return
	}
	expiry := id.Expiry
	if cap := time.Now().Add(8 * time.Hour); expiry.After(cap) {
		expiry = cap
	}
	p.ExpiresAt = expiry
	key := randomValue()
	a.mu.Lock()
	a.pruneLocked()
	if len(a.sessions) >= 10000 {
		a.mu.Unlock()
		http.Error(w, "too many sessions", http.StatusServiceUnavailable)
		return
	}
	if old, err := r.Cookie(sessionCookie); err == nil {
		delete(a.sessions, old.Value)
	}
	a.sessions[key] = session{principal: p, csrf: randomValue(), expires: expiry}
	a.mu.Unlock()
	http.SetCookie(w, a.cookie(sessionCookie, key, int(time.Until(expiry).Seconds())))
	http.Redirect(w, r, l.returnTo, http.StatusSeeOther)
}

func (a *Access) logout(w http.ResponseWriter, r *http.Request) {
	if _, err := a.Authenticate(r); err != nil || a.CSRFToken(r) == "" {
		if errors.Is(err, ErrForbidden) {
			http.Error(w, "forbidden", http.StatusForbidden)
		} else {
			unauthorized(w)
		}
		return
	}
	c, _ := r.Cookie(sessionCookie)
	a.mu.Lock()
	delete(a.sessions, c.Value)
	a.mu.Unlock()
	http.SetCookie(w, a.cookie(sessionCookie, "", -1))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}
