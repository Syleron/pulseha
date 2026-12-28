package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/charmbracelet/log"
	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
	"google.golang.org/grpc"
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
	s.memberList.ForgetMember(old)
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
	// Under the locks: a vote of the round before can still be on its way to a peer.
	for _, s := range peers[:2] {
		s.Lock()
		s.config.Lock()
		s.config.Nodes["0"] = s.config.Nodes["c"]
		delete(s.config.Nodes, "c")
		s.config.Unlock()
		s.Unlock()
		renameMember(t, s, "c", "0")
	}
	// The join broadcasts the next epoch, which every member adopts.
	for _, s := range peers {
		s.Lock()
		s.clusterEpoch = 5
		s.Unlock()
	}

	session, err := runNodeRound(t, rejoined, "0")
	if err != nil || session.Result == nil || !session.Result.Passed {
		t.Fatalf("the rejoined node could not win a vote: %+v %v", session, err)
	}
}

// Each identity keeps its own promises: the new one starts clean in the next
// epoch, and the old one's survive on disk and bind it again if it returns.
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

	// Back again before it voted as anybody else.
	rejoinAs(t, s, "z")
	rejoinAs(t, s, "a")
	if resp := prepare(t, s, "b", 6); resp.Granted || resp.PromisedBallot != 7 {
		t.Fatalf("the returning identity broke its promise: %v", resp)
	}

	rejoinAs(t, s, "z")
	if resp := prepare(t, s, "z", 8); resp.Granted {
		t.Fatalf("voted again in the same epoch under the new identity: %v", resp)
	}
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

}

func TestAReturningIdentityKeepsItsAcceptance(t *testing.T) {
	s := newVotingServer(t, "a")
	s.voteStatePath = filepath.Join(t.TempDir(), votesFile(voteIdentity(s.config)))
	if resp, err := preparedTestVote(s, nodeProposal(s, "a", 7)); err != nil || !resp.Granted {
		t.Fatal(resp, err)
	}
	rejoinAs(t, s, "z")
	rejoinAs(t, s, "a")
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
	if err := os.Remove(s.voteStatePath); err != nil {
		t.Fatal(err)
	}
	if resp := prepare(t, s, "a", 1); resp.Granted {
		t.Fatal("the failure did not stick")
	}
	rejoinAs(t, s, "z")
	if resp := prepare(t, s, "z", 1); !resp.Granted {
		t.Fatalf("the new identity inherited the old one's failure: %v", resp)
	}
}

// Changing identity must not take the node back to an epoch it has passed,
// including when it returns to an id that last voted long ago.
func TestChangingIdentityKeepsTheEpoch(t *testing.T) {
	s := newVotingServer(t, "a")
	s.voteStatePath = filepath.Join(t.TempDir(), "votes-"+voteIdentity(s.config)+".json")
	if resp := prepare(t, s, "a", 1); !resp.Granted {
		t.Fatal(resp)
	}
	s.voteEpochFloor.Store(9)
	// a comes back to find that this machine voted as z in epoch 10, so it is one on.
	for _, as := range []struct {
		id    string
		epoch int64
	}{{"z", 9}, {"a", 10}} {
		rejoinAs(t, s, as.id)
		if _, err := s.votingEpoch(s.config); err != nil {
			t.Fatal(err)
		}
		if resp := prepare(t, s, as.id, 2); !resp.Granted || s.GetClusterEpoch() != as.epoch {
			t.Fatalf("as %s: epoch = %d, want %d (%v)", as.id, s.GetClusterEpoch(), as.epoch, resp)
		}
	}
}

// newMachineNamedTwiceServer is node local in a cluster whose hostnames are not
// its ids. With hostname == id the old entry reads as a placeholder, and the
// dedupe in loadInitialMembers would drop it whatever ConfigSync did.
func newMachineNamedTwiceServer(t *testing.T, local string, peers ...string) (*Server, *membership.MemberList) {
	t.Helper()
	s, ml := newConfigSyncTestServer(t, local, peers...)
	s.config.Pulse.Mode = "active-passive"
	for id, node := range s.config.Nodes {
		node.Hostname = "host-" + id
		ml.GetMemberByID(id).SetStatus(membership.StatusPassive)
	}
	s.adoptConfigStamp(configStamp{version: 1, origin: "a"})
	return s, ml
}

// configNaming is s's config as the member called sender would send it.
func configNaming(s *Server, sender string, nodes map[string]*config.Node) *config.Config {
	cfg := &config.Config{Pulse: s.config.Pulse, Groups: s.config.Groups, Nodes: nodes}
	cfg.Pulse.LocalNode = sender
	return cfg
}

// A third member still holding the rejoined node's old id must end up with the
// id the incoming config names. "zz" sorts last, so that choosing the lowest id
// gives the wrong answer.
func TestConfigSyncReplacesARejoinedNodesOldID(t *testing.T) {
	for _, match := range []string{"hostname and endpoint", "hostname", "endpoint"} {
		t.Run(match, func(t *testing.T) {
			s, ml := newMachineNamedTwiceServer(t, "b", "a", "old")
			rejoined := *s.config.Nodes["old"]
			switch match {
			case "hostname":
				rejoined.IP = "192.0.2.99"
			case "endpoint":
				rejoined.Hostname = "renamed"
			}
			incoming := configNaming(s, "a", map[string]*config.Node{"a": s.config.Nodes["a"], "b": s.config.Nodes["b"], "zz": &rejoined})
			applyConfigPayload(t, s, incoming, nil, "a", configStamp{version: 2, origin: "a"})
			s.awaitAsyncReconfigures()

			if got := votingMembers(s.currentConfig()); !slices.Equal(got, []string{"a", "b", "zz"}) {
				t.Fatalf("members are %v, want a, b, zz", got)
			}
			if ml.GetMemberByID("old") != nil || ml.GetMemberByID("zz") == nil {
				t.Fatal("the member list did not follow the config")
			}
		})
	}
}

// The old id's machine was renamed, it did not fail. Treating it as a failed
// member handed its last known addresses to the first member available, which
// made this node Active with no vote while the real Active was only unknown here.
func TestDroppingAnOldIDDoesNotMoveItsAddresses(t *testing.T) {
	hold := func(ml *membership.MemberList) {
		ml.GetMemberByID("a").SetStatus(membership.StatusUnknown)
		ml.GetMemberByID("old").SetClaim(membership.Claim{Status: membership.StatusUnknown, ActiveIPs: []string{"10.0.0.1/24"}})
	}
	check := func(t *testing.T, ml *membership.MemberList) {
		t.Helper()
		if ml.GetMemberByID("old") != nil {
			t.Error("the old id is still a member")
		}
		if b := ml.GetMemberByID("b"); b.GetStatus() != membership.StatusPassive || len(b.GetActiveIPs()) != 0 {
			t.Errorf("this node is %v holding %v, want Passive holding nothing", b.GetStatus(), b.GetActiveIPs())
		}
	}
	t.Run("config sync", func(t *testing.T) {
		s, ml := newMachineNamedTwiceServer(t, "b", "a", "old")
		hold(ml)
		incoming := configNaming(s, "a", map[string]*config.Node{"a": s.config.Nodes["a"], "b": s.config.Nodes["b"], "zz": s.config.Nodes["old"]})
		applyConfigPayload(t, s, incoming, nil, "a", configStamp{version: 2, origin: "a"})
		s.awaitAsyncReconfigures()
		check(t, ml)
	})
	t.Run("duplicate in the held config", func(t *testing.T) {
		s, ml := newMachineNamedTwiceServer(t, "b", "a", "old")
		hold(ml)
		s.config.Nodes["new"] = s.config.Nodes["old"]
		if err := s.loadInitialMembers(s.config); err != nil {
			t.Fatal(err)
		}
		check(t, ml)
	})
	t.Run("join received", func(t *testing.T) {
		s, ml := newMachineNamedTwiceServer(t, "b", "a", "old")
		hold(ml)
		s.config.Pulse.ClusterToken = "token"
		old := s.config.Nodes["old"]
		resp, err := s.HandleNodeJoin(context.Background(), &rpc.JoinRequest{
			Token: "token", NodeId: "zz", Hostname: old.Hostname, BindIp: old.IP, BindPort: old.Port})
		if err != nil || !resp.Success {
			t.Fatal(resp, err)
		}
		check(t, ml)
	})
}

// A member that had not heard of the join changed the config, and its copy won.
// Only the rejoined node knows its own id for certain, so it says so, and the
// member that sent the stale copy follows.
func TestARejoinedNodeCorrectsAConfigNamingItsOldID(t *testing.T) {
	s, ml := newMachineNamedTwiceServer(t, "zz", "a", "b")
	mine := *s.config.Nodes["zz"]
	mine.TLSCert = ""
	stale := configNaming(s, "b", map[string]*config.Node{"a": s.config.Nodes["a"], "b": s.config.Nodes["b"], "old": &mine})
	stale.Groups = map[string][]string{"group1": {"10.0.0.9/24"}}
	applyConfigPayload(t, s, stale, nil, "b", configStamp{version: 5, origin: "b"})
	s.awaitAsyncReconfigures()

	held := s.currentConfig()
	if got := votingMembers(held); !slices.Equal(got, []string{"a", "b", "zz"}) {
		t.Fatalf("the rejoined node holds %v, want a, b, zz", got)
	}
	if !slices.Equal(held.Groups["group1"], []string{"10.0.0.9/24"}) {
		t.Error("the change that came with the stale copy was lost")
	}
	if ml.GetMemberByID("old") != nil {
		t.Error("the old id is a member")
	}
	stamp := s.loadConfigStamp()
	if stamp.version != 6 || stamp.origin != "zz" {
		t.Fatalf("holds version %d from %q; the correction was not published as the next version", stamp.version, stamp.origin)
	}

	// The version is minted for the corrected content. Dropping the old id only
	// afterwards would let the broadcast carry both.
	if hash, err := sharedConfigHash(held); err != nil || hash != held.Stamp.Content {
		t.Errorf("version 6 was minted for other content than this node holds (%v)", err)
	}

	peer, _ := newMachineNamedTwiceServer(t, "b", "a", "old")
	peer.config.Nodes["old"].IP, peer.config.Nodes["old"].Hostname = mine.IP, mine.Hostname
	peer.adoptConfigStamp(configStamp{version: 5, origin: "b"})
	applyConfigPayload(t, peer, held, nil, "zz", stamp)
	peer.awaitAsyncReconfigures()
	if got := votingMembers(peer.currentConfig()); !slices.Equal(got, []string{"a", "b", "zz"}) {
		t.Fatalf("the member that sent the stale copy holds %v, want a, b, zz", got)
	}
}

// A node the cluster removed, or whose hostname another machine now uses, has
// nothing to correct. Publishing itself would undo the removal, or start two
// machines overwriting each other.
func TestANodeMissingFromAConfigDoesNotReaddItself(t *testing.T) {
	for _, tc := range []struct {
		name  string
		other *config.Node
	}{
		{"removed", nil},
		{"hostname in use elsewhere", &config.Node{Hostname: "host-zz", IP: "192.0.2.77", Port: "8443"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newMachineNamedTwiceServer(t, "zz", "a", "b")
			nodes := map[string]*config.Node{"a": s.config.Nodes["a"], "b": s.config.Nodes["b"]}
			if tc.other != nil {
				nodes["other"] = tc.other
			}
			applyConfigPayload(t, s, configNaming(s, "b", nodes), nil, "b", configStamp{version: 5, origin: "b"})
			s.awaitAsyncReconfigures()
			if stamp := s.loadConfigStamp(); stamp.version != 5 || stamp.origin != "b" {
				t.Errorf("published version %d from %q", stamp.version, stamp.origin)
			}
		})
	}
}

// A config can arrive with a machine already named twice. What is dropped must
// leave the config, the file and the member list, and never be the local node.
func TestLoadInitialMembersDropsDuplicatesEverywhere(t *testing.T) {
	s, ml := newMachineNamedTwiceServer(t, "zz", "a", "b")
	s.config.Nodes["old"] = s.config.Nodes["zz"]
	if err := ml.AddMemberQuiet("old"); err != nil {
		t.Fatal(err)
	}
	if err := s.loadInitialMembers(s.config); err != nil {
		t.Fatal(err)
	}
	want := []string{"a", "b", "zz"}
	if got := votingMembers(s.config); !slices.Equal(got, want) {
		t.Errorf("config names %v, want %v", got, want)
	}
	if ml.GetMemberByID("old") != nil {
		t.Error("the duplicate is still a member")
	}
	data, err := os.ReadFile(config.CONFIG_LOCATION)
	if err != nil {
		t.Fatal(err)
	}
	var saved config.Config
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if got := votingMembers(&saved); !slices.Equal(got, want) {
		t.Errorf("the file names %v, want %v", got, want)
	}
}

func TestAPlaceholderDoesNotReplaceARealID(t *testing.T) {
	old := &config.Node{Hostname: "h", IP: "192.0.2.1", Port: "8443"}
	if got := replacementFor(old, map[string]*config.Node{"peer": old}); got != "" {
		t.Errorf("replaced by %q", got)
	}
	bracketed := &config.Node{Hostname: "x", IP: "[2001:db8::1]", Port: "8443"}
	if got := replacementFor(&config.Node{Hostname: "y", IP: "2001:db8::1", Port: "8443"}, map[string]*config.Node{"n": bracketed}); got != "n" {
		t.Errorf("the same IPv6 address written differently was not matched")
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

// One machine is one vote per epoch, whatever it is called.
func TestARejoinedNodeDoesNotVoteTwiceInAnEpoch(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		t.Run(map[bool]string{false: "same process", true: "restarted"}[restarted], func(t *testing.T) {
			s := newVotingServer(t, "a")
			dir := t.TempDir()
			s.voteStatePath = filepath.Join(dir, votesFile(voteIdentity(s.config)))
			if resp := prepare(t, s, "a", 1); !resp.Granted {
				t.Fatal(resp)
			}
			epoch := s.GetClusterEpoch() + 1

			if restarted {
				s = newVotingServer(t, "a")
				s.voteStatePath = filepath.Join(dir, votesFile(voteIdentityOf("z")))
			}
			if err := s.barEarlierVotes("z", []string{"b", "c", "z"}); err != nil {
				t.Fatal(err)
			}
			if got := s.GetClusterEpoch(); got != epoch-1 {
				t.Errorf("recording the bar moved the epoch to %d; the join's config sync would look old", got)
			}
			rejoinAs(t, s, "z")
			r := nodeProposal(s, "b", 9)
			r.MemberIds, r.Epoch, r.Phase = votingMembers(s.config), epoch, "prepare"
			resp, err := s.RequestVote(context.Background(), r)
			if err != nil || resp.Granted {
				t.Fatalf("voted in epoch %d under both ids: %v %v", epoch, resp, err)
			}
			if resp := prepare(t, s, "b", 1); !resp.Granted || resp.Epoch != epoch+1 {
				t.Fatalf("cannot vote in the next epoch: %v", resp)
			}
			// The first promise fixes the electorate, as in any other epoch.
			state, err := readVotes(filepath.Join(dir, votesFile(voteIdentityOf("z"))), voteIdentityOf("z"))
			if err != nil || !slices.Equal(state.Electorate, votingMembers(s.config)) {
				t.Fatalf("electorate not recorded: %+v %v", state, err)
			}
		})
	}
}

func TestEarlierVotesThatDoNotBindTheNewID(t *testing.T) {
	setup := func(t *testing.T, electorate ...string) (*Server, string) {
		s := newVotingServer(t, "a")
		dir := t.TempDir()
		s.voteStatePath = filepath.Join(dir, votesFile(voteIdentity(s.config)))
		old := newVotes(voteIdentityOf("old"))
		old.Epoch, old.Electorate = 5000, electorate
		if err := writeVotes(filepath.Join(dir, votesFile(old.Identity)), old); err != nil {
			t.Fatal(err)
		}
		return s, dir
	}
	epochOf := func(t *testing.T, dir, id string) int64 {
		t.Helper()
		state, err := readVotes(filepath.Join(dir, votesFile(voteIdentityOf(id))), voteIdentityOf(id))
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return state.Epoch
	}
	t.Run("another cluster", func(t *testing.T) {
		s, dir := setup(t, "old", "x", "y", "z")
		if err := s.barEarlierVotes("z", []string{"b", "c", "z"}); err != nil || epochOf(t, dir, "z") != 0 {
			t.Fatalf("epoch %d, err %v", epochOf(t, dir, "z"), err)
		}
	})
	t.Run("members unknown", func(t *testing.T) {
		s, dir := setup(t, "old", "x", "y")
		if err := s.barEarlierVotes("z", nil); err != nil || epochOf(t, dir, "z") != 5001 {
			t.Fatalf("epoch %d, err %v", epochOf(t, dir, "z"), err)
		}
	})
	// A join refuses to start over such a file. Once it is under way, or done, the
	// readable ones still count.
	t.Run("an unreadable file", func(t *testing.T) {
		s, dir := setup(t, "b", "old")
		if err := s.checkEarlierVotes(); err != nil {
			t.Fatalf("a join would be refused over good files: %v", err)
		}
		for _, name := range []string{"copy", "ab", voteIdentityOf("old") + "-copy"} {
			if err := os.WriteFile(filepath.Join(dir, votesFile(name)), []byte("broken"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.checkEarlierVotes(); err != nil {
			t.Fatalf("a join would be refused over an operator's copy: %v", err)
		}
		// Not as a file: some filesystems would take it for the real one.
		if _, ok := votesFileIdentity(votesFile(strings.ToUpper(voteIdentityOf("old")))); ok {
			t.Fatal("a name in capitals was taken for a vote file")
		}
		bad := filepath.Join(dir, votesFile(voteIdentityOf("bad")))
		if err := os.WriteFile(bad, []byte("broken"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.checkEarlierVotes(); err == nil || !strings.Contains(err.Error(), bad) {
			t.Fatalf("err = %v, want it to name %s", err, bad)
		}
		outside := &Server{logger: s.logger, voteStatePath: s.voteStatePath}
		resp, err := outside.InitiateJoin(context.Background(), &rpc.InitiateJoinRequest{TargetHost: "192.0.2.1"})
		if err != nil || resp.Success || !strings.Contains(resp.Message, bad) {
			t.Fatalf("the join was not refused for it: %v %v", resp, err)
		}
		if epoch, err := s.votingEpoch(s.config); err != nil || epoch != 5001 {
			t.Fatalf("a daemon already in its cluster: epoch %d, err %v", epoch, err)
		}
	})
	t.Run("a node outside a cluster", func(t *testing.T) {
		s, _ := setup(t, "b", "old")
		s.config.Pulse.LocalNode, s.config.Nodes = "", nil
		if epoch, err := s.votingEpoch(s.config); err != nil || epoch != 1 {
			t.Fatalf("epoch %d, err %v", epoch, err)
		}
	})
	t.Run("both ids voted in the same epoch", func(t *testing.T) {
		s, dir := setup(t, "b", "old")
		own := newVotes(voteIdentityOf("a"))
		own.Epoch, own.Electorate = 5000, votingMembers(s.config)
		if err := writeVotes(filepath.Join(dir, votesFile(own.Identity)), own); err != nil {
			t.Fatal(err)
		}
		if epoch, err := s.votingEpoch(s.config); err != nil || epoch != 5001 {
			t.Fatalf("epoch %d, err %v", epoch, err)
		}
	})
	t.Run("the same id returning with its votes still in memory", func(t *testing.T) {
		s, dir := setup(t, "x", "y")
		if epoch, err := s.votingEpoch(s.config); err != nil || epoch != 1 {
			t.Fatalf("epoch %d, err %v", epoch, err)
		}
		other := newVotes(voteIdentityOf("z"))
		other.Epoch, other.Electorate = 40, []string{"b", "z"}
		if err := writeVotes(filepath.Join(dir, votesFile(other.Identity)), other); err != nil {
			t.Fatal(err)
		}
		if err := s.barEarlierVotes("a", []string{"a", "b"}); err != nil {
			t.Fatal(err)
		}
		if epoch, err := s.votingEpoch(s.config); err != nil || epoch != 41 {
			t.Fatalf("epoch %d, err %v", epoch, err)
		}
	})
	t.Run("another cluster, on loading", func(t *testing.T) {
		s, _ := setup(t, "old", "x", "y")
		if epoch, err := s.votingEpoch(s.config); err != nil || epoch != 1 {
			t.Fatalf("epoch %d, err %v", epoch, err)
		}
	})
	t.Run("the same id returning keeps newer promises", func(t *testing.T) {
		s, dir := setup(t, "b", "old")
		s.voteEpochFloor.Store(6000)
		if resp := prepare(t, s, "a", 7); !resp.Granted {
			t.Fatal(resp)
		}
		if err := s.barEarlierVotes("a", []string{"b"}); err != nil || epochOf(t, dir, "a") != 6001 {
			t.Fatalf("epoch %d, err %v", epochOf(t, dir, "a"), err)
		}
		if resp := prepare(t, s, "b", 6); resp.Granted || resp.PromisedBallot != 7 {
			t.Fatalf("broke its promise: %v", resp)
		}
	})
	t.Run("the same id returning after voting under another", func(t *testing.T) {
		s, dir := setup(t, "b", "old")
		own := newVotes(voteIdentityOf("a"))
		own.Epoch, own.Electorate = 3, votingMembers(s.config)
		if err := writeVotes(filepath.Join(dir, votesFile(own.Identity)), own); err != nil {
			t.Fatal(err)
		}
		if err := s.barEarlierVotes("a", []string{"b"}); err != nil {
			t.Fatal(err)
		}
		if resp := prepare(t, s, "b", 1); resp.Epoch == 5001 || resp.Granted {
			// The first request loads the file and is refused for its old epoch.
			t.Fatalf("voted at epoch %d", resp.Epoch)
		}
		if resp := prepare(t, s, "b", 1); !resp.Granted || resp.Epoch != 5001 {
			t.Fatalf("cannot vote in the next epoch: %v", resp)
		}
	})
}

// A join that cannot record which epochs are used up leaves the node unable to vote,
// and a restart works them out again.
func TestANodeThatCannotRecordItsEarlierVotesDoesNotVote(t *testing.T) {
	s := newVotingServer(t, "a")
	dir := t.TempDir()
	s.voteStatePath = filepath.Join(dir, votesFile(voteIdentity(s.config)))
	if resp := prepare(t, s, "a", 1); !resp.Granted {
		t.Fatal(resp)
	}
	epoch := s.GetClusterEpoch() + 1

	// A directory in its place, because the tests may run as root.
	own := filepath.Join(dir, votesFile(voteIdentityOf("z")))
	if err := os.Mkdir(own, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.barEarlierVotes("z", []string{"b", "c", "z"}); err == nil {
		t.Fatal("no error")
	}
	if err := os.Remove(own); err != nil {
		t.Fatal(err)
	}
	rejoinAs(t, s, "z")
	for range 2 {
		if resp := prepare(t, s, "b", 9); resp.Granted {
			t.Fatalf("voted without the record: %v", resp)
		}
	}

	config := s.config
	s = newVotingServer(t, "a")
	s.voteStatePath = own
	rejoinAs(t, s, "z")
	s.config.Nodes = config.Nodes
	if got, err := s.votingEpoch(s.config); err != nil || got != epoch+1 {
		t.Fatalf("after a restart it votes in epoch %d, want %d (%v)", got, epoch+1, err)
	}
}

// clusterMember records the epochs it is told of, and joinTarget is the same member
// answering a join with the cluster's config.
type clusterMember struct {
	rpc.UnimplementedServerServer

	mu       sync.Mutex
	maxEpoch int64
}

type joinTarget struct {
	rpc.UnimplementedCLIServer

	config  []byte
	joining func()
	version int32 // the Witness protocol version the joiner sent
}

func (m *joinTarget) Join(_ context.Context, req *rpc.JoinRequest) (*rpc.JoinResponse, error) {
	m.joining()
	m.version = req.WitnessProtocolVersion
	return &rpc.JoinResponse{Success: true, NodeId: req.NodeId, ClusterConfig: m.config}, nil
}

func (m *clusterMember) ConfigSync(_ context.Context, req *rpc.ConfigSyncRequest) (*rpc.ConfigSyncResponse, error) {
	var state struct {
		Epoch int64 `json:"epoch"`
	}
	_ = json.Unmarshal(req.Config, &state)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.maxEpoch = max(m.maxEpoch, state.Epoch)
	return &rpc.ConfigSyncResponse{Success: true}, nil
}

// The whole join, from a machine that voted in epoch 7 as "a".
func TestJoiningUnderANewIDDoesNotVoteAgain(t *testing.T) {
	for _, breaks := range []bool{false, true} {
		t.Run(map[bool]string{false: "recorded", true: "votes break during the join"}[breaks], func(t *testing.T) {
			t.Setenv("PULSEHA_TEST", "true")
			dir := t.TempDir()
			prev := config.CONFIG_LOCATION
			config.CONFIG_LOCATION = filepath.Join(dir, "config.json")
			t.Cleanup(func() { config.CONFIG_LOCATION = prev })

			earlier := newVotes(voteIdentityOf("a"))
			earlier.Epoch, earlier.Electorate = 7, []string{"a", "b", "c"}
			earlierPath := filepath.Join(dir, votesFile(earlier.Identity))
			if err := writeVotes(earlierPath, earlier); err != nil {
				t.Fatal(err)
			}

			member, target := &clusterMember{}, &joinTarget{joining: func() {
				if breaks {
					if err := os.WriteFile(earlierPath, []byte("broken"), 0600); err != nil {
						t.Error(err)
					}
				}
			}}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			g := grpc.NewServer()
			rpc.RegisterServerServer(g, member)
			rpc.RegisterCLIServer(g, target)
			_, port, _ := net.SplitHostPort(ln.Addr().String())
			free, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			_, bindPort, _ := net.SplitHostPort(free.Addr().String())
			free.Close()

			joined := newVotingServer(t, "a").config
			joined.Nodes = map[string]*config.Node{
				"b": {Hostname: "host-b", IP: "127.0.0.1", Port: port},
				"c": {Hostname: "host-c", IP: "127.0.0.1", Port: "1"},
				"z": {Hostname: "host-z", IP: "127.0.0.1", Port: bindPort},
			}
			joined.Pulse.LocalNode, joined.Pulse.HealthCheckInterval = "b", 60000
			joined.Pulse.FailOverInterval, joined.Pulse.FailOverLimit = 60000, 120000
			if target.config, err = json.Marshal(joined); err != nil {
				t.Fatal(err)
			}
			go g.Serve(ln)
			t.Cleanup(g.Stop)

			alone := &config.Config{Pulse: joined.Pulse, Groups: map[string][]string{}, Nodes: map[string]*config.Node{}}
			alone.Pulse.LocalNode = ""
			logger := log.New(io.Discard)
			ml := membership.NewMemberList(alone, logger)
			s := NewServer(alone, logger, ml, membership.NewHealthChecker(ml, logger))
			s.certDir = t.TempDir()
			s.voteStatePath = filepath.Join(dir, "votes.json")
			t.Cleanup(s.Stop)

			resp, err := s.InitiateJoin(context.Background(), &rpc.InitiateJoinRequest{
				TargetHost: "127.0.0.1", TargetPort: port, BindIp: "127.0.0.1", BindPort: bindPort,
				NodeId: "z", Token: joined.Pulse.ClusterToken,
			})
			if err != nil || !resp.Success {
				t.Fatalf("join: %v %v", resp, err)
			}
			if target.version != witnessProtocolVersion {
				t.Errorf("joined with Witness protocol version %d, want %d: a cluster with a Witness would refuse it",
					target.version, witnessProtocolVersion)
			}
			cfg, err := s.voteConfig()
			if err != nil || cfg.Pulse.LocalNode != "z" || len(cfg.Nodes) != 3 {
				t.Fatalf("not joined: %+v %v", cfg, err)
			}

			own, readErr := readVotes(filepath.Join(dir, votesFile(voteIdentityOf("z"))), voteIdentityOf("z"))
			epoch, voteErr := s.votingEpoch(cfg)
			if breaks {
				if !os.IsNotExist(readErr) || voteErr == nil {
					t.Fatalf("votes in epoch %d with nothing recorded (%+v)", epoch, own)
				}
				return
			}
			if readErr != nil || own.Epoch != 8 || voteErr != nil || epoch != 9 {
				t.Fatalf("recorded %+v (%v), votes in epoch %d (%v), want 8 and 9", own, readErr, epoch, voteErr)
			}
			// Its peers have to hear of that epoch, or it would refuse theirs. The join
			// ends by telling them, so the next vote is in the one after.
			member.mu.Lock()
			defer member.mu.Unlock()
			if member.maxEpoch != 8 {
				t.Fatalf("told its peers of epoch %d, want 8", member.maxEpoch)
			}
		})
	}
}
