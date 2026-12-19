package reload

// The global outbound source-address is read once, when the daemon starts: the
// guarded transports and dialers of running checks cannot change under them. A
// reload that changes it must be rejected like the other restart-only keys.

import (
	"strings"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
)

func TestNonReloadableChangesOutboundSourceAddress(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{Risu: config.Risu{Networking: config.Networking{
			OutboundSourceAddress: "10.8.0.2",
		}}}
	}

	old, next := base(), base()
	next.Risu.Networking.OutboundSourceAddress = "10.9.0.3"

	changes := NonReloadableChanges(old, next)
	if len(changes) != 1 {
		t.Fatalf("NonReloadableChanges = %v, want exactly one change", changes)
	}
	if !strings.Contains(changes[0], "risu.networking.outbound_source_address") {
		t.Errorf("change = %q, want it to name risu.networking.outbound_source_address", changes[0])
	}
	// A source address is internal network detail. The rejection names the field
	// only; unlike the timeout keys it must not print old or new values.
	for _, address := range []string{"10.8.0.2", "10.9.0.3"} {
		if strings.Contains(changes[0], address) {
			t.Errorf("change %q exposes the configured address %q", changes[0], address)
		}
	}
	if want := "risu.networking.outbound_source_address"; changes[0] != want {
		t.Errorf("change = %q, want exactly the field name %q", changes[0], want)
	}

	t.Run("unset to set is also a change", func(t *testing.T) {
		old, next := &config.Config{}, base()
		changes := NonReloadableChanges(old, next)
		if len(changes) != 1 || !strings.Contains(changes[0], "risu.networking.outbound_source_address") {
			t.Fatalf("NonReloadableChanges = %v, want the source-address change", changes)
		}
	})

	t.Run("unrelated change is reloadable", func(t *testing.T) {
		old, next := base(), base()
		next.Risu.Name = "edge-2"
		if changes := NonReloadableChanges(old, next); len(changes) != 0 {
			t.Fatalf("NonReloadableChanges = %v, want none", changes)
		}
	})
}
