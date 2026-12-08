package platform

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

func TestIdentityReadAndWriteBudgets(t *testing.T) {
	var limits requestLimiter
	if !limits.allowIdentity("alice", http.MethodGet) {
		t.Fatal("first read was denied")
	}
	read := limits.entries["subject-read:alice"].limiter
	read.SetLimitAt(limits.entries["subject-read:alice"].seen, 0)
	for count := 1; count < 120; count++ {
		method := http.MethodGet
		if count%2 == 0 {
			method = http.MethodHead
		}
		if !limits.allowIdentity("alice", method) {
			t.Fatal("read burst was smaller than 120")
		}
	}
	if limits.allowIdentity("alice", http.MethodGet) || limits.allowIdentity("alice", http.MethodHead) {
		t.Fatal("GET and HEAD did not share a bounded read budget")
	}
	if !limits.allowIdentity("bob", http.MethodGet) || !limits.allowIdentity("alice", http.MethodPost) {
		t.Fatal("read exhaustion leaked into another identity or the write budget")
	}
	write := limits.entries["subject-write:alice"].limiter
	if write.Limit() != 3 {
		t.Fatal("write refill protection changed")
	}
	write.SetLimitAt(limits.entries["subject-write:alice"].seen, 0)
	for count := 1; count < 60; count++ {
		if !limits.allowIdentity("alice", http.MethodPatch) {
			t.Fatal("write burst was smaller than 60")
		}
	}
	if limits.allowIdentity("alice", http.MethodDelete) || limits.allowIdentity("alice", http.MethodPost) {
		t.Fatal("mutations did not share the bounded write budget")
	}
	if !limits.allowIdentity("bob", http.MethodGet) || limits.entries["subject-read:bob"].limiter.Limit() != 30 {
		t.Fatal("read budget did not refill at 30 requests per second")
	}
}

func TestServerIndependentIdentityRateBudgets(t *testing.T) {
	for _, blocked := range []string{"read", "write"} {
		t.Run(blocked, func(t *testing.T) {
			s := &Server{Authenticate: func(*http.Request) (Actor, error) {
				return Actor{Subject: "alice"}, nil
			}}
			s.limits.entries = map[string]requestLimit{
				"subject-" + blocked + ":alice": {limiter: rate.NewLimiter(0, 0), seen: time.Now()},
			}
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				path, want := "/api/v1/me", http.StatusOK
				if method == http.MethodPost {
					path, want = "/api/v1/rate-limit-probe", http.StatusNotFound
				}
				if (blocked == "read") == (method == http.MethodGet) {
					want = http.StatusTooManyRequests
				}
				r := httptest.NewRequest(method, path, nil)
				w := httptest.NewRecorder()
				s.ServeHTTP(w, r)
				if w.Code != want {
					t.Fatalf("%s after exhausted %s budget: got %d, want %d", method, blocked, w.Code, want)
				}
				if want == http.StatusTooManyRequests && (w.Header().Get("Retry-After") != "1" ||
					!strings.Contains(w.Body.String(), "identity request rate exceeded")) {
					t.Fatal("rate denial did not publish its scope and retry guidance")
				}
			}
		})
	}
}

func TestServerPeerLimitPrecedesAuthentication(t *testing.T) {
	authenticated := false
	s := &Server{
		Authenticate: func(*http.Request) (Actor, error) {
			authenticated = true
			return Actor{Subject: "alice"}, nil
		},
		Auth: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			authenticated = true
		}),
	}
	s.limits.entries = map[string]requestLimit{
		"peer:192.0.2.1": {limiter: rate.NewLimiter(0, 0), seen: time.Now()},
	}
	for _, path := range []string{"/api/v1/me", "/auth/login"} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.RemoteAddr = "192.0.2.1:1234"
		r.Header.Set("X-Forwarded-For", "192.0.2.2")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusTooManyRequests || authenticated || w.Header().Get("Retry-After") != "1" {
			t.Fatal("shared peer protection did not run before API or browser authentication")
		}
	}
}
