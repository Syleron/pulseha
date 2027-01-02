package membership

import (
	"io"
	"testing"
	"time"

	log "github.com/charmbracelet/log"
	"github.com/syleron/pulseha/packages/config"
)

// Members used to be checked one after another, so one that was down held up the pass
// by the 2s its check takes to give up. A Witness that was only switched off therefore
// added seconds to noticing that the Active had died.

// newParallelTestChecker builds a checker whose next pass deep-checks every peer. The
// peers start Passive.
func newParallelTestChecker(peerIDs ...string) (*HealthChecker, map[string]*Member, *stubServer) {
	cfg := &config.Config{
		Pulse: config.Local{Mode: "active-passive", LocalNode: "node-local", FailOverLimit: 10000},
		Nodes: map[string]*config.Node{"node-local": {Hostname: "node-local"}},
	}
	members := []*Member{newAATestMember("node-local", "node-local", StatusPassive, nil)}
	peers := map[string]*Member{}
	for _, id := range peerIDs {
		cfg.Nodes[id] = &config.Node{Hostname: id}
		peers[id] = newAATestMember(id, id, StatusPassive, nil)
		members = append(members, peers[id])
	}
	ml := newAATestMemberList(cfg, members...)
	h := NewHealthChecker(ml, log.New(io.Discard))
	stub := &stubServer{members: ml}
	h.server = stub
	h.deepCheckCounter = 4 // the next pass is the fifth
	return h, peers, stub
}

// Every check is under way before any has finished.
func TestPeersAreCheckedAtTheSameTime(t *testing.T) {
	h, peers, _ := newParallelTestChecker("node-a", "node-b", "witness")

	arrived := make(chan struct{}, len(peers))
	all := make(chan struct{})
	go func() {
		for range peers {
			<-arrived
		}
		close(all)
	}()
	h.deepCheck = func(m *Member) (membershipVerdict, MemberStatus) {
		arrived <- struct{}{}
		select {
		case <-all:
			return membershipConfirmed, StatusPassive
		case <-time.After(5 * time.Second):
			t.Errorf("%s was being checked and the others had not been started", m.ID)
			return membershipUnverified, StatusUnknown
		}
	}

	h.performHealthChecks()

	for id, m := range peers {
		if got := statusOf(m); got != StatusPassive {
			t.Errorf("%s = %s after every peer answered, want Passive", id, StatusToString(got))
		}
	}
}

// A dead peer is marked so while another is still being waited for, rather than at the
// end of the pass.
func TestADeadPeerIsNoticedWhileAnotherIsStillBeingChecked(t *testing.T) {
	h, peers, _ := newParallelTestChecker("node-dead", "witness")

	noticed := make(chan struct{})
	h.deepCheck = func(m *Member) (membershipVerdict, MemberStatus) {
		if m.ID == "witness" {
			select {
			case <-noticed:
			case <-time.After(5 * time.Second):
				t.Error("the dead peer was not noticed until the slow one had finished")
			}
		}
		return membershipUnverified, StatusUnknown
	}
	go func() {
		for statusOf(peers["node-dead"]) != StatusUnknown {
			time.Sleep(time.Millisecond)
		}
		close(noticed)
	}()

	h.performHealthChecks()
}

// Each answer lands on the member that gave it, latches included.
func TestEachAnswerIsForItsOwnMember(t *testing.T) {
	h, peers, _ := newParallelTestChecker("node-up", "node-foreign", "node-wedged")
	h.deepCheck = func(m *Member) (membershipVerdict, MemberStatus) {
		switch m.ID {
		case "node-foreign":
			return membershipRejected, StatusUnknown
		case "node-wedged":
			return membershipUnverified, StatusUnknown
		}
		return membershipConfirmed, StatusPassive
	}

	h.performHealthChecks()

	for id, want := range map[string]struct {
		status              MemberStatus
		rejected, unsettled bool
	}{
		"node-up":      {StatusPassive, false, false},
		"node-foreign": {StatusUnknown, true, false},
		"node-wedged":  {StatusUnknown, false, true},
	} {
		if got := statusOf(peers[id]); got != want.status {
			t.Errorf("%s = %s, want %s", id, StatusToString(got), StatusToString(want.status))
		}
		if h.membershipCheckFailed[id] != want.rejected || h.membershipUnresolved[id] != want.unsettled ||
			h.membershipRetry[id] != want.unsettled {
			t.Errorf("%s: rejected %v, unresolved %v, retry %v; want %v, %v, %v", id,
				h.membershipCheckFailed[id], h.membershipUnresolved[id], h.membershipRetry[id],
				want.rejected, want.unsettled, want.unsettled)
		}
	}
}

// slowBroadcast holds up a state broadcast, as a peer that is down does.
type slowBroadcast struct {
	*stubServer
	entered, release chan struct{}
}

func (s *slowBroadcast) BroadcastClusterState(states map[string]MemberStatus, epoch int64, leaderID string,
	leases map[string]string) error {
	select {
	case <-s.entered:
	default:
		close(s.entered)
	}
	<-s.release
	return s.stubServer.BroadcastClusterState(states, epoch, leaderID, leases)
}

func (s *slowBroadcast) BroadcastObservedStates(states map[string]MemberStatus, epoch int64, leaderID string) error {
	return s.BroadcastClusterState(states, epoch, leaderID, nil)
}

// LastHCResponse says when a member answered. An answer can now wait behind the
// broadcast for a member that went first, and dating it from when the pass got to it
// would hide that much of a silence that had already begun.
func TestAnAnswerIsDatedWhenItCame(t *testing.T) {
	h, peers, stub := newParallelTestChecker("node-dead", "node-up")
	slow := &slowBroadcast{stub, make(chan struct{}), make(chan struct{})}
	h.server = slow

	h.deepCheck = func(m *Member) (membershipVerdict, MemberStatus) {
		if m.ID == "node-dead" {
			return membershipUnverified, StatusUnknown
		}
		<-slow.entered // answers once the pass is busy telling peers about the dead one
		return membershipConfirmed, StatusPassive
	}
	var released time.Time
	go func() {
		<-slow.entered
		time.Sleep(100 * time.Millisecond)
		released = time.Now()
		close(slow.release)
	}()

	h.performHealthChecks()

	up := peers["node-up"]
	up.mu.Lock()
	defer up.mu.Unlock()
	if up.LastHCResponse.IsZero() || !up.LastHCResponse.Before(released) {
		t.Errorf("answered before %v and was dated %v", released, up.LastHCResponse)
	}
}

// With no config the pass used to leave a member that answered locked for good.
func TestAPassWithoutAConfigLeavesNoMemberLocked(t *testing.T) {
	h, peers, _ := newParallelTestChecker("node-up")
	h.deepCheck = func(*Member) (membershipVerdict, MemberStatus) { return membershipConfirmed, StatusPassive }
	for _, m := range h.members.Members {
		if m.ID == "node-local" {
			delete(h.members.Members, m.ID) // it is recognised by its config
		}
	}
	h.members.config = nil

	h.performHealthChecks()

	if !peers["node-up"].mu.TryLock() {
		t.Fatal("the member is still locked after the pass")
	}
	peers["node-up"].mu.Unlock()
}
