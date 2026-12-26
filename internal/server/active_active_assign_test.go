package server

import (
	"slices"
	"testing"

	"github.com/syleron/pulseha/internal/membership"
)

func TestAnAddressIsAssignedBeforeItIsPlaced(t *testing.T) {
	for _, tc := range []struct {
		mode            string
		added, assigned []string
	}{
		{"active-active", []string{"10.0.0.2/32"}, []string{"10.0.0.1/32", "10.0.0.2/32"}},
		{"active-passive", nil, []string{"10.0.0.1/32"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			s := newVotingServer(t, "a")
			s.config.Pulse.Mode = tc.mode
			local := s.memberList.GetMemberByID("a")
			local.SetClaim(membership.Claim{Status: membership.StatusActive, ActiveIPs: []string{"10.0.0.1/32"}})

			added := s.assignBeforePlacing([]string{"10.0.0.1/32", "10.0.0.2/32"})

			// Only what this request added is taken back if it does not come up.
			if !slices.Equal(added, tc.added) {
				t.Errorf("added %v, want %v", added, tc.added)
			}
			if got := local.GetActiveIPs(); !slices.Equal(got, tc.assigned) {
				t.Errorf("assigned %v, want %v", got, tc.assigned)
			}
			s.recordVerifiedIPs("a", intersect(added, []string{"10.0.0.1/32", "10.0.0.2/32"}), false)
			if got := local.GetActiveIPs(); !slices.Equal(got, []string{"10.0.0.1/32"}) {
				t.Errorf("after both failed, assigned %v", got)
			}
		})
	}
}

func TestANodeGivenAnAddressBecomesActiveUnlessInMaintenance(t *testing.T) {
	for _, tc := range []struct {
		mode      string
		was, want membership.MemberStatus
	}{
		{"active-active", membership.StatusPassive, membership.StatusActive},
		{"active-active", membership.StatusUnknown, membership.StatusActive},
		{"active-active", membership.StatusMaintenance, membership.StatusMaintenance},
		{"active-passive", membership.StatusPassive, membership.StatusPassive},
	} {
		s := newVotingServer(t, "a")
		s.config.Pulse.Mode = tc.mode
		local := s.memberList.GetMemberByID("a")
		local.SetStatus(tc.was)
		s.assignBeforePlacing([]string{"10.0.0.1/32"})
		if got := local.GetStatus(); got != tc.want {
			t.Errorf("%s: %v became %v, want %v", tc.mode, tc.was, got, tc.want)
		}
	}
}
