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

	a.memberList.GetMemberByID("a").SetStatus(membership.StatusActive) // the old daemon
	for _, id := range []string{"b", "c"} {
		h := membership.NewHealthChecker(servers[id].memberList, servers[id].logger)
		h.Start(20 * time.Millisecond)
		t.Cleanup(h.Stop)
	}
	waitFor(t, 5*time.Second, func() bool {
		return recorded(servers["b"], "a") == membership.StatusActive && recorded(servers["c"], "a") == membership.StatusActive
	}, "b and c never heard that a is Active")

	a.memberList.GetMemberByID("a").SetStatus(membership.StatusPassive) // the new one
	a.memberList.GetMemberByID("b").SetStatus(membership.StatusPassive)
	a.memberList.GetMemberByID("c").SetStatus(membership.StatusPassive)
	if runElection(t, a, "a") {
		t.Fatal("setup: elected although b and c know an Active")
	}
	waitFor(t, 5*time.Second, func() bool { return runElection(t, a, "a") }, "nobody can be elected: b and c still hold a to be Active")
}
