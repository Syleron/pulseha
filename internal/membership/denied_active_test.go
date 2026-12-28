package membership

import (
	"testing"
	"time"

	"github.com/syleron/pulseha/rpc"
)

// After all three daemons of an active-passive cluster were restarted at once, two of them
// asked the third for its role while its old daemon was still stopping, and were told Active.
// Its new daemon came up Passive between two of their checks. A role was only ever taken from a
// peer recorded as Unknown, so they kept "Active", refused every election because an Active was
// known, and the group was up nowhere for as long as the test ran: 5 of 25 restarts.

// deepCycle runs one pass in which the peer is asked for its role.
func deepCycle(h *HealthChecker) {
	h.deepCheckCounter = 4
	h.performHealthChecks()
}

// newDeniedActiveChecker is a Passive node whose peer says what *role holds when it is asked.
func newDeniedActiveChecker(t *testing.T) (*HealthChecker, *Member, *MemberStatus) {
	t.Helper()
	h, peer, _ := newLatchTestChecker(t)
	h.members.GetMemberByID("node-local").SetStatus(StatusPassive)
	peer.SetStatus(StatusUnknown)
	role := StatusActive
	h.deepCheck = func(*Member) (membershipVerdict, MemberStatus) { return membershipConfirmed, role }
	return h, peer, &role
}

func TestAPeerThatSaidItWasActiveIsBelievedWhenItSaysItIsNot(t *testing.T) {
	for _, now := range []MemberStatus{StatusPassive, StatusMaintenance} {
		h, peer, role := newDeniedActiveChecker(t)

		deepCycle(h)
		if got := peer.GetStatus(); got != StatusActive {
			t.Fatalf("setup: the peer is recorded as %v, want Active", got)
		}
		peer.SetActiveIPs([]string{"10.0.0.1/24"})

		*role = now
		deepCycle(h)
		if got := peer.GetStatus(); got != now {
			t.Errorf("recorded as %v after the peer said %v: no election can succeed", got, now)
		}
		if ips := peer.GetActiveIPs(); len(ips) != 0 {
			t.Errorf("a peer that is %v is still recorded as holding %v", now, ips)
		}
	}
}

// What it learned has to reach the others, which may never have asked the peer themselves.
func TestADeniedActiveIsBroadcastAsADecision(t *testing.T) {
	h, peer, role := newDeniedActiveChecker(t)
	stub := &stubServer{members: h.members, epoch: 7}
	h.server = stub
	deepCycle(h)
	*role = StatusPassive
	before := stub.epoch
	deepCycle(h)
	if stub.broadcastStates[peer.ID] != StatusPassive || stub.broadcastLeader != "" {
		t.Errorf("broadcast %v with leader %q, want the peer Passive and no leader", stub.broadcastStates, stub.broadcastLeader)
	}
	if stub.broadcastEpoch <= before {
		t.Errorf("broadcast at epoch %d, want one past %d: peers ignore the rest", stub.broadcastEpoch, before)
	}
}

// Confirmed again on an ordinary check, not only when the role was first learned from it.
func TestAPeerRecordedAsActiveConfirmsItWhenAsked(t *testing.T) {
	h, peer, role := newDeniedActiveChecker(t)
	peer.SetStatus(StatusActive) // a broadcast, or a promotion sent to it
	deepCycle(h)
	*role = StatusPassive
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusPassive {
		t.Errorf("recorded as %v, want Passive", got)
	}
}

// A node that sent a promotion records the target as Active when it is accepted. The target says
// Passive until it has made sure of the previous Active, which can take as long as a demotion.
// Taking that at its word would start another election, and demote the target as it comes up.
func TestAPeerThatHasNotYetSaidItIsActiveIsGivenTimeToBecomeIt(t *testing.T) {
	h, peer, role := newDeniedActiveChecker(t)
	*role = StatusPassive
	peer.SetStatus(StatusActive)

	deepCycle(h)
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusActive {
		t.Fatalf("recorded as %v while it is being promoted, want Active", got)
	}

	peer.mu.Lock()
	peer.deniedAt = time.Now().Add(-h.makePassiveTimeout() + 2*time.Second)
	peer.mu.Unlock()
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusActive {
		t.Fatalf("recorded as %v before a demotion could have finished, want Active", got)
	}

	// It never came up, so nobody is Active and an election has to be possible again.
	peer.mu.Lock()
	peer.deniedAt = time.Now().Add(-h.makePassiveTimeout())
	peer.mu.Unlock()
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusPassive {
		t.Errorf("recorded as %v although the promotion never came about, want Passive", got)
	}
}

// Said Active, demoted, and promoted again: what it said the first time is not about this time.
func TestWhatAPeerSaidBeforeItWasPromotedAgainDoesNotCount(t *testing.T) {
	h, peer, role := newDeniedActiveChecker(t)
	deepCycle(h)
	peer.SetStatus(StatusPassive)
	peer.SetStatus(StatusActive)
	*role = StatusPassive
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusActive {
		t.Errorf("recorded as %v while it is being promoted again, want Active", got)
	}

	// Nor does the time it took the last time.
	peer.mu.Lock()
	peer.deniedAt = time.Now().Add(-time.Hour)
	peer.mu.Unlock()
	peer.SetStatus(StatusPassive)
	peer.SetStatus(StatusActive)
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusActive {
		t.Errorf("recorded as %v on the strength of an earlier promotion, want Active", got)
	}
}

// Confirming it ends the wait, so that a later denial is not measured from before it.
func TestAPeerThatBecameActiveIsNoLongerWaitedFor(t *testing.T) {
	h, peer, role := newDeniedActiveChecker(t)
	*role = StatusPassive
	peer.SetStatus(StatusActive)
	deepCycle(h)
	*role = StatusActive
	deepCycle(h)
	peer.mu.Lock()
	said, denied := peer.saidActive, peer.deniedAt
	peer.mu.Unlock()
	if !said || !denied.IsZero() {
		t.Errorf("saidActive=%v deniedAt=%v after the peer confirmed it", said, denied)
	}
}

// The answer is from before the promotion, however late it is acted on.
func TestAnAnswerFromBeforeThePromotionDoesNotCount(t *testing.T) {
	h, peer, _ := newDeniedActiveChecker(t)
	deepCycle(h)
	h.deepCheck = func(m *Member) (membershipVerdict, MemberStatus) {
		m.SetStatus(StatusPassive)
		m.SetStatus(StatusActive)
		return membershipConfirmed, StatusPassive
	}
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusActive {
		t.Errorf("recorded as %v on an answer from before it was promoted, want Active", got)
	}
	peer.mu.Lock()
	denied := peer.deniedAt
	peer.mu.Unlock()
	if !denied.IsZero() {
		t.Error("the wait was started by an answer from before the promotion")
	}
}

// Only a record of Active is corrected. Any other change of role reaches the peers as a
// broadcast, which is ordered by epoch; an answer is not.
func TestAPeerNotRecordedAsActiveIsNotCorrected(t *testing.T) {
	h, peer, role := newDeniedActiveChecker(t)
	deepCycle(h)
	peer.SetStatus(StatusMaintenance)
	*role = StatusPassive
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusMaintenance {
		t.Errorf("recorded as %v, want Maintenance until it is broadcast otherwise", got)
	}
}

func TestNoAnswerDeniesNothing(t *testing.T) {
	h, peer, role := newDeniedActiveChecker(t)
	deepCycle(h)
	*role = StatusUnknown // an identified answer without a role
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusActive {
		t.Errorf("recorded as %v on an answer without a role, want Active", got)
	}
}

// In a handoff the previous Active is Passive before the next one is Active, on purpose (#266).
func TestAPeerThatHasHandedTheGroupOverIsLeftToTheHandoff(t *testing.T) {
	h, peer, _ := newDeniedActiveChecker(t)
	deepCycle(h)

	h.deepCheck = nil // the real thing
	reply := &rpc.HealthCheckResponse{Success: true, ClusterToken: "token-a", NodeId: peer.ID,
		Status: rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE, HandoffTo: "node-c"}
	servePeer(t, peer, reply)
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusActive {
		t.Errorf("recorded as %v during the handoff, want Active until the handoff says otherwise", got)
	}

	servePeer(t, peer, &rpc.HealthCheckResponse{Success: true, ClusterToken: "token-a", NodeId: peer.ID,
		Status: rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE})
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusPassive {
		t.Errorf("recorded as %v after the handoff, want Passive", got)
	}
}

// In active-active, Active means holding addresses, and the Coordinator records that first.
func TestInActiveActiveThePeersWordChangesNothing(t *testing.T) {
	h, peer, role := newDeniedActiveChecker(t)
	h.members.Config().Pulse.Mode = "active-active"
	peer.SetStatus(StatusActive)
	deepCycle(h)
	*role = StatusPassive
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusActive {
		t.Errorf("recorded as %v, want Active", got)
	}
}
