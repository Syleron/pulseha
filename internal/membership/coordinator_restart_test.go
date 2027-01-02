package membership

import (
	"testing"
)

// canServe assigns group1 to every node of h's cluster.
func canServe(h *HealthChecker) {
	for _, n := range h.members.Config().Nodes {
		n.IPGroups = map[string][]string{"eth-none": {"group1"}}
	}
}

// A Coordinator that restarts has let its addresses go, and no other node places them while it is
// back. It waited ten checks before it did, with them on nobody (docs/TEST-PLAN.md #137).
func TestARestartedCoordinatorPlacesWhatItLostAtOnce(t *testing.T) {
	const x, y = "10.0.0.1/24", "10.0.0.2/24"
	for name, tc := range map[string]struct {
		cycles      int
		b           MemberStatus
		answer      bool
		catchingUp  bool
		asks, place bool
	}{
		"everybody answers":            {1, StatusActive, true, false, true, true},
		"one does not answer":          {1, StatusActive, false, false, true, false},
		"one has not been seen":        {1, StatusUnknown, true, false, false, false},
		"this node was away":           {1, StatusActive, true, true, false, false},
		"later it goes by a calm view": {reconcileGraceCycles, StatusActive, true, false, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAATestMember("node-a", "host-a", StatusPassive, nil)
			b := newAATestMember("node-b", "host-b", tc.b, []string{y})
			h, stub := newAPTestChecker("node-a", a, b)
			h.members.Config().Pulse.Mode = "active-active"
			h.members.Config().Groups = map[string][]string{"group1": {x, y}}
			canServe(h)
			h.reconcileCycles, h.checksWithoutChange = tc.cycles, 0
			stub.othersAnswer, stub.catchingUp = tc.answer, tc.catchingUp

			h.reconcileActiveActive(h.members.Members)

			if asked := stub.asked > 0; asked != tc.asks {
				t.Errorf("asked the others: %v, want %v", asked, tc.asks)
			}
			// Asked of every plan just before it is carried out.
			if placed := stub.planned != nil; placed != tc.place {
				t.Errorf("placed %v; want something placed: %v", stub.planned, tc.place)
			}
			for id, ips := range stub.planned {
				for _, ip := range ips {
					if ip != x {
						t.Errorf("%s is to be given %s, which node-b holds", id, ip)
					}
				}
			}
		})
	}
}

// Only the Coordinator places, however new it is.
func TestARestartedNodeThatIsNotTheCoordinatorPlacesNothing(t *testing.T) {
	a := newAATestMember("node-a", "host-a", StatusActive, nil)
	b := newAATestMember("node-b", "host-b", StatusPassive, nil)
	h, stub := newAPTestChecker("node-b", a, b)
	h.members.Config().Pulse.Mode = "active-active"
	canServe(h)
	h.reconcileCycles, stub.othersAnswer = 1, true
	h.reconcileActiveActive(h.members.Members)
	if stub.asked > 0 || stub.planned != nil {
		t.Errorf("asked %d times and placed %v", stub.asked, stub.planned)
	}
}
