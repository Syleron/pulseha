package membership

import (
	"fmt"
	"io"
	"reflect"
	"sort"
	"testing"
	"time"

	log "github.com/charmbracelet/log"
	"github.com/syleron/pulseha/packages/config"
)

func newAATestConfig(groups map[string][]string) *config.Config {
	return &config.Config{
		Pulse:  config.Local{Mode: "active-active", LocalNode: "node-a"},
		Groups: groups,
		Nodes:  map[string]*config.Node{},
	}
}

func newAATestMember(id, hostname string, status MemberStatus, ips []string) *Member {
	m := NewMember(id, hostname, nil, log.New(io.Discard))
	m.Status = status
	m.ActiveIPs = ips
	return m
}

func newAATestMemberList(cfg *config.Config, members ...*Member) *MemberList {
	ml := NewMemberList(cfg, log.New(io.Discard))
	for _, m := range members {
		m.config.Store(cfg)
		ml.Members[m.ID] = m
	}
	return ml
}

func TestCalculateIPDistributionEvenSpread(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{
		"group1": {"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24", "10.0.0.4/24", "10.0.0.5/24", "10.0.0.6/24"},
	})
	a := newAATestMember("node-a", "host-a", StatusActive, nil)
	b := newAATestMember("node-b", "host-b", StatusActive, nil)
	c := newAATestMember("node-c", "host-c", StatusActive, nil)
	ml := newAATestMemberList(cfg, a, b, c)

	dist := ml.calculateIPDistribution(cfg.Groups["group1"], []*Member{a, b, c})

	total := 0
	for _, host := range []string{"host-a", "host-b", "host-c"} {
		got := len(dist[host])
		if got != 2 {
			t.Errorf("expected 2 IPs on %s, got %d (%v)", host, got, dist[host])
		}
		total += got
	}
	if total != 6 {
		t.Errorf("expected all 6 IPs distributed, got %d", total)
	}
}

// Regression: with a single group holding more IPs than there are groups, the
// old "unlimited" capacity sentinel (len(Groups)+1) silently dropped IPs.
func TestCalculateIPDistributionMoreIPsThanGroups(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{
		"group1": {"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24", "10.0.0.4/24", "10.0.0.5/24", "10.0.0.6/24"},
	})
	a := newAATestMember("node-a", "host-a", StatusActive, nil)
	b := newAATestMember("node-b", "host-b", StatusActive, nil)
	ml := newAATestMemberList(cfg, a, b)

	dist := ml.calculateIPDistribution(cfg.Groups["group1"], []*Member{a, b})

	if total := len(dist["host-a"]) + len(dist["host-b"]); total != 6 {
		t.Errorf("expected all 6 IPs distributed across 2 nodes, got %d: %v", total, dist)
	}
}

func TestCalculateIPDistributionAccountsForExistingIPs(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{
		"group1": {"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24", "10.0.0.4/24"},
	})
	a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24", "10.0.0.2/24"})
	b := newAATestMember("node-b", "host-b", StatusActive, nil)
	ml := newAATestMemberList(cfg, a, b)

	dist := ml.calculateIPDistribution([]string{"10.0.0.3/24", "10.0.0.4/24"}, []*Member{a, b})

	if len(dist["host-a"]) != 0 {
		t.Errorf("expected loaded node-a to receive nothing, got %v", dist["host-a"])
	}
	if !reflect.DeepEqual(dist["host-b"], []string{"10.0.0.3/24", "10.0.0.4/24"}) {
		t.Errorf("expected empty node-b to receive both IPs, got %v", dist["host-b"])
	}
}

func TestCalculateIPDistributionRespectsCapacity(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{
		"group1": {"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"},
	})
	a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24"})
	a.Capacity = 1
	b := newAATestMember("node-b", "host-b", StatusActive, nil)
	ml := newAATestMemberList(cfg, a, b)

	dist := ml.calculateIPDistribution([]string{"10.0.0.2/24", "10.0.0.3/24"}, []*Member{a, b})

	if len(dist["host-a"]) != 0 {
		t.Errorf("expected at-capacity node-a to receive nothing, got %v", dist["host-a"])
	}
	if len(dist["host-b"]) != 2 {
		t.Errorf("expected node-b to receive both IPs, got %v", dist["host-b"])
	}
}

func TestPlanRebalanceMoves(t *testing.T) {
	t.Run("moves from most to least loaded", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"})
		b := newAATestMember("node-b", "host-b", StatusActive, nil)
		moves := planRebalanceMoves([]*Member{a, b}, nil)
		if len(moves) != 1 {
			t.Fatalf("expected a single batched move, got %v", moves)
		}
		if moves[0].Src != 0 || moves[0].Dst != 1 {
			t.Errorf("expected move from node-a to node-b, got %+v", moves[0])
		}
		if moves[0].Count != 1 {
			t.Errorf("expected 1 IP to reach a 2/1 split, got %d", moves[0].Count)
		}
	})

	// The mode-switch case: the whole group sits on the former sole Active and
	// has to reach the other three nodes in one batch per pair, not one address
	// per IP-failover round trip (docs/TEST-PLAN.md defects #2/#26).
	t.Run("drains a whole group in one batch per destination", func(t *testing.T) {
		var group []string
		for i := 1; i <= 200; i++ {
			group = append(group, fmt.Sprintf("10.0.0.%d/24", i))
		}
		a := newAATestMember("node-a", "host-a", StatusActive, group)
		b := newAATestMember("node-b", "host-b", StatusActive, nil)
		c := newAATestMember("node-c", "host-c", StatusActive, nil)
		d := newAATestMember("node-d", "host-d", StatusActive, nil)

		moves := planRebalanceMoves([]*Member{a, b, c, d}, nil)

		if len(moves) != 3 {
			t.Fatalf("expected one batch per destination, got %d: %+v", len(moves), moves)
		}
		total := 0
		for _, move := range moves {
			if move.Src != 0 {
				t.Errorf("expected every batch to come from the loaded node, got %+v", move)
			}
			if move.Count != 50 {
				t.Errorf("expected 50 IPs per destination, got %+v", move)
			}
			total += move.Count
		}
		if total != 150 {
			t.Errorf("expected 150 IPs moved to reach an even 50/50/50/50, got %d", total)
		}
	})

	t.Run("balanced cluster plans no move", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24", "10.0.0.2/24"})
		b := newAATestMember("node-b", "host-b", StatusActive, []string{"10.0.0.3/24"})
		if moves := planRebalanceMoves([]*Member{a, b}, nil); len(moves) != 0 {
			t.Errorf("expected no move for max-min diff of 1, got %+v", moves)
		}
	})

	t.Run("skips destinations at capacity", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"})
		b := newAATestMember("node-b", "host-b", StatusActive, []string{"10.0.0.4/24"})
		b.Capacity = 1
		if moves := planRebalanceMoves([]*Member{a, b}, nil); len(moves) != 0 {
			t.Errorf("expected no move when only destination is at capacity, got %+v", moves)
		}
	})

	t.Run("single node plans no move", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24", "10.0.0.2/24"})
		if moves := planRebalanceMoves([]*Member{a}, nil); len(moves) != 0 {
			t.Error("expected no move with a single node")
		}
	})
}

// Regression for docs/TEST-PLAN.md defects #2/#26: recovering an active-active
// node to Passive costs it every floating IP it was assigned.
func TestRecoveredStatus(t *testing.T) {
	if got := recoveredStatus("active-active"); got != StatusActive {
		t.Errorf("active-active recovery = %s, want Active", StatusToString(got))
	}
	if got := recoveredStatus("active-passive"); got != StatusPassive {
		t.Errorf("active-passive recovery = %s, want Passive", StatusToString(got))
	}
	if got := recoveredStatus(""); got != StatusPassive {
		t.Errorf("unset mode recovery = %s, want Passive", StatusToString(got))
	}
}

func TestClusterCoordinator(t *testing.T) {
	members := map[string]*Member{
		"node-c": newAATestMember("node-c", "host-c", StatusActive, nil),
		"node-a": newAATestMember("node-a", "host-a", StatusUnknown, nil),
		"node-b": newAATestMember("node-b", "host-b", StatusPassive, nil),
		"node-d": newAATestMember("node-d", "host-d", StatusMaintenance, nil),
	}
	if got := clusterCoordinator(members, 10*time.Second); got != "node-b" {
		t.Errorf("expected lowest healthy node-b as coordinator, got %q", got)
	}

	if got := clusterCoordinator(map[string]*Member{
		"node-a": newAATestMember("node-a", "host-a", StatusUnknown, nil),
	}, 10*time.Second); got != "" {
		t.Errorf("expected no coordinator with no healthy nodes, got %q", got)
	}
}

// Regression for docs/TEST-PLAN.md defects #2/#26. A coordinator part-way
// through a batch of moves is slow enough to miss a health check; handing the
// role to the next node in ID order there had it re-place addresses the first
// one was still holding.
func TestClusterCoordinatorKeepsBrieflySilentNode(t *testing.T) {
	busy := newAATestMember("node-a", "host-a", StatusUnknown, nil)
	busy.LastHCResponse = time.Now().Add(-2 * time.Second)
	peer := newAATestMember("node-b", "host-b", StatusActive, nil)
	members := map[string]*Member{"node-a": busy, "node-b": peer}

	if got := clusterCoordinator(members, 10*time.Second); got != "node-a" {
		t.Errorf("expected the briefly silent node-a to keep the role, got %q", got)
	}

	busy.LastHCResponse = time.Now().Add(-30 * time.Second)
	if got := clusterCoordinator(members, 10*time.Second); got != "node-b" {
		t.Errorf("expected the role to move once node-a passed the grace window, got %q", got)
	}
}

// Regression for docs/TEST-PLAN.md defects #2/#26. Reclaiming a node's
// addresses on its first missed health check took them off a node that was only
// busy, and brought them up elsewhere while it was still serving them.
func TestRedistributeOrphanedIPsWaitsOutTheFailoverLimit(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{
		"group1": {"10.0.0.1/24", "10.0.0.2/24"},
	})
	cfg.Pulse.FailOverLimit = 10000

	busy := newAATestMember("node-a", "host-a", StatusUnknown, []string{"10.0.0.1/24", "10.0.0.2/24"})
	busy.LastHCResponse = time.Now().Add(-2 * time.Second)
	peer := newAATestMember("node-b", "host-b", StatusActive, nil)
	ml := newAATestMemberList(cfg, busy, peer)
	h := NewHealthChecker(ml, log.New(io.Discard))

	if placed, _ := h.redistributeOrphanedIPs(ml.Members); placed {
		t.Error("expected no redistribution while the silent node is inside the failover limit")
	}
	if len(busy.ActiveIPs) != 2 {
		t.Errorf("expected the busy node to keep its assignments, got %v", busy.ActiveIPs)
	}

	// Past the limit it is genuinely failed and its addresses are orphaned.
	busy.LastHCResponse = time.Now().Add(-30 * time.Second)
	h.redistributeOrphanedIPs(ml.Members)
	if len(busy.ActiveIPs) != 0 {
		t.Errorf("expected a failed node's assignments to be cleared, got %v", busy.ActiveIPs)
	}
}

func TestOrphanedGroupIPs(t *testing.T) {
	groups := map[string][]string{
		"group1": {"10.0.0.2/24", "10.0.0.1/24"},
		"group2": {"10.0.1.1/24"},
	}
	hosted := map[string]bool{"10.0.0.1/24": true}

	got := orphanedGroupIPs(groups, hosted)
	want := []string{"10.0.0.2/24", "10.0.1.1/24"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("expected orphaned IPs %v, got %v", want, got)
	}

	if got := orphanedGroupIPs(groups, map[string]bool{
		"10.0.0.1/24": true, "10.0.0.2/24": true, "10.0.1.1/24": true,
	}); len(got) != 0 {
		t.Errorf("expected no orphans when everything is hosted, got %v", got)
	}
}

// Regression: redistribution must merge with a node's existing assignments.
// MakeActive's replace semantics used to wipe them.
func TestRedistributeIPsMergesExistingAssignments(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{
		"group1": {"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"},
	})
	a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24"})
	b := newAATestMember("node-b", "host-b", StatusActive, nil)
	ml := newAATestMemberList(cfg, a, b)

	// Bring-up will fail (no node configs / no network in unit tests) but the
	// assignment bookkeeping must still be recorded before that.
	err := ml.Place(ml.PlanPlacement([]string{"10.0.0.2/24", "10.0.0.3/24"}), func() {})
	if err != nil {
		t.Fatalf("Place returned error: %v", err)
	}

	var all []string
	all = append(all, a.ActiveIPs...)
	all = append(all, b.ActiveIPs...)
	sort.Strings(all)
	want := []string{"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"}
	if !reflect.DeepEqual(all, want) {
		t.Errorf("expected all IPs tracked across nodes after redistribution, got a=%v b=%v", a.ActiveIPs, b.ActiveIPs)
	}
	if len(a.ActiveIPs) == 0 || a.ActiveIPs[0] != "10.0.0.1/24" {
		t.Errorf("expected node-a to keep its existing IP 10.0.0.1/24, got %v", a.ActiveIPs)
	}
}

func TestResolveDuplicateAssignments(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{
		"group1": {"10.0.0.1/24", "10.0.0.2/24"},
	})
	a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24", "10.0.0.2/24"})
	b := newAATestMember("node-b", "host-b", StatusActive, []string{"10.0.0.2/24"})
	ml := newAATestMemberList(cfg, a, b)
	h := NewHealthChecker(ml, log.New(io.Discard))

	resolved := h.resolveDuplicateAssignments(ml.Members)

	if !resolved {
		t.Error("expected duplicate to be reported as resolved")
	}
	// Lowest node ID keeps the IP; the other loses it.
	if !reflect.DeepEqual(a.ActiveIPs, []string{"10.0.0.1/24", "10.0.0.2/24"}) {
		t.Errorf("expected node-a to keep both IPs, got %v", a.ActiveIPs)
	}
	if len(b.ActiveIPs) != 0 {
		t.Errorf("expected duplicate removed from node-b, got %v", b.ActiveIPs)
	}

	if h.resolveDuplicateAssignments(ml.Members) {
		t.Error("expected no duplicates on second pass")
	}
}

// Regression for docs/TEST-PLAN.md defects #2/#26. A node listing the same IP
// twice used to be reported as "assigned to both host-a and host-a" and the
// address was brought down, so a node lost an address it was the only owner of.
func TestResolveDuplicateAssignmentsCollapsesSameNodeDuplicates(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{
		"group1": {"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"},
	})
	a := newAATestMember("node-a", "host-a", StatusActive,
		[]string{"10.0.0.1/24", "10.0.0.2/24", "10.0.0.1/24"})
	b := newAATestMember("node-b", "host-b", StatusActive, []string{"10.0.0.3/24"})
	ml := newAATestMemberList(cfg, a, b)
	h := NewHealthChecker(ml, log.New(io.Discard))

	if !h.resolveDuplicateAssignments(ml.Members) {
		t.Error("expected the doubled entry to be reported as resolved")
	}
	if !reflect.DeepEqual(a.ActiveIPs, []string{"10.0.0.1/24", "10.0.0.2/24"}) {
		t.Errorf("expected node-a to keep one copy of each of its own IPs, got %v", a.ActiveIPs)
	}
	if !reflect.DeepEqual(b.ActiveIPs, []string{"10.0.0.3/24"}) {
		t.Errorf("expected node-b untouched, got %v", b.ActiveIPs)
	}
	if h.resolveDuplicateAssignments(ml.Members) {
		t.Error("expected a collapsed list to be stable on a second pass")
	}
}

func TestRemoveIPFromList(t *testing.T) {
	got := removeIPFromList([]string{"a", "b", "c"}, "b")
	if !reflect.DeepEqual(got, []string{"a", "c"}) {
		t.Errorf("expected [a c], got %v", got)
	}
	if got := removeIPFromList(nil, "a"); len(got) != 0 {
		t.Errorf("expected empty result, got %v", got)
	}
}

// Regression: capacity must not exclude nodes from redistribution
// eligibility. In active-passive mode all IPs go to one node regardless of
// capacity; in active-active mode ipam.Distribute enforces capacity during
// placement. Filtering here made active-passive failover error with "no
// available nodes" once capacities were set.
func TestGetAvailableNodesIgnoresCapacity(t *testing.T) {
	cfg := newAATestConfig(nil)
	cfg.Pulse.Mode = "active-passive"
	a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24"})
	a.Capacity = 1 // at capacity
	b := newAATestMember("node-b", "host-b", StatusPassive, []string{"10.0.0.2/24"})
	b.Capacity = 1 // at capacity
	ml := newAATestMemberList(cfg, a, b)

	nodes := ml.getAvailableNodes()

	if len(nodes) != 2 {
		t.Fatalf("expected both at-capacity nodes to remain eligible, got %d", len(nodes))
	}
}

func TestAddMemberSeedsCapacityFromConfig(t *testing.T) {
	cfg := newAATestConfig(nil)
	cfg.Nodes["node-a"] = &config.Node{Hostname: "host-a", Capacity: 3}
	ml := newAATestMemberList(cfg)

	if err := ml.AddMember("node-a", "host-a", "127.0.0.1", "1234"); err != nil {
		t.Fatalf("AddMember failed: %v", err)
	}

	if got := ml.Members["node-a"].Capacity; got != 3 {
		t.Errorf("expected capacity 3 seeded from config, got %d", got)
	}
}

// ConsolidationTarget picks the node that keeps every floating IP when the
// cluster switches from active-active to active-passive.
func TestConsolidationTarget(t *testing.T) {
	members := func(ms ...*Member) map[string]*Member {
		out := make(map[string]*Member, len(ms))
		for _, m := range ms {
			out[m.ID] = m
		}
		return out
	}

	t.Run("prefers the most loaded active node", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24"})
		b := newAATestMember("node-b", "host-b", StatusActive, []string{"10.0.0.2/24", "10.0.0.3/24"})
		c := newAATestMember("node-c", "host-c", StatusPassive, nil)

		if got := ConsolidationTarget(members(a, b, c), ""); got != b {
			t.Errorf("expected most-loaded node-b, got %v", got)
		}
	})

	t.Run("breaks load ties on lowest node ID", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24"})
		b := newAATestMember("node-b", "host-b", StatusActive, []string{"10.0.0.2/24"})

		// Run repeatedly: the selection must not depend on map iteration order.
		for i := 0; i < 20; i++ {
			if got := ConsolidationTarget(members(a, b), ""); got != a {
				t.Fatalf("expected lowest-ID node-a on tie, got %v", got)
			}
		}
	})

	t.Run("never selects a failed or maintenance node", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusUnknown, []string{"10.0.0.1/24"})
		b := newAATestMember("node-b", "host-b", StatusMaintenance, nil)
		c := newAATestMember("node-c", "host-c", StatusActive, nil)

		if got := ConsolidationTarget(members(a, b, c), "node-a"); got != c {
			t.Errorf("expected healthy node-c, got %v", got)
		}
	})

	t.Run("falls back to the healthy leader when no node is active", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusPassive, nil)
		b := newAATestMember("node-b", "host-b", StatusPassive, nil)

		if got := ConsolidationTarget(members(a, b), "node-b"); got != b {
			t.Errorf("expected leader node-b, got %v", got)
		}
	})

	t.Run("falls back to the lowest-ID healthy node", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusPassive, nil)
		b := newAATestMember("node-b", "host-b", StatusPassive, nil)

		if got := ConsolidationTarget(members(a, b), "node-gone"); got != a {
			t.Errorf("expected lowest-ID node-a, got %v", got)
		}
	})

	t.Run("returns nil when no node is healthy", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusUnknown, nil)
		b := newAATestMember("node-b", "host-b", StatusMaintenance, nil)

		if got := ConsolidationTarget(members(a, b), "node-a"); got != nil {
			t.Errorf("expected nil, got %v", got)
		}
	})
}

func TestUpdateConfigRefreshesCapacity(t *testing.T) {
	cfg := newAATestConfig(nil)
	cfg.Nodes["node-a"] = &config.Node{Hostname: "host-a"}
	a := newAATestMember("node-a", "host-a", StatusActive, nil)
	ml := newAATestMemberList(cfg, a)

	newCfg := newAATestConfig(nil)
	newCfg.Nodes["node-a"] = &config.Node{Hostname: "host-a", Capacity: 2}
	ml.UpdateConfig(newCfg)

	if got := a.Capacity; got != 2 {
		t.Errorf("expected capacity refreshed to 2 after config sync, got %d", got)
	}
}

// assignGroups records a node's group->interface mapping in the config, the way
// `pulsectl group assign` does.
func assignGroups(cfg *config.Config, nodeID string, ipGroups map[string][]string) {
	cfg.Nodes[nodeID] = &config.Node{IPGroups: ipGroups}
}

// Regression for docs/TEST-PLAN.md defect #40. Placement offered every healthy
// node as a candidate regardless of whether the group was assigned to it, so the
// coordinator picked the node the group had just been unassigned from. The
// assign was correctly refused and the addresses were placed nowhere: 61 down
// cluster-wide behind a passing quorum vote.
func TestCalculateIPDistributionSkipsNodesWithoutTheGroup(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{
		"RealTest": {"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24", "10.0.0.4/24"},
	})
	assignGroups(cfg, "node-a", map[string][]string{"eth0": {"RealTest"}})
	assignGroups(cfg, "node-b", map[string][]string{"eth0": {"Management"}})
	assignGroups(cfg, "node-c", map[string][]string{"eth0": {"RealTest"}})
	a := newAATestMember("node-a", "host-a", StatusActive, nil)
	b := newAATestMember("node-b", "host-b", StatusActive, nil)
	c := newAATestMember("node-c", "host-c", StatusActive, nil)
	ml := newAATestMemberList(cfg, a, b, c)

	dist := ml.calculateIPDistribution(cfg.Groups["RealTest"], []*Member{a, b, c})

	if len(dist["host-b"]) != 0 {
		t.Errorf("expected nothing placed on the node without the group, got %v", dist["host-b"])
	}
	if len(dist["host-a"]) != 2 || len(dist["host-c"]) != 2 {
		t.Errorf("expected an even split across the eligible nodes, got %v", dist)
	}
}

// A node whose only group was unassigned has its interface entry deleted
// entirely, so an empty IPGroups map means "hosts nothing", not "unknown".
func TestCalculateIPDistributionTreatsEmptyAssignmentsAsIneligible(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{"RealTest": {"10.0.0.1/24", "10.0.0.2/24"}})
	assignGroups(cfg, "node-a", map[string][]string{"eth0": {"RealTest"}})
	assignGroups(cfg, "node-b", map[string][]string{})
	a := newAATestMember("node-a", "host-a", StatusActive, nil)
	b := newAATestMember("node-b", "host-b", StatusActive, nil)
	ml := newAATestMemberList(cfg, a, b)

	dist := ml.calculateIPDistribution(cfg.Groups["RealTest"], []*Member{a, b})

	if len(dist["host-b"]) != 0 {
		t.Errorf("expected nothing placed on the node with no groups assigned, got %v", dist["host-b"])
	}
	if len(dist["host-a"]) != 2 {
		t.Errorf("expected both IPs on the only eligible node, got %v", dist["host-a"])
	}
}

// A node the config has no entry for is unconstrained: absent configuration is
// not evidence that the node cannot host a group, and refusing to place on that
// basis would strand addresses on a cluster whose config has not synced yet.
func TestCalculateIPDistributionTreatsUnknownNodesAsEligible(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{"RealTest": {"10.0.0.1/24", "10.0.0.2/24"}})
	a := newAATestMember("node-a", "host-a", StatusActive, nil)
	b := newAATestMember("node-b", "host-b", StatusActive, nil)
	ml := newAATestMemberList(cfg, a, b)

	dist := ml.calculateIPDistribution(cfg.Groups["RealTest"], []*Member{a, b})

	if len(dist["host-a"]) != 1 || len(dist["host-b"]) != 1 {
		t.Errorf("expected an even split when no node declares its groups, got %v", dist)
	}
}

func TestRedistributeIPsSkipsNodeWithoutTheGroup(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{
		"RealTest": {"10.0.0.1/24", "10.0.0.2/24"},
	})
	assignGroups(cfg, "node-a", map[string][]string{"eth0": {"RealTest"}})
	assignGroups(cfg, "node-b", map[string][]string{"eth0": {"Management"}})
	a := newAATestMember("node-a", "host-a", StatusActive, nil)
	b := newAATestMember("node-b", "host-b", StatusActive, nil)
	ml := newAATestMemberList(cfg, a, b)

	err := ml.Place(ml.PlanPlacement(cfg.Groups["RealTest"]), func() {})
	if err != nil {
		t.Fatalf("Place returned error: %v", err)
	}

	if len(b.ActiveIPs) != 0 {
		t.Errorf("expected no assignment recorded against the ineligible node, got %v", b.ActiveIPs)
	}
	if len(a.ActiveIPs) != 2 {
		t.Errorf("expected both addresses recorded against the eligible node, got %v", a.ActiveIPs)
	}
}

func TestGroupIndex(t *testing.T) {
	index := groupIndex(map[string][]string{
		"RealTest":   {"10.0.0.1/24", "10.0.0.2/24"},
		"Management": {"10.0.1.1/24"},
	})

	if index["10.0.0.2/24"] != "RealTest" {
		t.Errorf("10.0.0.2/24 indexed as %q, want RealTest", index["10.0.0.2/24"])
	}
	if index["10.0.1.1/24"] != "Management" {
		t.Errorf("10.0.1.1/24 indexed as %q, want Management", index["10.0.1.1/24"])
	}
	if _, ok := index["192.168.1.1/24"]; ok {
		t.Error("expected an address outside every group to have no group")
	}
}

// An address configured into two groups must index to the same one every time,
// or placement decisions for it would differ between nodes.
func TestGroupIndexIsDeterministic(t *testing.T) {
	groups := map[string][]string{
		"beta":  {"10.0.0.1/24"},
		"alpha": {"10.0.0.1/24"},
	}

	for i := 0; i < 20; i++ {
		if got := groupIndex(groups)["10.0.0.1/24"]; got != "alpha" {
			t.Fatalf("indexed as %q, want alpha on every pass", got)
		}
	}
}

// Regression for docs/TEST-PLAN.md defect #40, rebalance direction. An empty
// node that cannot host the loaded node's group is not a valid destination:
// OrchestrateIPFailover fails for it and rebalanceActiveActive breaks out of its
// loop on error, so one ineligible node stalled all rebalancing.
func TestPlanRebalanceMovesSkipsDestinationWithoutTheGroup(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{
		"RealTest": {"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24", "10.0.0.4/24"},
	})
	assignGroups(cfg, "node-a", map[string][]string{"eth0": {"RealTest"}})
	assignGroups(cfg, "node-b", map[string][]string{"eth0": {"Management"}})
	a := newAATestMember("node-a", "host-a", StatusActive, cfg.Groups["RealTest"])
	b := newAATestMember("node-b", "host-b", StatusActive, nil)

	if moves := planRebalanceMoves([]*Member{a, b}, cfg); len(moves) != 0 {
		t.Errorf("expected no move to a node that cannot host the group, got %+v", moves)
	}
}

// The batch has to name the group it drains so the caller can pick those
// addresses off the source. Taking an arbitrary tail of ActiveIPs would hand the
// destination addresses of a group it cannot host.
func TestPlanRebalanceMovesNamesTheGroupItMoves(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{
		"RealTest":   {"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"},
		"Management": {"10.0.1.1/24"},
	})
	assignGroups(cfg, "node-a", map[string][]string{"eth0": {"RealTest", "Management"}})
	assignGroups(cfg, "node-b", map[string][]string{"eth0": {"Management"}})
	a := newAATestMember("node-a", "host-a", StatusActive,
		[]string{"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24", "10.0.1.1/24"})
	b := newAATestMember("node-b", "host-b", StatusActive, nil)

	moves := planRebalanceMoves([]*Member{a, b}, cfg)

	if len(moves) != 1 {
		t.Fatalf("expected a single move of the one address the destination can host, got %+v", moves)
	}
	if moves[0].Group != "Management" || moves[0].Count != 1 {
		t.Errorf("expected 1 Management address moved, got %+v", moves[0])
	}
}

// The addresses handed to a failover must come from the batch's group, not from
// wherever the source's list happens to end.
func TestRebalanceMoveIPsPicksTheBatchesGroup(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{
		"RealTest":   {"10.0.0.1/24", "10.0.0.2/24"},
		"Management": {"10.0.1.1/24", "10.0.1.2/24"},
	})
	held := []string{"10.0.0.1/24", "10.0.1.1/24", "10.0.0.2/24", "10.0.1.2/24"}
	a := newAATestMember("node-a", "host-a", StatusActive, held)

	got := rebalanceMoveIPs(a, cfg, "Management", 2)

	sort.Strings(got)
	want := []string{"10.0.1.1/24", "10.0.1.2/24"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rebalanceMoveIPs picked %v, want %v", got, want)
	}
}

// A group-blind batch (no group named, as planned for a cluster whose nodes
// declare no assignments) still takes addresses off the source.
func TestRebalanceMoveIPsWithoutAGroupTakesAnyAddresses(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{"RealTest": {"10.0.0.1/24", "10.0.0.2/24"}})
	a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24", "10.0.0.2/24"})

	if got := rebalanceMoveIPs(a, cfg, "", 1); len(got) != 1 {
		t.Errorf("expected 1 address picked, got %v", got)
	}
}

// The Coordinator's view was steady before its daemon stood still, and reads as steady
// after it. It took the addresses the others had taken over back from them.
func TestACoordinatorThatIsCatchingUpDoesNotReconcile(t *testing.T) {
	const x = "10.0.0.1/24"
	for _, catchingUp := range []bool{true, false} {
		a := newAATestMember("node-a", "host-a", StatusActive, nil)
		b := newAATestMember("node-b", "host-b", StatusActive, []string{x, x})
		h, stub := newAPTestChecker("node-a", a, b)
		h.members.Config().Pulse.Mode = "active-active"
		h.members.Config().Groups = map[string][]string{"group1": {x}}
		h.checksWithoutChange = viewStableCycles
		stub.catchingUp = catchingUp

		h.reconcileActiveActive(h.members.Members)

		// Collapsing b's double entry is the first thing a pass does.
		if acted := len(b.GetActiveIPs()) == 1; acted == catchingUp {
			t.Errorf("catching up %v: reconciled %v", catchingUp, acted)
		}
	}
}
