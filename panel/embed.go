// Package panel serves the static dashboard (§12) from the daemon binary.
//
// Vite generates panel/dist before the daemon is built. The daemon embeds those
// assets, so one binary and one config file suffice for deployment (§0).
//
// Handler is a plain http.Handler rather than a route on the API's router: the
// panel is not an API resource, it carries no permission check of its own, and
// the API is mounted around it. Handler refuses /api/ so that it can never
// shadow the versioned routes whatever the mount order is.
package panel

import (
	"bytes"
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"
)

// dist is the generated Vite build. `all:` includes the files Vite emits whose
// names begin with a dot or an underscore (asset manifests, for instance),
// which the default embed pattern would silently drop.
//
//go:embed all:dist
var dist embed.FS

// The two names the SPA contract depends on.
const (
	indexFile = "index.html"
	rootDir   = "dist"
	// apiPrefix is the one path prefix the panel never answers. Anything under
	// it belongs to internal/api.
	apiPrefix = "/api/"
)

// handler serves the embedded build.
type handler struct {
	files fs.FS
}

// Handler returns the request handler for the panel.
//
// Routing, in full:
//
//   - `/` and any path that resolves to a file in the build: that file.
//   - any other path: index.html, so a client-side route reloads instead of
//     404ing (the panel has no router today, and this keeps a future one from
//     needing a server change).
//   - `/api/...`: 404, always. The panel must never answer for the API: a
//     fallback to index.html there would turn a missing or denied endpoint into
//     an HTML 200 and hide exactly the failure an operator is looking at.
//   - anything but GET and HEAD: 405.
//
// Caching splits by whether the name is content-addressed: Vite hashes asset
// filenames, so those are immutable and cached for a year, while index.html —
// the only file whose name is stable — is never cached, or a browser would keep
// pointing at a build that no longer exists.
func Handler() http.Handler {
	sub, err := fs.Sub(dist, rootDir)
	if err != nil {
		// Unreachable: the embed directive above fails the build if dist is
		// missing. A handler that cannot serve is still better than a nil one.
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "panel unavailable", http.StatusServiceUnavailable)
		})
	}
	return handler{files: sub}
}

func (h handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	name := r.URL.Path
	if name == "" {
		name = "/"
	}
	// The API keeps every path under /api/, including the bare /api listing: the
	// panel answers none of them, so nothing can shadow the API.
	if name == "/api" || strings.HasPrefix(name, apiPrefix) {
		http.NotFound(w, r)
		return
	}

	clean := strings.TrimPrefix(path.Clean("/"+name), "/")
	if clean == "" || clean == "." {
		h.serveFile(w, r, indexFile)
		return
	}
	if !h.exists(clean) {
		// SPA fallback: an unknown path is a client-side route, not a missing
		// asset the operator should be told about.
		h.serveFile(w, r, indexFile)
		return
	}
	h.serveFile(w, r, clean)
}

func (h handler) exists(name string) bool {
	info, err := fs.Stat(h.files, name)
	return err == nil && !info.IsDir()
}

// serveFile writes one file from the build.
func (h handler) serveFile(w http.ResponseWriter, r *http.Request, name string) {
	data, err := fs.ReadFile(h.files, name)
	if err != nil {
		// The build has no index.html: the binary was produced from an empty
		// dist and cannot serve a panel at all.
		http.Error(w, "panel unavailable", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", contentType(name))
	w.Header().Set("Cache-Control", cacheControl(name))
	// X-Content-Type-Options is per-file (it is about this response's body) and
	// is set here with the other two. The framing/CSP headers are set once for
	// every response in ServeHTTP.
	w.Header().Set("X-Content-Type-Options", "nosniff")

	// A zero modtime tells ServeContent to omit Last-Modified: embedded files
	// carry no build timestamp, and inventing one would make a cache revalidate
	// against a date the release does not have.
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}

// contentSecurityPolicy is the one policy every panel response carries (§12).
//
//   - default-src/script-src 'self': the panel ships its own bundle; no CDN, no
//     inline script. Vite emits the script as a module file, so there is no
//     inline bootstrap to allow.
//   - style-src 'self' 'unsafe-inline': React sets per-row `style` attributes
//     (tree indentation), which CSP treats as inline style.
//   - img-src 'self' data:: the favicon and any icon are files; `data:` stays
//     allowed for small inline images a future build may embed.
//   - connect-src 'self' http: https:: the panel is normally same-origin with
//     the daemon it was served by, but it can also be pointed at another daemon
//     via the server switcher or an absolute `risu.apiBase` (see README). That
//     is supported by design, so any http(s) origin is an allowed connection
//     target; restricting this to 'self' would silently break the switch with
//     nothing but browser-console errors to show for it.
//   - object-src/base-uri 'none', frame-ancestors 'none', form-action 'self':
//     the panel embeds no plugin content, has no <base>, refuses framing, and
//     only ever posts to its own sign-in/acknowledgement endpoints.
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; font-src 'self'; connect-src 'self' http: https:; object-src 'none'; " +
	"base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

// setSecurityHeaders applies the policy to every response the panel produces:
// the shell, the SPA fallback and the hashed assets alike. X-Frame-Options and
// Referrer-Policy repeat, in older spellings, what the CSP already says, because
// a browser that ignores frame-ancestors still honours XFO.
func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

// contentType names the type of one build file explicitly for the extensions
// the panel ships, rather than depending on the host's mime.types, which a
// minimal container may not have.
func contentType(name string) string {
	switch path.Ext(name) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json", ".map":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".ico":
		return "image/x-icon"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".woff2":
		return "font/woff2"
	}
	if byExt := mime.TypeByExtension(path.Ext(name)); byExt != "" {
		return byExt
	}
	return "application/octet-stream"
}

// cacheControl is the caching policy of one file. index.html must never be
// cached: it is what points at the hashed assets, so a stale copy is a stale
// panel. Everything Vite writes into assets/ carries a content hash in its
// name, so it can be cached for a year; anything else is revalidated, because
// guessing long-lived caching for an unhashed name pins a client to a copy that
// a later build has replaced.
func cacheControl(name string) string {
	base := path.Base(name)
	if base == indexFile {
		return "no-cache"
	}
	if strings.HasPrefix(name, "assets/") || hasHashedName(base) {
		return "public, max-age=31536000, immutable"
	}
	return "no-cache"
}

// hasHashedName reports a Vite content hash in a file name, e.g.
// `index-C3sT9kQ2.js`. The pattern is a single dash followed by eight or more
// base64url characters before the extension.
func hasHashedName(base string) bool {
	dot := strings.LastIndex(base, ".")
	if dot < 0 {
		return false
	}
	stem := base[:dot]
	dash := strings.LastIndex(stem, "-")
	if dash < 0 || dash == len(stem)-1 {
		return false
	}
	hash := stem[dash+1:]
	if len(hash) < 8 {
		return false
	}
	for _, r := range hash {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}
