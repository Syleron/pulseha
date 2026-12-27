package membership

import "testing"

// Found on three lab nodes: a node with no group was elected over one that could
// have served, and was then Active with nothing up anywhere.
func TestTheElectionPrefersANodeThatCarriesAddresses(t *testing.T) {
	carries := map[string][]string{"eth0": {"group"}}
	for _, tc := range []struct {
		name         string
		mode         string
		local, other map[string][]string
		otherIs      MemberStatus
		addresses    []string
		wantTheOther bool
	}{
		{"only the other carries any", "active-passive", nil, carries, StatusPassive, []string{"10.0.0.1/24"}, true},
		{"both do", "active-passive", carries, carries, StatusPassive, []string{"10.0.0.1/24"}, false},
		{"neither does", "active-passive", nil, nil, StatusPassive, []string{"10.0.0.1/24"}, false},
		{"its group is empty", "active-passive", nil, carries, StatusPassive, nil, false},
		{"the other is unreachable", "active-passive", nil, carries, StatusUnknown, []string{"10.0.0.1/24"}, false},
		{"the other is in maintenance", "active-passive", nil, carries, StatusMaintenance, []string{"10.0.0.1/24"}, false},
		{"active-active", "active-active", nil, carries, StatusPassive, []string{"10.0.0.1/24"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The id breaks ties, so "z" wins unless something outweighs it.
			local := newAATestMember("z", "z", StatusPassive, nil)
			other := newAATestMember("a", "a", tc.otherIs, nil)
			h, _ := newAPTestChecker("z", local, other)
			cfg := h.members.Config()
			cfg.Pulse.Mode = tc.mode
			cfg.Groups = map[string][]string{"group": tc.addresses}
			cfg.Nodes["z"].IPGroups, cfg.Nodes["a"].IPGroups = tc.local, tc.other

			want := "z"
			if tc.wantTheOther {
				want = "a"
			}
			if got := h.selectBestCandidate(); got == nil || got.ID != want {
				t.Errorf("elected %v, want %s", got, want)
			}
		})
	}
}
