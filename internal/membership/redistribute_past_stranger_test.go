package membership

import (
	"slices"
	"testing"
	"time"
)

func TestAddressesAStrangerStillHoldsAreNotSharedOut(t *testing.T) {
	const one, two, three = "10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"
	for _, tc := range []struct {
		name   string
		held   map[string]bool
		placed []string
		acted  bool
	}{
		{"none held", nil, []string{two, three}, true},
		{"one held", map[string]bool{two: true}, []string{three}, true},
		{"all held", map[string]bool{two: true, three: true}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAATestMember("a", "host-a", StatusActive, []string{one})
			b := newAATestMember("b", "host-b", StatusUnknown, []string{two, three})
			b.LastHCResponse = time.Now().Add(-time.Hour)
			h, stub := newAPTestChecker("a", a, b)
			cfg := h.members.Config()
			cfg.Pulse.Mode = "active-active"
			for _, n := range cfg.Nodes {
				n.IPGroups = map[string][]string{"eth-none": {"group1"}}
			}
			stub.heldByStranger = tc.held

			if acted, _ := h.redistributeOrphanedIPs(h.members.MembersSnapshot()); acted != tc.acted {
				t.Errorf("acted = %v, want %v", acted, tc.acted)
			}

			if asked := slices.Sorted(slices.Values(stub.planned["a"])); len(tc.held) == 0 && !slices.Equal(asked, []string{two, three}) {
				t.Errorf("asked about %v", stub.planned)
			}
			if got := a.GetActiveIPs(); !slices.Equal(got, append([]string{one}, tc.placed...)) {
				t.Errorf("a was given %v, want %v more", got, tc.placed)
			}
		})
	}
}
