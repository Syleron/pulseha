package server

import (
	"slices"
	"testing"

	"github.com/syleron/pulseha/internal/membership"
)

func TestAnAddressIsClaimedBeforeItIsPlaced(t *testing.T) {
	const (
		active, passive, unknown = membership.StatusActive, membership.StatusPassive, membership.StatusUnknown
		maintenance              = membership.StatusMaintenance
		one, two, three          = "10.0.0.1/32", "10.0.0.2/32", "10.0.0.3/32"
	)
	claim := func(status membership.MemberStatus, ips ...string) membership.Claim {
		return membership.Claim{Status: status, ActiveIPs: ips}
	}
	for _, tc := range []struct {
		name                  string
		mode                  string
		before, during, after membership.Claim // given two and three
		failed                []string
	}{
		{"both come up", "active-active", claim(active, one), claim(active, one, two, three), claim(active, one, two, three), nil},
		{"one fails", "active-active", claim(active, one), claim(active, one, two, three), claim(active, one, two), []string{three}},
		{"one it already had fails", "active-active", claim(active, two), claim(active, two, three), claim(active, two), []string{two, three}},
		{"passive", "active-active", claim(passive), claim(active, two, three), claim(active, two, three), nil},
		{"unknown", "active-active", claim(unknown), claim(active, two, three), claim(active, two, three), nil},
		{"passive, one fails", "active-active", claim(passive), claim(active, two, three), claim(active, two), []string{three}},
		{"passive, both fail", "active-active", claim(passive), claim(active, two, three), claim(passive), []string{two, three}},
		{"active, both fail", "active-active", claim(active), claim(active, two, three), claim(active), []string{two, three}},
		{"maintenance", "active-active", claim(maintenance), claim(maintenance, two, three), claim(maintenance), []string{two, three}},
		{"active-passive", "active-passive", claim(passive), claim(passive), claim(passive), []string{two, three}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newVotingServer(t, "a")
			s.config.Pulse.Mode = tc.mode
			local := s.memberList.GetMemberByID("a")
			local.SetClaim(tc.before)
			check := func(when string, want membership.Claim) {
				t.Helper()
				if got := local.Claim(); got.Status != want.Status || !slices.Equal(got.ActiveIPs, want.ActiveIPs) {
					t.Errorf("%s: claim = %v, want %v", when, got, want)
				}
			}

			takeBack := s.claimBeforePlacing(s.config, []string{two, three})
			check("while placing", tc.during)
			takeBack(tc.failed)
			check("afterwards", tc.after)
		})
	}
}
