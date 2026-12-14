package api

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// RealIP replaces r.RemoteAddr with the client address reported by a
// trusted reverse proxy, so that rate limits and logs see real clients
// rather than the proxy. Headers are checked in order: Fly-Client-IP (Fly.io),
// CF-Connecting-IP and True-Client-IP (Cloudflare, which fronts Render), then
// the last X-Forwarded-For hop, the one appended by the nearest proxy.
// Enable it only behind such a proxy: otherwise clients could spoof it.
func RealIP(trust bool) Middleware {
	return func(next http.Handler) http.Handler {
		if !trust {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ip := proxiedIP(r.Header); ip != "" {
				r2 := r.Clone(r.Context())
				r2.RemoteAddr = net.JoinHostPort(ip, "0")
				r = r2
			}
			next.ServeHTTP(w, r)
		})
	}
}

func proxiedIP(h http.Header) string {
	for _, k := range []string{"Fly-Client-IP", "CF-Connecting-IP", "True-Client-IP"} {
		if ip := net.ParseIP(strings.TrimSpace(h.Get(k))); ip != nil {
			return ip.String()
		}
	}
	if xff := h.Values("X-Forwarded-For"); len(xff) > 0 {
		hops := strings.Split(xff[len(xff)-1], ",")
		if ip := net.ParseIP(strings.TrimSpace(hops[len(hops)-1])); ip != nil {
			return ip.String()
		}
	}
	return ""
}

// SecurityHeaders sets defensive headers on every response, API included.
// The CSP allows only same-origin resources. Inline style attributes are
// allowed because charts size bars and swatches with them; scripts are
// same-origin only, with no inline script or eval.
func SecurityHeaders() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			securityHeaders(w.Header())
			next.ServeHTTP(w, r)
		})
	}
}

// TriggerGuard throttles incident triggers on a public demo: each client
// may trigger once per cooldown, and everyone together at most perHour
// times in any rolling hour.
type TriggerGuard struct {
	cooldown time.Duration
	perHour  int
	now      func() time.Time
	what     string // "incident", "summary regeneration"

	mu     sync.Mutex
	last   map[string]time.Time
	recent []time.Time
}

// NewTriggerGuard returns a guard; zero cooldown or perHour disables that
// limit.
func NewTriggerGuard(cooldown time.Duration, perHour int, now func() time.Time) *TriggerGuard {
	if now == nil {
		now = time.Now
	}
	return &TriggerGuard{cooldown: cooldown, perHour: perHour, now: now, what: "incident", last: map[string]time.Time{}}
}

// Allow records a trigger by client, or reports why not and how long to
// wait.
func (g *TriggerGuard) Allow(client string) (ok bool, retry time.Duration, why string) {
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	for k, t := range g.last {
		if now.Sub(t) >= g.cooldown {
			delete(g.last, k)
		}
	}
	if t, seen := g.last[client]; seen && g.cooldown > 0 {
		return false, g.cooldown - now.Sub(t), "one " + g.what + " per client every " + g.cooldown.String()
	}
	i := 0
	for i < len(g.recent) && now.Sub(g.recent[i]) >= time.Hour {
		i++
	}
	g.recent = g.recent[i:]
	if g.perHour > 0 && len(g.recent) >= g.perHour {
		return false, time.Hour - now.Sub(g.recent[0]), "the hourly " + g.what + " budget is used up"
	}
	g.recent = append(g.recent, now)
	if g.cooldown > 0 {
		g.last[client] = now
	}
	return true, 0, ""
}
