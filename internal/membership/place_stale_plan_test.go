package membership

import (
	"slices"
	"testing"
)

// Asking who holds the addresses takes seconds, and the cluster does not stand still.
func TestAPlanIsNotCarriedOutWhereItNoLongerHolds(t *testing.T) {
	const one, two = "10.0.0.1/24", "10.0.0.2/24"
	for _, tc := range []struct {
		name      string
		meanwhile func(ml *MemberList)
		want      []string
		refused   bool
	}{
		{"nothing changed", func(*MemberList) {}, []string{one, two}, false},
		{"the mode was switched", func(ml *MemberList) { ml.config.Pulse.Mode = "active-passive" }, nil, true},
		{"the failed node came back with one", func(ml *MemberList) {
			ml.Members["b"].SetClaim(Claim{Status: StatusActive, ActiveIPs: []string{one}})
		}, []string{two}, false},
		{"the target went away", func(ml *MemberList) { ml.Members["a"].SetStatus(StatusUnknown) }, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newAATestConfig(map[string][]string{"group": {one, two}})
			a := newAATestMember("a", "host-a", StatusPassive, nil)
			ml := newAATestMemberList(cfg, a, newAATestMember("b", "host-b", StatusUnknown, nil))
			plan := ml.PlanPlacement([]string{one, two})
			if !slices.Equal(plan["a"], []string{one, two}) {
				t.Fatalf("plan = %v", plan)
			}

			tc.meanwhile(ml)
			err := ml.Place(plan, func() {})

			if (err != nil) != tc.refused {
				t.Errorf("err = %v, want refused %v", err, tc.refused)
			}
			if got := a.GetActiveIPs(); !slices.Equal(got, tc.want) {
				t.Errorf("a was given %v, want %v", got, tc.want)
			}
			if tc.refused && a.GetStatus() == StatusActive {
				t.Error("a was made Active by a plan that no longer held")
			}
		})
	}
}
