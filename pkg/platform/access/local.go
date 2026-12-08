package access

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"time"
)

type localClaims struct {
	Subject string `json:"sub"`
	Issued  int64  `json:"iat"`
	Expires int64  `json:"exp"`
	Nonce   string `json:"jti"`
}

func (a *Access) initLocal(cfg LocalConfig) error {
	host, _, err := net.SplitHostPort(cfg.ListenAddress)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() || cfg.Production {
		return errors.New("local identity requires a literal loopback listen address and non-production mode")
	}
	if cfg.TokenTTL == 0 {
		cfg.TokenTTL = 5 * time.Minute
	}
	if cfg.TokenTTL < time.Second || cfg.TokenTTL > 15*time.Minute {
		return errors.New("local token lifetime must be between one second and fifteen minutes")
	}
	users := make(map[string][]string, len(cfg.Users))
	for user, groups := range cfg.Users {
		if strings.TrimSpace(user) == "" {
			return errors.New("local user subject must not be empty")
		}
		users[user] = append([]string(nil), groups...)
	}
	if len(users) == 0 {
		return errors.New("local identity requires configured users")
	}
	cfg.Users = users
	a.config.Local = &cfg
	a.localTTL = cfg.TokenTTL
	a.localKey = make([]byte, 32)
	_, err = rand.Read(a.localKey)
	return err
}

// IssueLocalToken is a trusted application API, not a passwordless login
// handler. Never expose it to unauthenticated callers. Keys are per-process,
// so restart invalidates all local sessions.
func (a *Access) IssueLocalToken(subject string) (string, error) {
	if a.localKey == nil {
		return "", errors.New("local identity is disabled")
	}
	if _, ok := a.config.Local.Users[subject]; !ok {
		return "", ErrUnauthenticated
	}
	nonce := make([]byte, 24)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	now := time.Now()
	body, err := json.Marshal(localClaims{subject, now.Unix(), now.Add(a.localTTL).Unix(), base64.RawURLEncoding.EncodeToString(nonce)})
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(body)
	mac := hmac.New(sha256.New, a.localKey)
	mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (a *Access) verifyLocal(token string) (Principal, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 || a.localKey == nil {
		return Principal{}, ErrUnauthenticated
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Principal{}, ErrUnauthenticated
	}
	mac := hmac.New(sha256.New, a.localKey)
	mac.Write([]byte(parts[0]))
	if !hmac.Equal(mac.Sum(nil), sig) {
		return Principal{}, ErrUnauthenticated
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[0])
	var claims localClaims
	now := time.Now().Unix()
	if err != nil || json.Unmarshal(body, &claims) != nil || claims.Expires <= now || claims.Issued > now || claims.Expires <= claims.Issued || claims.Expires-claims.Issued > int64(a.localTTL/time.Second) || claims.Nonce == "" {
		return Principal{}, ErrUnauthenticated
	}
	groups, ok := a.config.Local.Users[claims.Subject]
	if !ok {
		return Principal{}, ErrUnauthenticated
	}
	return Principal{Subject: claims.Subject, Groups: append([]string(nil), groups...), ExpiresAt: time.Unix(claims.Expires, 0).UTC()}, nil
}
