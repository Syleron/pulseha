package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

// tellOwnRole has s hear from a peer, at the next epoch, that its own role is st.
func tellOwnRole(t *testing.T, s *Server, id string, st membership.MemberStatus, observed bool) membership.MemberStatus {
	t.Helper()
	states := map[string]any{"member_states": map[string]int{id: int(st)}, "epoch": s.GetClusterEpoch() + 1, "leader_id": "other"}
	if observed {
		states["observed"] = true
	}
	payload, _ := json.Marshal(states)
	if _, err := s.ConfigSync(context.Background(), &rpc.ConfigSyncRequest{Config: payload}); err != nil {
		t.Fatal(err)
	}
	return s.memberList.GetMemberByID(id).GetStatus()
}

func newDemotedServer(t *testing.T, mode string) *Server {
	t.Helper()
	s, ml := newConfigSyncTestServer(t, "me", "other")
	s.config.Pulse.Mode = mode
	s.config.Groups = nil
	ml.GetMemberByID("me").SetStatus(membership.StatusActive)
	if resp, err := s.MakePassive(context.Background(), &rpc.MakePassiveRequest{NodeId: "me"}); err != nil || !resp.Success {
		t.Fatalf("demotion: %+v %v", resp, err)
	}
	return s
}

// A peer's health check broadcast, sent just before this node was demoted, arrives just after.
func TestAPeersOldViewDoesNotMakeADemotedNodeActiveAgain(t *testing.T) {
	s := newDemotedServer(t, "active-passive")
	if got := tellOwnRole(t, s, "me", membership.StatusActive, true); got != membership.StatusPassive {
		t.Errorf("%v again, by what a peer had seen before the demotion", got)
	}
}

// A handoff that fails gives the group back at once, and that is a decision.
func TestAPeersDecisionIsTakenRightAfterADemotion(t *testing.T) {
	s := newDemotedServer(t, "active-passive")
	if got := tellOwnRole(t, s, "me", membership.StatusActive, false); got != membership.StatusActive {
		t.Errorf("%v after a peer decided it is Active", got)
	}
}

// A role given by a peer's decision is a new one too, and what others saw before it is old.
func TestAPeersOldViewDoesNotUndoAnothersDecision(t *testing.T) {
	s := newDemotedServer(t, "active-passive")
	s.ownRole.mu.Lock()
	s.ownRole.taken = time.Now().Add(-time.Hour)
	s.ownRole.mu.Unlock()
	if got := tellOwnRole(t, s, "me", membership.StatusActive, false); got != membership.StatusActive {
		t.Fatalf("setup: %v after a peer decided it is Active", got)
	}
	if got := tellOwnRole(t, s, "me", membership.StatusPassive, true); got != membership.StatusActive {
		t.Errorf("%v, by what a peer had seen before it was made Active", got)
	}
}

// Only for as long as such a broadcast can be on its way. A node that missed a decision, or has
// only started, still learns its role from its peers.
func TestAPeersViewIsTakenOnceTheRoleIsOld(t *testing.T) {
	s := newDemotedServer(t, "active-passive")
	s.ownRole.mu.Lock()
	s.ownRole.taken = time.Now().Add(-s.demotionTimeout())
	s.ownRole.mu.Unlock()
	if got := tellOwnRole(t, s, "me", membership.StatusActive, true); got != membership.StatusActive {
		t.Errorf("%v: a role taken long ago is kept against every peer", got)
	}

	fresh, ml := newConfigSyncTestServer(t, "me", "other")
	fresh.config.Pulse.Mode = "active-passive"
	ml.GetMemberByID("me").SetStatus(membership.StatusPassive)
	if got := tellOwnRole(t, fresh, "me", membership.StatusActive, true); got != membership.StatusActive {
		t.Errorf("%v: a daemon that has only started keeps its role against every peer", got)
	}
}

// In active-active the coordinator's view settles roles, and there is no handoff to undo.
func TestAPeersViewIsTakenInActiveActive(t *testing.T) {
	s := newDemotedServer(t, "active-active")
	if got := tellOwnRole(t, s, "me", membership.StatusActive, true); got != membership.StatusActive {
		t.Errorf("%v, want Active", got)
	}
}

// The same broadcast, sent just before an election is won, arrives while the addresses come up.
func TestAPeersOldViewDoesNotDemoteANodeThatWasJustPromoted(t *testing.T) {
	s, ml := newConfigSyncTestServer(t, "me", "other")
	s.config.Pulse.Mode = "active-passive"
	s.config.Groups = nil
	ml.GetMemberByID("me").SetStatus(membership.StatusPassive)
	ml.GetMemberByID("other").SetStatus(membership.StatusPassive)
	s.performPromotionAsync("me", nil, false)
	if got := ml.GetMemberByID("me").GetStatus(); got != membership.StatusActive {
		t.Fatalf("setup: %v after its promotion", got)
	}
	if got := tellOwnRole(t, s, "me", membership.StatusPassive, true); got != membership.StatusActive {
		t.Errorf("%v, by what a peer had seen before the promotion", got)
	}
}

// Between real servers: c still has a as Active and loses sight of a fourth member, which its
// health check broadcasts. a has handed the group to b in the meantime.
func TestAHealthCheckBroadcastDoesNotUndoAHandoff(t *testing.T) {
	servers := map[string]*Server{}
	addresses := map[string]string{}
	for _, id := range []string{"a", "b", "c"} {
		s := newVotingServer(t, id)
		s.config.Pulse.Mode = "active-passive"
		s.config.Groups = nil
		s.config.Nodes["d"] = &config.Node{Hostname: "d", IP: "127.0.0.1", Port: "1"}
		if err := s.memberList.AddMember("d", "d", "127.0.0.1", "1"); err != nil {
			t.Fatal(err)
		}
		for other, m := range s.memberList.MembersSnapshot() {
			m.SetStatus(membership.StatusPassive)
			if other == "a" {
				m.SetStatus(membership.StatusActive)
			}
		}
		servers[id] = s
		addresses[id] = serveVoter(t, s)
	}
	for _, s := range servers {
		for id, addr := range addresses {
			setVoterAddress(t, s, id, addr)
			s.memberList.GetMemberByID(id).SetEndpoint(s.config.Nodes[id].IP, s.config.Nodes[id].Port, id)
		}
	}
	a, b, c := servers["a"], servers["b"], servers["c"]
	if resp, err := b.MakePassive(context.Background(), &rpc.MakePassiveRequest{NodeId: "a", HandoffTo: "b"}); err != nil || !resp.Success {
		t.Fatalf("demotion over RPC: %+v %v", resp, err)
	}

	h := membership.NewHealthChecker(c.memberList, c.logger)
	h.SetServerReference(c)
	before := a.GetClusterEpoch()
	h.Start(20 * time.Millisecond)
	t.Cleanup(h.Stop)
	waitFor(t, 10*time.Second, func() bool {
		return a.GetClusterEpoch() > before && a.memberList.GetMemberByID("d").GetStatus() == membership.StatusUnknown
	}, "c never told a that d is gone")
	if got := a.memberList.GetMemberByID("a").GetStatus(); got != membership.StatusPassive {
		t.Errorf("a is %v again after it handed the group to b", got)
	}
}
