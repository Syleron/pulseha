package server

import (
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

// The group commands, as an operator or lb_api gives them. None may fail.
func command(t *testing.T, s *Server, words string) {
	t.Helper()
	w := strings.Fields(words)
	var resp interface {
		GetSuccess() bool
		GetMessage() string
	}
	var err error
	switch w[0] {
	case "create":
		resp, err = s.CreateGroup(t.Context(), &rpc.CreateGroupRequest{Name: w[1]})
	case "delete":
		resp, err = s.DeleteGroup(t.Context(), &rpc.DeleteGroupRequest{GroupName: w[1], Force: true})
	case "add":
		resp, err = s.AddIPToGroup(t.Context(), &rpc.AddIPToGroupRequest{GroupName: w[1], Ip: w[2]})
	case "remove":
		resp, err = s.RemoveIPFromGroup(t.Context(), &rpc.RemoveIPFromGroupRequest{GroupName: w[1], Ip: w[2]})
	case "assign":
		resp, err = s.AssignGroupToNode(t.Context(), &rpc.AssignGroupRequest{GroupName: w[1], NodeId: w[2], Interface: "eth0"})
	default:
		t.Fatalf("no command %q", words)
	}
	if err != nil || !resp.GetSuccess() {
		t.Errorf("%s: %v %v", words, resp, err)
	}
}

// groupsOf returns s's groups and their addresses, sorted, as one line.
func groupsOf(t *testing.T, s *Server) string {
	t.Helper()
	cfg := copyConfig(t, s)
	var out []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Groups)) {
		ips := slices.Clone(cfg.Groups[name])
		slices.Sort(ips)
		out = append(out, name+strings.ReplaceAll(fmt.Sprint(ips), "/24", ""))
	}
	return strings.Join(out, " ")
}

// groupPair is two nodes with the groups g [1.1.1.1 1.1.1.2] and h [], neither of them assigned.
// What they have is older than their lists, as it is after an upgrade.
func groupPair(t *testing.T) []*Server {
	t.Helper()
	a, b := unassignedPair(t)
	for _, s := range []*Server{a, b} {
		s.config.Groups = map[string][]string{"g": {"1.1.1.1/24", "1.1.1.2/24"}, "h": {}}
		s.config.RecentChanges = &config.RecentChanges{Since: 60}
	}
	return []*Server{a, b}
}

// END-2747: a change to a group was lost when another node changed any group at the same moment.
func TestTwoNodesChangingGroupsAtTheSameMoment(t *testing.T) {
	for _, tc := range []struct {
		name      string
		one, two  []string
		want      string
		orWithTwo string // when the second one's change is the newer, if that makes a difference
	}{
		{"two adds", []string{"add g 1.1.1.3/24"}, []string{"add g 1.1.1.4/24"}, "g[1.1.1.1 1.1.1.2 1.1.1.3 1.1.1.4] h[]", ""},
		{"the same add", []string{"add g 1.1.1.3/24"}, []string{"add g 1.1.1.3/24"}, "g[1.1.1.1 1.1.1.2 1.1.1.3] h[]", ""},
		{"two removes", []string{"remove g 1.1.1.1/24"}, []string{"remove g 1.1.1.2/24"}, "g[] h[]", ""},
		{"the same remove", []string{"remove g 1.1.1.1/24"}, []string{"remove g 1.1.1.1/24"}, "g[1.1.1.2] h[]", ""},
		{"an add and a remove", []string{"add g 1.1.1.3/24"}, []string{"remove g 1.1.1.1/24"}, "g[1.1.1.2 1.1.1.3] h[]", ""},
		{"two creates", []string{"create x"}, []string{"create y"}, "g[1.1.1.1 1.1.1.2] h[] x[] y[]", ""},
		{"the same create, each with an address", []string{"create x", "add x 1.1.1.3/24"}, []string{"create x", "add x 1.1.1.4/24"},
			"g[1.1.1.1 1.1.1.2] h[] x[1.1.1.3 1.1.1.4]", ""},
		{"a create and an add", []string{"create x", "add x 1.1.1.3/24"}, []string{"add g 1.1.1.4/24"}, "g[1.1.1.1 1.1.1.2 1.1.1.4] h[] x[1.1.1.3]", ""},
		{"two deletes", []string{"delete g"}, []string{"delete h"}, "", ""},
		{"a delete and a create", []string{"delete h"}, []string{"create x"}, "g[1.1.1.1 1.1.1.2] x[]", ""},
		{"an address moved and another added", []string{"remove g 1.1.1.1/24", "add h 1.1.1.1/24"}, []string{"add g 1.1.1.3/24"}, "g[1.1.1.2 1.1.1.3] h[1.1.1.1]", ""},
		// These contradict each other, and have one outcome whichever config wins.
		{"an add to a group that is deleted", []string{"add g 1.1.1.3/24"}, []string{"delete g"}, "h[]", ""},
		{"deleted and created again, and added to", []string{"delete g", "create g"}, []string{"add g 1.1.1.3/24"}, "g[1.1.1.3] h[]", ""},
		{"an address added to two groups", []string{"add g 1.1.1.3/24"}, []string{"add h 1.1.1.3/24"},
			"g[1.1.1.1 1.1.1.2 1.1.1.3] h[]", "g[1.1.1.1 1.1.1.2] h[1.1.1.3]"},
	} {
		for _, swapped := range []bool{false, true} { // node-b wins a tie
			for _, first := range []int{0, 1} {
				t.Run(fmt.Sprintf("%s, swapped %v, sender %d first", tc.name, swapped, first), func(t *testing.T) {
					nodes := groupPair(t)
					one, two, want := nodes[0], nodes[1], tc.want
					if tc.orWithTwo != "" && !swapped {
						want = tc.orWithTwo
					}
					if swapped {
						one, two = two, one
					}
					for _, c := range tc.one {
						command(t, one, c)
					}
					for _, c := range tc.two {
						command(t, two, c)
					}
					settle(t, nodes[first], nodes[1-first])
					for i, s := range nodes {
						if got := groupsOf(t, s); got != want {
							t.Errorf("node %d has %s, want %s", i, got, want)
						}
					}
					if heldStamp(nodes[0]) != heldStamp(nodes[1]) {
						t.Errorf("the nodes hold different versions: %v %v", heldStamp(nodes[0]), heldStamp(nodes[1]))
					}
				})
			}
		}
	}
}

// A node that was cut off comes back with a config that is older than its peer's.
func TestANodeThatWasCutOffKeepsItsOwnGroupChangesAndTakesTheOthers(t *testing.T) {
	nodes := groupPair(t)
	a, b := nodes[0], nodes[1]
	command(t, a, "add g 1.1.1.3/24")
	for _, c := range []string{"remove g 1.1.1.1/24", "create x", "add x 1.1.1.1/24", "delete h"} {
		command(t, b, c)
	}
	settle(t, a, b)
	for i, s := range nodes {
		if got, want := groupsOf(t, s), "g[1.1.1.2 1.1.1.3] x[1.1.1.1]"; got != want {
			t.Errorf("node %d has %s, want %s", i, got, want)
		}
	}
}

// What an older build sends is as it says, and only a change made at the same moment survives it.
func TestAnOlderBuildsGroupsAreTakenAsTheyAre(t *testing.T) {
	for version, want := range map[int64]string{68: "g[1.1.1.1 1.1.1.2 1.1.1.3] h[]", 69: "g[1.1.1.1 1.1.1.2] h[]"} {
		s := groupPair(t)[0]
		incoming := copyConfig(t, s)
		incoming.RecentChanges = nil
		command(t, s, "add g 1.1.1.3/24") // 68
		applyConfigPayload(t, s, incoming, allActive, "node-b", configStamp{version: version, origin: "node-b"})
		if got := groupsOf(t, s); got != want {
			t.Errorf("after an older build's config at %d: %s, want %s", version, got, want)
		}
	}
}

// Three nodes give commands at random, and send at random. They all end up with the same config,
// it makes sense, and it has every change that nothing contradicts.
func TestGroupChangesInAnyOrderAreSettled(t *testing.T) {
	ids := []string{"node-a", "node-b", "node-c"}
	for seed := range 40 {
		r := rand.New(rand.NewSource(int64(seed)))
		nodes := unassigned(t, ids...)
		for _, s := range nodes {
			s.config.Groups = map[string][]string{"g0": {"1.1.1.1/24"}, "g1": {}, "g2": {}, "keep": {}}
			s.ipVerificationSnapshot = func() (ipStateLookup, error) { // nothing is up anywhere
				return func(string) (bool, string, error) { return false, "", nil }, nil
			}
		}
		var did []string
		for step := range 30 {
			i := r.Intn(len(nodes))
			s, g, ip := nodes[i], fmt.Sprint("g", r.Intn(3)), fmt.Sprintf("1.1.1.%d/24", 1+r.Intn(4))
			cfg := copyConfig(t, s)
			_, exists := cfg.Groups[g]
			_, in := anAddress(ip).in(cfg)
			var c string
			switch what := r.Intn(8); {
			case what < 2:
				s.awaitConfigRepairs()
				select {
				case <-s.broadcastTrigger:
					s.broadcastConfigToPeersOnce()
					s.awaitConfigRepairs()
				default:
				}
				continue
			case what == 2: // nothing else touches what it adds
				c = fmt.Sprintf("add keep 1.1.2.%d/24", step)
			case !exists:
				c = "create " + g
			case what == 3:
				c = "delete " + g
			case what == 4:
				c = "assign " + g + " " + ids[r.Intn(3)]
			case in == "":
				c = "add " + g + " " + ip
			default:
				c = "remove " + in + " " + ip
			}
			command(t, s, c)
			did = append(did, ids[i]+" "+c)
		}
		settle(t, nodes...)
		cfg, want := copyConfig(t, nodes[0]), groupsOf(t, nodes[0])
		for i, s := range nodes {
			if got := groupsOf(t, s); got != want || hashOf(t, copyConfig(t, s)) != hashOf(t, cfg) {
				t.Errorf("seed %d: %s has %s, and node-a %s; after %q", seed, ids[i], got, want, did)
			}
		}
		seen := map[string]bool{}
		for g, ips := range cfg.Groups {
			for _, ip := range ips {
				if seen[ip] {
					t.Errorf("seed %d: %s is in %s and another group, after %q", seed, ip, g, did)
				}
				seen[ip] = true
			}
		}
		for id, node := range cfg.Nodes {
			for _, g := range node.IPGroups["eth0"] {
				if _, exists := cfg.Groups[g]; !exists {
					t.Errorf("seed %d: %s is assigned on %s and does not exist, after %q", seed, g, id, did)
				}
			}
		}
		for _, c := range did {
			if _, ip, added := strings.Cut(c, "add keep "); added && !seen[ip] {
				t.Errorf("seed %d: %q was lost, after %q", seed, c, did)
			}
		}
	}
}
