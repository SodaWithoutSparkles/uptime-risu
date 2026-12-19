package authz

import (
	"context"
	"net/http"
	"strings"
)

// Authenticator validates a bearer token and returns the principal it belongs
// to. It must not log, echo or otherwise disclose the token. An empty token is
// supplied when the request carried none; an implementation may accept it only
// if it really means "anonymous".
type Authenticator interface {
	Authenticate(token string) (Principal, bool)
}

// principalKey is the context key for Principal. An unexported struct type
// keeps another package from colliding with it.
type principalKey struct{}

// WithPrincipal returns ctx carrying p as the authenticated caller.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the authenticated caller stored in ctx. ok is false
// when the request did not pass RequireAuthentication; callers must then treat
// the zero Principal as unauthenticated and denied, which is what Router does.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// eventsPath is the one route where a query token is accepted: EventSource
// cannot set an Authorization header (§10.3, §11.5).
const eventsPath = "/api/v1/events"

// RequireAuthentication wraps next with bearer extraction and token validation.
//
// The token comes from Authorization: Bearer <token>. On GET /api/v1/events
// (matched by path, since the handler is mounted with the method pattern) an
// access_token query parameter is used when the Authorization header is absent.
// A present header always wins: a malformed or unknown header token is a 401
// even if the query carries a valid one, so a caller cannot silently downgrade
// to the weaker transport.
//
// Missing or unknown token: 401 with WWW-Authenticate: Bearer realm="risu" and
// body "unauthorized\n". This middleware never writes 403; an authenticated
// caller that lacks permission is rejected later by Router with 403.
func RequireAuthentication(a Authenticator, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a == nil {
			// No authenticator can only fail closed. A panic here would be a
			// startup-time defect, but the middleware has no constructor to
			// fail in, so deny instead of serving an unauthenticated request.
			unauthorized(w)
			return
		}
		token := requestToken(r)
		p, ok := a.Authenticate(token)
		if !ok {
			unauthorized(w)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
	})
}

// requestToken extracts the bearer token, preferring the header. It returns an
// empty token when neither transport supplied a usable one; the Authenticator
// decides whether that authenticates.
func requestToken(r *http.Request) string {
	// Presence matters, not just a non-empty value: an Authorization header
	// that is present but unusable must not fall back to the query token.
	if values := r.Header.Values("Authorization"); len(values) > 0 {
		scheme, value, ok := strings.Cut(values[0], " ")
		if !ok || !strings.EqualFold(scheme, "bearer") {
			return ""
		}
		return strings.TrimSpace(value)
	}
	if r.URL.Path == eventsPath {
		return r.URL.Query().Get("access_token")
	}
	return ""
}

// unauthorized writes the frozen 401 response of §11.6: a challenge and a
// generic body that discloses neither the token nor the route's permissions.
func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="risu"`)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}
