package membership

import (
	"testing"
	"time"
)

// This node leaves the election to one with a lower ID, which is then lost. It waited 14s for an
// Active that could not come, with the group on nobody (docs/TEST-PLAN.md #136).
func TestAnElectionLeftToANodeThatIsLostIsNotWaitedFor(t *testing.T) {
	for name, becomes := range map[string]MemberStatus{
		"lost": StatusUnknown, "in maintenance": StatusMaintenance, "Active": StatusActive,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAATestMember("node-a", "host-a", StatusPassive, nil)
			b := newAATestMember("node-b", "host-b", StatusPassive, nil)
			h, _ := newAPTestChecker("node-b", a, b)
			waited := make(chan struct{})
			go func() { defer close(waited); h.electNewActiveNode() }()

			// The control: as long as the other one is there, this node leaves it to it.
			select {
			case <-waited:
				t.Fatal("did not wait for the node that comes first")
			case <-time.After(1500 * time.Millisecond):
			}
			a.SetStatus(becomes)
			select {
			case <-waited:
			case <-time.After(3 * time.Second):
				t.Errorf("still waiting 3s after the other node was %s", name)
			}
			if got := b.GetStatus(); got != StatusPassive {
				t.Errorf("this node is %s", StatusToString(got))
			}
		})
	}
}
