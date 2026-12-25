package httpapi

import (
	"errors"
	"mime"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/foisalislambd/openbackup/internal/api"
	"github.com/foisalislambd/openbackup/internal/server/auth"
	"github.com/foisalislambd/openbackup/internal/server/store"
)

// sessionCookieName is the dashboard session cookie.
const sessionCookieName = "openbackup_session"

// agentOnly authenticates a device token.
func (s *Server) agentOnly(next func(http.ResponseWriter, *http.Request, *store.Device)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := auth.BearerToken(r.Header.Get(api.HeaderDeviceToken))
		if token == "" {
			writeError(w, http.StatusUnauthorized, api.CodeInvalidToken, "missing device token")
			return
		}
		device, err := s.db.DeviceByTokenHash(r.Context(), auth.HashToken(token))
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				// A revoked or deleted device gets a definitive answer so the
				// agent can stop retrying and tell the user to re-enrol.
				writeError(w, http.StatusUnauthorized, api.CodeInvalidToken, "device token is not valid")
				return
			}
			writeStoreError(w, err)
			return
		}
		next(w, r, device)
	})
}

// userOnly authenticates a dashboard session.
// currentUser resolves the session without writing a response, for endpoints
// that are reachable both signed in and signed out.
func (s *Server) currentUser(r *http.Request) (*store.User, error) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return nil, store.ErrNotFound
	}
	return s.db.SessionUser(r.Context(), auth.HashToken(cookie.Value))
}

func (s *Server) userOnly(next func(http.ResponseWriter, *http.Request, *store.User)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil || cookie.Value == "" {
			writeError(w, http.StatusUnauthorized, api.CodeInvalidToken, "not signed in")
			return
		}
		user, err := s.db.SessionUser(r.Context(), auth.HashToken(cookie.Value))
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				// A genuinely unknown or expired session: clear the cookie and
				// answer 401 so the dashboard shows the sign-in form.
				s.clearSessionCookie(w)
				writeError(w, http.StatusUnauthorized, api.CodeInvalidToken, "session expired")
				return
			}
			// A transient failure (SQLite busy, disk error) must not destroy
			// the user's live session; that would mass-log-out every dashboard
			// user on a brief database hiccup.
			writeStoreError(w, err)
			return
		}
		next(w, r, user)
	})
}

// smallBodyPaths are JSON endpoints whose legitimate bodies are tiny. Giving
// them the full 32 MiB JSON allowance only helps an attacker make the server
// buffer and parse megabytes per request on the unauthenticated endpoints.
var smallBodyPaths = map[string]int64{
	"/api/v1/ui/setup":       16 << 10,
	"/api/v1/ui/login":       16 << 10,
	"/api/v1/ui/logout":      16 << 10,
	"/api/v1/ui/password":    16 << 10,
	"/api/v1/ui/join-tokens": 16 << 10,
	"/api/v1/ui/settings":    64 << 10,
	api.PathEnroll:           64 << 10,
	api.PathHeartbeat:        64 << 10,
	api.PathKeyEscrow:        64 << 10,
}

// withBodyLimit caps request bodies. Chunk uploads get the larger chunk limit;
// everything else gets the JSON limit, so a malicious client cannot make the
// server buffer gigabytes of JSON.
func (s *Server) withBodyLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := s.cfg.MaxBodyBytes
		if limit <= 0 {
			// Config validation rejects this, but a Server built by hand must
			// still not end up with an unlimited body.
			limit = 32 << 20
		}
		chunkUpload := r.Method == http.MethodPut &&
			(strings.HasPrefix(r.URL.Path, "/api/v1/agent/chunks/") || r.URL.Path == api.PathChunkBatch)
		switch {
		case chunkUpload:
			limit = s.cfg.MaxChunkBytes
			if limit <= 0 {
				limit = 16 << 20
			}
			if r.URL.Path == api.PathChunkBatch {
				// A batch carries many chunks. Cap it at the in-flight budget,
				// which is larger than one chunk and still bounded.
				if budget := s.uploadBudgetWeight(); budget > limit {
					limit = budget
				}
			}
		default:
			if small, ok := smallBodyPaths[r.URL.Path]; ok && small < limit {
				limit = small
			}
			// A JSON request that dribbles its body for an hour pins a
			// goroutine and a connection. Chunk uploads and archive
			// downloads are exempt: they legitimately run long on slow
			// links, and the upload budget bounds their memory.
			if strings.HasPrefix(r.URL.Path, "/api/") &&
				r.Method != http.MethodGet && r.Method != http.MethodHead {
				rc := http.NewResponseController(w)
				_ = rc.SetReadDeadline(time.Now().Add(2 * time.Minute))
			}
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

// withCSRFGuard protects the cookie-authenticated dashboard API. The session
// cookie is SameSite=Lax, which already withholds it from cross-site POSTs in
// modern browsers; this is the second layer for older browsers, same-site
// subdomain attackers (Lax does not distinguish subdomains), and login CSRF.
// Agent endpoints are exempt: they authenticate with a bearer token a
// cross-site form cannot set.
func (s *Server) withCSRFGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/ui/") &&
			r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" {
				writeError(w, http.StatusForbidden, "", "cross-site request refused")
				return
			}
			if origin := r.Header.Get("Origin"); origin != "" && !s.originAllowed(origin, r.Host) {
				writeError(w, http.StatusForbidden, "", "cross-site request refused")
				return
			}
			// A cross-site HTML form can only send urlencoded, multipart or
			// text/plain bodies. Requiring JSON for dashboard mutations with
			// a body removes that whole class even where Origin is absent.
			if r.ContentLength != 0 {
				mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
				if err != nil || mediaType != "application/json" {
					writeError(w, http.StatusUnsupportedMediaType, "", "content type must be application/json")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// originAllowed reports whether an Origin header names this server: either
// the host the request was addressed to, or the configured public URL (the
// dashboard may be reached through a proxy that rewrites Host).
func (s *Server) originAllowed(origin, host string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, host) {
		return true
	}
	if s.cfg.PublicURL != "" {
		if pub, err := url.Parse(s.cfg.PublicURL); err == nil &&
			strings.EqualFold(u.Host, pub.Host) {
			return true
		}
	}
	return false
}

// withSecurityHeaders applies conservative defaults.
func (s *Server) withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		// The dashboard is fully self-hosted with no third-party assets, so it
		// can run under a strict policy. 'unsafe-inline' covers the single style
		// block Vite emits for the initial paint. blob: is required for file
		// previews: the dashboard fetches image/video/audio/PDF bytes with the
		// session cookie and renders them from object URLs, which the browser
		// otherwise blocks under this policy.
		h.Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data: blob:; media-src 'self' blob:; "+
				"frame-src 'self' blob:; style-src 'self' 'unsafe-inline'; "+
				"script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; "+
				"form-action 'self'; object-src 'none'; worker-src 'self'; manifest-src 'self'")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			// Authenticated API responses are private data. Without an
			// explicit directive a shared proxy or the browser cache may
			// keep a copy; handlers that stream immutable chunks override
			// this with their own Cache-Control.
			h.Set("Cache-Control", "no-store")
			h.Set("Vary", "Cookie, Authorization")
		}
		if s.cfg.SecureCookies {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

// statusRecorder captures the response status for logging.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *statusRecorder) WriteHeader(status int) {
	if r.status != 0 {
		// The first status wins on the wire; record that one, not the
		// superfluous second call net/http is about to ignore.
		r.ResponseWriter.WriteHeader(status)
		return
	}
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

// Unwrap lets http.ResponseController reach the real connection (read/write
// deadlines) through the logging wrapper.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += int64(n)
	return n, err
}

// Flush forwards flushes so streaming archive downloads work through the
// recorder.
func (r *statusRecorder) Flush() {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		level := "debug"
		if rec.status >= 500 {
			level = "error"
		} else if rec.status >= 400 {
			level = "warn"
		}
		attrs := []any{
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"bytes", rec.bytes,
			"duration_ms", time.Since(start).Milliseconds(),
			"remote", s.clientIP(r),
		}
		switch level {
		case "error":
			s.log.Error("request", attrs...)
		case "warn":
			s.log.Warn("request", attrs...)
		default:
			s.log.Debug("request", attrs...)
		}
	})
}

// trackingWriter remembers whether any part of the response has been sent,
// so panic recovery knows whether a clean 500 is still possible.
type trackingWriter struct {
	http.ResponseWriter
	wrote bool
}

func (t *trackingWriter) WriteHeader(status int) {
	t.wrote = true
	t.ResponseWriter.WriteHeader(status)
}

func (t *trackingWriter) Write(b []byte) (int, error) {
	t.wrote = true
	return t.ResponseWriter.Write(b)
}

func (t *trackingWriter) Flush() {
	t.wrote = true
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (t *trackingWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }

// withRecovery turns a panic into a 500 instead of killing the process. A single
// malformed request must never take a backup server down.
func (s *Server) withRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tw := &trackingWriter{ResponseWriter: w}
		defer func() {
			if rec := recover(); rec != nil {
				// net/http uses this sentinel to abort a response deliberately;
				// it must keep propagating.
				if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(rec)
				}
				s.log.Error("panic serving request",
					"path", r.URL.Path, "panic", rec, "stack", string(debug.Stack()))
				if tw.wrote {
					// Part of the response (say, half a ZIP) is already on
					// the wire. Appending a JSON error would corrupt it
					// further; aborting the connection at least leaves a
					// detectably truncated download.
					panic(http.ErrAbortHandler)
				}
				// A handler may have set download headers before panicking;
				// they must not describe the error body.
				h := tw.Header()
				h.Del("Content-Length")
				h.Del("Content-Disposition")
				writeError(tw, http.StatusInternalServerError, "", "internal error")
			}
		}()
		next.ServeHTTP(tw, r)
	})
}

// clientIP resolves the caller address, honouring proxy headers only when the
// deployment says a proxy is in front. Trusting them unconditionally would let
// anyone spoof the address used for rate limiting.
//
// When a proxy is trusted we take the right-most X-Forwarded-For entry: proxies
// append, so that entry is what the trusted proxy saw. The left-most entry is
// fully client-controlled and would let an attacker rotate fake IPs to dodge
// rate limiting. The entry must parse as an IP address; anything else (a
// proxy that forwards garbage, or a client probing with a huge header) falls
// back to the connection address, which also keeps limiter keys and log lines
// bounded. X-Real-IP is deliberately not honoured: the documented contract
// is X-Forwarded-For, and a proxy that sets only the former would pass a
// client-supplied X-Real-IP straight through to the rate limiter.
func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxy {
		if v := r.Header.Get("X-Forwarded-For"); v != "" {
			if i := strings.LastIndex(v, ","); i >= 0 {
				v = v[i+1:]
			}
			if ip := net.ParseIP(strings.TrimSpace(v)); ip != nil {
				return ip.String()
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		if ip := net.ParseIP(r.RemoteAddr); ip != nil {
			return ip.String()
		}
		return "unknown"
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return host
}

// attemptLimiter is a small sliding-window limiter for login attempts.
type attemptLimiter struct {
	mu        sync.Mutex
	attempts  map[string][]time.Time
	limit     int
	window    time.Duration
	lastSweep time.Time
}

func newAttemptLimiter(limit int, window time.Duration) *attemptLimiter {
	return &attemptLimiter{attempts: make(map[string][]time.Time), limit: limit, window: window}
}

// maxLimiterKeys bounds the limiter map. Past it, new keys share one overflow
// bucket: memory stays bounded under an address-rotation flood, and the
// overflow bucket still rate-limits the flood as a whole.
const maxLimiterKeys = 50000

// Allow records an attempt and reports whether it is within the limit.
func (l *attemptLimiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-l.window)
	// Opportunistically drop keys whose window has passed so the map cannot
	// grow without bound. Evicting only expired keys — rather than wiping the
	// whole map — keeps brute-force counters against active offenders intact.
	// The sweep itself is throttled: running it on every request once the map
	// is large would turn the limiter into a quadratic CPU sink an attacker
	// can drive with rotating addresses.
	if len(l.attempts) > 10000 && now.Sub(l.lastSweep) > time.Minute {
		l.lastSweep = now
		for k, ts := range l.attempts {
			if len(ts) == 0 || !ts[len(ts)-1].After(cutoff) {
				delete(l.attempts, k)
			}
		}
	}
	if _, known := l.attempts[key]; !known && len(l.attempts) >= maxLimiterKeys {
		key = "\x00overflow"
	}
	kept := l.attempts[key][:0]
	for _, t := range l.attempts[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.limit {
		l.attempts[key] = kept
		return false
	}
	l.attempts[key] = append(kept, now)
	return true
}

// Reset clears a key after a successful login.
func (l *attemptLimiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.attempts, key)
}
