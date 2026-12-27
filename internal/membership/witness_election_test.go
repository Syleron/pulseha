package membership

import (
	"testing"
	"time"
)

// The Witness lost sight of the Active and of nothing else. The pair was healthy and
// its own link was up, but the one Passive the Witness could see made it the
// "only available node", so it elected that node and moved all 117 addresses off a
// serving Active in 8s -- measured on the lab appliances. It must only watch
// (ADR-0008).
func TestTheWitnessNeverElects(t *testing.T) {
	newCluster := func(local string) (*HealthChecker, *stubServer, *Member) {
		// "0w" sorts first, so a lowest-ID choice cannot be what saves it.
		w := newWitnessMember("0w", StatusWitness)
		unseen := newAATestMember("a", "a", StatusUnknown, nil)
		unseen.LastHCResponse = time.Now().Add(-time.Hour)
		passive := newAATestMember("b", "b", StatusPassive, nil)
		h, stub := newAPTestChecker(local, w, unseen, passive)
		h.members.Config().Pulse.FailOverLimit = 5000
		h.members.Config().Nodes["0w"].Witness = true
		return h, stub, passive
	}

	for name, act := range map[string]func(*HealthChecker, *Member){
		"health pass": func(h *HealthChecker, _ *Member) { h.checkForActiveNodeFailure() },
		"promotion":   func(h *HealthChecker, passive *Member) { h.tryAutomaticPromotion(passive) },
	} {
		t.Run(name, func(t *testing.T) {
			h, stub, passive := newCluster("0w")
			act(h, passive)
			if len(stub.promotions) != 0 {
				t.Errorf("the Witness asked for %d promotion(s), of %s", len(stub.promotions), stub.promotions[0].NodeId)
			}

			// The same view from the Passive itself is a real failover, so the
			// silence above is the role and not a cluster that could not elect.
			h, stub, passive = newCluster("b")
			act(h, passive)
			if len(stub.promotions) != 1 || stub.promotions[0].NodeId != "b" {
				t.Errorf("control: the surviving node made %d promotion requests, want one for itself", len(stub.promotions))
			}
		})
	}
}

// An Active the Witness can still see but which has stopped answering it is the other
// way in: the pass marks it Unknown and elects.
func TestTheWitnessDoesNotFailASilentActive(t *testing.T) {
	w := newWitnessMember("0w", StatusWitness)
	silent := newAATestMember("a", "a", StatusActive, []string{"10.0.0.1/24"})
	silent.LastHCResponse = time.Now().Add(-time.Hour)
	h, stub := newAPTestChecker("0w", w, silent, newAATestMember("b", "b", StatusPassive, nil))
	h.members.Config().Pulse.FailOverLimit = 5000
	h.members.Config().Nodes["0w"].Witness = true

	h.checkForActiveNodeFailure()
	if silent.GetStatus() != StatusActive || len(stub.promotions) != 0 {
		t.Errorf("the Witness left the Active %s and made %d promotion requests; want it untouched and none",
			StatusToString(silent.GetStatus()), len(stub.promotions))
	}
}
