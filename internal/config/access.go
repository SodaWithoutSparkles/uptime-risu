package config

import (
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"gopkg.in/yaml.v3"
)

const (
	// DefaultPublicStatusCacheTTL is how long GET /api/v1/status/history reuses
	// a cached bulk response when access.public_status_cache_ttl is omitted.
	DefaultPublicStatusCacheTTL = 30 * time.Second
	// MaxPublicStatusCacheTTL bounds access.public_status_cache_ttl.
	MaxPublicStatusCacheTTL = time.Hour
)

// Access is the resolved `access:` block (§11, §16 Phase 6).
//
// The zero value is the fail-closed configuration: no tokens and no public
// status, so every protected route answers 401 and the anonymous status route
// is 404 (§11.1, §12.1). A configuration that omits `access:` resolves to
// exactly this, which is why this block is a value rather than a pointer: there
// is no "absent" state to distinguish from "deny everything".
type Access struct {
	// PublicStatus exposes the anonymous status document. Default false: a
	// public view is opt-in (§12.1).
	PublicStatus bool
	// PublicStatusCacheTTL is how long the bulk public history response is
	// cached in memory. Defaults to DefaultPublicStatusCacheTTL; 0 disables it.
	PublicStatusCacheTTL time.Duration
	// Tokens are the configured credentials in configuration order.
	Tokens []Token
}

// SecretSource names where a Token's secret came from. It is carried on the
// resolved token so a configuration renderer can say `token: <redacted>` or
// repeat the non-secret `token_file`/`token_env` reference without inventing a
// value that was never configured (§11.1, `risu config show`).
type SecretSource string

const (
	// SecretSourceLiteral is a secret written in the configuration as `token:`.
	SecretSourceLiteral SecretSource = "literal"
	// SecretSourceFile is a secret read once from `token_file:`.
	SecretSourceFile SecretSource = "file"
	// SecretSourceEnv is a secret read from `token_env:`.
	SecretSourceEnv SecretSource = "env"
)

// Token is one resolved access credential (§11.1).
//
// Secret is the resolved bearer token: the literal `token`, the contents of
// `token_file`, or `token_env`'s value. It lives in memory only. The field's
// yaml/json tags hide it from both encoders, and nothing in this package
// serialises a Token; a renderer that shows configuration must omit the field
// explicitly (`risu config show` redacts it, §14.2). Never log it, never echo
// it in a diagnostic, and never put it in an API response.
type Token struct {
	// Name is the unique, stable identity of the credential. Diagnostic
	// Resource and the resolver's Principal.ID use it.
	Name string
	// Role is one of the four built-in roles (authz.RoleAdmin, RoleOperator,
	// RoleViewer, RoleStatusOnly). Roles are permission presets; they confer
	// no resources on their own (§11.3).
	Role authz.Role
	// Secret is the resolved bearer token. See the type comment: memory only.
	// The tags are the enforcement, not just documentation: encoding/json and
	// yaml.v3 skip the field, so no caller can serialise a credential by
	// marshalling a Token.
	Secret string `json:"-" yaml:"-"`
	// Source records which of token/token_file/token_env produced Secret, so a
	// renderer can redact without inventing a source.
	Source SecretSource
	// SecretFile is the configured `token_file` path when Source is
	// SecretSourceFile, and empty otherwise. A path is not a secret.
	SecretFile string
	// SecretEnv is the configured `token_env` variable name when Source is
	// SecretSourceEnv, and empty otherwise. A variable name is not a secret.
	SecretEnv string
	// Grants are the resource scopes this credential may see. A group grant
	// covers the group and every descendant; a direct resource grant covers
	// exactly one monitor or group (§11.4). Non-admin tokens require at least
	// one; admin tokens must have none.
	Grants []Grant
}

// Grant is one resolved resource scope of a Token (§11.4).
//
// Type selects the semantics: authz.GrantGroup covers the group named by ID and
// every descendant; authz.GrantResource covers exactly the resource named by
// Kind and ID. Kind is empty for a group grant (the kind is implied by the
// type) and is model.KindGroup or model.KindMonitor for a resource grant.
type Grant struct {
	// Type is authz.GrantGroup or authz.GrantResource.
	Type authz.GrantType
	// Kind is model.KindGroup or model.KindMonitor for a resource grant, and
	// empty for a group grant.
	Kind model.ResourceKind
	// ID is the stable id of the granted group or monitor.
	ID string
}

// rawAccess is the YAML shape of `access:` before resolution (§11.1).
type rawAccess struct {
	// PublicStatus is a pointer so an omitted key keeps the false default while
	// an explicit false stays indistinguishable from it (both mean "off").
	PublicStatus         *bool       `yaml:"public_status"`
	PublicStatusCacheTTL yaml.Node   `yaml:"public_status_cache_ttl"`
	Tokens               []*rawToken `yaml:"tokens"`

	src  *yaml.Node
	file string
}

// rawToken is one entry of `access.tokens:` (§11.1).
//
// The three secret sources are pointers so that "key absent" is distinct from
// "key present but empty": an explicitly empty `token: ""` is a malformed
// credential, not a missing one. Exactly one may be present.
type rawToken struct {
	Name      string      `yaml:"name"`
	Role      string      `yaml:"role"`
	Token     *string     `yaml:"token"`
	TokenFile *string     `yaml:"token_file"`
	TokenEnv  *string     `yaml:"token_env"`
	Grants    []*rawGrant `yaml:"grants"`

	src *yaml.Node
}

// rawGrant is one entry of a token's `grants:` (§11.4).
//
// Type is required and one of group|resource. A group grant names a configured
// group and must not set kind; a resource grant names exactly one monitor or
// group and requires kind. ID is required either way.
type rawGrant struct {
	Type string `yaml:"type"`
	Kind string `yaml:"kind"`
	ID   string `yaml:"id"`

	src *yaml.Node
}

// mergeAccess applies §2.3 to `access:`: the scalar key from a later file
// overrides the earlier one and the token sequence appends in file order. A
// later file cannot contribute fields to an existing token; two tokens sharing
// a name are a duplicate name, not a merge.
func mergeAccess(l *loader, dst, src *rawAccess) {
	if src.PublicStatus != nil {
		dst.PublicStatus = src.PublicStatus
	}
	if present(&src.PublicStatusCacheTTL) {
		dst.PublicStatusCacheTTL = src.PublicStatusCacheTTL
		l.noteSource(&dst.PublicStatusCacheTTL, src.file)
	}
	dst.Tokens = append(dst.Tokens, src.Tokens...)
}

// resolveAccess resolves `access:` (§11.1). It always returns a value: an absent
// section is the zero Access, which is fail-closed.
//
// Secret resolution happens here, at load, so that a credential that cannot be
// used is a structural error rejecting the whole configuration rather than a
// surprise at request time: a reload must not apply with a silently unusable
// token (§11.1). Monitors and groups must already be resolved; a grant is
// checked against them.
func (l *loader) resolveAccess(monitors map[string]*Monitor, groups map[string]*Group) Access {
	a := Access{PublicStatusCacheTTL: DefaultPublicStatusCacheTTL}
	raw := l.raw.Access
	if raw == nil {
		return a
	}
	if raw.PublicStatus != nil {
		a.PublicStatus = *raw.PublicStatus
	}
	if present(&raw.PublicStatusCacheTTL) {
		r := refIn(&raw.PublicStatusCacheTTL, "access.public_status_cache_ttl", "", raw.file)
		if d, ok := l.duration(&raw.PublicStatusCacheTTL, r, "public_status_cache_ttl"); ok {
			if d < 0 || d > MaxPublicStatusCacheTTL {
				l.errAt(ErrInvalidValue, r,
					"public_status_cache_ttl must be between 0 and %s, got %s; use 0 to disable caching",
					MaxPublicStatusCacheTTL, d)
			} else {
				a.PublicStatusCacheTTL = d
			}
		}
	}

	seen := make(map[string]bool, len(raw.Tokens))
	for i, rt := range raw.Tokens {
		path := fmt.Sprintf("access.tokens[%d]", i)
		if rt == nil {
			l.errAt(ErrInvalidValue, fieldRef{path: path}, "access.tokens[%d] must be a mapping", i)
			continue
		}

		tok := Token{Name: rt.Name}
		switch {
		case rt.Name == "":
			l.errAt(ErrInvalidValue, ref(rt.src, path+".name", "", "name"),
				"token name is required: it is the stable identity of the credential (§11.1)")
		case seen[rt.Name]:
			l.errAt(ErrAccessDuplicateToken, ref(rt.src, path+".name", rt.Name, "name"),
				"duplicate token name %q; names identify credentials, so two tokens may not share one (§11.1)", rt.Name)
		default:
			seen[rt.Name] = true
		}

		tok.Role = l.resolveTokenRole(rt, path, rt.Name)
		tok.Grants = l.resolveGrants(rt, path, rt.Name, tok.Role, monitors, groups)
		l.resolveSecret(&tok, rt, path)
		l.checkSecretLength(&tok, rt, path)
		a.Tokens = append(a.Tokens, tok)
	}
	return a
}

// resolveTokenRole reads the role name and validates it against the four
// built-in roles (§11.3). An unknown role is a structural error: defaulting it
// would silently grant or deny something the operator did not ask for.
func (l *loader) resolveTokenRole(rt *rawToken, path, name string) authz.Role {
	r := authz.Role(rt.Role)
	switch r {
	case authz.RoleAdmin, authz.RoleOperator, authz.RoleViewer, authz.RoleStatusOnly:
		return r
	}
	if rt.Role == "" {
		l.errAt(ErrAccessUnknownRole, ref(rt.src, path+".role", name, "role"),
			"token role is required; supported roles are admin, operator, viewer and status-only (§11.3)")
		return ""
	}
	l.errAt(ErrAccessUnknownRole, ref(rt.src, path+".role", name, "role"),
		"unknown token role %q; supported roles are admin, operator, viewer and status-only (§11.3)", rt.Role)
	return ""
}

// resolveGrants validates a token's resource scopes (§11.3, §11.4).
//
// Admin holds every resource by role, so a grant on an admin token is a
// contradiction reported once, without validating the grants further: they can
// have no effect either way. Every other role is scoped by its grants, so an
// empty list would authenticate a credential that can see nothing.
func (l *loader) resolveGrants(rt *rawToken, path, name string, role authz.Role, monitors map[string]*Monitor, groups map[string]*Group) []Grant {
	if role == authz.RoleAdmin {
		if len(rt.Grants) > 0 {
			l.errAt(ErrAccessGrantsForAdmin, ref(rt.src, path+".grants", name, "grants"),
				"token %q is an admin and already sees every resource, so grants are forbidden on it; remove them (§11.3)", name)
		}
		return nil
	}
	if role == "" {
		// The role is already reported; validating scopes against an unknown
		// role would add noise, not information.
		return nil
	}
	if len(rt.Grants) == 0 {
		l.errAt(ErrInvalidValue, ref(rt.src, path+".grants", name, "grants"),
			"token %q has role %q, which is scoped by its grants; at least one grant is required (§11.3)", name, role)
		return nil
	}

	out := make([]Grant, 0, len(rt.Grants))
	seen := make(map[Grant]bool, len(rt.Grants))
	for _, rg := range rt.Grants {
		if rg == nil {
			l.errAt(ErrInvalidValue, ref(rt.src, path+".grants", name, "grants"),
				"each grant must be a mapping of type and id (§11.4)")
			continue
		}

		var grantType authz.GrantType
		switch rg.Type {
		case string(authz.GrantGroup):
			grantType = authz.GrantGroup
		case string(authz.GrantResource):
			grantType = authz.GrantResource
		case "":
			l.errAt(ErrAccessInvalidGrant, ref(rg.src, path+".grants", name, "type"),
				"grant type is required: group (the group and its descendants) or resource (one monitor or group) (§11.4)")
			continue
		default:
			l.errAt(ErrAccessInvalidGrant, ref(rg.src, path+".grants", name, "type"),
				"unknown grant type %q; supported types are group and resource (§11.4)", rg.Type)
			continue
		}

		g := Grant{Type: grantType, ID: rg.ID}
		if grantType == authz.GrantGroup {
			// The group type implies the resource kind. A kind here would read
			// as "a group grant that names a monitor", which is a contradiction,
			// not a synonym: one group only is type: resource, kind: group.
			if rg.Kind != "" {
				l.errAt(ErrAccessInvalidGrant, ref(rg.src, path+".grants", name, "kind"),
					"a group grant must not set kind: it always descends from a group; use type: resource, kind: group to grant one group without its descendants (§11.4)")
				continue
			}
		} else {
			switch rg.Kind {
			case string(model.KindGroup):
				g.Kind = model.KindGroup
			case string(model.KindMonitor):
				g.Kind = model.KindMonitor
			case "":
				l.errAt(ErrAccessInvalidGrant, ref(rg.src, path+".grants", name, "kind"),
					"a resource grant requires kind: monitor or group, naming the kind of the one resource it covers (§11.4)")
				continue
			default:
				l.errAt(ErrAccessUnknownResource, ref(rg.src, path+".grants", name, "kind"),
					"unknown grant kind %q; supported kinds are group and monitor (§11.4)", rg.Kind)
				continue
			}
		}

		kind := g.Kind
		if grantType == authz.GrantGroup {
			kind = model.KindGroup
		}
		gr := ref(rg.src, path+".grants", name, "id")
		if rg.ID == "" {
			l.errAt(ErrAccessUnknownResource, gr, "grant %s requires an id naming a declared %s (§11.4)", grantType, kind)
			continue
		}

		if seen[g] {
			l.errAt(ErrAccessDuplicateGrant, gr, "duplicate grant (type %s, id %q); the same scope listed twice grants nothing extra (§11.4)", grantType, rg.ID)
			continue
		}
		seen[g] = true

		if !grantExists(kind, g.ID, monitors, groups) {
			other := "monitor"
			if kind == model.KindGroup {
				other = "group"
			}
			if monitors[g.ID] != nil || groups[g.ID] != nil {
				l.errAt(ErrAccessUnknownResource, gr,
					"grant names %q as %s, but no %s declares that id (it is a %s) (§11.4)", g.ID, kind, kind, other)
			} else {
				l.errAt(ErrAccessUnknownResource, gr, "unknown resource %q in a %s grant: no %s declares that id (§11.4)", g.ID, kind, kind)
			}
			continue
		}
		out = append(out, g)
	}
	return out
}

// grantExists reports whether a grant names a declared resource of the matching
// kind. Monitors and groups share one id space, so the kind check matters: a
// group grant naming a monitor is a mistake, not a synonym. A group grant always
// checks the group namespace because its kind is implied by the type.
func grantExists(kind model.ResourceKind, id string, monitors map[string]*Monitor, groups map[string]*Group) bool {
	if kind == model.KindGroup {
		return groups[id] != nil
	}
	return monitors[id] != nil
}

// resolveSecret resolves the token's one secret source (§11.1) into tok,
// recording which source produced it and the non-secret file path or variable
// name so a renderer can redact without inventing a value.
//
// `token` is taken verbatim, so a value with leading or trailing whitespace is
// rejected: bearer extraction trims it, and a stored credential that can never
// match is a structural error, not a surprise at request time. `token_file` is
// read once and loses a single trailing newline (the newline an editor or
// `echo` leaves behind); `token_env` is read from the process environment and
// trimmed. A missing, unreadable or empty source, and zero or several sources,
// are structural errors: none of them yields a credential the daemon could
// authenticate with, and a reload must not apply a token that silently never
// matches. The resolved value stays in memory and is never quoted into a
// message.
func (l *loader) resolveSecret(tok *Token, rt *rawToken, path string) {
	name := tok.Name
	sources := 0
	for _, set := range []bool{rt.Token != nil, rt.TokenFile != nil, rt.TokenEnv != nil} {
		if set {
			sources++
		}
	}
	switch sources {
	case 1:
	case 0:
		l.errAt(ErrAccessSecretInvalid, fieldRef{path: path, resource: name, node: rt.src},
			"token %q has no secret: exactly one of token, token_file or token_env is required (§11.1)", name)
		return
	default:
		l.errAt(ErrAccessSecretInvalid, fieldRef{path: path, resource: name, node: rt.src},
			"token %q declares more than one of token, token_file and token_env; exactly one is required (§11.1)", name)
		return
	}

	switch {
	case rt.Token != nil:
		r := ref(rt.src, path+".token", name, "token")
		if *rt.Token == "" {
			l.errAt(ErrAccessSecretInvalid, r,
				"token %q has an empty token value; a credential needs a non-empty secret (§11.1)", name)
			return
		}
		if *rt.Token != strings.TrimSpace(*rt.Token) {
			l.errAt(ErrAccessSecretInvalid, r,
				"token %q has leading or trailing whitespace in its token value; bearer extraction trims whitespace, so this credential could never match (§11.1)", name)
			return
		}
		tok.Secret = *rt.Token
		tok.Source = SecretSourceLiteral

	case rt.TokenFile != nil:
		r := ref(rt.src, path+".token_file", name, "token_file")
		if *rt.TokenFile == "" {
			l.errAt(ErrAccessSecretInvalid, r, "token %q has an empty token_file path (§11.1)", name)
			return
		}
		data, err := os.ReadFile(*rt.TokenFile)
		if err != nil {
			l.errAt(ErrAccessSecretInvalid, r, "token %q: cannot read token_file: %v (§11.1)", name, err)
			return
		}
		secret := trimOneTrailingNewline(string(data))
		if secret == "" {
			l.errAt(ErrAccessSecretInvalid, r, "token %q: token_file is empty after trimming one trailing newline; a credential needs a non-empty secret (§11.1)", name)
			return
		}
		tok.Secret = secret
		tok.Source = SecretSourceFile
		tok.SecretFile = *rt.TokenFile

	default: // rt.TokenEnv != nil
		r := ref(rt.src, path+".token_env", name, "token_env")
		if *rt.TokenEnv == "" {
			l.errAt(ErrAccessSecretInvalid, r, "token %q has an empty token_env name (§11.1)", name)
			return
		}
		secret, ok := os.LookupEnv(*rt.TokenEnv)
		if !ok {
			l.errAt(ErrAccessSecretInvalid, r,
				"token %q: environment variable %s is not set; a credential needs a non-empty secret (§11.1)", name, *rt.TokenEnv)
			return
		}
		secret = strings.TrimSpace(secret)
		if secret == "" {
			l.errAt(ErrAccessSecretInvalid, r,
				"token %q: environment variable %s is empty or whitespace; a credential needs a non-empty secret (§11.1)", name, *rt.TokenEnv)
			return
		}
		tok.Secret = secret
		tok.Source = SecretSourceEnv
		tok.SecretEnv = *rt.TokenEnv
	}
}

// checkSecretLength enforces the MinTokenLength floor on a principal's resolved
// secret (§11.1). A bearer token is the whole credential, so a short one is
// brute-forceable by anything that can reach the API. The floor applies to every
// source: a literal `token`, the contents of `token_file`, and the value of
// `token_env`.
//
// The diagnostic names the principal and, for a file or environment source, the
// path that was read or the variable that was consulted; it never quotes the
// secret. It runs only when a secret was resolved, so a missing or unreadable
// source reports that problem alone instead of a length error about the empty
// string it left behind.
func (l *loader) checkSecretLength(tok *Token, rt *rawToken, path string) {
	if tok.Secret == "" {
		return
	}
	n := utf8.RuneCountInString(tok.Secret)
	if n >= MinTokenLength {
		return
	}
	switch tok.Source {
	case SecretSourceFile:
		l.errAt(ErrAccessTokenShort, ref(rt.src, path+".token_file", tok.Name, "token_file"),
			"token %q: token_file %s holds a %d-character secret; it must be at least %d characters so the credential cannot be brute-forced (§11.1)",
			tok.Name, tok.SecretFile, n, MinTokenLength)
	case SecretSourceEnv:
		l.errAt(ErrAccessTokenShort, ref(rt.src, path+".token_env", tok.Name, "token_env"),
			"token %q: environment variable %s holds a %d-character secret; it must be at least %d characters so the credential cannot be brute-forced (§11.1)",
			tok.Name, tok.SecretEnv, n, MinTokenLength)
	default:
		l.errAt(ErrAccessTokenShort, ref(rt.src, path+".token", tok.Name, "token"),
			"token %q is %d characters; it must be at least %d characters so the credential cannot be brute-forced (§11.1)",
			tok.Name, n, MinTokenLength)
	}
}

// trimOneTrailingNewline removes exactly one trailing "\r\n" or "\n", the line
// ending a file is likely to carry. It removes one and no more: a secret that
// genuinely ends in whitespace keeps everything but that one line ending.
func trimOneTrailingNewline(s string) string {
	if v, ok := strings.CutSuffix(s, "\r\n"); ok {
		return v
	}
	return strings.TrimSuffix(s, "\n")
}

// AuthzResolverConfig converts the resolved configuration into the immutable
// input of authz.NewResolver (§11.5, §16 Phase 6). It is the boundary between
// "what the operator configured" and "what the resolver enforces": the resolver
// never sees this package's types, and config never holds a live resolver.
//
// The method is nil-safe so a caller can build it from a Load that produced no
// configuration (an invalid file still reaches this code path): a nil *Config
// yields the empty resolver config, which denies every token and disables the
// public view.
//
// Children exposes the configured DAG as group id → direct members. Every
// member is included, disabled ones too: the resolver expands a group grant
// over the whole descendant set, and grant scope is not an evaluation question
// (§11.4). The returned function is safe to call concurrently and returns nil
// for a non-group kind or an unknown id, which means "grants do not expand".
//
// Published is the set of monitors and groups whose `published` flag is true;
// an anonymous or status-only projection may only show those (§12.1). An empty
// set is nil, the zero ResolverConfig.
func (c *Config) AuthzResolverConfig() authz.ResolverConfig {
	var rc authz.ResolverConfig
	if c == nil {
		return rc
	}

	rc.PublicStatus = c.Access.PublicStatus
	if len(c.Access.Tokens) > 0 {
		rc.Credentials = make([]authz.Credential, 0, len(c.Access.Tokens))
		for _, t := range c.Access.Tokens {
			cred := authz.Credential{Name: t.Name, Role: t.Role, Secret: t.Secret}
			if len(t.Grants) > 0 {
				cred.Grants = make([]authz.Grant, 0, len(t.Grants))
				for _, g := range t.Grants {
					cred.Grants = append(cred.Grants, authz.Grant{Type: g.Type, Kind: g.Kind, ID: g.ID})
				}
			}
			rc.Credentials = append(rc.Credentials, cred)
		}
	}

	children := make(map[string][]authz.ResourceRef, len(c.Groups))
	for _, g := range c.Groups {
		if g == nil || g.ID == "" {
			continue
		}
		refs := make([]authz.ResourceRef, 0, len(g.Members))
		for _, m := range g.Members {
			refs = append(refs, authz.ResourceRef{Kind: m.Kind, ID: m.ID})
		}
		children[g.ID] = refs
	}
	rc.Children = func(kind model.ResourceKind, id string) []authz.ResourceRef {
		if kind != model.KindGroup {
			return nil
		}
		return children[id]
	}

	published := make(map[authz.ResourceRef]bool)
	for _, m := range c.Monitors {
		if m != nil && m.Published {
			published[authz.ResourceRef{Kind: model.KindMonitor, ID: m.ID}] = true
		}
	}
	for _, g := range c.Groups {
		if g != nil && g.Published {
			published[authz.ResourceRef{Kind: model.KindGroup, ID: g.ID}] = true
		}
	}
	if len(published) > 0 {
		rc.Published = published
	}
	return rc
}
