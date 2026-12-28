package server

import (
	"testing"
	"time"

	"github.com/syleron/pulseha/internal/membership"
)

// The daemons of a three-node cluster restarted at once: b and c learn that a is Active from
// its old daemon, and its new one is Passive before either of them misses it. With real voters
// and real health checks, a has to be electable again.
func TestAMemberWhosePeersHeardItsOldDaemonCanBeElected(t *testing.T) {
	servers := map[string]*Server{}
	addresses := map[string]string{}
	for _, id := range []string{"a", "b", "c"} {
		s := newVotingServer(t, id)
		s.config.Pulse.Mode = "active-passive"
		s.config.Groups = nil
		for other, m := range s.memberList.MembersSnapshot() {
			m.SetStatus(membership.StatusUnknown)
			if other == id {
				m.SetStatus(membership.StatusPassive)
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
	a := servers["a"]
	recorded := func(s *Server, of string) membership.MemberStatus { return s.memberList.GetMemberByID(of).GetStatus() }

	// b asks a itself. c only knows it from a broadcast, and has to be corrected by one.
	a.memberList.GetMemberByID("a").SetStatus(membership.StatusActive) // the old daemon
	servers["c"].memberList.GetMemberByID("a").SetStatus(membership.StatusActive)
	b := servers["b"]
	h := membership.NewHealthChecker(b.memberList, b.logger)
	h.SetServerReference(b)
	h.Start(20 * time.Millisecond)
	t.Cleanup(h.Stop)
	waitFor(t, 5*time.Second, func() bool {
		return recorded(b, "a") == membership.StatusActive && a.GetLeaderID() == "a" && servers["c"].GetLeaderID() == "a"
	}, "b never heard that a is Active, or did not say so")

	// The new daemon. Set until it holds: what b broadcast above can still be on its way in.
	for range 10 {
		for _, id := range []string{"a", "b", "c"} {
			a.memberList.GetMemberByID(id).SetStatus(membership.StatusPassive)
		}
		time.Sleep(5 * time.Millisecond)
	}
	waitFor(t, 5*time.Second, func() bool { return runElection(t, a, "a") }, "nobody can be elected: b and c still hold a to be Active")
	if got := recorded(servers["c"], "a"); got == membership.StatusActive {
		t.Errorf("c still has a as %v: b did not broadcast what it learned", got)
	}
}
