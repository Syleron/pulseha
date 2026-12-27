package membership

import (
	"context"
	"crypto/subtle"
	"fmt"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/charmbracelet/log"
	"github.com/syleron/pulseha/internal/ipam"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/pulselock"
)

// MemberList defines our member list object
type MemberList struct {
	pulselock.RWMutex
	Members   map[string]*Member
	config    *config.Config
	logger    *log.Logger
	ipMonitor *IPMonitor
	// certDir is where this cluster's local node keeps its own certificate and
	// key. Empty means the process-wide default, which is what the daemon runs
	// with; the integration harness sets one per node, because its nodes are all
	// Servers in one process and a shared directory means a shared identity --
	// which makes TLS between them untestable (#111).
	//
	// Atomic rather than guarded by this list's lock, and that is not a
	// micro-optimisation. initializeClient reads it, and that runs under paths
	// that already hold the write lock, as redistributeIPsLocked → BringUpIPs does, so a
	// read lock here can never be granted and the daemon wedges. The integration
	// suite found it on the first run, which the unit suite could not: nothing
	// there drives a member all the way to dialling.
	certDir atomic.Pointer[string]

	// retiredToken is the cluster token this node held before its most recent
	// change, and until when a peer presenting it is read as behind rather than
	// foreign. See RetireClusterToken. Atomic for the same reason as certDir: the
	// health checker and the HealthCheck handler both read it on every call.
	retiredToken atomic.Pointer[retiredClusterToken]

	// placing is closed when the latest Place has finished; nil if there was none.
	placing atomic.Pointer[chan struct{}]
}

// RetiredClusterTokenGrace is how long a replaced cluster token keeps being
// recognised as this cluster's (END-3614).
//
// A rotation reaches the peers by broadcast, so for a moment the nodes hold
// different tokens, and a health check reads a different token as a different
// cluster and latches that verdict until a later deep check (every fifth cycle)
// confirms otherwise. With a slow hcs_interval that latch outlasts fo_limit, and
// a token rotation turns into a failover. The broadcast takes well under a
// second on a healthy cluster; two minutes also covers the broadcaster's retries
// to a peer that missed it. After that a peer still holding the old token is
// treated as the different cluster it then is.
const RetiredClusterTokenGrace = 2 * time.Minute

type retiredClusterToken struct {
	token string
	until time.Time
}

// RetireClusterToken records that this node has stopped using token, and that a
// peer presenting it until the given time is a member that has not yet heard of
// the change rather than a node from another cluster.
//
// Only the health check consults it. It does not let the retired token join,
// vote, or do anything else: a token is retired because it may have been seen,
// and the health check is the one place where mistaking a lagging peer for a
// foreign one costs a failover.
func (m *MemberList) RetireClusterToken(token string, until time.Time) {
	if token == "" {
		return
	}
	m.retiredToken.Store(&retiredClusterToken{token: token, until: until})
}

// IsRetiredClusterToken reports whether token is the one this node retired, and
// the grace period has not yet run out. Constant-time, because the HealthCheck
// handler calls it with a token any peer can send.
func (m *MemberList) IsRetiredClusterToken(token string, now time.Time) bool {
	r := m.retiredToken.Load()
	if r == nil || token == "" || now.After(r.until) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(r.token)) == 1
}

// SetCertDir points this node's TLS identity at a directory other than the
// process-wide one. Called before the member list is used.
func (m *MemberList) SetCertDir(dir string) {
	m.certDir.Store(&dir)
}

// CertDir is where this node's own certificate and key live, "" meaning the
// process-wide default.
//
// Takes no lock, deliberately -- see the field.
func (m *MemberList) CertDir() string {
	if dir := m.certDir.Load(); dir != nil {
		return *dir
	}
	return ""
}

// NewMemberList creates a new member list
func NewMemberList(cfg *config.Config, logger *log.Logger) *MemberList {
	ml := &MemberList{
		Members: make(map[string]*Member),
		config:  cfg,
		logger:  logger,
	}
	return ml
}

// SetIPMonitor sets the IP monitor reference
func (m *MemberList) SetIPMonitor(monitor *IPMonitor) {
	m.Lock()
	defer m.Unlock()
	m.ipMonitor = monitor
}

// Config returns the config the member list currently holds.
//
// UpdateConfig swaps the pointer under the write lock, and every read of it has to
// come through here. Defect #32 made each snapshot's *contents* stable, which
// stopped the observable corruption, but left the pointer read itself racing — the
// health check and enforce passes dereferenced m.config bare on every tick.
// TestConfigPointerIsNotReadWhileUpdateConfigSwapsIt is the driver that exposes it;
// nothing in the suite had previously run UpdateConfig against a read pass, which is
// why -race stayed quiet.
//
// Call this once per pass and work from the returned pointer, rather than calling it
// per field: the value is a snapshot either way, and taking the lock repeatedly
// inside a loop is the cost this is meant to avoid. May return nil — several callers
// already branch on that and must keep seeing it.
func (m *MemberList) Config() *config.Config {
	m.RLock()
	defer m.RUnlock()

	return m.config
}

// UpdateConfig updates the config reference for the member list and all existing members
func (m *MemberList) UpdateConfig(cfg *config.Config) {
	m.Lock()
	defer m.Unlock()

	oldConfig := m.config
	m.config = cfg

	// Get local node ID from both old and new configs for comparison
	var oldLocalID, newLocalID string
	if oldConfig != nil {
		oldLocalID, _ = oldConfig.GetLocalNodeUUID()
	}
	if cfg != nil {
		newLocalID, _ = cfg.GetLocalNodeUUID()
	}

	m.logger.Info("CONFIG_UPDATE: Updating member list config reference",
		"member_count", len(m.Members),
		"old_local_id", oldLocalID,
		"new_local_id", newLocalID)

	// Update config reference for all existing members to prevent stale references
	updatedCount := 0
	for id, member := range m.Members {
		if member != nil {
			// Check if this member's IsLocal() result will change
			wasLocal := false
			if oldConfig != nil {
				oldID, err := oldConfig.GetLocalNodeUUID()
				wasLocal = err == nil && member.ID == oldID
			}

			member.config.Store(cfg)

			// Refresh capacity from config so synced changes take effect
			// without recreating the member.
			if cfg != nil {
				if node, ok := cfg.Nodes[id]; ok {
					member.mu.Lock()
					member.Capacity = node.Capacity
					member.mu.Unlock()
					// The role is fixed at join, so this only ever turns it on:
					// for a member added before the config that names it arrived.
					member.setWitness(node.IsWitness())
				}
			}

			willBeLocal := false
			if cfg != nil {
				newID, err := cfg.GetLocalNodeUUID()
				willBeLocal = err == nil && member.ID == newID
			}

			if wasLocal != willBeLocal {
				m.logger.Warn("CONFIG_UPDATE: Member local status changed",
					"member_id", id,
					"hostname", member.Hostname,
					"was_local", wasLocal,
					"will_be_local", willBeLocal)
			}

			updatedCount++
			m.logger.Debug("CONFIG_UPDATE: Updated config reference for member",
				"member_id", id,
				"hostname", member.Hostname,
				"is_local", willBeLocal)
		}
	}

	m.logger.Info("CONFIG_UPDATE: Completed config update",
		"updated_members", updatedCount,
		"total_members", len(m.Members))
}

// bringUp is addresses recorded as a member's and not yet up on it.
type bringUp struct {
	member *Member
	ips    []string
}

// bringUpAll brings each member's addresses up, on every member at once, and returns when
// all have finished. A member that fails does not stop the others.
//
// Never with the list locked. Each member takes about four seconds, most of it spent
// announcing. One after another, the last node's addresses were down for all of it; with
// the lock held, this node could not answer a health check, and past fo_limit another took
// over as coordinator and brought the same addresses up a second time.
func (m *MemberList) bringUpAll(work []bringUp) {
	var wg sync.WaitGroup
	for _, w := range work {
		wg.Go(func() {
			if err := w.member.BringUpIPs(w.ips); err != nil {
				m.logger.Error("Failed to assign IPs to node", "hostname", w.member.Hostname, "error", err)
			}
		})
	}
	wg.Wait()
}

// redistributeIPsLocked places a removed member's IPs on healthy nodes.
//
// Requires m.Lock() held.
func (m *MemberList) redistributeIPsLocked(failedIPs []string) error {
	// Get available nodes for redistribution
	availableNodes := m.getAvailableNodes()
	if len(availableNodes) == 0 {
		return fmt.Errorf("no available nodes for IP redistribution")
	}

	// Handle distribution based on mode
	switch m.config.Pulse.Mode {
	case "active-passive":
		// In active-passive mode, find the active node or promote one
		activeNode := m.getActiveNode()
		if activeNode == nil {
			// No active node, promote the first available node
			activeNode = availableNodes[0]
			if err := activeNode.MakeActive(failedIPs); err != nil {
				return fmt.Errorf("failed to promote node to active: %v", err)
			}
		} else {
			// Assign all IPs to the active node
			if err := activeNode.BringUpIPs(failedIPs); err != nil {
				return fmt.Errorf("failed to assign IPs to active node: %v", err)
			}
		}

	case "active-active":
		// One node at a time and with the list locked, unlike Place. Every node runs this
		// for a removal, and a peer that finishes too soon pulls the removed node back
		// from the one asking (docs/TEST-PLAN.md #129).
		for _, w := range claimPlan(m.planLocked(failedIPs, availableNodes), availableNodes) {
			if err := w.member.BringUpIPs(w.ips); err != nil {
				// Continue with other nodes even if one fails
				m.logger.Error("Failed to assign IPs to node", "hostname", w.member.Hostname, "error", err)
			}
		}

	default:
		return fmt.Errorf("invalid cluster mode: %s", m.config.Pulse.Mode)
	}

	return nil
}

// PlanPlacement decides which node each of ips goes to in active-active, node id to
// addresses, and places nothing. Place carries it out. They are apart so that the
// caller can ask the network about the addresses without holding the lock.
func (m *MemberList) PlanPlacement(ips []string) map[string][]string {
	m.Lock()
	defer m.Unlock()
	return m.planLocked(ips, m.getAvailableNodes())
}

// Place brings plan's addresses up on the nodes it names. The plan may be seconds old,
// so what no longer holds of it is left for the next pass: a node that has become
// unavailable, an address a member has claimed since, such as one that came back, and
// all of it if the cluster is no longer active-active, where one node carries them all.
//
// tellPeers is called first if any of those nodes was not Active. Each such node becomes
// Active when it is asked, sees the others change, and broadcasts what it knows of them.
// Asked at once, they each still knew the others as Passive, and that demoted them: they
// dropped the addresses they had just been given.
func (m *MemberList) Place(plan map[string][]string, tellPeers func()) error {
	placed := make(chan struct{})
	m.placing.Store(&placed)
	defer close(placed)

	// Before the claims are recorded, not between that and the bring-up. It waits up to 2s
	// for a peer that is down, and a node that reports what it holds meanwhile, nothing
	// yet, would overwrite its claim.
	if m.makeActive(plan) {
		tellPeers()
	}
	work, err := m.claimPlacement(plan)
	if err != nil {
		return err
	}
	m.bringUpAll(work)
	return nil
}

// AwaitPlacement waits for a Place that is running to finish. A command that takes
// addresses away calls it first: run while they are going up, it finds an address not there
// yet, reports it gone, and it is then brought up for good. Nothing a health check needs
// may wait here, which is why it is not the list lock.
func (m *MemberList) AwaitPlacement(ctx context.Context) error {
	placed := m.placing.Load()
	if placed == nil {
		return nil
	}
	select {
	case <-*placed:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("this node is still sharing out floating IPs; try again shortly: %w", ctx.Err())
	}
}

// makeActive makes the nodes plan names Active, and reports whether any was not.
func (m *MemberList) makeActive(plan map[string][]string) (changed bool) {
	m.Lock()
	defer m.Unlock()
	if m.config.Pulse.Mode != "active-active" {
		return false
	}
	for _, node := range m.getAvailableNodes() {
		if len(plan[node.ID]) == 0 {
			continue
		}
		node.UpdateClaim(func(current Claim) (Claim, bool) {
			if current.Status == StatusActive {
				return current, false
			}
			changed = true
			current.Status = StatusActive
			return current, true
		})
	}
	return changed
}

// claimPlacement checks plan against the cluster as it is now and records what still
// holds of it, so that nothing else counts those addresses as free while they come up.
func (m *MemberList) claimPlacement(plan map[string][]string) ([]bringUp, error) {
	m.Lock()
	defer m.Unlock()
	if m.config.Pulse.Mode != "active-active" {
		return nil, fmt.Errorf("the cluster is no longer active-active")
	}
	nodes := m.getAvailableNodes()
	if len(nodes) == 0 {
		return nil, fmt.Errorf("no available nodes for IP redistribution")
	}
	groups := groupIndex(m.config.Groups)
	for id, ips := range plan {
		// One address the node cannot place, in no group or in none of its groups, would
		// have its whole share refused.
		hosts := nodeHostableGroups(m.config, id)
		plan[id] = slices.DeleteFunc(m.unclaimedLocked(ips), func(ip string) bool {
			return hosts != nil && !hosts[groups[ip]]
		})
	}
	return claimPlan(plan, nodes), nil
}

func (m *MemberList) planLocked(ips []string, nodes []*Member) map[string][]string {
	byHostname := m.calculateIPDistribution(ips, nodes)
	plan := make(map[string][]string, len(byHostname))
	for _, node := range nodes {
		if ips := byHostname[node.Hostname]; len(ips) > 0 {
			plan[node.ID] = ips
		}
	}
	return plan
}

// claimPlan records plan's addresses against the nodes it names. The list lock is held.
func claimPlan(plan map[string][]string, nodes []*Member) []bringUp {
	var work []bringUp
	for _, node := range nodes {
		if len(plan[node.ID]) == 0 {
			continue
		}
		if added := node.claimActiveIPs(plan[node.ID]); len(added) > 0 {
			work = append(work, bringUp{node, added})
		}
	}
	return work
}

// getAvailableNodes returns a list of nodes that can accept new IPs,
// sorted by node ID so distribution decisions are deterministic.
// Capacity and group eligibility are deliberately not checked here:
// active-passive assigns all IPs to a single node regardless of capacity, and
// active-active placement enforces both in ipam.Distribute, which knows which
// group each address belongs to.
// Status is read under each member's own lock: the member list lock this runs
// under does not cover it, because promotions and the health check loop write
// Status while holding only the member lock.
func (m *MemberList) getAvailableNodes() []*Member {
	var available []*Member
	for _, member := range m.candidatesLocked() {
		member.mu.Lock()
		status := member.Status
		member.mu.Unlock()

		// Skip nodes that are down or in maintenance
		if status == StatusUnknown || status == StatusMaintenance {
			continue
		}
		available = append(available, member)
	}
	sort.Slice(available, func(i, j int) bool { return available[i].ID < available[j].ID })
	return available
}

// calculateIPDistribution determines how to distribute IPs across available nodes
func (m *MemberList) calculateIPDistribution(ips []string, nodes []*Member) map[string][]string {
	distribution := make(map[string][]string)
	if len(nodes) == 0 {
		return distribution
	}

	switch m.config.Pulse.Mode {
	case "active-passive":
		// All IPs go to the active node
		activeNode := m.getActiveNode()
		if activeNode != nil {
			distribution[activeNode.Hostname] = ips
		}

	case "active-active":
		// Balance by IP count: each IP goes to the node currently holding the
		// fewest IPs (existing assignments plus IPs handed out in this pass),
		// ties broken by node order (sorted by ID for determinism).
		//
		// Only nodes the address's group is assigned to are candidates. A node
		// without the group cannot bring the address up — BringUpIPs refuses
		// it — and the refusal used to end the address's journey: unassigning a
		// group left the coordinator picking the node it had just been removed
		// from, over and over, with 61 addresses down cluster-wide behind a
		// passing quorum vote (docs/TEST-PLAN.md defect #40).
		index := groupIndex(m.config.Groups)
		placements := make([]ipam.IP, 0, len(ips))
		for _, ip := range ips {
			placements = append(placements, ipam.IP{Addr: ip, Group: index[ip]})
		}

		// ActiveIPs and Capacity are both written under the member lock —
		// claimActiveIPs appends, UpdateConfig refreshes capacity — so the counts
		// feeding placement have to be snapshotted under it, not read raw.
		snapshots := make([]ipam.Node, 0, len(nodes))
		for _, node := range nodes {
			node.mu.Lock()
			ipCount := len(node.ActiveIPs)
			capacity := node.Capacity
			node.mu.Unlock()

			snapshots = append(snapshots, ipam.Node{
				Hostname: node.Hostname,
				IPCount:  ipCount,
				Capacity: capacity,
				Groups:   nodeHostableGroups(m.config, node.ID),
			})
		}

		// Aggregate per group rather than per address. Unassigning a group from
		// every node leaves its whole set unplaceable, and one line per address
		// was 245 warnings per reclaim cycle on the test cluster.
		assignments, unplaced := ipam.Distribute(placements, snapshots)
		if len(unplaced) > 0 {
			byGroup := make(map[string]int, len(unplaced))
			for _, ip := range unplaced {
				byGroup[index[ip]]++
			}
			groups := make([]string, 0, len(byGroup))
			for group := range byGroup {
				groups = append(groups, group)
			}
			sort.Strings(groups)
			for _, group := range groups {
				m.logger.Warn("No eligible node with available capacity for floating IPs",
					"group", group, "count", byGroup[group], "nodes_considered", len(nodes))
			}
		}
		distribution = assignments
	}

	return distribution
}

// groupIndex maps every configured floating IP to the group it belongs to.
// Group names are visited in sorted order, so an address configured into more
// than one group resolves to the same group on every node.
func groupIndex(groups map[string][]string) map[string]string {
	names := make([]string, 0, len(groups))
	for name := range groups {
		names = append(names, name)
	}
	sort.Strings(names)

	index := make(map[string]string)
	for _, name := range names {
		for _, ip := range groups[name] {
			if _, seen := index[ip]; !seen {
				index[ip] = name
			}
		}
	}
	return index
}

// nodeHostableGroups returns the groups a node may host, as ipam expects them:
// the union of the groups mapped to its interfaces.
//
// A nil result means unrestricted, and is returned only when the config has no
// entry for the node at all. Absent configuration is not evidence that a node
// cannot host a group — a cluster whose config has not finished syncing would
// otherwise have every placement refused — whereas an *empty* mapping is
// evidence, because unassigning a node's last group deletes the interface entry
// outright.
func nodeHostableGroups(cfg *config.Config, nodeID string) map[string]bool {
	if cfg == nil {
		return nil
	}
	nodeCfg, ok := cfg.Nodes[nodeID]
	if !ok || nodeCfg == nil {
		return nil
	}

	groups := make(map[string]bool)
	for _, assigned := range nodeCfg.IPGroups {
		for _, group := range assigned {
			groups[group] = true
		}
	}
	return groups
}

// getActiveNode returns the current active node in the cluster.
//
// Callers hold the member list lock, which covers the map but not Status — that
// is written under the member's own lock, so it is snapshotted under it here.
func (m *MemberList) getActiveNode() *Member {
	for _, member := range m.Members {
		member.mu.Lock()
		status := member.Status
		member.mu.Unlock()

		if status == StatusActive {
			return member
		}
	}
	return nil
}

// ConsolidationTarget picks the single node that should hold every floating IP
// once the cluster runs in active-passive mode. Preference order:
//
//  1. the most-loaded Active node — it already holds the most IPs, so the
//     fewest have to move;
//  2. the current leader, if it is healthy;
//  3. the lowest-ID healthy node.
//
// Ties break on the lowest node ID so the choice is deterministic rather than
// dependent on map iteration order. Failed and maintenance nodes are never
// selected. Returns nil when no healthy node exists.
func ConsolidationTarget(members map[string]*Member, leaderID string) *Member {
	var mostLoadedActive, lowestHealthy, healthyLeader *Member
	mostLoadedIPs := -1

	for id, member := range members {
		member.mu.Lock()
		status := member.Status
		ipCount := len(member.ActiveIPs)
		member.mu.Unlock()

		if status == StatusUnknown || status == StatusMaintenance {
			continue
		}

		if lowestHealthy == nil || id < lowestHealthy.ID {
			lowestHealthy = member
		}
		if id == leaderID {
			healthyLeader = member
		}

		if status != StatusActive {
			continue
		}
		if ipCount > mostLoadedIPs || (ipCount == mostLoadedIPs && id < mostLoadedActive.ID) {
			mostLoadedActive = member
			mostLoadedIPs = ipCount
		}
	}

	if mostLoadedActive != nil {
		return mostLoadedActive
	}
	if healthyLeader != nil {
		return healthyLeader
	}
	return lowestHealthy
}

// AddMember adds a new member to the member list
func (m *MemberList) AddMember(nodeID, hostname, bindIP, bindPort string) error {
	m.Lock()
	defer m.Unlock()

	m.logger.Debug("Starting AddMember process", "id", nodeID)

	// Check if member already exists
	if _, exists := m.Members[nodeID]; exists {
		m.logger.Warn("Member already exists in member list", "id", nodeID)
		return nil
	}

	// Create new member instance — start in maintenance so the operator can
	// verify the node before it becomes eligible for failover promotion.
	m.logger.Debug("Creating new member instance", "hostname", hostname, "id", nodeID)
	member := &Member{
		ID:       nodeID,
		Hostname: hostname,
		IP:       bindIP,
		Port:     bindPort,
		Status:   StatusMaintenance,
		logger:   m.logger,
	}
	member.config.Store(m.config)

	// Seed capacity from config so distribution decisions respect it immediately
	if m.config != nil {
		if node, ok := m.config.Nodes[nodeID]; ok {
			member.Capacity = node.Capacity
			// A Witness is never parked in Maintenance: it is never eligible, so
			// there is nothing to verify before it becomes so. It starts Unknown
			// like any remote node until it answers a health check.
			if node.IsWitness() {
				member.witness = true
				member.Status = StatusUnknown
			}
		}
	}

	// Set back-reference so member methods can access the list (e.g., during MakeActive)
	member.memberList = m

	m.logger.Debug("Member instance created successfully", "hostname", hostname, "id", nodeID)

	// Add member to list
	m.Members[nodeID] = member

	m.logger.Info("Successfully added member to member list", "hostname", hostname, "id", nodeID)
	return nil
}

// AddWitness adds the cluster's Witness. For the join path, which adds the
// member before the config entry naming its role exists, so AddMember cannot
// read the role from there. The Witness starts Unknown, like any remote node,
// until it answers a health check -- and never in Maintenance.
func (m *MemberList) AddWitness(nodeID, hostname, bindIP, bindPort string) error {
	if err := m.AddMember(nodeID, hostname, bindIP, bindPort); err != nil {
		return err
	}
	member := m.GetMemberByID(nodeID)
	if member == nil {
		return fmt.Errorf("witness %s missing from the member list after it was added", nodeID)
	}
	member.setWitness(true)
	member.SetClaim(Claim{Status: StatusUnknown})
	return nil
}

// AddMemberQuiet adds a member with just the ID for backward compatibility
func (m *MemberList) AddMemberQuiet(id string) error {
	// Get node config
	node, ok := m.config.Nodes[id]
	if !ok {
		m.logger.Error("No configuration found for member ID", "id", id)
		return fmt.Errorf("no configuration found for member ID %s", id)
	}

	return m.AddMember(id, node.Hostname, node.IP, node.Port)
}

// GetMemberByID returns a member by ID
func (m *MemberList) GetMemberByID(id string) *Member {
	m.RLock()
	defer m.RUnlock()
	return m.Members[id]
}

// GetMemberByHostname returns a member by hostname
func (m *MemberList) GetMemberByHostname(hostname string) *Member {
	m.RLock()
	defer m.RUnlock()
	for _, member := range m.Members {
		if member.Hostname == hostname {
			return member
		}
	}
	return nil
}

// GetMemberCount returns the total number of members in the list
func (m *MemberList) GetMemberCount() int {
	m.RLock()
	defer m.RUnlock()
	return len(m.Members)
}

// Clear removes all members from the list.
func (m *MemberList) Clear() {
	m.Lock()
	defer m.Unlock()
	m.Members = make(map[string]*Member)
}

// RemoveMember removes a member from the list
// The id parameter can be either a node ID or a hostname
func (m *MemberList) RemoveMember(id string) error {
	_ = m.AwaitPlacement(context.Background())
	m.Lock()
	defer m.Unlock()

	member := m.Members[id]
	if member == nil {
		for _, candidate := range m.Members {
			if candidate.Hostname == id {
				member = candidate
				break
			}
		}
	}
	if member == nil {
		return fmt.Errorf("member with ID or hostname %s not found", id)
	}
	m.logger.Debug("Removing member", "id", member.ID, "hostname", member.Hostname)

	// Redistribute what it held. This runs on every node, and only the coordinator
	// clears what a failed member held once it has placed it elsewhere, so the record
	// here can be of addresses another member serves by now.
	if held := m.unclaimedLocked(member.GetActiveIPs(), member.ID); len(held) > 0 {
		if err := m.redistributeIPsLocked(held); err != nil {
			m.logger.Error("Failed to redistribute IPs for removed member", "hostname", member.Hostname, "error", err)
		}
	}

	// TODO: Add selective connection cleanup - connections needed for voting
	// member.Close()

	delete(m.Members, member.ID)
	return nil
}

// unclaimedLocked returns those of ips that no member claims, not counting except.
//
// Requires m.Lock() held.
func (m *MemberList) unclaimedLocked(ips []string, except ...string) []string {
	claimed := make(map[string]bool)
	for id, member := range m.Members {
		if slices.Contains(except, id) {
			continue
		}
		for _, ip := range member.GetActiveIPs() {
			claimed[ip] = true
		}
	}
	return slices.DeleteFunc(slices.Clone(ips), func(ip string) bool { return claimed[ip] })
}

// ForgetMember drops a member without moving its addresses.
//
// For an id that is out of date rather than a node that is gone: the machine
// rejoined under another id, or the config names it twice. RemoveMember would
// treat its last known addresses as failed and hand them to whoever is available,
// making that node Active with no vote.
func (m *MemberList) ForgetMember(id string) {
	m.Lock()
	defer m.Unlock()
	delete(m.Members, id)
}

// GetMemberByIdentifier returns a member by either node ID or hostname
func (m *MemberList) GetMemberByIdentifier(identifier string) *Member {
	m.RLock()
	defer m.RUnlock()
	// First try by ID
	if member, exists := m.Members[identifier]; exists {
		return member
	}

	// Then try by hostname
	for _, member := range m.Members {
		if member.Hostname == identifier {
			return member
		}
	}

	return nil
}
