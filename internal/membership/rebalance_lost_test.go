package membership

import (
	"fmt"
	"testing"
)

// Found on real daemons: a node was restarted while addresses were being moved back to another
// one. The Coordinator made every move that was left, some 4 seconds each, before it placed
// what the restarted node had held (docs/TEST-PLAN.md #144).
func TestRebalancingStopsWhenAddressesAreLostMeanwhile(t *testing.T) {
	setup := func(t *testing.T) (*HealthChecker, *Member, *int, *func()) {
		var held []string
		for i := range 6 {
			held = append(held, fmt.Sprintf("10.0.0.%d/24", i+1))
		}
		a := newAATestMember("a", "host-a", StatusActive, held[:5])
		b := newAATestMember("b", "host-b", StatusActive, nil)
		c := newAATestMember("c", "host-c", StatusActive, nil)
		d := newAATestMember("d", "host-d", StatusActive, held[5:])
		h, stub := newAPTestChecker("a", a, b, c, d)
		cfg := h.members.Config()
		cfg.Pulse.Mode = "active-active"
		cfg.Groups = map[string][]string{"group1": held}
		canServe(h)
		moves, during := 0, func() {}
		stub.onFailover = func(string, []string) { moves++; during() }
		return h, d, &moves, &during
	}
	pass := func(h *HealthChecker) { h.rebalanceActiveActive(h.members.Members, h.orphanedIPs(h.members.Members)) }

	t.Run("nothing is lost", func(t *testing.T) {
		h, _, moves, _ := setup(t)
		if pass(h); *moves != 2 {
			t.Errorf("%d moves, want 2", *moves)
		}
	})
	t.Run("lost during the first move", func(t *testing.T) {
		h, d, moves, during := setup(t)
		*during = func() { d.SetActiveIPs(nil) }
		if pass(h); *moves != 1 {
			t.Errorf("%d moves, want 1", *moves)
		}
	})
	t.Run("lost while the pass placed another address", func(t *testing.T) {
		h, d, moves, _ := setup(t)
		before := h.orphanedIPs(h.members.Members)
		d.SetActiveIPs(nil)
		if h.rebalanceActiveActive(h.members.Members, before); *moves != 0 {
			t.Errorf("%d moves, want none", *moves)
		}
	})
}

// An address of a group that no node has is never placed. That must not end rebalancing.
func TestAnAddressNobodyCanTakeDoesNotStopRebalancing(t *testing.T) {
	h, stub, _ := newSettledCoordinator(t, "10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24", "10.0.0.4/24")
	h.members.Config().Groups["unassigned"] = []string{"10.0.0.9/24"}
	moves := 0
	stub.onFailover = func(string, []string) { moves++ }
	h.reconcileActiveActive(h.members.Members)
	if moves == 0 {
		t.Error("nothing was moved")
	}
}
