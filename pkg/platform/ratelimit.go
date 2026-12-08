package platform

import (
	"net/http"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

type requestLimit struct {
	limiter *rate.Limiter
	seen    time.Time
}

type requestLimiter struct {
	mu      sync.Mutex
	entries map[string]requestLimit
}

func (l *requestLimiter) allowIdentity(subject, method string) bool {
	if method == http.MethodGet || method == http.MethodHead {
		return l.allow("subject-read:"+subject, 30, 120)
	}
	return l.allow("subject-write:"+subject, 3, 60)
}

func (l *requestLimiter) allow(key string, perSecond rate.Limit, burst int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.entries == nil {
		l.entries = make(map[string]requestLimit)
	}
	entry, ok := l.entries[key]
	if !ok {
		if len(l.entries) >= 4096 {
			for key, existing := range l.entries {
				if now.Sub(existing.seen) > 20*time.Minute {
					delete(l.entries, key)
				}
			}
			if len(l.entries) >= 4096 {
				return false
			}
		}
		entry.limiter = rate.NewLimiter(perSecond, burst)
	}
	entry.seen = now
	l.entries[key] = entry
	return entry.limiter.Allow()
}
