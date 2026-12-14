package httpapi

import (
	"bufio"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/mickeyzzc/incus-fleet/internal/auth"
)

func (a *API) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, ok := a.authenticate(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}

		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxSessionKey{}, session)))
	})
}

// requireWriter rejects read-only roles on mutating endpoints.
func (a *API) requireWriter(next http.Handler) http.Handler {
	return a.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, ok := sessionFromContext(r.Context())
		if !ok || !session.Role.CanWrite() {
			writeError(w, http.StatusForbidden, "forbidden", "this account is read-only")
			return
		}

		next.ServeHTTP(w, r)
	}))
}

// requireWrite authorises a mutating route for a role-based session or for an
// API token holding the matching write scope. Tokens used to be rejected by
// requireWriter, which made every write:* scope unusable on the routes that
// actually need it.
func (a *API) requireWrite(scope auth.Scope) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
				principal, err := a.auth.AuthenticateAPIToken(r.Context(), strings.TrimSpace(bearer))
				if err == nil {
					if !principal.HasScope(scope) {
						writeError(w, http.StatusForbidden, "forbidden", "token lacks scope "+string(scope))
						return
					}
					next.ServeHTTP(w, r.WithContext(withPrincipal(r.Context(), principal)))

					return
				}
			}

			session, ok := a.authenticate(r)
			if !ok {
				writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
				return
			}
			if !session.Role.CanWrite() {
				writeError(w, http.StatusForbidden, "forbidden", "this account is read-only")
				return
			}
			next.ServeHTTP(w, r.WithContext(withSession(r.Context(), session)))
		})
	}
}

// requireAdmin restricts an endpoint to administrators.
func (a *API) requireAdmin(next http.Handler) http.Handler {
	return a.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, ok := sessionFromContext(r.Context())
		if !ok || !session.Role.CanAdmin() {
			writeError(w, http.StatusForbidden, "forbidden", "administrator role required")
			return
		}

		next.ServeHTTP(w, r)
	}))
}

// authenticate resolves the caller identity. It accepts the bootstrap bearer
// token (only while no local account exists) and the session cookie.
func (a *API) authenticate(r *http.Request) (auth.Session, bool) {
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		if a.auth.ValidateToken(strings.TrimSpace(token)) && a.auth.BootstrapAllowed(r.Context()) {
			return auth.Session{UserID: "bootstrap", Username: "bootstrap-admin", Role: auth.RoleAdmin}, true
		}
	}

	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return auth.Session{}, false
	}

	return a.auth.Session(r.Context(), cookie.Value)
}

// ctxSessionKey carries the authenticated session for authorization checks.
type ctxSessionKey struct{}

// sessionFromContext returns the session attached by requireAuth.
func sessionFromContext(ctx context.Context) (auth.Session, bool) {
	session, ok := ctx.Value(ctxSessionKey{}).(auth.Session)
	return session, ok
}

func (a *API) logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		level := slog.LevelDebug
		if r.Method != http.MethodGet || rec.status >= 400 {
			level = slog.LevelInfo
		}
		a.logger.Log(r.Context(), level, "http request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"bytes", rec.bytes,
			"duration", time.Since(start).Round(time.Millisecond),
		)
	})
}

func (a *API) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// SAMEORIGIN (not DENY) because plugin UIs are served through a
		// same-origin reverse proxy and rendered in a frame; a cross-origin page
		// still cannot frame fleet.
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Referrer-Policy", "same-origin")
		// Browsers ignore this header on plain HTTP, so setting it
		// unconditionally also covers TLS-terminating reverse proxies.
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; font-src 'self' data:; frame-ancestors 'self'")
		next.ServeHTTP(w, r)
	})
}

func (a *API) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				a.logger.Error("panic serving request", "path", r.URL.Path, "panic", recovered)
				writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
			}
		}()

		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

// Unwrap exposes the wrapped writer so http.ResponseController can reach the
// connection to adjust deadlines. Without it every SetReadDeadline /
// SetWriteDeadline call through this wrapper fails with ErrNotSupported, which
// silently capped long uploads and node joins at the global server timeout.
func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// Hijack lets websocket upgrades pass through the logging wrapper.
func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := r.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("statusRecorder: response writer does not support hijacking")
	}

	r.status = http.StatusSwitchingProtocols

	return hijacker.Hijack()
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(data []byte) (int, error) {
	n, err := r.ResponseWriter.Write(data)
	r.bytes += n

	return n, err
}
