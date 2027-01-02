package membership

import (
	"slices"
	"testing"
	"time"
)

// newSettledCoordinator is node-a, past its grace period, with node-b holding held.
func newSettledCoordinator(t *testing.T, held ...string) (h *HealthChecker, stub *stubServer, b *Member) {
	t.Helper()
	a := newAATestMember("node-a", "host-a", StatusActive, nil)
	b = newAATestMember("node-b", "host-b", StatusActive, held)
	h, stub = newAPTestChecker("node-a", a, b)
	h.members.Config().Pulse.Mode = "active-active"
	h.members.Config().Groups = map[string][]string{"group1": slices.Clone(held)}
	canServe(h)
	h.reconcileCycles, h.checksWithoutChange = reconcileGraceCycles, viewStableCycles
	return h, stub, b
}

// Found on three and four real daemons: up to 8 of 40 addresses that add-ip gave to one node were
// placed on a second one by the Coordinator, which had not heard yet that they were held, and
// stayed on both for up to 18s (docs/TEST-PLAN.md #140).
func TestAnAddressAMemberWasJustGivenIsNotPlacedAgain(t *testing.T) {
	const x = "10.0.0.1/24"
	for name, answers := range map[string]bool{"it says it holds it": true, "it holds nothing": false} {
		t.Run(name, func(t *testing.T) {
			h, stub, b := newSettledCoordinator(t)
			h.members.Config().Groups = map[string][]string{"group1": {x}}
			stub.onAsk = func() {
				if answers {
					b.SetActiveIPs([]string{x})
				}
			}
			h.redistributeOrphanedIPs(h.members.Members)
			if stub.asked != 1 {
				t.Errorf("asked the others %d times, want once", stub.asked)
			}
			if placed := stub.planned != nil; placed == answers {
				t.Errorf("placed %v", stub.planned)
			}
		})
	}
}

func TestNobodyIsAskedWhileEveryAddressIsHeld(t *testing.T) {
	h, stub, _ := newSettledCoordinator(t, "10.0.0.1/24")
	h.redistributeOrphanedIPs(h.members.Members)
	if stub.asked != 0 || stub.planned != nil {
		t.Errorf("asked %d times and placed %v", stub.asked, stub.planned)
	}
}

// add-ip tells the node it picked a moment after the address is in the config. Until then even
// that node says it does not hold it.
func TestANewAddressIsLeftToTheNodeItWasGivenTo(t *testing.T) {
	const old, added = "10.0.0.1/24", "10.0.0.2/24"
	h, stub, b := newSettledCoordinator(t, old)
	pass := func() (placed []string) {
		stub.planned = nil
		h.reconcileActiveActive(h.members.Members)
		for _, ips := range stub.planned {
			placed = append(placed, ips...)
		}
		return placed
	}
	if got := pass(); got != nil {
		t.Fatalf("setup: placed %v", got)
	}
	h.members.Config().Groups["group1"] = []string{old, added}
	if got := pass(); got != nil {
		t.Errorf("placed %v as soon as it was configured", got)
	}

	// One that a failed node held is not new, and does not wait.
	b.SetStatus(StatusUnknown)
	b.LastHCResponse = time.Now().Add(-time.Hour)
	if got := pass(); !slices.Equal(got, []string{old}) {
		t.Errorf("placed %v, want %s at once", got, old)
	}

	// Nobody took it.
	h.configuredMu.Lock()
	h.configuredSince[added] = time.Now().Add(-newAddressGrace)
	h.configuredMu.Unlock()
	if got := pass(); !slices.Contains(got, added) {
		t.Errorf("placed %v, want %s now that nobody has taken it", got, added)
	}
}

// What a daemon finds in its config when it starts is not new.
func TestWhatIsConfiguredAtTheFirstPassDoesNotWait(t *testing.T) {
	h, stub, _ := newSettledCoordinator(t)
	h.members.Config().Groups = map[string][]string{"group1": {"10.0.0.1/24"}}
	h.reconcileActiveActive(h.members.Members)
	if stub.planned == nil {
		t.Error("nothing was placed")
	}
}

// Found on the lab appliances: remove-ip on one node had the address released, the Coordinator
// placed it again before it had the new config, and it stayed up in no group at all
// (docs/TEST-PLAN.md #142).
func TestAnAddressRemovedFromTheConfigIsReleased(t *testing.T) {
	const kept, removed = "10.0.0.1/24", "10.0.0.2/24"
	setup := func(t *testing.T) (*HealthChecker, *stubServer, func(...string), func() []string) {
		h, stub, _ := newSettledCoordinator(t, kept, removed)
		a := h.members.Members["node-a"]
		configure := func(ips ...string) { h.members.Config().Groups["group1"] = ips }
		pass := func() []string {
			// The last pass is one grace ago.
			h.configuredMu.Lock()
			for ip, since := range h.removedHeld {
				if !since.IsZero() {
					h.removedHeld[ip] = since.Add(-removedAddressGrace)
				}
			}
			h.configuredMu.Unlock()
			stub.released = nil
			h.reconcileActiveActive(h.members.Members)
			return stub.released
		}
		h.members.Members["node-b"].SetActiveIPs([]string{kept})
		a.SetActiveIPs([]string{removed})
		if got := pass(); got != nil {
			t.Fatalf("setup: released %v", got)
		}
		configure(kept)
		if got := pass(); got != nil {
			t.Fatalf("released %v without a grace", got)
		}
		return h, stub, configure, pass
	}

	t.Run("after a grace, and until it is down", func(t *testing.T) {
		h, _, _, pass := setup(t)
		for range 2 {
			if got := pass(); !slices.Equal(got, []string{removed}) {
				t.Fatalf("released %v, want %s", got, removed)
			}
		}
		h.members.Members["node-a"].SetActiveIPs(nil)
		if got := pass(); got != nil {
			t.Errorf("released %v once it was down", got)
		}
	})
	t.Run("not when it is added again", func(t *testing.T) {
		_, _, configure, pass := setup(t)
		configure(kept, removed)
		if got := pass(); got != nil {
			t.Errorf("released %v", got)
		}
	})
	t.Run("not when this node is given it just before the config says so", func(t *testing.T) {
		h, _, configure, pass := setup(t)
		a := h.members.Members["node-a"]
		a.SetActiveIPs(nil)
		pass()
		a.SetActiveIPs([]string{removed})
		if got := pass(); got != nil {
			t.Errorf("released %v as soon as it was given", got)
		}
		configure(kept, removed)
		if got := pass(); got != nil {
			t.Errorf("released %v", got)
		}
	})
	t.Run("not on the word of a config without this node", func(t *testing.T) {
		h, _, _, pass := setup(t)
		delete(h.members.Config().Nodes, "node-a")
		if got := pass(); got != nil {
			t.Errorf("released %v", got)
		}
	})
	t.Run("later if it was never configured here", func(t *testing.T) {
		const unknown, own = "10.0.0.9/24", "10.0.0.200/24"
		h, _, _, pass := setup(t)
		h.members.Config().Nodes["node-a"].IP = "10.0.0.200"
		h.members.Members["node-a"].SetActiveIPs([]string{unknown, own})
		passes := int(unknownAddressGrace / removedAddressGrace) // each is one grace after the last
		for range passes {
			if got := pass(); got != nil {
				t.Fatalf("released %v; the config with it may be late", got)
			}
		}
		if got := pass(); !slices.Equal(got, []string{unknown}) {
			t.Errorf("released %v, want %s and never the node's own address", got, unknown)
		}
	})
}

// Found on real daemons: the vote on two lost addresses failed because the epoch rose in the
// middle of it, and the same pass went on to a move that took 4s. They waited for that.
func TestNothingIsMovedWhileTheVoteOnLostAddressesFails(t *testing.T) {
	const lost = "10.0.0.9/24"
	held := []string{"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24", "10.0.0.4/24"}
	for name, configured := range map[string][]string{
		"one is lost": append(slices.Clone(held), lost),
		"none is":     held,
	} {
		t.Run(name, func(t *testing.T) {
			a := newAATestMember("node-a", "host-a", StatusActive, nil)
			b := newAATestMember("node-b", "host-b", StatusActive, slices.Clone(held))
			c := newAATestMember("node-c", "host-c", StatusActive, nil)
			h, stub := newAPTestChecker("node-a", a, b, c) // without a quorum manager no vote passes
			cfg := h.members.Config()
			cfg.Pulse.Mode = "active-active"
			cfg.Groups = map[string][]string{"group1": configured}
			canServe(h)
			h.reconcileCycles, h.checksWithoutChange = reconcileGraceCycles, viewStableCycles
			moves := 0
			stub.onFailover = func(string, []string) { moves++ }
			h.reconcileActiveActive(h.members.Members)
			if moved := moves > 0; moved == slices.Contains(configured, lost) {
				t.Errorf("%d moves", moves)
			}
		})
	}
}

// END-2747: a node added an address to a group while another deleted the group. The address was
// then up on the Active, in no group, for good.
func TestTheActiveReleasesAnAddressThatIsInNoGroup(t *testing.T) {
	const kept, other = "10.0.0.1/24", "10.0.0.2/24"
	const six, sixInConfig = "2001:db8::1/64", "2001:DB8:0::1/64"
	h, stub, _ := newSettledCoordinator(t, kept)
	cfg := h.members.Config()
	cfg.Pulse.Mode = "active-passive"
	h.members.Members["node-a"].SetClaim(Claim{Status: StatusActive, ActiveIPs: []string{kept, six, other}})
	h.members.Members["node-b"].SetClaim(Claim{Status: StatusPassive})
	pass := func() []string {
		h.configuredMu.Lock() // the last pass is one grace ago
		for ip, since := range h.removedHeld {
			if !since.IsZero() {
				h.removedHeld[ip] = since.Add(-removedAddressGrace)
			}
		}
		h.configuredMu.Unlock()
		stub.released = nil
		h.checkForActiveNodeFailure()
		return stub.released
	}
	cfg.Groups = map[string][]string{"group1": {kept, sixInConfig}, "group2": {other}}
	for range 8 {
		if got := pass(); got != nil {
			t.Fatalf("released %v with everything configured", got)
		}
	}
	delete(cfg.Groups, "group2")
	if got := pass(); got != nil {
		t.Errorf("released %v at once; it may be on its way back", got)
	}
	if got := pass(); !slices.Equal(got, []string{other}) {
		t.Errorf("released %v, want %s", got, other)
	}
	cfg.Groups["group2"] = []string{other}
	for range 8 {
		if got := pass(); got != nil {
			t.Errorf("released %v, which is configured again", got)
		}
	}
}
