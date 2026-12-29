package membership

import "testing"

// Found on the lab nodes: the mode was switched while the pass was still asking who held
// a failed node's address. It went on to rebalance, and moved two addresses off the one
// Active to a Passive node, which dropped them.
func TestRebalancingStopsWhenTheModeIsSwitched(t *testing.T) {
	for _, tc := range []struct {
		name          string
		switchedAfter int // moves made before the switch; -1 for never
		want          int
	}{
		{"not switched", -1, 2},
		{"before the first move", 0, 0},
		{"after the first move", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAATestMember("a", "host-a", StatusActive, []string{"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"})
			b := newAATestMember("b", "host-b", StatusPassive, nil)
			c := newAATestMember("c", "host-c", StatusPassive, nil)
			h, stub := newAPTestChecker("a", a, b, c)
			cfg := h.members.Config()
			cfg.Pulse.Mode = "active-active"
			cfg.Groups = map[string][]string{"group": a.GetActiveIPs()}
			for _, n := range cfg.Nodes {
				n.IPGroups = map[string][]string{"eth-none": {"group"}}
			}
			moves := 0
			switchMode := func() {
				if moves == tc.switchedAfter {
					cfg.Pulse.Mode = "active-passive"
				}
			}
			stub.onFailover = func(string, []string) { moves++; switchMode() }

			switchMode()
			h.rebalanceActiveActive(h.members.MembersSnapshot(), nil)

			if moves != tc.want {
				t.Errorf("%d moves, want %d", moves, tc.want)
			}
		})
	}
}
