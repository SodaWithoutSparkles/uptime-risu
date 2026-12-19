package authz

import (
	"context"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// revalidateFixtures builds two resolvers that share the credential name
// "alice" but disagree about its policy: aliceViewer grants the root group,
// aliceNarrow grants one monitor inside it. A revalidating caller of the second
// resolver must observe both the new role and the new grant set.
func revalidateResolvers() (wide, narrow *Resolver) {
	wide = NewResolver(ResolverConfig{
		Children: dagChildren(dag()),
		Credentials: []Credential{
			{Name: "alice", Role: RoleOperator, Secret: "tok-alice",
				Grants: []Grant{{Type: GrantGroup, ID: "root"}}},
			{Name: "root", Role: RoleAdmin, Secret: "tok-root"},
		},
	})
	narrow = NewResolver(ResolverConfig{
		Children: dagChildren(dag()),
		Credentials: []Credential{
			{Name: "alice", Role: RoleViewer, Secret: "tok-alice-2",
				Grants: []Grant{{Type: GrantResource, Kind: model.KindMonitor, ID: "root-mon"}}},
		},
	})
	return wide, narrow
}

// TestRevalidateRemoval asserts that a principal captured before a credential
// was removed does not revalidate against the resolver that no longer holds it.
func TestRevalidateRemoval(t *testing.T) {
	wide, _ := revalidateResolvers()
	removed := NewResolver(ResolverConfig{
		Credentials: []Credential{{Name: "root", Role: RoleAdmin, Secret: "tok-root"}},
	})

	stale, ok := wide.Authenticate("tok-alice")
	if !ok || stale.ID != "alice" {
		t.Fatalf("fixture does not authenticate alice: (%+v, %v)", stale, ok)
	}

	// While the ID exists, the resolver's current policy is the answer.
	fresh, ok := wide.Revalidate(stale)
	if !ok || fresh != (Principal{ID: "alice", Name: "alice", Role: RoleOperator}) {
		t.Errorf("Revalidate on the issuing resolver = (%+v, %v), want the operator principal", fresh, ok)
	}

	if got, ok := removed.Revalidate(stale); ok {
		t.Errorf("Revalidate after removal = (%+v, %v), want false", got, ok)
	}
	if stale.Role != RoleOperator || stale.Name != "alice" {
		t.Errorf("Revalidate mutated its input: %+v", stale)
	}
}

// TestRevalidateRoleChange asserts that Revalidate returns the CURRENT role
// while Authorize keeps its contract: it trusts the Principal it is handed, so
// the stale snapshot still authorizes and only the revalidated one does not.
func TestRevalidateRoleChange(t *testing.T) {
	ctx := context.Background()

	// wide: alice is an operator; demoted: the same ID is a viewer.
	wide, demoted := NewResolver(ResolverConfig{
		Credentials: []Credential{{Name: "alice", Role: RoleOperator, Secret: "tok-alice"}},
	}), NewResolver(ResolverConfig{
		Credentials: []Credential{{Name: "alice", Role: RoleViewer, Secret: "tok-alice"}},
	})

	stale, ok := wide.Authenticate("tok-alice")
	if !ok || stale.Role != RoleOperator {
		t.Fatalf("fixture does not authenticate the operator: (%+v, %v)", stale, ok)
	}

	fresh, ok := demoted.Revalidate(stale)
	if !ok {
		t.Fatal("Revalidate reported a present credential as removed")
	}
	if fresh.Role != RoleViewer || fresh.ID != "alice" || fresh.Name != "alice" {
		t.Errorf("Revalidate = %+v, want alice as viewer", fresh)
	}
	if stale.Role != RoleOperator {
		t.Errorf("Revalidate mutated its input role: %+v", stale)
	}

	// Authorize's documented contract is unchanged: it trusts the supplied
	// Principal's role, so the stale operator still passes the route-level
	// acknowledge check and the revalidated viewer does not. That is exactly why
	// a long-lived connection must call Revalidate instead of reusing its
	// context Principal.
	if err := wide.Authorize(ctx, stale, PermIncidentAcknowledge, ResourceRef{}); err != nil {
		t.Errorf("stale operator acknowledge = %v, want nil (Authorize trusts its input)", err)
	}
	if err := demoted.Authorize(ctx, fresh, PermIncidentAcknowledge, ResourceRef{}); err == nil {
		t.Error("revalidated viewer acknowledge was allowed")
	}
}

// TestRevalidateGrantChangeScope asserts that Scope answers from the resolver
// that is asked, so a revalidated principal sees the swapped-in grant set.
func TestRevalidateGrantChangeScope(t *testing.T) {
	ctx := context.Background()
	wide, narrow := revalidateResolvers()

	stale, ok := wide.Authenticate("tok-alice")
	if !ok {
		t.Fatal("fixture does not authenticate alice")
	}

	before, err := wide.Scope(ctx, stale)
	if err != nil {
		t.Fatalf("Scope before: %v", err)
	}
	if !before.Contains(model.KindMonitor, "deep-mon") {
		t.Fatalf("scope before the change does not contain the granted descendant deep-mon: %+v", before)
	}
	// Removing the group grant removes the descendants: proves the change is a
	// grant change, not just a role change.
	if !before.Contains(model.KindMonitor, "root-mon") {
		t.Fatalf("scope before the change does not contain root-mon: %+v", before)
	}

	fresh, ok := narrow.Revalidate(stale)
	if !ok {
		t.Fatal("Revalidate reported the still-present credential as removed")
	}
	after, err := narrow.Scope(ctx, fresh)
	if err != nil {
		t.Fatalf("Scope after: %v", err)
	}
	if !after.Contains(model.KindMonitor, "root-mon") {
		t.Errorf("scope after the change lost the new monitor grant: %+v", after)
	}
	if after.Contains(model.KindMonitor, "deep-mon") {
		t.Errorf("scope after the change still contains the removed group descendant: %+v", after)
	}
	if after.StatusOnly {
		t.Errorf("revalidated viewer scope is status-only: %+v", after)
	}
}

// TestSwapperRevalidate asserts that Swapper answers from the resolver that is
// current at call time, and fails closed with no resolver.
func TestSwapperRevalidate(t *testing.T) {
	ctx := context.Background()
	wide, narrow := revalidateResolvers()
	s := NewSwapper(wide)

	stale, ok := s.Authenticate("tok-alice")
	if !ok || stale.Role != RoleOperator {
		t.Fatalf("swapper fixture does not authenticate the operator: (%+v, %v)", stale, ok)
	}
	if fresh, ok := s.Revalidate(stale); !ok || fresh.Role != RoleOperator {
		t.Errorf("Revalidate before swap = (%+v, %v), want the operator", fresh, ok)
	}

	// Swap to a resolver with the same ID and different policy: the SAME
	// principal revalidates true with the new role, without reconnecting.
	s.Swap(narrow)
	fresh, ok := s.Revalidate(stale)
	if !ok {
		t.Error("after swap: Revalidate reported a present credential as removed")
	}
	if fresh.Role != RoleViewer {
		t.Errorf("after swap: Revalidate role = %q, want %q", fresh.Role, RoleViewer)
	}
	if sc, err := narrow.Scope(ctx, fresh); err != nil || !sc.Contains(model.KindMonitor, "root-mon") {
		t.Error("after swap: the revalidated principal does not see the new grant")
	}

	// Swap to a resolver without the ID: the open stream's principal is now
	// unknown, so the next heartbeat must stop.
	s.Swap(NewResolver(ResolverConfig{
		Credentials: []Credential{{Name: "other", Role: RoleAdmin, Secret: "tok-other"}},
	}))
	if p, ok := s.Revalidate(stale); ok {
		t.Errorf("after revoking swap: Revalidate = (%+v, %v), want false", p, ok)
	}

	// No resolver installed, in every way a Swapper can have none.
	for name, swapper := range map[string]*Swapper{
		"swapped to nil": func() *Swapper { s := NewSwapper(wide); s.Swap(nil); return s }(),
		"new with nil":   NewSwapper(nil),
		"zero value":     {},
	} {
		t.Run(name, func(t *testing.T) {
			if p, ok := swapper.Revalidate(stale); ok {
				t.Errorf("Revalidate with no resolver = (%+v, %v), want false", p, ok)
			}
			if _, ok := swapper.Revalidate(Principal{}); ok {
				t.Error("Revalidate of the zero Principal with no resolver = true")
			}
		})
	}

	var nilSwapper *Swapper
	if p, ok := nilSwapper.Revalidate(stale); ok {
		t.Errorf("nil *Swapper.Revalidate = (%+v, %v), want false", p, ok)
	}
}

// TestAllowAllRevalidate asserts the permissive implementation never expires a
// principal, which keeps devserver and tests free of revalidation noise.
func TestAllowAllRevalidate(t *testing.T) {
	var a AllowAll
	for _, p := range []Principal{
		{ID: "dev", Name: "dev", Role: RoleAdmin},
		{},
	} {
		got, ok := a.Revalidate(p)
		if !ok {
			t.Errorf("AllowAll.Revalidate(%+v) reported removal", p)
		}
		if got != p {
			t.Errorf("AllowAll.Revalidate(%+v) = %+v, want the input unchanged", p, got)
		}
	}
}

// TestRevalidateEdgeCases covers the fail-closed inputs: no resolver, no ID,
// unknown ID, and a credential the resolver itself cannot authenticate.
func TestRevalidateEdgeCases(t *testing.T) {
	wide, _ := revalidateResolvers()
	for name, tc := range map[string]struct {
		r *Resolver
		p Principal
	}{
		"nil resolver":                {nil, Principal{ID: "alice", Role: RoleAdmin}},
		"nil resolver zero principal": {nil, Principal{}},
		"empty id":                    {wide, Principal{Role: RoleAdmin}},
		"unknown id":                  {wide, Principal{ID: "ghost", Role: RoleAdmin}},
		"empty secret": {NewResolver(ResolverConfig{Credentials: []Credential{
			{Name: "alice", Role: RoleAdmin},
		}}), Principal{ID: "alice", Role: RoleAdmin}},
	} {
		t.Run(name, func(t *testing.T) {
			if p, ok := tc.r.Revalidate(tc.p); ok {
				t.Errorf("Revalidate = (%+v, %v), want false", p, ok)
			}
		})
	}
	if _, ok := (*Resolver)(nil).Revalidate(Principal{ID: "alice"}); ok {
		t.Error("nil *Resolver revalidated a principal")
	}
}
