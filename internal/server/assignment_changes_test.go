package server

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

// unassigned returns a server for each id. Each can reach the others, all are at the same
// version, and group1 is on no interface.
func unassigned(t *testing.T, ids ...string) []*Server {
	t.Helper()
	var nodes []*Server
	for i, id := range ids {
		s, _ := newConfigSyncTestServer(t, id, slices.Delete(slices.Clone(ids), i, i+1)...)
		for _, node := range s.config.Nodes {
			node.IPGroups = map[string][]string{}
		}
		setStamp(s, 67, "node-a")
		s.broadcastTrigger = make(chan struct{}, 1)
		s.broadcastStop = make(chan struct{})
		nodes = append(nodes, s)
	}
	// In every config, since each ends up with another's.
	for i, id := range ids {
		ip, port, err := net.SplitHostPort(serveNode(t, nodes[i]))
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range nodes {
			pointAt(s, id, ip, port)
		}
	}
	return nodes
}

// The id of node-b is the higher one, so its config wins a tie.
func unassignedPair(t *testing.T) (a, b *Server) {
	t.Helper()
	nodes := unassigned(t, "node-a", "node-b")
	return nodes[0], nodes[1]
}

func assign(t *testing.T, s *Server, node string) {
	t.Helper()
	assignGroup(t, s, node, "group1")
}

func assignGroup(t *testing.T, s *Server, node, group string) {
	t.Helper()
	resp, err := s.AssignGroupToNode(t.Context(), &rpc.AssignGroupRequest{GroupName: group, NodeId: node, Interface: "eth0"})
	if err != nil || !resp.Success {
		t.Errorf("assign on %s: %v %v", node, resp, err)
	}
}

func unassign(t *testing.T, s *Server, node string) {
	t.Helper()
	resp, err := s.UnassignGroupFromNode(t.Context(), &rpc.UnassignGroupRequest{GroupName: "group1", NodeId: node, Interface: "eth0"})
	if err != nil || !resp.Success {
		t.Fatalf("unassign on %s: %v %v", node, resp, err)
	}
}

func isAssigned(s *Server, node string) bool {
	s.RLock()
	defer s.RUnlock()
	n := s.config.Nodes[node]
	return n != nil && slices.Contains(n.IPGroups["eth0"], "group1")
}

// settle broadcasts from whichever node has something to send, until neither has.
func settle(t *testing.T, nodes ...*Server) {
	t.Helper()
	for range 10 {
		sent := false
		for _, s := range nodes {
			s.awaitConfigRepairs()
			select {
			case <-s.broadcastTrigger:
				s.broadcastConfigToPeersOnce()
				s.awaitConfigRepairs()
				sent = true
			default:
			}
		}
		if !sent {
			return
		}
	}
	t.Fatal("the nodes go on publishing configs to each other")
}

// END-3918: lb_api repairs a pair by assigning the group on each node. Both calls answered
// success, and the node whose config lost the tie then took over the other's, without its own
// assignment.
func TestTwoNodesAssigningAtTheSameMomentBothKeepIt(t *testing.T) {
	for _, first := range []string{"node-a", "node-b"} {
		t.Run(first+" sends first", func(t *testing.T) {
			a, b := unassignedPair(t)
			assign(t, a, "node-a")
			assign(t, b, "node-b")
			if heldStamp(a).version != heldStamp(b).version {
				t.Fatalf("the two changes are not at the same version: %v %v", heldStamp(a), heldStamp(b))
			}
			if first == "node-a" {
				settle(t, a, b)
			} else {
				settle(t, b, a)
			}
			for name, s := range map[string]*Server{"node-a": a, "node-b": b} {
				for _, node := range []string{"node-a", "node-b"} {
					if !isAssigned(s, node) {
						t.Errorf("%s's config: the group is not assigned on %s", name, node)
					}
				}
			}
			if heldStamp(a) != heldStamp(b) {
				t.Errorf("the nodes hold different versions: %v %v", heldStamp(a), heldStamp(b))
			}
		})
	}
}

// One node made more changes than the other, so its version is higher and there is no tie.
func TestAnAssignmentSurvivesAConfigThatIsSeveralChangesAhead(t *testing.T) {
	a, b := unassignedPair(t)
	assign(t, b, "node-b")
	addAddress(a, "group1", "10.0.0.7/24")
	addAddress(a, "group1", "10.0.0.8/24")
	assign(t, a, "node-a")
	settle(t, a, b)
	for name, s := range map[string]*Server{"node-a": a, "node-b": b} {
		if !isAssigned(s, "node-a") || !isAssigned(s, "node-b") {
			t.Errorf("%s's config lacks an assignment", name)
		}
	}
}

func TestTwoNodesUnassigningAtTheSameMomentBothKeepIt(t *testing.T) {
	a, b := unassignedPair(t)
	assign(t, a, "node-a")
	assign(t, a, "node-b")
	settle(t, a, b)
	unassign(t, a, "node-a")
	unassign(t, b, "node-b")
	settle(t, a, b)
	for name, s := range map[string]*Server{"node-a": a, "node-b": b} {
		if isAssigned(s, "node-a") || isAssigned(s, "node-b") {
			t.Errorf("%s's config still has an assignment that was taken away", name)
		}
	}
}

// What a peer does after it has seen the assignment is not a config that had not heard of it.
func TestAPeerCanUnassignWhatThisNodeAssigned(t *testing.T) {
	a, b := unassignedPair(t)
	assign(t, a, "node-a")
	settle(t, a, b)
	unassign(t, b, "node-a")
	settle(t, a, b)
	if isAssigned(a, "node-a") || isAssigned(b, "node-a") {
		t.Error("the node put back an assignment that its peer took away")
	}
}

// node-b's unassign reached node-a by a pull and not by node-b's push, so node-b could not
// tell that node-a had it, and undid the new assign. Found in the review of the first fix.
func TestANodeThatWasDownCanAssignAgainWhatWasUnassignedMeanwhile(t *testing.T) {
	a, b := unassignedPair(t)
	assign(t, a, "node-a")
	settle(t, a, b)
	unassign(t, b, "node-a")
	<-b.broadcastTrigger // node-a is down, and this does not reach it
	a.startStartupConfigSync()
	a.awaitConfigRepairs()
	if isAssigned(a, "node-a") {
		t.Fatal("node-a did not take over the config from while it was down")
	}
	assign(t, a, "node-a")
	settle(t, a, b)
	if !isAssigned(a, "node-a") || !isAssigned(b, "node-a") {
		t.Error("the assignment was undone by an older change")
	}
}

// Opposite changes to one assignment at the same moment. In the review, the nodes went on
// undoing each other's for ever.
func TestOppositeChangesAtTheSameMomentAreSettled(t *testing.T) {
	both := func(s *Server) { assign(t, s, "node-a"); unassign(t, s, "node-a") }
	one := func(s *Server) { assign(t, s, "node-a") }
	for name, changes := range map[string][2]func(*Server){"node-b has more": {one, both}, "node-a has more": {both, one}} {
		for _, first := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s, sender %d first", name, first), func(t *testing.T) {
				a, b := unassignedPair(t)
				nodes := []*Server{a, b}
				for i, s := range nodes {
					changes[i](s)
				}
				settle(t, nodes[first], nodes[1-first])
				// The unassign is the second change on its node, so it is the newer one.
				if isAssigned(a, "node-a") || isAssigned(b, "node-a") {
					t.Errorf("assigned: %v on node-a, %v on node-b; the unassign is newer", isAssigned(a, "node-a"), isAssigned(b, "node-a"))
				}
				if heldStamp(a) != heldStamp(b) {
					t.Errorf("the nodes hold different versions: %v %v", heldStamp(a), heldStamp(b))
				}
			})
		}
	}
}

// node-a with group1 assigned to itself at version 68, and its config from before that.
func assignedOnA(t *testing.T) (s *Server, before *config.Config) {
	t.Helper()
	s, _ = newConfigSyncTestServer(t, "node-a", "node-b", "node-c")
	s.config.Nodes["node-a"].IPGroups = map[string][]string{}
	s.config.AssignmentChanges = &config.AssignmentChanges{Since: 10}
	before = copyConfig(t, s)
	setStamp(s, 67, "node-a")
	assign(t, s, "node-a")
	return s, before
}

func TestWhichOfTwoConfigsKnowsMoreAboutAnAssignment(t *testing.T) {
	unassignedAt := func(version int64, origin string) []config.AssignmentChange {
		return []config.AssignmentChange{{Node: "node-a", Interface: "eth0", Group: "group1", Version: version, Origin: origin}}
	}
	for name, tc := range map[string]struct {
		changes *config.AssignmentChanges
		stamp   configStamp
		kept    bool
	}{
		"the sender has not heard of it":      {&config.AssignmentChanges{Since: 10}, configStamp{75, "node-c"}, true},
		"the sender undid it":                 {&config.AssignmentChanges{Since: 10, Changes: unassignedAt(69, "node-b")}, configStamp{75, "node-c"}, false},
		"the sender has an older change":      {&config.AssignmentChanges{Since: 10, Changes: unassignedAt(60, "node-b")}, configStamp{75, "node-c"}, true},
		"undone at the same moment":           {&config.AssignmentChanges{Since: 10, Changes: unassignedAt(68, "node-b")}, configStamp{68, "node-b"}, false},
		"the sender's list begins later":      {&config.AssignmentChanges{Since: 70}, configStamp{75, "node-c"}, false},
		"an older build, later":               {nil, configStamp{69, "node-b"}, false},
		"an older build, at the same moment":  {nil, configStamp{68, "node-b"}, true},
		"an older build that has no versions": {nil, configStamp{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, incoming := assignedOnA(t)
			incoming.AssignmentChanges = tc.changes
			applyConfigPayload(t, s, incoming, allActive, "node-b", tc.stamp)
			if got := isAssigned(s, "node-a"); got != tc.kept {
				t.Errorf("assigned = %v, want %v", got, tc.kept)
			}
			if published := heldStamp(s).origin == "node-a" && heldStamp(s).version == tc.stamp.version+1; tc.kept != published {
				t.Errorf("holds %v after %v; a config that was changed has to be published, and no other", heldStamp(s), tc.stamp)
			}
		})
	}
}

// In the review, a node forgot its change once one config it took over had it. The next, made
// at the same version on a node that had not heard of it, then took it away.
func TestAnAssignmentSurvivesASecondConfigThatLacksIt(t *testing.T) {
	s, without := assignedOnA(t)
	with := copyConfig(t, s)
	applyConfigPayload(t, s, with, allActive, "node-b", configStamp{version: 72, origin: "node-b"})
	applyConfigPayload(t, s, without, allActive, "node-c", configStamp{version: 72, origin: "node-c"})
	if !isAssigned(s, "node-a") {
		t.Error("the assignment was lost to a node that had not heard of it")
	}
}

// Nothing can be assigned to a group, or on a node, that is gone from the config taken over.
func TestAnAssignmentDoesNotBringBackWhatWasDeleted(t *testing.T) {
	for _, gone := range []string{"group", "node"} {
		t.Run(gone, func(t *testing.T) {
			s, _ := newConfigSyncTestServer(t, "node-a", "node-b", "node-c")
			s.config.Nodes["node-c"].IPGroups = map[string][]string{}
			incoming := copyConfig(t, s)
			incoming.AssignmentChanges = &config.AssignmentChanges{Since: 10}
			setStamp(s, 67, "node-a")
			assign(t, s, "node-c")
			if gone == "group" {
				delete(incoming.Groups, "group1")
				for _, n := range incoming.Nodes {
					n.IPGroups = map[string][]string{}
				}
			} else {
				delete(incoming.Nodes, "node-c")
				incoming.Removed = []config.RemovedNode{{ID: "node-c", Change: 1}}
			}
			applyConfigPayload(t, s, incoming, allActive, "node-b", configStamp{version: 68, origin: "node-b"})
			if isAssigned(s, "node-c") {
				t.Errorf("the assignment came back without its %s", gone)
			}
			if got := heldStamp(s); got.origin != "node-b" {
				t.Errorf("published a config of its own, %v", got)
			}
			if got := copyConfig(t, s).AssignmentChanges.Changes; len(got) != 0 {
				t.Errorf("still lists %v", got)
			}
		})
	}
}

// Deleting a group and removing a node take assignments away without naming them. A node that
// was away for it does not bring one back when the group or the node is there again.
func TestWhatIsDeletedTakesItsAssignmentsAlong(t *testing.T) {
	for name, remove := range map[string]func(*testing.T, *Server){
		"group": func(t *testing.T, s *Server) {
			s.ipVerificationSnapshot = func() (ipStateLookup, error) {
				return func(string) (bool, string, error) { return false, "", nil }, nil
			}
			resp, err := s.DeleteGroup(t.Context(), &rpc.DeleteGroupRequest{GroupName: "group1", Force: true})
			if err != nil || !resp.Success {
				t.Fatalf("delete: %v %v", resp, err)
			}
		},
		"node": func(t *testing.T, s *Server) {
			if _, err := s.commitNodeRemoval("node-c"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newConfigSyncTestServer(t, "node-a", "node-b", "node-c")
			for _, node := range s.config.Nodes {
				node.IPGroups = map[string][]string{}
			}
			setStamp(s, 67, "node-a")
			assign(t, s, "node-c")
			away := s.config.Clone()

			remove(t, s)
			got, _ := changeTo(s.config.AssignmentChanges, groupAssignment{"node-c", "eth0", "group1"})
			if got.Assigned || got.Version <= 68 {
				t.Fatalf("the list says %+v, want unassigned and newer than the assign", got)
			}

			back := away.Clone() // the group and the node exist again, unassigned
			back.Nodes["node-c"].IPGroups = map[string][]string{}
			back.AssignmentChanges = s.config.AssignmentChanges
			if again := keepNewerAssignments(away.AssignmentChanges, back, 80); len(again) != 0 {
				t.Errorf("a node that was away made %v again", again)
			}
		})
	}
}

// The list is saved with the assignment, so a daemon that restarts before its change is out
// still has it.
func TestTheListIsSavedWithTheAssignment(t *testing.T) {
	s, without := assignedOnA(t)
	data, err := os.ReadFile(config.CONFIG_LOCATION)
	if err != nil {
		t.Fatal(err)
	}
	var saved config.Config
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(saved.AssignmentChanges, s.config.AssignmentChanges) {
		t.Fatalf("saved %+v, holds %+v", saved.AssignmentChanges, s.config.AssignmentChanges)
	}
	if again := keepNewerAssignments(saved.AssignmentChanges, without, 75); len(again) != 1 {
		t.Errorf("after a restart the node made %v again, want its assignment", again)
	}
}

// A build without the list drops it, and must not look diverged for ever.
func TestTheListIsNotPartOfTheFingerprint(t *testing.T) {
	s, _ := assignedOnA(t)
	with := hashOf(t, s.config)
	s.config.AssignmentChanges = nil
	if hashOf(t, s.config) != with {
		t.Error("two configs that differ only in the list have different fingerprints")
	}
}

func TestTheListIsBounded(t *testing.T) {
	cfg := &config.Config{Nodes: map[string]*config.Node{"n": {}}}
	for i := range maxAssignmentChanges + 5 {
		recordAssignment(cfg, groupAssignment{"n", "eth0", fmt.Sprint("g", i)}, int64(i), "n")
	}
	got := cfg.AssignmentChanges
	if len(got.Changes) != maxAssignmentChanges || got.Since != 5 || got.Changes[0].Version != 6 {
		t.Errorf("%d changes since %d, the first at %d", len(got.Changes), got.Since, got.Changes[0].Version)
	}
}

// Three nodes, two groups each, with the calls and the broadcasts in any order.
func TestAssignmentsInAnyOrderAreAllKept(t *testing.T) {
	ids := []string{"node-a", "node-b", "node-c"}
	for seed := range 40 {
		r := rand.New(rand.NewSource(int64(seed)))
		nodes := unassigned(t, ids...)
		for _, s := range nodes {
			s.config.Groups["group2"] = []string{"10.0.1.1/24"}
		}
		var steps [][2]int // node, and the group to assign or 0 to send
		for i := range nodes {
			steps = append(steps, [2]int{i, 1}, [2]int{i, 2}, [2]int{i, 0}, [2]int{i, 0})
		}
		r.Shuffle(len(steps), func(i, j int) { steps[i], steps[j] = steps[j], steps[i] })
		for _, step := range steps {
			s := nodes[step[0]]
			if step[1] != 0 {
				assignGroup(t, s, ids[step[0]], fmt.Sprint("group", step[1]))
				continue
			}
			select {
			case <-s.broadcastTrigger:
				s.broadcastConfigToPeersOnce()
				s.awaitConfigRepairs()
			default:
			}
		}
		settle(t, nodes...)
		for i, s := range nodes {
			for _, id := range ids {
				s.RLock()
				got := slices.Clone(s.config.Nodes[id].IPGroups["eth0"])
				s.RUnlock()
				if len(got) != 2 {
					t.Errorf("seed %d, steps %v: %s has %v for %s", seed, steps, ids[i], got, id)
				}
			}
		}
	}
}

// The calls are made at once, and every node sends when it has something to send. Not with
// startConfigBroadcaster, whose goroutine the test could not wait for.
func TestConcurrentAssignmentsOnEveryNodeAreAllKept(t *testing.T) {
	for _, ids := range [][]string{{"node-a", "node-b"}, {"node-a", "node-b", "node-c"}} {
		t.Run(fmt.Sprintf("%d nodes", len(ids)), func(t *testing.T) {
			nodes := unassigned(t, ids...)
			var senders sync.WaitGroup
			for _, s := range nodes {
				senders.Go(func() {
					for {
						select {
						case <-s.broadcastStop:
							return
						case <-s.broadcastTrigger:
						}
						if !s.lingerForMoreMutations() {
							return
						}
						s.broadcastConfigToPeersOnce()
					}
				})
			}
			t.Cleanup(func() {
				for _, s := range nodes {
					s.stopConfigBroadcaster()
				}
				senders.Wait()
			})
			var calls sync.WaitGroup
			for i, s := range nodes {
				calls.Go(func() { assign(t, s, ids[i]) })
			}
			calls.Wait()
			waitFor(t, 15*time.Second, func() bool {
				for _, s := range nodes {
					if heldStamp(s) != heldStamp(nodes[0]) {
						return false
					}
					for _, id := range ids {
						if !isAssigned(s, id) {
							return false
						}
					}
				}
				return true
			}, "an assignment was lost, or the nodes do not agree")
		})
	}
}
