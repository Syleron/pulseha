package membership

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

// After all three daemons of an active-passive cluster were restarted at once, two of them
// asked the third for its role while its old daemon was still stopping, and were told Active.
// Its new daemon came up Passive between two of their checks. A role was only ever taken from a
// peer recorded as Unknown, so they kept "Active", refused every election because an Active was
// known, and the group was up nowhere for as long as the test ran.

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

// The rest of a pass can take seconds, and what it ends with is broadcast as a decision. The peer
// can have been elected meanwhile, and would drop the group again.
func TestAPeerElectedDuringThePassIsNotBroadcastAsPassive(t *testing.T) {
	h, peer, _ := newDeniedActiveChecker(t)
	stub := &stubServer{members: h.members}
	h.server = stub
	deepCycle(h)
	stub.broadcastStates = nil
	asked := 0
	h.deepCheck = func(*Member) (membershipVerdict, MemberStatus) {
		if asked++; asked == 1 {
			return membershipConfirmed, StatusPassive
		}
		return membershipConfirmed, StatusActive
	}
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusActive || stub.broadcastStates[peer.ID] == StatusPassive {
		t.Errorf("recorded as %v, broadcast %v; it had become Active by the end of the pass", got, stub.broadcastStates)
	}
}

// newDeniedActiveTrio adds a third member to newDeniedActiveChecker.
func newDeniedActiveTrio(t *testing.T) (h *HealthChecker, peer, next *Member) {
	t.Helper()
	h, peer, _ = newDeniedActiveChecker(t)
	next = listeningPeer(t, "node-next", "host-next")
	h.members.Config().Nodes[next.ID] = &config.Node{Hostname: next.Hostname, IP: next.IP, Port: next.Port}
	h.members = newAATestMemberList(h.members.Config(), h.members.GetMemberByID("node-local"), peer, next)
	return h, peer, next
}

// Any other can have been elected too since it was asked, or was not asked in this pass at all:
// four in five only ask the member that has not confirmed it is Active.
func TestAnotherElectedDuringThePassIsNotBroadcastAsPassive(t *testing.T) {
	for _, full := range []bool{true, false} {
		h, peer, next := newDeniedActiveTrio(t)
		stub := &stubServer{members: h.members}
		h.server = stub
		peer.SetStatus(StatusActive)
		peer.mu.Lock()
		peer.deniedAt = time.Now().Add(-time.Hour) // its time to come up has run out
		peer.activeSince = peer.deniedAt
		peer.mu.Unlock()
		// Passive the first time it is asked in a full pass. The others do not ask it at all
		// until the denial, by when it has been elected.
		var asked atomic.Int32
		h.deepCheck = func(m *Member) (membershipVerdict, MemberStatus) {
			if m == peer || full && asked.Add(1) == 1 {
				return membershipConfirmed, StatusPassive
			}
			return membershipConfirmed, StatusActive
		}
		if full {
			h.deepCheckCounter = 4
		}
		h.performHealthChecks()
		if stub.broadcastStates[next.ID] == StatusPassive && stub.broadcastStates[peer.ID] == StatusPassive {
			t.Errorf("full pass %v: broadcast %v, and %s had just been elected", full, stub.broadcastStates, next.ID)
		}
		if got := peer.GetStatus(); got != StatusActive {
			t.Errorf("full pass %v: recorded as %v before the new Active is known", full, got)
		}
	}
}

// Nor is a peer that has just become Active in its place, and is not recorded as such yet.
func TestADenialWaitsForTheBroadcastOfTheNextActive(t *testing.T) {
	h, peer, next := newDeniedActiveTrio(t)
	peer.SetStatus(StatusActive)
	peer.mu.Lock()
	peer.saidActive = true
	peer.mu.Unlock()
	stub := &stubServer{members: h.members}
	h.server = stub
	h.performHealthChecks() // as recorded, before either is asked
	stub.broadcastStates = nil
	h.deepCheck = func(m *Member) (membershipVerdict, MemberStatus) {
		if m == next {
			return membershipConfirmed, StatusActive
		}
		return membershipConfirmed, StatusPassive
	}

	deepCycle(h)
	if got := peer.GetStatus(); got != StatusActive {
		t.Errorf("recorded as %v: the broadcast that follows says that nobody is Active", got)
	}
	if stub.broadcastStates != nil {
		t.Errorf("broadcast %v as a change, and nothing had changed", stub.broadcastStates)
	}

	next.SetStatus(StatusActive) // its broadcast has arrived
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusPassive {
		t.Errorf("recorded as %v next to the new Active, want Passive", got)
	}
}

// The node that takes a group over reports the handoff until the last address is up.
func TestAnActiveThatIsStillTakingOverHasSaidSo(t *testing.T) {
	h, peer, _ := newDeniedActiveChecker(t)
	h.deepCheck = nil
	peer.SetStatus(StatusActive)
	servePeer(t, peer, &rpc.HealthCheckResponse{Success: true, ClusterToken: "token-a", NodeId: peer.ID,
		Status: rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE, HandoffTo: peer.ID})
	deepCycle(h)
	peer.mu.Lock()
	defer peer.mu.Unlock()
	if !peer.saidActive {
		t.Error("it said it was Active, and that was not taken in")
	}
}

// Until it has said so a restart cannot be told from a promotion, which costs a long wait. So it
// is asked on every pass, not every fifth.
func TestAPeerRecordedAsActiveIsAskedUntilItHasSaidSo(t *testing.T) {
	h, peer, role := newDeniedActiveChecker(t)
	calls := 0
	h.deepCheck = func(*Member) (membershipVerdict, MemberStatus) { calls++; return membershipConfirmed, *role }
	peer.SetStatus(StatusActive)
	*role = StatusPassive
	runCycles(h, 2)
	*role = StatusActive
	runCycles(h, 2)
	if calls != 3 {
		t.Errorf("asked %d times in four passes, want 3: until the pass in which it said so", calls)
	}
}

// Without a second answer the first one is too old to act on. The peer is asked again later.
func TestADenialThatCannotBeRepeatedIsNotActedOn(t *testing.T) {
	for _, second := range []membershipVerdict{membershipConfirmed, membershipUnverified} {
		h, peer, _ := newDeniedActiveChecker(t)
		deepCycle(h)
		asked := 0
		h.deepCheck = func(*Member) (membershipVerdict, MemberStatus) {
			if asked++; asked == 1 {
				return membershipConfirmed, StatusPassive
			}
			return second, StatusUnknown
		}
		deepCycle(h)
		if got := peer.GetStatus(); got != StatusActive || asked != 2 {
			t.Errorf("verdict %v: recorded as %v after asking %d times, want Active after 2", second, got, asked)
		}
	}
}

// A node that has just been elected can be too busy with the group's addresses to answer again.
func TestADenialWaitsForAMemberThatNoLongerAnswers(t *testing.T) {
	h, peer, next := newDeniedActiveTrio(t)
	next.SetStatus(StatusPassive)
	peer.SetStatus(StatusActive)
	peer.mu.Lock()
	peer.saidActive = true
	peer.mu.Unlock()
	stub := &stubServer{members: h.members}
	h.server = stub
	h.performHealthChecks() // as recorded, before either is asked
	stub.broadcastStates = nil
	var asked atomic.Int32
	silent := true
	h.deepCheck = func(m *Member) (membershipVerdict, MemberStatus) {
		if m == next && silent && asked.Add(1) > 1 {
			return membershipUnverified, StatusUnknown
		}
		return membershipConfirmed, StatusPassive
	}
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusActive || stub.broadcastStates != nil {
		t.Errorf("recorded as %v, broadcast %v; %s may have been elected", got, stub.broadcastStates, next.ID)
	}

	// Recorded as Unknown by the next full check, it holds nothing up any more.
	deepCycle(h)
	if got := peer.GetStatus(); got != StatusPassive {
		t.Errorf("recorded as %v with %s recorded as %v, want Passive", got, next.ID, next.GetStatus())
	}
}

// Neither holds the correction up, however often it is asked: an older build does not say what it
// is, and a Witness cannot be elected.
func TestADenialDoesNotWaitForAMemberThatCannotSay(t *testing.T) {
	for _, witness := range []bool{false, true} {
		h, peer, next := newDeniedActiveTrio(t)
		next.setWitness(witness)
		peer.SetStatus(StatusActive)
		peer.mu.Lock()
		peer.saidActive = true
		peer.mu.Unlock()
		var asked atomic.Int32
		h.deepCheck = func(m *Member) (membershipVerdict, MemberStatus) {
			if m == next && witness && asked.Add(1) > 1 {
				return membershipUnverified, StatusUnknown
			}
			if m == next {
				return membershipConfirmed, StatusUnknown
			}
			return membershipConfirmed, StatusPassive
		}
		deepCycle(h)
		if got := peer.GetStatus(); got != StatusPassive {
			t.Errorf("witness %v: recorded as %v, want Passive", witness, got)
		}
	}
}

// What a pass broadcasts is what it saw. A node that has taken another role since keeps it, which
// it does not when it is told of a decision.
func TestAPassBroadcastsWhatItSawAsThat(t *testing.T) {
	h, peer, role := newDeniedActiveChecker(t)
	stub := &stubServer{members: h.members}
	h.server = stub
	deepCycle(h) // the peer turns out to be Active
	*role = StatusPassive
	deepCycle(h) // and then Passive
	if got := stub.broadcastStates[peer.ID]; got != StatusPassive || stub.decided != 0 {
		t.Errorf("broadcast the peer as %v, %d times as a decision", got, stub.decided)
	}
}
