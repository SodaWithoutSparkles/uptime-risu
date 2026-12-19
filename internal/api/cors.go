package api

import (
	"net/http"
	"strings"
)

// CORS is a transport permission, not authorization. A browser blocks a
// cross-origin response from reaching JavaScript unless the server names the
// reader's origin in Access-Control-Allow-Origin; the header says which origins
// a browser may read a response from, and nothing about who may call the API.
// Every route keeps its own authentication and permission checks exactly as
// before, so an allowlisted origin gains no access a same-origin caller would
// not also need.
//
// The allowlist is the exact-normalized `risu.cors_origins` list (§4.5). Matching
// is exact string equality on the Origin header: never a substring or suffix
// match (which would let https://evil.example.com match a listed
// https://example.com, or https://example.com.evil match a suffix test), never
// the literal "null" (an opaque sandboxed or file:// origin, not a site), and
// never "*" (the configuration rejects it, and a wildcard would hand every site
// read access to the API). The comparison therefore never reflects an
// unvalidated header.
//
// A preflight is answered by the middleware itself, before next runs:
//
//   - An OPTIONS request is a browser asking what a cross-origin call would be
//     allowed to send. It carries no credentials, no body and no application
//     data, and it is the browser — not the user — that issues it. Requiring a
//     bearer token on it is impossible in practice: the browser does not attach
//     Authorization to a preflight, so an authenticated preflight would reject
//     every legitimate cross-origin call while still returning a bare status
//     line. The middleware answers it without authentication and without routing
//     to any handler, so no route's existence is revealed: a listed and an
//     unlisted, existing and non-existing /api/ path all receive the same bare
//     204 and the same header set for a given origin. The response includes the
//     allow headers only for an allowlisted origin; an unlisted origin learns
//     that a CORS policy exists, which is not a secret, and nothing else.
//   - The permission decision is still the browser's: with no
//     Access-Control-Allow-Origin for its origin, the preflight "succeeds" as
//     transport but the browser refuses to send the real request. The real
//     request then meets the ordinary authentication and authorization checks,
//     which are untouched.
//
// Every response, preflight or not, carries Vary: Origin, because the response
// body and headers depend on the request's Origin; a shared cache must not reuse
// an allowlisted response for a different origin.

// corsAllowMethods is the method set a cross-origin caller may use. It is the
// union of the API's documented methods: the read routes, the push and silence
// POSTs, and the silence DELETE. OPTIONS itself is listed because the preflight
// method is part of the contract a browser reads back.
const corsAllowMethods = "GET, POST, DELETE, OPTIONS"

// corsAllowHeaders is the request header set a cross-origin caller may send.
// Authorization carries the bearer token of every protected route; Content-Type
// allows the JSON bodies of the POST routes. Nothing else is needed, and
// listing nothing else keeps a site from smuggling arbitrary headers through
// the preflight.
const corsAllowHeaders = "Authorization, Content-Type"

// corsMaxAge is how long a browser may cache a successful preflight, in
// seconds. Ten minutes keeps a long-lived panel from re-preflighting on every
// request while still letting an allowlist reload take effect promptly.
const corsMaxAge = "600"

// withCORS wraps the API surface with the cross-origin transport policy. It
// reads the live configuration per request, so a reload that changes
// risu.cors_origins is observed by the next request without rebuilding the
// server.
//
// It runs outside authz.RequireAuthentication: the preflight path must answer
// before authentication, and the simple-request path only adds response headers
// and then calls next, which still performs the full authentication and
// per-route permission checks for the real request.
func (s *Server) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The response varies with the request's Origin on every path,
		// including the paths that send no CORS headers, because a cache must
		// not serve an allowlisted response to an unlisted origin.
		w.Header().Add("Vary", "Origin")

		origin := r.Header.Get("Origin")
		allowed := s.originAllowed(origin)

		if allowed {
			// Echo the exact configured origin. No
			// Access-Control-Allow-Credentials is set: the API authenticates
			// with a Bearer header, never with a cookie, so a browser never
			// needs credentialed CORS and enabling it would widen the surface
			// for no gain.
			w.Header().Set("Access-Control-Allow-Origin", origin)
		}

		if r.Method == http.MethodOptions && strings.HasPrefix(r.URL.Path, "/api/") {
			// Answered here and never passed on. See the package comment above
			// for why authentication is deliberately not required.
			if allowed {
				w.Header().Set("Access-Control-Allow-Methods", corsAllowMethods)
				w.Header().Set("Access-Control-Allow-Headers", corsAllowHeaders)
				w.Header().Set("Access-Control-Max-Age", corsMaxAge)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// originAllowed reports whether origin is one of the exact configured origins.
// It is nil-safe: no configuration, or an empty list, allows nothing, which is
// the same-origin deployment the field documents as unchanged. An empty Origin
// header never matches.
func (s *Server) originAllowed(origin string) bool {
	if origin == "" {
		return false
	}
	cfg := s.currentConfig()
	if cfg == nil {
		return false
	}
	for _, candidate := range cfg.Risu.CORSOrigins {
		if candidate == origin {
			return true
		}
	}
	return false
}
