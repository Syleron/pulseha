package server

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

const (
	seen    = "seen"
	decided = "decided"
	unsaid  = "" // an older build
)

// hear has s receive a broadcast of roles at epoch from sender, and returns the role s then has.
func hear(t *testing.T, s *Server, sender, kind string, epoch int64, roles map[string]membership.MemberStatus) membership.MemberStatus {
	t.Helper()
	states := map[string]int{}
	for id, st := range roles {
		states[id] = int(st)
	}
	envelope := map[string]any{"member_states": states, "epoch": epoch, "leader_id": sender, "sender_id": sender}
	if kind != unsaid {
		envelope["observed"] = kind == seen
	}
	payload, _ := json.Marshal(envelope)
	if _, err := s.ConfigSync(context.Background(), &rpc.ConfigSyncRequest{Config: payload}); err != nil {
		t.Fatal(err)
	}
	return ownRoleOf(s)
}

func ownRoleOf(s *Server) membership.MemberStatus {
	return s.memberList.GetMemberByID(s.config.Pulse.LocalNode).GetStatus()
}

// tellOwnRole has s hear from a peer, at the next epoch, that its own role is st.
func tellOwnRole(t *testing.T, s *Server, id string, st membership.MemberStatus, kind string) membership.MemberStatus {
	t.Helper()
	return hear(t, s, "other", kind, s.GetClusterEpoch()+1, map[string]membership.MemberStatus{id: st})
}

// refusingPeers gives every other node an address that refuses at once, so that nothing waits for it.
func refusingPeers(s *Server) {
	for id, node := range s.config.Nodes {
		if id != s.config.Pulse.LocalNode {
			node.IP, node.Port = "127.0.0.1", "1"
		}
	}
}

func ageOwnRole(s *Server, by time.Duration) {
	s.ownRole.mu.Lock()
	s.ownRole.taken = time.Now().Add(-by)
	s.ownRole.mu.Unlock()
}

func newDemotedServer(t *testing.T, mode string) *Server {
	t.Helper()
	s, ml := newConfigSyncTestServer(t, "me", "other")
	s.config.Pulse.Mode = mode
	refusingPeers(s)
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
	if got := tellOwnRole(t, s, "me", membership.StatusActive, seen); got != membership.StatusPassive {
		t.Errorf("%v again, by what a peer had seen before the demotion", got)
	}
}

// A handoff that fails gives the group back at once, and that is a decision.
func TestAPeersDecisionIsTakenRightAfterADemotion(t *testing.T) {
	s := newDemotedServer(t, "active-passive")
	if got := tellOwnRole(t, s, "me", membership.StatusActive, decided); got != membership.StatusActive {
		t.Errorf("%v after a peer decided it is Active", got)
	}
}

// A role given by a peer's decision is a new one too, and what others saw before it is old.
func TestAPeersOldViewDoesNotUndoAnothersDecision(t *testing.T) {
	s := newDemotedServer(t, "active-passive")
	ageOwnRole(s, time.Hour)
	if got := tellOwnRole(t, s, "me", membership.StatusActive, decided); got != membership.StatusActive {
		t.Fatalf("setup: %v after a peer decided it is Active", got)
	}
	if got := tellOwnRole(t, s, "me", membership.StatusPassive, seen); got != membership.StatusActive {
		t.Errorf("%v, by what a peer had seen before it was made Active", got)
	}
}

// Only for as long as such a broadcast can be on its way. A node that missed a decision, or has
// only started, still learns its role from its peers.
func TestAPeersViewIsTakenOnceTheRoleIsOld(t *testing.T) {
	s := newDemotedServer(t, "active-passive")
	ageOwnRole(s, s.demotionTimeout())
	if got := tellOwnRole(t, s, "me", membership.StatusActive, seen); got != membership.StatusActive {
		t.Errorf("%v: a role taken long ago is kept against every peer", got)
	}

	fresh, ml := newConfigSyncTestServer(t, "me", "other")
	fresh.config.Pulse.Mode = "active-passive"
	ml.GetMemberByID("me").SetStatus(membership.StatusPassive)
	if got := tellOwnRole(t, fresh, "me", membership.StatusActive, seen); got != membership.StatusActive {
		t.Errorf("%v: a daemon that has only started keeps its role against every peer", got)
	}
}

// In active-active the coordinator's view settles roles, and there is no handoff to undo.
func TestAPeersViewIsTakenInActiveActive(t *testing.T) {
	s := newDemotedServer(t, "active-active")
	if got := tellOwnRole(t, s, "me", membership.StatusActive, seen); got != membership.StatusActive {
		t.Errorf("%v, want Active", got)
	}
}

// The same broadcast, sent just before an election is won, arrives while the addresses come up.
func TestAPeersOldViewDoesNotDemoteANodeThatWasJustPromoted(t *testing.T) {
	s, ml := newConfigSyncTestServer(t, "me", "other")
	s.config.Pulse.Mode = "active-passive"
	s.config.Groups = nil
	refusingPeers(s)
	ml.GetMemberByID("me").SetStatus(membership.StatusPassive)
	ml.GetMemberByID("other").SetStatus(membership.StatusPassive)
	s.performPromotionAsync("me", nil, false)
	if got := ml.GetMemberByID("me").GetStatus(); got != membership.StatusActive {
		t.Fatalf("setup: %v after its promotion", got)
	}
	if got := tellOwnRole(t, s, "me", membership.StatusPassive, seen); got != membership.StatusActive {
		t.Errorf("%v, by what a peer had seen before the promotion", got)
	}
}

// Two nodes pick the same next epoch when they broadcast at the same moment. The old Active refuses
// what the one had seen, and has to take the rollback of the other all the same.
func TestARollbackCountsAtTheEpochOfARefusedView(t *testing.T) {
	s := newDemotedServer(t, "active-passive")
	next := s.GetClusterEpoch() + 1
	before := map[string]membership.MemberStatus{"me": membership.StatusActive}
	if got := hear(t, s, "other", seen, next, before); got != membership.StatusPassive {
		t.Fatalf("setup: %v by an old view", got)
	}
	if got := hear(t, s, "third", decided, next, before); got != membership.StatusActive {
		t.Errorf("%v after the rollback, at the epoch of a view that was refused", got)
	}
	// It is a repeat only now, whoever sends it.
	if got := hear(t, s, "other", decided, next, map[string]membership.MemberStatus{"me": membership.StatusPassive}); got != membership.StatusActive {
		t.Errorf("%v: a second decision at the same epoch was taken", got)
	}
}

// The same when this node is the one that had broadcast what it saw.
func TestADecisionCountsAtTheEpochOfThisNodesOwnView(t *testing.T) {
	s := newDemotedServer(t, "active-passive")
	next := s.GetClusterEpoch() + 1
	_ = s.BroadcastObservedStates(map[string]membership.MemberStatus{"me": membership.StatusPassive}, next, "me")
	if got := hear(t, s, "other", decided, next, map[string]membership.MemberStatus{"me": membership.StatusActive}); got != membership.StatusActive {
		t.Errorf("%v after a decision at the epoch this node had taken for what it saw", got)
	}
}

// The demotion can come in while the broadcast is being taken over.
func TestADemotionDuringAPeersOldViewHolds(t *testing.T) {
	s := newDemotedServer(t, "active-passive")
	again := 0
	const rounds = 2000
	for i := range rounds {
		s.memberList.GetMemberByID("me").SetStatus(membership.StatusActive)
		ageOwnRole(s, time.Hour)
		next := s.GetClusterEpoch() + 1
		done := make(chan struct{})
		go func() {
			defer close(done)
			time.Sleep(time.Duration(i%60) * time.Microsecond)
			_, _ = s.MakePassive(context.Background(), &rpc.MakePassiveRequest{NodeId: "me"})
		}()
		hear(t, s, "other", seen, next, map[string]membership.MemberStatus{"me": membership.StatusActive})
		<-done
		if ownRoleOf(s) == membership.StatusActive {
			again++
		}
	}
	if again > 0 {
		t.Errorf("Active again after its demotion in %d of %d", again, rounds)
	}
}

// A config is sent with the roles its sender last saw. Only a mode switch decides them too.
func TestTheRolesInAConfigPushWereOnlySeen(t *testing.T) {
	for name, build := range map[string]func(*Server, map[string]membership.MemberStatus) ([]byte, error){
		"push": func(s *Server, st map[string]membership.MemberStatus) ([]byte, error) {
			return buildFullConfigPayload(s.config, st, s.clusterEpoch+1, "other", "other", configStamp{version: 99, origin: "other"})
		},
		"repair": func(s *Server, st map[string]membership.MemberStatus) ([]byte, error) {
			return buildRepairConfigPayload(s.config, st, s.clusterEpoch+1, "other", "other", configStamp{version: 99, origin: "other"}, "me")
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newDemotedServer(t, "active-passive")
			s.RLock()
			payload, err := build(s, map[string]membership.MemberStatus{"me": membership.StatusActive, "other": membership.StatusPassive})
			s.RUnlock()
			if err != nil {
				t.Fatal(err)
			}
			if resp, err := s.ConfigSync(context.Background(), &rpc.ConfigSyncRequest{Config: payload}); err != nil || !resp.Success {
				t.Fatalf("%+v %v", resp, err)
			}
			s.asyncReconfigures.Wait()
			if got := ownRoleOf(s); got != membership.StatusPassive {
				t.Errorf("%v again, by the roles sent along with a config", got)
			}
		})
	}
}

// It cannot be known which of the two an older build means. It is taken, as it always was, but the
// role that comes from it can be put right by the next node that sees better.
func TestAnOlderBuildsViewIsTakenAndDoesNotStick(t *testing.T) {
	s := newDemotedServer(t, "active-passive")
	ageOwnRole(s, time.Hour)
	if got := tellOwnRole(t, s, "me", membership.StatusActive, unsaid); got != membership.StatusActive {
		t.Errorf("%v: an older build was not believed", got)
	}
	if got := tellOwnRole(t, s, "me", membership.StatusPassive, seen); got != membership.StatusPassive {
		t.Errorf("%v: a role from an older build is kept against what others see", got)
	}
}

// The node that runs the mode switch changes its own role as well.
func TestAPeersOldViewDoesNotUndoAModeSwitch(t *testing.T) {
	s, ml := newConfigSyncTestServer(t, "me", "other")
	s.config.Groups = nil
	refusingPeers(s)
	s.config.Nodes["me"].IPGroups, s.config.Nodes["other"].IPGroups = nil, nil
	ml.GetMemberByID("other").SetActiveIPs([]string{"10.0.0.1/24"}) // so that it is the one that stays
	resp, err := s.SetMode(context.Background(), &rpc.SetModeRequest{Mode: "active-passive"})
	if err != nil || !resp.Success || ownRoleOf(s) != membership.StatusPassive {
		t.Fatalf("setup: %+v %v, %v", resp, err, ownRoleOf(s))
	}
	if got := tellOwnRole(t, s, "me", membership.StatusActive, seen); got != membership.StatusPassive {
		t.Errorf("%v again after the switch demoted it", got)
	}
}

// The Active hands its own group over, the other node fails, and it takes the group back. That can be
// longer after its demotion than an old view is refused for: a call to the other node has 10s.
func TestAPeersOldViewDoesNotUndoARollback(t *testing.T) {
	s := newDemotedServer(t, "active-passive")
	ageOwnRole(s, time.Hour)
	s.giveBack("me", "other", map[string]membership.MemberStatus{"me": membership.StatusActive, "other": membership.StatusPassive})
	if got := ownRoleOf(s); got != membership.StatusActive {
		t.Fatalf("%v after the handoff failed: nobody serves", got)
	}
	if got := tellOwnRole(t, s, "me", membership.StatusPassive, seen); got != membership.StatusActive {
		t.Errorf("%v, by what a peer had seen before the rollback", got)
	}
}

// Every other broadcast repeats what this node has on record, and must not pass for a decision: that
// is how a handoff was undone. Add a function here only if it settles the roles it sends.
func TestOnlyTheseDecideRoles(t *testing.T) {
	decides := map[string][]string{
		"BroadcastClusterState":    {"performPromotionAsync", "broadcastNextEpoch", "enforceSingleActive", "broadcastStatuses"},
		"broadcastNextEpoch":       {"performPromotionAsync", "giveBack"},
		"buildConfigPayload":       {"buildFullConfigPayload", "broadcastConfigAndStates"},
		"broadcastConfigAndStates": {"SetMode"},
	}
	files, _ := filepath.Glob("*.go")
	others, _ := filepath.Glob("../membership/*.go")
	found := map[string]bool{}
	aborts := 0 // of a promotion, sent as a decision
	for _, file := range append(files, others...) {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				name := ""
				switch f := call.Fun.(type) {
				case *ast.Ident:
					name = f.Name
				case *ast.SelectorExpr:
					name = f.Sel.Name
				}
				if by, ok := decides[name]; ok {
					found[name] = true
					if name == "broadcastNextEpoch" && fn.Name.Name == "performPromotionAsync" {
						aborts++
					}
					if !slices.Contains(by, fn.Name.Name) {
						t.Errorf("%s calls %s, so what it sends is taken for a decision", fn.Name.Name, name)
					}
				}
				return true
			})
		}
	}
	// Only when the old Active may have been demoted without saying so. If it was, giveBack does it, and
	// if nobody was asked to give up a role there is nothing to decide.
	if aborts != 1 {
		t.Errorf("a promotion that is called off sends a decision in %d places, want 1", aborts)
	}
	if len(found) != len(decides) {
		t.Errorf("found only %v: renamed?", found)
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
