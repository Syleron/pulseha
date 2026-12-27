package membership

import (
	"testing"
	"time"
)

// A pass that loses a peer can take 6s: the 2s deep check, then two broadcasts that each
// wait 2s for it. The Active read that as 6s of its own silence, marked itself Unknown,
// and was then refused by its own election, because only a Passive node may stand. It
// could not take over again until it was restarted.
func TestTheActiveDoesNotFailItselfAfterASlowPass(t *testing.T) {
	for _, tc := range []struct {
		local string
		want  MemberStatus
	}{
		{"a", StatusActive},  // the Active's own pass
		{"b", StatusUnknown}, // control: a peer that long silent has failed
	} {
		t.Run("seen from "+tc.local, func(t *testing.T) {
			active := newAATestMember("a", "a", StatusActive, nil)
			active.LastHCResponse = time.Now().Add(-6 * time.Second)
			h, stub := newAPTestChecker(tc.local, active, newAATestMember("b", "b", StatusPassive, nil))
			h.members.Config().Pulse.FailOverLimit = 5000

			h.checkForActiveNodeFailure()
			if got := active.GetStatus(); got != tc.want {
				t.Errorf("the Active is %s, want %s", StatusToString(got), StatusToString(tc.want))
			}
			if wantVote := tc.want == StatusUnknown; (len(stub.promotions) > 0) != wantVote {
				t.Errorf("%d promotion requests, want any: %v", len(stub.promotions), wantVote)
			}
		})
	}
}
