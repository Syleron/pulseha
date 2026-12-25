package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

// rejoinAs is what a leave followed by a join under a new id does to a voter's
// config, without restarting the daemon.
func rejoinAs(t *testing.T, s *Server, id string) {
	t.Helper()
	old := s.config.Pulse.LocalNode
	s.config.Nodes[id] = s.config.Nodes[old]
	delete(s.config.Nodes, old)
	s.config.Pulse.LocalNode = id
	renameMember(t, s, old, id)
}

func renameMember(t *testing.T, s *Server, old, id string) {
	t.Helper()
	if err := s.memberList.RemoveMember(old); err != nil {
		t.Fatal(err)
	}
	if err := s.memberList.AddMember(id, id, "127.0.0.1", "1"); err != nil {
		t.Fatal(err)
	}
	s.memberList.GetMemberByID(id).SetStatus(membership.StatusPassive)
}

func prepare(t *testing.T, s *Server, subject string, ballot uint64) *rpc.RequestVoteResponse {
	t.Helper()
	r := nodeProposal(s, subject, ballot)
	r.MemberIds = votingMembers(s.config)
	r.Epoch = s.GetClusterEpoch() + 1
	r.Phase = "prepare"
	resp, err := s.RequestVote(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// The rejoined node takes the lowest id, so it is the one that has to propose:
// when its votes failed, nobody else would try and the cluster had no Active.
func TestRejoinedNodeCanWinAnElectionWithoutARestart(t *testing.T) {
	peers := []*Server{newVotingServer(t, "a"), newVotingServer(t, "b"), newVotingServer(t, "c")}
	linkVoters(t, peers...)
	if _, err := runNodeRound(t, peers[2], "c"); err != nil {
		t.Fatalf("before the rejoin: %v", err)
	}

	rejoined := peers[2]
	rejoinAs(t, rejoined, "0")
	for _, s := range peers[:2] {
		s.config.Nodes["0"] = s.config.Nodes["c"]
		delete(s.config.Nodes, "c")
		renameMember(t, s, "c", "0")
	}
	// The join broadcasts the next epoch, which every member adopts.
	for _, s := range peers {
		s.clusterEpoch = 5
	}

	session, err := runNodeRound(t, rejoined, "0")
	if err != nil || session.Result == nil || !session.Result.Passed {
		t.Fatalf("the rejoined node could not win a vote: %+v %v", session, err)
	}
}

// Each identity keeps its own promises: the new one starts clean, and the old
// one's survive on disk and bind it again if it returns.
func TestVotesFollowTheNodeIdentity(t *testing.T) {
	s := newVotingServer(t, "a")
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "votes-"+voteIdentity(s.config)+".json")
	s.voteStatePath = oldPath

	resp, err := preparedTestVote(s, nodeProposal(s, "a", 7))
	if err != nil || !resp.Granted {
		t.Fatal(resp, err)
	}
	before, err := os.ReadFile(oldPath)
	if err != nil {
		t.Fatal(err)
	}

	rejoinAs(t, s, "z")
	if resp := prepare(t, s, "z", 1); !resp.Granted || resp.AcceptedBallot != 0 {
		t.Fatalf("the new identity did not start with a clean vote: %v", resp)
	}
	if _, err := os.Stat(filepath.Join(dir, "votes-"+voteIdentity(s.config)+".json")); err != nil {
		t.Fatalf("the new identity's promise is not in its own file: %v", err)
	}
	after, err := os.ReadFile(oldPath)
	if err != nil || string(after) != string(before) {
		t.Fatalf("the old identity's promises changed: %v", err)
	}

	rejoinAs(t, s, "a")
	if resp := prepare(t, s, "b", 6); resp.Granted || resp.PromisedBallot != 7 {
		t.Fatalf("the returning identity broke its promise: %v", resp)
	}
	if resp := prepare(t, s, "b", 8); !resp.Granted || resp.AcceptedSubject != "a" {
		t.Fatalf("the returning identity forgot its acceptance: %v", resp)
	}
}

// Unusable state disables the identity it belongs to and not the next one.
func TestBrokenVotesDoNotOutliveTheirIdentity(t *testing.T) {
	s := newVotingServer(t, "a")
	if err := os.WriteFile(s.voteStatePath, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if resp := prepare(t, s, "a", 1); resp.Granted {
		t.Fatal("voted without readable state")
	}
	if resp := prepare(t, s, "a", 1); resp.Granted {
		t.Fatal("the failure did not stick")
	}
	rejoinAs(t, s, "z")
	if resp := prepare(t, s, "z", 1); !resp.Granted {
		t.Fatalf("the new identity inherited the old one's failure: %v", resp)
	}
}

// Changing identity must not take the node back to an epoch it has passed.
func TestChangingIdentityKeepsTheEpoch(t *testing.T) {
	s := newVotingServer(t, "a")
	s.voteEpochFloor.Store(9)
	if resp := prepare(t, s, "a", 1); !resp.Granted {
		t.Fatal(resp)
	}
	rejoinAs(t, s, "z")
	if resp := prepare(t, s, "z", 1); !resp.Granted || s.GetClusterEpoch() != 9 {
		t.Fatalf("epoch = %d, want 9 (%v)", s.GetClusterEpoch(), resp)
	}
}

// A third member still holding the rejoined node's old id must end up with the
// id the incoming config names. Which one survived used to depend on map order,
// so this repeats it: the old id won about one run in eight.
func TestConfigSyncReplacesARejoinedNodesOldID(t *testing.T) {
	for _, match := range []string{"hostname and endpoint", "hostname", "endpoint"} {
		t.Run(match, func(t *testing.T) {
			for i := 0; i < 60; i++ {
				s, ml := newConfigSyncTestServer(t, "b", "a", "old")
				s.adoptConfigStamp(configStamp{version: 1, origin: "a"})

				rejoined := *s.config.Nodes["old"]
				switch match {
				case "hostname":
					rejoined.IP = "192.0.2.99"
				case "endpoint":
					rejoined.Hostname = "renamed"
				}
				incoming := &config.Config{Pulse: s.config.Pulse, Groups: s.config.Groups,
					Nodes: map[string]*config.Node{"a": s.config.Nodes["a"], "b": s.config.Nodes["b"], "new": &rejoined}}
				incoming.Pulse.LocalNode = "a"
				applyConfigPayload(t, s, incoming, nil, "a", configStamp{version: 2, origin: "a"})
				s.awaitAsyncReconfigures()

				if got := votingMembers(s.currentConfig()); !slices.Equal(got, []string{"a", "b", "new"}) {
					t.Fatalf("run %d: members are %v, want a, b, new", i, got)
				}
				if ml.GetMemberByID("old") != nil || ml.GetMemberByID("new") == nil {
					t.Fatalf("run %d: the member list did not follow the config", i)
				}
			}
		})
	}
}

// Only a node that came back is replaced. One the sender has simply not heard of
// is still kept.
func TestConfigSyncKeepsANodeTheSenderDoesNotKnow(t *testing.T) {
	s, _ := newConfigSyncTestServer(t, "b", "a", "c")
	incoming := &config.Config{Pulse: s.config.Pulse, Groups: s.config.Groups,
		Nodes: map[string]*config.Node{"a": s.config.Nodes["a"], "b": s.config.Nodes["b"]}}
	applyConfigPayload(t, s, incoming, nil, "a", configStamp{version: 2, origin: "a"})
	s.awaitAsyncReconfigures()
	if got := votingMembers(s.currentConfig()); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("members are %v, want a, b, c", got)
	}
}

func TestDuplicateNodesAreResolvedTheSameWayEveryTime(t *testing.T) {
	node := func(host, ip string) *config.Node { return &config.Node{Hostname: host, IP: ip, Port: "8443"} }
	for _, tc := range []struct {
		name  string
		local string
		nodes map[string]*config.Node
		want  []string
	}{
		{"local id wins", "z", map[string]*config.Node{"m": node("h", "192.0.2.1"), "z": node("h", "192.0.2.1")}, []string{"m"}},
		{"placeholder loses", "l", map[string]*config.Node{"peer": node("h", "192.0.2.1"), "z": node("h", "192.0.2.1")}, []string{"peer"}},
		{"hostname as id loses", "l", map[string]*config.Node{"h": node("h", "192.0.2.1"), "z": node("h", "192.0.2.1")}, []string{"h"}},
		{"otherwise lowest id", "l", map[string]*config.Node{"y": node("h", "192.0.2.1"), "z": node("h", "192.0.2.2")}, []string{"z"}},
		{"a dropped entry drops nobody else", "l", map[string]*config.Node{
			"x": node("h", "192.0.2.1"), "y": node("h", "192.0.2.2"), "z": node("other", "192.0.2.2")}, []string{"y"}},
		{"unset fields are not a match", "l", map[string]*config.Node{"y": node("", ""), "z": node("", "")}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 20; i++ {
				if got := duplicateNodes(tc.nodes, tc.local); !slices.Equal(got, tc.want) {
					t.Fatalf("run %d: dropped %v, want %v", i, got, tc.want)
				}
			}
		})
	}
}
