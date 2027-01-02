package membership

import (
	"slices"
	"testing"
)

// END-3918: an address the enforce pass brought up was in no record. The Active then reported
// that it did not hold what it was serving.
func TestThePassRecordsWhatTheActiveHolds(t *testing.T) {
	const a, b, c = "10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"
	all := []string{a, b, c}
	up := func(ips ...string) func(string, []string) []string {
		return func(_ string, asked []string) []string {
			return slices.DeleteFunc(slices.Clone(asked), func(ip string) bool { return !slices.Contains(ips, ip) })
		}
	}
	for _, tc := range []struct {
		name     string
		mode     string
		status   MemberStatus
		recorded []string
		released []string
		heldOn   func(string, []string) []string
		want     []string
	}{
		{name: "nothing recorded yet", status: StatusActive, heldOn: up(a, b, c), want: all},
		{name: "one that did not come up", status: StatusActive, heldOn: up(a, c), want: []string{a, c}},
		{name: "some recorded already", status: StatusActive, recorded: []string{b}, heldOn: up(a, b, c), want: []string{b, a, c}},
		{name: "no longer Active", status: StatusPassive, heldOn: up(a, b, c)},
		{name: "one it was told to release", status: StatusActive, released: []string{b}, heldOn: up(a, b, c), want: []string{a, c}},
		{name: "active-active, where the claim comes first", mode: "active-active", status: StatusActive, recorded: []string{a}, heldOn: up(a, b, c), want: []string{a}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mode == "" {
				tc.mode = "active-passive"
			}
			m, localID, member := newExpectationsMonitor(tc.mode, all, tc.recorded)
			m.enforce = func() {}
			member.SetClaim(Claim{Status: tc.status, ActiveIPs: tc.recorded})
			m.RemoveExpectedIPs("eth0", tc.released)
			m.recordHeldIPs(localID, "eth0", all, tc.heldOn)
			if got := member.GetActiveIPs(); !slices.Equal(got, tc.want) {
				t.Errorf("recorded %v, want %v", got, tc.want)
			}
		})
	}
}

// The release runs between the look at the interface and the record. It finds nothing to take
// off the claim, so the address must not be put on it afterwards.
func TestAnAddressReleasedMeanwhileIsNotRecorded(t *testing.T) {
	const a, b = "10.0.0.1/24", "10.0.0.2/24"
	m, localID, member := newExpectationsMonitor("active-passive", []string{a, b}, nil)
	m.enforce = func() {}
	member.SetClaim(Claim{Status: StatusActive})
	m.recordHeldIPs(localID, "eth0", []string{a, b}, func(iface string, ips []string) []string {
		m.RemoveExpectedIPs(iface, []string{b})
		member.RemoveActiveIPs([]string{b})
		return ips
	})
	if got := member.GetActiveIPs(); !slices.Equal(got, []string{a}) {
		t.Errorf("recorded %v, want only %s", got, a)
	}
}

func TestARecordedGroupIsNotLookedUpAgain(t *testing.T) {
	m, localID, member := newExpectationsMonitor("active-passive", []string{"fd00::A/64"}, nil)
	member.SetClaim(Claim{Status: StatusActive, ActiveIPs: []string{"fd00::a/64"}})
	m.recordHeldIPs(localID, "eth0", []string{"fd00::A/64"}, func(string, []string) []string {
		t.Error("looked at the interfaces although every address is recorded")
		return nil
	})
}
