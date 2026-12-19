package authz

import (
	"context"
	"fmt"
	"sync/atomic"
)

// Swapper holds the live Resolver behind an atomic pointer. Phase 6 constructs
// the resolver once; Phase 7's SIGHUP reload builds a new Resolver and calls
// Swap, so revocation applies without changing API wiring (§11.6, D25).
//
// The zero value is usable and fails closed: Load returns nil, Authenticate
// rejects every token, Authorize denies, Scope is empty, and Revalidate reports
// false. Methods are safe for concurrent use.
type Swapper struct {
	current atomic.Pointer[Resolver]
}

// NewSwapper returns a Swapper holding r. r may be nil, in which case every
// request fails closed until Swap installs a resolver.
func NewSwapper(r *Resolver) *Swapper {
	s := &Swapper{}
	s.current.Store(r)
	return s
}

// Load returns the current resolver, or nil when none is installed.
func (s *Swapper) Load() *Resolver {
	if s == nil {
		return nil
	}
	return s.current.Load()
}

// Swap installs r as the live resolver. Installing nil disables all access until
// a resolver is swapped in again.
func (s *Swapper) Swap(r *Resolver) {
	if s == nil {
		return
	}
	s.current.Store(r)
}

// Authenticate delegates to the current resolver. A nil resolver rejects the
// token (401 at the middleware), never authenticating a caller.
func (s *Swapper) Authenticate(token string) (Principal, bool) {
	r := s.Load()
	if r == nil {
		return Principal{}, false
	}
	return r.Authenticate(token)
}

// Authorize delegates to the current resolver. With no resolver installed the
// answer is denial; a reserved permission stays a programming error.
func (s *Swapper) Authorize(ctx context.Context, p Principal, perm Permission, res ResourceRef) error {
	r := s.Load()
	if r == nil {
		if Reserved(perm) {
			return fmt.Errorf("%w: %s", ErrReservedPermission, perm)
		}
		return fmt.Errorf("%w: %s", ErrDenied, perm)
	}
	return r.Authorize(ctx, p, perm, res)
}

// Scope delegates to the current resolver. With no resolver installed the scope
// is empty, so a projection shows nothing.
func (s *Swapper) Scope(ctx context.Context, p Principal) (Scope, error) {
	r := s.Load()
	if r == nil {
		return Scope{}, nil
	}
	return r.Scope(ctx, p)
}

// Revalidate delegates to the current resolver, so a swap changes the answer
// on the next heartbeat of an already-open stream. With no resolver installed
// (nil, zero Swapper, or swapped to nil) no credential exists and the answer is
// false, which closes the stream rather than keeping it alive.
func (s *Swapper) Revalidate(p Principal) (Principal, bool) {
	r := s.Load()
	if r == nil {
		return Principal{}, false
	}
	return r.Revalidate(p)
}

var (
	_ Authenticator = (*Swapper)(nil)
	_ Authorizer    = (*Swapper)(nil)
	_ Validator     = (*Swapper)(nil)
)
