package membership

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/charmbracelet/log"
	"github.com/syleron/pulseha/internal/client"
	"github.com/syleron/pulseha/internal/clustertls"
	"github.com/syleron/pulseha/internal/ipam"
	"github.com/syleron/pulseha/internal/quorum"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/network"
	"github.com/syleron/pulseha/packages/pulselock"
	"github.com/syleron/pulseha/packages/utils"
	rpc "github.com/syleron/pulseha/rpc"
)

// Object pools for health checker to reduce memory allocations
var (
	memberStatusMapPool = sync.Pool{
		New: func() interface{} {
			return make(map[string]MemberStatus, 8)
		},
	}
)

// Helper functions for health checker object pools
func getMemberStatusMap() map[string]MemberStatus {
	m := memberStatusMapPool.Get().(map[string]MemberStatus)
	// Clear the map
	for k := range m {
		delete(m, k)
	}
	return m
}

func putMemberStatusMap(m map[string]MemberStatus) {
	if m != nil {
		memberStatusMapPool.Put(m)
	}
}

// ServerReference is an interface for the server methods needed by the health checker
type ServerReference interface {
	// Add methods that the health checker needs to call on the server
	GetQuorumManager() *quorum.QuorumManager
	OrchestrateIPFailover(oldNodeID, newNodeID string, ips []string) error
	// Cluster-state convergence helpers
	GetClusterEpoch() int64
	BroadcastClusterState(memberStates map[string]MemberStatus, epoch int64, leaderID string,
		leases map[string]string) error
	// The same for what a health check has seen, which does not change a role that the
	// node it is about has only just taken
	BroadcastObservedStates(memberStates map[string]MemberStatus, epoch int64, leaderID string) error
	// Leader getters for lease-based failover
	GetLeaderID() string
	GetLeaderLeaseUntil() time.Time
	// IP monitor refresh
	RefreshLocalMonitorExpectedIPs()
	// Vote broadcasting for quorum elections
	BroadcastVoteRequest(sessionID string, voteType, subject, description string, timeoutSeconds int64) error
	// Promotion orchestration
	Promote(ctx context.Context, req *rpc.PromoteRequest) (*rpc.PromoteResponse, error)
	// Demotion orchestration; releases every group IP the node could host
	MakePassive(ctx context.Context, req *rpc.MakePassiveRequest) (*rpc.MakePassiveResponse, error)
	// Re-announcement of the addresses a node is configured to hold, for when the
	// segment's idea of who owns them has gone stale without any address moving.
	// contestedAt is the last moment another node may have held them, zero when
	// there is no sign that one did; see the method for what turns on it.
	AnnounceNodeIPs(nodeID string, contestedAt time.Time) error
	// Re-broadcast of the current config, for the periodic reconcile below
	RequestConfigReconcile()
	// The addresses in plan, node id to addresses, that another host still answers
	// for. Asked only when a machine that was reset is at an unreachable member's
	// address
	AddressesHeldByStranger(plan map[string][]string) map[string]bool
	// The target of a live handoff this node is part of — orchestrating it, or
	// demoted by it — or "" when there is none (GitHub #286).
	HandoffInProgress() string
	// Addresses orphan redistribution must leave alone, because the Witness
	// says a peer this node cannot see is still serving them, or a Ruling took
	// them from this node. Never blocks; empty without a Witness (ADR-0008).
	WitnessHeldBack() map[string]bool
	// Asks every other member that is up what it holds and records that; false unless all
	// of them answered.
	LearnWhatOthersHold() bool
	// Takes addresses down on this node that are in no group any more.
	ReleaseRemoved(ips []string)
	// This node has been out of the cluster and is not done settling with the others what
	// it still holds (ADR-0010). Lapses by itself.
	CatchingUp() bool
}

// reconcileConfigAcrossPeers re-broadcasts the coordinator's config once a
// minute on an otherwise stable cluster, so a peer that missed a config
// broadcast is repaired instead of staying diverged forever.
//
// This is the "it never self-heals" half of docs/TEST-PLAN.md defect #5. A
// mutation's broadcast was fire-and-forget with the RPC error discarded, so a
// single dropped ConfigSync diverged a node permanently: on whitecrane 200 serial
// add-ip calls left node-3 holding precisely the last four it had missed, and it
// stayed that way. The broadcaster now retries, but retries are bounded and a
// peer can be down for longer than they last.
//
// Coordinator-gated, and that gate is the load-bearing part. The receiver applies
// a config wholesale, so if every node re-broadcast its own view, a node that was
// *behind* would push its stale config at a generation its peers had not seen
// from it and they would adopt it — turning the repair into the corruption. One
// speaker per cluster is what makes a re-broadcast safe. clusterCoordinator waits
// out FailOverLimit before appointing anyone, so a node doing bulk IP work does
// not get a second coordinator appointed beside it (the runs 8-14 fix).
func (h *HealthChecker) reconcileConfigAcrossPeers(members map[string]*Member) {
	if h.server == nil || h.members == nil {
		return
	}
	cfg := h.members.Config()
	if cfg == nil {
		return
	}
	localID, err := cfg.GetLocalNodeUUID()
	if err != nil {
		return
	}
	if clusterCoordinator(members, h.failoverGrace()) != localID {
		return
	}
	h.logger.Debug("CONFIG_RECONCILE: re-broadcasting config from the coordinator")
	h.server.RequestConfigReconcile()
}

// Coordinator names the node the cluster treats as authoritative for config, or
// "" while nobody qualifies.
//
// Exported so the server's divergence detector reads the role from the same
// function and the same member list as the periodic reconcile does. Two
// reckonings of "who is the coordinator" would be worse than none: a node could
// pull a repair from a peer that does not consider itself authoritative, or
// refuse one from the peer that is.
func (h *HealthChecker) Coordinator() string {
	if h.members == nil {
		return ""
	}
	return clusterCoordinator(h.members.CandidatesSnapshot(), h.failoverGrace())
}

// HealthCheck represents the result of a health check
type HealthCheck struct {
	IP        string
	Available bool
	Latency   time.Duration
	Error     error
}

// HealthChecker handles health checking for nodes and IPs
type HealthChecker struct {
	pulselock.RWMutex
	members     *MemberList
	checkTicker *time.Ticker
	stopChan    chan struct{}
	stopOnce    sync.Once // Ensure we only close stopChan once
	logger      *log.Logger
	// lastPeerViews is the previous pass's view of every OTHER member, so a status
	// change can be detected regardless of which node originated it. Only read and
	// written from the reconciliation pass, of which one runs at a time.
	lastPeerViews map[string]peerView

	// ready and stopped are atomic rather than plain fields under the health
	// checker's own RWMutex, because IsRunning is read from a caller that already
	// holds the *server's* write lock — Server.Start's startHealthChecker probe —
	// while performHealthChecks holds this lock for its whole body and calls back
	// into the server for the epoch and the state broadcast. Those two orders are
	// opposite, so the probe and a health-check pass deadlocked whenever the first
	// tick landed before Server.Start returned. Reading these without the lock
	// removes the probe's edge; see #79 for the crossings that remain, and #56 for
	// the same non-reentrancy trap one lock in.
	//
	// Nothing needs the pair to be consistent with each other: IsRunning is
	// advisory, and every state change still happens under the lock.
	ready                 atomic.Bool
	stopped               atomic.Bool // Track if we're stopped
	server                ServerReference
	lastClusterState      string          // Track last cluster state to only log changes
	checksWithoutChange   int             // Counter for periodic status logs
	lastLeaderBroadcast   time.Time       // suppress elections briefly after leader broadcast
	lastTick              time.Time       // last time a check cycle executed
	loggedNoMembers       bool            // Tracks if a no-member condition has already been logged in the current state
	deepCheckCounter      int             // incremented each cycle; triggers cluster-membership gRPC check every 5 cycles
	membershipCheckFailed map[string]bool // nodes the last deep check REJECTED; cleared only when a later deep check confirms

	// membershipUnresolved is nodes whose last deep check could not be
	// completed. It does two things: keeps the node unreachable until a deep
	// check actually concludes, and forces that deep check on the very next
	// cycle instead of waiting for the fifth.
	//
	// Both halves matter, and getting only one of them was a live regression.
	// Latching an unresolved check like a rejection costs four extra cycles of
	// Unknown after a transient deadline -- the lb_api CI flake. But NOT
	// carrying it at all is worse: the four cheap cycles that follow answer on
	// a TCP dial alone, so a frozen-but-listening peer read healthy four cycles
	// in five. Measured on the docker rig: a peer frozen for 14s was reported
	// Active for 6.2s of it. A listening socket outlives a wedged daemon (#56,
	// #79), which is the failure this daemon is most prone to.
	//
	// Re-checking next cycle resolves both: a transient recovers in about one
	// cycle, and a genuinely wedged peer is deep-checked every cycle and stays
	// Unknown for as long as it stays wedged. The cost is one extra gRPC call
	// per cycle per suspect node, and only while it is suspect.
	membershipUnresolved map[string]bool

	// membershipRetry is nodes to deep-check on the very next cycle, set once
	// when a node first becomes unresolved.
	//
	// It exists to bound a cost the previous version did not: the deep check
	// makes a gRPC call with a 2s deadline, and a pass lasts as long as its
	// slowest check. Deep-checking an unresolved node *every* cycle therefore
	// stretched every pass by up to two seconds -- and a
	// wedged-but-listening peer is exactly the case that keeps a node
	// unresolved, so the cost applied precisely when the feature was working.
	// The whole cluster's health-check rate dropped with it, delaying detection
	// of unrelated failures.
	//
	// Keeping a node Unknown and re-checking it often are separable, and
	// conflating them was the mistake. Staying Unknown needs only the cheap
	// branch to honour membershipUnresolved, the way it already honours
	// membershipCheckFailed. Only the *first* retry needs to be immediate,
	// because that is what makes a transient recover in one cycle instead of
	// five. After that the scheduled cadence is enough: the node is already
	// being reported Unknown.
	membershipRetry map[string]bool

	// dialFailed is nodes that did not answer the last dial. One that is unresolved and answers
	// the next was out of reach and is back, and is asked at once: after a cut has healed, two
	// Actives both hold every address until the coordinator sees the other. A wedged daemon goes
	// on answering, so it is not in here and stays on the scheduled cadence.
	dialFailed map[string]bool

	// deepCheck is checkClusterMembership, indirected so a test can drive each
	// verdict without a peer to answer it. Same reason IPMonitor indirects
	// enforce and now: the real thing needs a network, and what needs testing
	// here is what the caller does with the answer rather than how it is
	// obtained. nil in the daemon, which uses the method.
	deepCheck       func(*Member) (membershipVerdict, MemberStatus)
	reconcileCycles int // cycles since startup; reconciliation waits for a grace period

	// reconcileInFlight guards the reconciliation pass, which runs off the tick.
	// While a pass is running later ticks skip it rather than queue behind it, so
	// a slow peer cannot accumulate goroutines.
	reconcileInFlight atomic.Bool

	// configuredSince is when a pass first found each address in the config, and zero for
	// those the first pass found. See newAddressGrace.
	configuredMu    pulselock.Mutex
	configuredSince map[string]time.Time
	// removedHeld has the addresses that have left the config, with since when this node has
	// held each one all the same, zero if it does not. See releaseRemoved.
	removedHeld map[string]time.Time

	// ipPresence reports whether an address is up on a local interface. Overridden
	// in tests; nil means read the real interfaces.
	ipPresence ipPresenceFunc
}

// ipPresenceFunc reports whether an address is currently on a local interface.
type ipPresenceFunc func(string) (bool, string, error)

// NewHealthChecker creates a new health checker
func NewHealthChecker(members *MemberList, logger *log.Logger) *HealthChecker {
	if logger == nil {
		logger = log.New(nil)
	}
	return &HealthChecker{
		members:               members,
		logger:                logger,
		stopChan:              make(chan struct{}),
		membershipCheckFailed: make(map[string]bool),
		membershipUnresolved:  make(map[string]bool),
		membershipRetry:       make(map[string]bool),
		dialFailed:            make(map[string]bool),
	}
}

// SetServerReference sets the server reference for the health checker
func (h *HealthChecker) SetServerReference(server ServerReference) {
	h.Lock()
	defer h.Unlock()
	h.server = server
	h.logger.Debug("Server reference set for health checker")
}

// Start begins the health checking process
func (h *HealthChecker) Start(interval time.Duration) {
	h.Lock()
	defer h.Unlock()

	if h.stopped.Load() {
		h.logger.Debug("Health checker is stopped, reinitializing...")
		h.stopChan, h.stopOnce = make(chan struct{}), sync.Once{}
		h.stopped.Store(false)
	}
	h.checkTicker = time.NewTicker(interval)
	h.ready.Store(true)

	// Add initial delay before starting health checks
	h.logger.Debug("Adding initial delay before starting health checks...")
	time.Sleep(500 * time.Millisecond)

	go h.run(h.checkTicker, h.stopChan)
	h.logger.Debug("Health checker is now running")
}

// IsRunning returns true if the health checker is currently running.
//
// Deliberately takes no lock. Server.Start probes this from inside the server's
// write lock, while a health-check pass holds this lock and waits on that same
// server lock — see the note on the ready/stopped fields. Both reads are atomic,
// and the answer is advisory in every caller: it decides whether to call Start,
// which re-checks under the lock.
func (h *HealthChecker) IsRunning() bool {
	return h.ready.Load() && !h.stopped.Load()
}

// Stop halts the health checking process
func (h *HealthChecker) Stop() {
	h.Lock()
	defer h.Unlock()

	h.logger.Debug("Stopping health checker...")

	// Set flags first to prevent new checks from starting
	h.ready.Store(false)
	h.stopped.Store(true)

	// Stop the ticker
	if h.checkTicker != nil {
		h.checkTicker.Stop()
		h.checkTicker = nil
	}

	// Only close stopChan once
	h.stopOnce.Do(func() {
		h.logger.Debug("Closing stop channel...")
		close(h.stopChan)
	})
}

// run executes the health check loop. ticker and stop are those of the Start it belongs to: a
// loop that finds the ones of a later Start goes on beside the loop that has them.
func (h *HealthChecker) run(ticker *time.Ticker, stop <-chan struct{}) {
	h.logger.Debug("Health check loop started")
	for {
		select {
		case <-stop:
			h.logger.Debug("Health checker stopping")
			return
		case <-ticker.C:
		}
		h.Lock()
		running := h.ready.Load() && !h.stopped.Load()
		if running {
			h.lastTick = time.Now()
		}
		h.Unlock()
		if !running {
			return
		}
		h.performHealthChecks()
	}
}

// LastTickTime returns the timestamp of the last check tick
func (h *HealthChecker) LastTickTime() time.Time {
	h.RLock()
	defer h.RUnlock()
	return h.lastTick
}

// performHealthChecks executes health checks on all nodes and their IPs
func (h *HealthChecker) performHealthChecks() {
	defer h.Unlock()
	h.Lock()
	h.logger.Debug("HEALTH_CHECK: Starting health check cycle...")
	h.deepCheckCounter++
	doDeepCheck := h.deepCheckCounter%5 == 0
	membersSnapshot := h.members.MembersSnapshot()
	memberCount := len(membersSnapshot)

	// One config snapshot for the whole pass, taken here because no member lock is
	// held yet.
	//
	// The per-member loop below reads this while holding member.Lock() (taken at
	// the reachability check), and MemberList.Config() takes the member-list read
	// lock — so that read inverted against UpdateConfig, which holds the member-list
	// *write* lock and then reaches for a member lock. Two parties, opposite orders,
	// and it deadlocked the daemon: CI caught twelve goroutines stacked behind the
	// member list, including Server.Stop, Promote, ConfigSync and the IP monitor.
	//
	// #71 introduced it and named the right remedy in its own write-up —
	// "snapshotted once per pass" — but left this call site reading per member.
	// Before #71 it was a bare pointer read: racy, and precisely because it took no
	// lock, it could not deadlock. Replacing an unsynchronised read with a lock
	// acquisition inside another lock is the trade that has to be checked, and this
	// is the site where it was not.
	passCfg := h.members.Config()
	activePatience := demotionTimeoutForGroups(passCfg)
	if memberCount == 0 {
		// Use a field to print the "no members" message only once to the logs.
		if !h.loggedNoMembers {
			h.logger.Warn("No members in cluster, skipping health check. " +
				"This message will only be logged once until members are added.")
			h.loggedNoMembers = true
		}
		// No health check is needed when no members exist.
		return
	}
	// Reset the "no members" log field, as we now have members.
	h.loggedNoMembers = false
	// Collect cluster status information for a single consolidated log
	clusterStatus := make([]string, 0, memberCount)
	clusterStatusForComparison := make([]string, 0, memberCount)
	var failedMembers []string
	var statusChanges []string

	// Check if we are a passive node and need to detect active node failure
	var localMember *Member
	for _, m := range membersSnapshot {
		if m.IsLocal() {
			localMember = m
			break
		}
	}

	// Every peer is probed at once, and each answer is acted on as it arrives. One
	// after another, a member that is down held up everything behind it by up to 2s,
	// so a Witness that was only switched off delayed noticing a dead Active.
	//
	// Buffered for every probe, so none is left blocked on a send.
	probes := make(chan memberProbe, memberCount)
	probing := 0
	for _, member := range membersSnapshot {
		// If this is the local node, just update its health check time
		if member.IsLocal() {
			member.mu.Lock()
			member.LastHCResponse = time.Now()
			member.Latency = "0ms"
			member.mu.Unlock()
			// Add to display status (local node)
			clusterStatus = append(clusterStatus, fmt.Sprintf("%s(local/%s)",
				member.Hostname, StatusToString(member.GetStatus())))

			// Add to comparison status (without latency for change detection)
			clusterStatusForComparison = append(clusterStatusForComparison, fmt.Sprintf("%s(%s)",
				member.Hostname, StatusToString(member.GetStatus())))
			continue
		}

		// Store previous state for change detection
		member.mu.Lock()
		wasUnknown := member.Status == StatusUnknown
		unconfirmed := member.Status == StatusActive && !member.saidActive
		member.mu.Unlock()

		// Check node connectivity. Every 5th cycle we do a full cluster-membership gRPC
		// check (verifies the remote node shares our cluster token, catching split-cluster
		// scenarios where a rebooted peer is running its own isolated cluster).
		// All other cycles use a cheap TCP dial for low-latency failure detection.
		//
		// A node the deep check *rejects* — it does not know us, or it echoes a
		// different cluster token — stays unreachable until a later deep check
		// confirms it, because a passing TCP dial says nothing about which cluster
		// answered. A node whose deep check could not be *completed* also stays
		// unreachable, but is re-checked on the next cycle rather than the fifth;
		// see membershipUnresolved for why that distinction is not the same one.
		//
		// The scheduled deep check, or the single immediate retry a node earns
		// when it first becomes unresolved. Per member, not per pass: one slow
		// peer must not drag every other node onto the expensive path.
		deep := doDeepCheck || h.membershipRetry[member.ID]

		// An active-passive peer whose role is unknown but which answers TCP is
		// asked for its role now rather than on the fifth cycle (GitHub #276).
		// Only the deep check can recover the role, and until it does this node
		// reads "no Active" — which is how a daemon one second into a restart
		// elected itself and demoted a healthy Active holding all 118 addresses.
		// Gated on the dial so a down peer stays on the cheap path: the deep
		// check's 2s deadline holds up the end of the pass. A peer the last deep
		// check rejected or could not resolve already has its own handling below.
		//
		// So is one recorded as Active that has not said so itself. If its daemon is
		// restarted before it has, that looks like a promotion that is still under way,
		// and nobody can be elected for as long as that is given (deniesActiveLocked).
		askRole := !deep && (wasUnknown || unconfirmed) && passCfg != nil && passCfg.Pulse.Mode == "active-passive" &&
			!h.membershipCheckFailed[member.ID] && !h.membershipUnresolved[member.ID]

		// And one the last deep check could not be completed for, if it is back; see dialFailed.
		isBack := !deep && h.membershipUnresolved[member.ID] && h.dialFailed[member.ID]

		probing++
		go func(member *Member) {
			probe := h.probeMember(member, deep, askRole || isBack)
			probe.wasUnknown = wasUnknown
			probes <- probe
		}(member)
	}

	// addStatus adds a member that answered to the display status, and without its latency to
	// the one that is compared for changes. The caller holds the member's lock.
	addStatus := func(member *Member) {
		clusterStatus = append(clusterStatus, fmt.Sprintf("%s(%s/%s)",
			member.Hostname, member.Latency, StatusToString(member.Status)))
		clusterStatusForComparison = append(clusterStatusForComparison, fmt.Sprintf("%s(%s)",
			member.Hostname, StatusToString(member.Status)))
	}

	// The members that answered, and of those the ones recorded as Active that said they are not.
	var answered, denied []*Member

	for ; probing > 0; probing-- {
		probe := <-probes
		member, isReachable := probe.member, probe.reachable
		wasUnknown, reportedRole, responseTime := probe.wasUnknown, probe.role, probe.took

		if probe.dialled {
			h.dialFailed[member.ID] = !probe.dialAnswered
		}

		if probe.deep {
			// One-shot. A node that stays unresolved falls back to the
			// scheduled cadence and is held Unknown by the cheap branch below,
			// which costs nothing.
			delete(h.membershipRetry, member.ID)

			switch probe.verdict {
			case membershipConfirmed:
				delete(h.membershipCheckFailed, member.ID)
				delete(h.membershipUnresolved, member.ID)
				delete(h.membershipRetry, member.ID)
			case membershipRejected:
				// A conclusion about the peer's cluster. Latches until a later
				// deep check confirms it, because a passing TCP dial says
				// nothing about which cluster answered.
				h.membershipCheckFailed[member.ID] = true
				delete(h.membershipUnresolved, member.ID)
				delete(h.membershipRetry, member.ID)
			default:
				// Not a conclusion at all. Do not manufacture a rejection out
				// of a timeout, and do not clear a real one merely because the
				// peer has since stopped answering.
				if !h.membershipUnresolved[member.ID] {
					// First failure of this episode: retry at once rather than
					// waiting out the period, which is what makes a transient
					// cost one cycle instead of five.
					h.membershipRetry[member.ID] = true
				}
				h.membershipUnresolved[member.ID] = true
			}
		} else {
			// A node the last deep check placed in a different cluster stays
			// unreachable however well it answers a TCP dial -- and so does one
			// whose deep check could not be completed. A listening socket
			// outlives a wedged daemon (#56, #79), so a passing dial is not
			// evidence that the peer is serving.
			if isReachable && h.membershipCheckFailed[member.ID] {
				h.logger.Debugf("Node %s passes TCP but the last deep check rejected its membership; treating as unreachable", member.Hostname)
				isReachable = false
			} else if isReachable && h.membershipUnresolved[member.ID] {
				h.logger.Debugf("Node %s passes TCP but its last deep check could not be completed; treating as unreachable", member.Hostname)
				isReachable = false
			}
		}
		h.logger.Debugf("Connectivity check result for %s: reachable=%v, responseTime=%v", member.Hostname, isReachable,
			responseTime)

		member.mu.Lock()
		// Stamped only when the member actually answered. It used to be stamped
		// here unconditionally, immediately before the branch below decided the
		// member was unreachable — so the field recorded whether a member had
		// ever responded, not when it last did, and every consumer measuring
		// silence with it was reading a constant. And stamped with when it answered,
		// which can be a while before this pass gets round to saying so.
		if isReachable && probe.at.After(member.LastHCResponse) {
			member.LastHCResponse = probe.at
		}

		if !isReachable {
			// Mark node as unknown when unreachable
			previousStatus := member.Status
			member.setStatusLocked(StatusUnknown)
			member.Latency = "N/A"
			member.mu.Unlock()

			// Log status change if node went from reachable to unreachable
			if previousStatus != StatusUnknown {
				statusChanges = append(statusChanges, fmt.Sprintf("%s became unreachable (was %s)",
					member.Hostname, StatusToString(previousStatus)))
				// Immediate convergence nudge on status change
				if h.server != nil {
					states := getMemberStatusMap()
					for id, m := range membersSnapshot {
						m.mu.Lock()
						states[id] = m.Status
						m.mu.Unlock()
					}
					_ = h.server.BroadcastObservedStates(states, h.server.GetClusterEpoch()+1, h.getCurrentLeaderID())
					putMemberStatusMap(states)
					h.lastLeaderBroadcast = time.Now()
				}
			}

			clusterStatus = append(clusterStatus, fmt.Sprintf("%s(unreachable/%s)",
				member.Hostname, StatusToString(member.GetStatus())))
			clusterStatusForComparison = append(clusterStatusForComparison, fmt.Sprintf("%s(%s)",
				member.Hostname, StatusToString(member.GetStatus())))
			failedMembers = append(failedMembers, member.Hostname)
			continue
		}

		answered = append(answered, member)

		// Node is reachable - update latency once
		member.Latency = fmt.Sprintf("%.2fms", float64(responseTime.Nanoseconds())/1000000)

		// Handle auto-failback for previously failed nodes.
		//
		// The pass snapshot, not a fresh Config(): a member lock is held here, and
		// taking the member-list lock under it is what deadlocked against
		// UpdateConfig. See passCfg above.
		hcCfg := passCfg
		if hcCfg == nil {
			member.mu.Unlock()
			continue
		}
		autoFailback := hcCfg.Pulse.AutoFailback
		mode := hcCfg.Pulse.Mode

		if mode == "active-passive" {
			// A successful TCP dial proves neither a role nor ownership. Only a
			// fresh, identified health reply may recover an Unknown peer's role.
			// Never overwrite a role that changed while the probe was in flight.
			// In particular, reachability alone must neither promote a Passive
			// nor demote an existing Active (including when auto_failback is on).
			if member.Status == StatusUnknown && reportedRole != StatusUnknown {
				member.setStatusLocked(reportedRole)
				statusChanges = append(statusChanges, fmt.Sprintf("%s reports %s after recovery",
					member.Hostname, StatusToString(reportedRole)))
				member.saidActive = member.Status == StatusActive
			} else if member.deniesActiveLocked(reportedRole, probe.asked, activePatience) {
				member.mu.Unlock()
				denied = append(denied, member)
				continue
			}
		} else if wasUnknown && autoFailback {
			member.setStatusLocked(recoveredStatus(mode))
			statusChanges = append(statusChanges, fmt.Sprintf("%s restored to %s", member.Hostname, StatusToString(member.Status)))
		} else if member.Status == StatusUnknown {
			// setStatusLocked applies the Witness role: in active-active the
			// recovery default is Active, which a returning Witness must not get.
			member.setStatusLocked(recoveredStatus(mode))
			statusChanges = append(statusChanges, fmt.Sprintf("%s recovered to %s",
				member.Hostname, StatusToString(member.Status)))
		}

		addStatus(member)
		member.mu.Unlock()

		// Floating IP health checks are disabled; failover decisions are based solely on node health
	}

	// A promise not to elect during a handoff ends when another member is seen Active, and that
	// is only noticed by asking. The member can be gone again by the next election.
	if h.server != nil {
		_ = h.server.HandoffInProgress()
	}

	// Last, because what they are recorded as is broadcast below at the next epoch, and the pass
	// can have taken seconds since they were asked.
	if len(denied) > 0 {
		for _, member := range h.correctDeniedActives(denied, answered, activePatience) {
			statusChanges = append(statusChanges, fmt.Sprintf("%s was recorded as Active and reports %s",
				member.Hostname, StatusToString(member.GetStatus())))
		}
		for _, member := range denied {
			member.mu.Lock()
			addStatus(member)
			member.mu.Unlock()
		}
	}

	// Sort status for consistent comparison (status without latency)
	sort.Strings(clusterStatusForComparison)
	currentClusterStateForComparison := strings.Join(clusterStatusForComparison, ", ")

	// Sort display status for consistent ordering
	sort.Strings(clusterStatus)
	currentClusterDisplayState := strings.Join(clusterStatus, ", ")

	// Only log if the cluster state has changed (ignoring latency variations)
	if currentClusterStateForComparison != h.lastClusterState {
		h.logger.Infof("HEALTH_CHECK: Cluster state changed - %s", currentClusterDisplayState)
		h.logger.Debug("HEALTH_CHECK: Previous state was", "lastState", h.lastClusterState)
		h.lastClusterState = currentClusterStateForComparison
		h.resetChecksWithoutChangeLocked()

		// Proactively broadcast updated member states so all nodes converge quickly
		if h.server != nil {
			h.logger.Debug("HEALTH_CHECK: Broadcasting cluster state due to health check changes")
			states := getMemberStatusMap()
			for id, m := range membersSnapshot {
				m.mu.Lock()
				states[id] = m.Status
				m.mu.Unlock()
			}
			_ = h.server.BroadcastObservedStates(states, h.server.GetClusterEpoch()+1, h.getCurrentLeaderID())
			putMemberStatusMap(states)
			h.lastLeaderBroadcast = time.Now()
			h.logger.Debug("HEALTH_CHECK: Cluster state broadcast completed")
		}
	} else {
		// Increment counter for unchanged state
		checksWithoutChange := h.incChecksWithoutChangeLocked()

		// Heartbeat convergence nudge every 3 checks (~3s) to re-assert an
		// already-agreed view and keep peers aligned.
		//
		// It used to advance every member's LastResponse here as well, "for
		// consistent display" — including members it had just failed to reach.
		// That is what made LastResponse unable to measure silence, and the
		// alignment this nudge exists for does not depend on it: the broadcast
		// carries member statuses, the epoch and the leader, and no timestamp.
		if h.server != nil && checksWithoutChange%3 == 0 {
			h.logger.Debug("HEALTH_CHECK: Performing heartbeat convergence nudge", "checksWithoutChange",
				checksWithoutChange)
			states := getMemberStatusMap()
			for id, m := range membersSnapshot {
				m.mu.Lock()
				states[id] = m.Status
				m.mu.Unlock()
			}
			// Deliberately the current epoch, not epoch+1. This fires on *unchanged*
			// state, so it carries no decision — it exists to advance LastResponse and
			// re-assert an already-agreed view. Claiming a new epoch made every node's
			// three-second keepalive outrank the last real decision, so a peer holding a
			// stale view could undo a coordinator assignment simply by being the most
			// recent to speak. In active-active that became an endless loop: the
			// coordinator assigned IPs to a node, the node went Active, a peer's next
			// nudge demoted it at a higher epoch, its IPs were stripped, and the
			// coordinator assigned them again ~3s later (docs/TEST-PLAN.md defect #2).
			_ = h.server.BroadcastObservedStates(states, h.server.GetClusterEpoch(), h.getCurrentLeaderID())
			putMemberStatusMap(states)
			h.logger.Debug("HEALTH_CHECK: Heartbeat convergence broadcast completed")
		}

		// Log periodic summary every 60 checks (roughly every minute with 1s interval).
		// Counts up rather than resetting: reconcileActiveActive reads this as the
		// number of consecutive unchanged cycles, and zeroing it here would stand
		// the coordinator down once a minute on a perfectly stable cluster.
		if checksWithoutChange%60 == 0 {
			h.logger.Infof("Cluster stable for %d checks: %s", checksWithoutChange, currentClusterDisplayState)
			h.reconcileConfigAcrossPeers(membersSnapshot)
		}
	}

	// Log any status changes
	for _, change := range statusChanges {
		h.logger.Infof("Status change: %s", change)
	}

	// Log any failed members (already captured in status change, so skip if unchanged)
	// The cluster state change will already indicate when nodes become unreachable

	// Check for active node failure and initiate failover if needed
	if localMember != nil {
		h.logger.Debug("HEALTH_CHECK: Local member has status, checking for active node failure", "hostname",
			localMember.Hostname, "status", StatusToString(localMember.GetStatus()))
		// Always check for active node failure, not just when passive. Runs off
		// the tick — see startReconcilePass for why.
		h.startReconcilePassLocked()
	} else {
		// Debug why no local member found - this indicates a serious configuration issue
		diagCfg := h.members.Config()
		var localNodeID string
		var err error
		if diagCfg != nil {
			localNodeID, err = diagCfg.GetLocalNodeUUID()
		}
		memberCount := len(membersSnapshot)
		var memberIDs []string
		var memberDetails []string
		for id, m := range membersSnapshot {
			memberIDs = append(memberIDs, id)
			// Check each member's IsLocal() status for debugging
			isLocal := m.IsLocal()
			memberDetails = append(memberDetails, fmt.Sprintf("%s(isLocal=%v,hostname=%s)", id, isLocal, m.Hostname))
		}

		h.logger.Warnf("HEALTH_CHECK: No local member found! This indicates config/member mismatch. "+
			"LocalNodeID=%s (err=%v), MemberCount=%d, MemberIDs=%v, MemberDetails=%v",
			localNodeID, err, memberCount, memberIDs, memberDetails)

		// Additional diagnostic logging
		if diagCfg != nil {
			h.logger.Info("HEALTH_CHECK: MemberList config state",
				"local_node_id", localNodeID,
				"cluster_check", diagCfg.ClusterCheck(),
				"node_count_in_config", len(diagCfg.Nodes))
		} else {
			h.logger.Error("HEALTH_CHECK: MemberList config is nil!")
		}
	}
}

// correctDeniedActives records what members recorded as Active, and that have just denied it, say
// they are, and returns those it did that for.
//
// Such a member's daemon was replaced before anybody missed it, and its peers had asked the old
// one. That has to be put right here: a known Active refuses every election, and the member's own
// broadcasts are ignored while they are at an epoch its peers already have, under another leader.
//
// The record is broadcast at the next epoch, with that of everybody else. It demotes a node that
// has become Active and is not recorded as such yet, unless that node has only just done so and
// refuses it (ADR-0011), which one on an older build does not. So everybody that answered in this pass
// is asked again, at once, and nothing is done if there is such a node: it is serving, and its own
// broadcast normally corrects this too. One that no longer answers may be such a node, busy taking
// the group over; that holds this up until the next full check has it recorded as Unknown. Nor is
// anything done for a member that is part of a handoff, whose previous Active is Passive on
// purpose (#266).
func (h *HealthChecker) correctDeniedActives(denied, answered []*Member, patience time.Duration) []*Member {
	probes := make(chan memberProbe, len(answered))
	for _, member := range answered {
		go func(member *Member) { probes <- h.probeMember(member, true, false) }(member)
	}
	again := make(map[*Member]memberProbe, len(answered))
	maybeElected := false
	for range answered {
		probe := <-probes
		again[probe.member] = probe
		// Silence, not a missing role: older builds answer without one, every time.
		if (probe.role == StatusActive || !probe.reachable && !probe.member.IsWitness()) &&
			probe.member.GetStatus() != StatusActive {
			maybeElected = true
		}
	}
	if maybeElected {
		return nil
	}

	var corrected []*Member
	for _, member := range denied {
		probe := again[member]
		if !probe.reachable || probe.handoffTo != "" {
			continue
		}
		member.mu.Lock()
		if member.deniesActiveLocked(probe.role, probe.asked, patience) {
			member.setClaimLocked(Claim{Status: probe.role})
			corrected = append(corrected, member)
		}
		member.mu.Unlock()
	}
	return corrected
}

// memberProbe is what one health check of one peer found.
type memberProbe struct {
	member *Member
	// wasUnknown is the member's status before it was asked.
	wasUnknown bool
	// deep is whether the peer was asked about its cluster, not only dialled;
	// verdict and role are its answer, and mean nothing otherwise.
	deep    bool
	verdict membershipVerdict
	role    MemberStatus
	// handoffTo is the target of a handoff the peer says it is part of; empty when none.
	handoffTo string
	reachable bool
	// dialled is whether the peer was dialled, and dialAnswered whether it answered that.
	dialled, dialAnswered bool

	asked, at time.Time // when the check started and finished
	took      time.Duration
}

// probeMember checks one peer over the network: the deep check, or a dial that is
// followed by the deep check when askRole is set and the peer answers.
//
// Runs beside the other members' probes, while the pass holds h's lock on their
// behalf, so it must neither take that lock nor touch what it guards. What the
// answer means for the membership latches is for the pass to decide.
func (h *HealthChecker) probeMember(member *Member, deep, askRole bool) memberProbe {
	start := time.Now()
	probe := memberProbe{member: member, deep: deep, role: StatusUnknown, asked: start}

	if !deep {
		h.logger.Debugf("About to check connectivity for %s (IP:%s Port:%s)", member.Hostname, member.IP, member.Port)
		probe.reachable = h.checkNodeConnectivity(member)
		probe.dialled, probe.dialAnswered = true, probe.reachable
		if askRole && probe.reachable {
			h.logger.Debugf("Node %s answers; asking for its cluster and role now", member.Hostname)
			probe.deep = true
		}
	}
	if probe.deep {
		h.logger.Debugf("About to deep-check cluster membership for %s (IP:%s Port:%s)", member.Hostname, member.IP, member.Port)
		probe.verdict, probe.role, probe.handoffTo = h.membershipOf(member)
		if probe.verdict == membershipConfirmed && probe.role != StatusUnknown {
			member.ObserveRole(probe.role, time.Now())
		}

		// Only a confirmed membership counts as reachable. Neither a
		// rejection nor an unresolved check falls back to the TCP dial: a
		// listening socket outlives a wedged daemon (#56, #79), so
		// answering "reachable" on the strength of TCP alone would hide
		// exactly the failure this daemon is most prone to.
		probe.reachable = probe.verdict == membershipConfirmed
	}

	probe.at = time.Now()
	probe.took = probe.at.Sub(start)
	return probe
}

// getCurrentLeaderID returns the ID of the current active node if any
func (h *HealthChecker) getCurrentLeaderID() string {
	members := h.members.MembersSnapshot()

	for id, m := range members {
		m.mu.Lock()
		isActive := m.Status == StatusActive
		m.mu.Unlock()
		if isActive {
			return id
		}
	}
	return ""
}

// reconcileBudget bounds one reconciliation pass. It exists so a pass that is
// making no progress — a peer that accepts connections and never answers — cannot
// hold the single-flight guard and stop reconciliation indefinitely.
//
// Comfortably above demoteMaxTimeout plus the quorum vote's 30s poll, so the
// backstop only fires for work that is genuinely stuck rather than for a large
// group being released legitimately. It bounds reconciliation latency, not
// health-check responsiveness — the pass no longer runs on the tick.
const reconcileBudget = 3 * time.Minute

// nextReconcileCycle advances and returns the cycle counter, and reports the
// consecutive-unchanged-cycles count alongside it.
//
// Both counters are written by the tick and read by the reconciliation pass, which
// now runs on its own goroutine, so they move under the health checker lock.
func (h *HealthChecker) nextReconcileCycle() (cycles, stable int) {
	h.Lock()
	defer h.Unlock()
	h.reconcileCycles++
	return h.reconcileCycles, h.checksWithoutChange
}

// reconcileCounters reads the two counters the reconciliation thresholds consult.
func (h *HealthChecker) reconcileCounters() (cycles, stable int) {
	h.RLock()
	defer h.RUnlock()
	return h.reconcileCycles, h.checksWithoutChange
}

// resetChecksWithoutChangeLocked zeroes the consecutive-unchanged-cycles counter.
//
// The caller holds h's write lock. performHealthChecks takes it for its whole
// body, so a helper that took it again wedged the health-check goroutine *with
// the lock held* — no ticks, no promotion, no placement (docs/TEST-PLAN.md
// defect #56).
func (h *HealthChecker) resetChecksWithoutChangeLocked() {
	h.checksWithoutChange = 0
}

// incChecksWithoutChangeLocked advances the consecutive-unchanged-cycles counter
// and returns its new value, so the tick reads one consistent number for the rest
// of the cycle rather than re-reading a field the reconciliation pass also
// consults. The caller holds h's write lock — see
// resetChecksWithoutChangeLocked.
func (h *HealthChecker) incChecksWithoutChangeLocked() int {
	h.checksWithoutChange++
	return h.checksWithoutChange
}

// startReconcilePass runs cluster reconciliation off the health-check tick.
//
// Everything the pass reaches can block for tens of seconds: a serial MakePassive
// per extra Active, a quorum vote that polls for 30s, a remote BringDownIPs per
// duplicate address, and the bring-ups redistribution performs. Running that
// inline meant a 1s tick could take a minute, so this node stopped answering its
// own health checks, peers marked it Unknown and elected around it — the same
// "busy node looks dead" failure the batched GARP and the coordinator grace period
// were added to prevent (docs/TEST-PLAN.md defects #2/#26).
//
// At most one pass runs at a time. A tick arriving while one is in flight skips,
// which is why the pass reads the counters live rather than a snapshot: it should
// act on the cluster as it is when it gets there, not as it was several ticks ago.
// The caller holds h's write lock: this is called from performHealthChecks, which
// takes it for its whole body. Calling the exported IsRunning here took the read
// lock on top of that write lock, and sync.RWMutex is not reentrant, so the first
// tick to reach this line wedged the health-check goroutine *with the write lock
// held*. On whitecrane run 24 that stopped reconciliation dead: no node was ever
// promoted, nothing placed the 287-address group, and all four nodes sat
// Standby/Passive with the whole group down (docs/TEST-PLAN.md defect #56).
func (h *HealthChecker) startReconcilePassLocked() {
	if !h.ready.Load() || h.stopped.Load() {
		return
	}
	if !h.reconcileInFlight.CompareAndSwap(false, true) {
		h.logger.Debug("ACTIVE_CHECK: reconciliation still running, skipping this cycle")
		return
	}

	go func() {
		defer h.reconcileInFlight.Store(false)

		done := make(chan struct{})
		go func() {
			defer close(done)
			h.checkForActiveNodeFailure()
		}()

		select {
		case <-done:
		case <-time.After(reconcileBudget):
			// The pass is abandoned, not cancelled — the operations below it are
			// bounded individually, so it will finish on its own. Releasing the
			// guard here keeps a wedged peer from stopping reconciliation for good.
			h.logger.Warn("ACTIVE_CHECK: reconciliation exceeded its budget, releasing it for the next cycle",
				"budget", reconcileBudget)
		}
	}()
}

// checkForActiveNodeFailure checks if the active node has failed and initiates failover
func (h *HealthChecker) checkForActiveNodeFailure() {
	h.logger.Debug("ACTIVE_CHECK: Starting active node failure check")

	// Everything below acts on the cluster, and the Witness only watches it (ADR-0008).
	// Taking it out of the candidates did not stop it acting on them: with the Active out
	// of its sight, a healthy pair showed it one Passive node, and it elected that one.
	if h.localIsWitness() {
		return
	}

	h.nextReconcileCycle()

	members := h.members.CandidatesSnapshot()
	config := h.members.Config()

	// Find the active node
	var activeMember *Member
	var memberStatuses []string
	for _, member := range members {
		member.mu.Lock()
		isActive := member.Status == StatusActive
		status := StatusToString(member.Status)
		memberStatuses = append(memberStatuses, fmt.Sprintf("%s:%s", member.Hostname, status))
		member.mu.Unlock()
		if isActive {
			activeMember = member
		}
	}

	// In active-active mode, all eligible nodes are StatusActive. The
	// coordinator reconciles orphaned IPs (dead nodes, restarts) and
	// rebalances load onto empty nodes (fresh joins, failback) every cycle.
	if config.Pulse.Mode == "active-active" {
		h.reconcileActiveActive(members)
		return
	}

	h.releaseRemovedFrom(config, members)

	// Active-passive tolerates exactly one Active node. If more than one is
	// Active the scan above picked one of them arbitrarily, so consolidate now
	// and re-evaluate failover next cycle against a single-Active view.
	if h.enforceSingleActive(members) {
		return
	}

	h.announceOnPeerDemotion(members)

	if activeMember == nil {
		h.logger.Error("ACTIVE_CHECK: No active node found in cluster, initiating leader election")
		h.electNewActiveNode()
		return
	}

	h.logger.Debug("ACTIVE_CHECK: Active node found", "hostname", activeMember.Hostname, "nodeID", activeMember.ID)

	// This node is never out of its own reach. Its LastHCResponse is the start of its last
	// pass, and a pass that has just lost a peer can outlast the limit: the 2s deep check,
	// then two broadcasts that each wait 2s for it. Read as silence, that made a healthy
	// Active mark itself Unknown, which no election will promote.
	if localID, err := h.localNodeID(); err == nil && activeMember.ID == localID {
		return
	}

	// Check if the active node has been unreachable for too long
	member := activeMember
	member.mu.Lock()
	timeSinceLastResponse := time.Since(member.LastHCResponse)
	isUnreachable := member.Status == StatusUnknown ||
		timeSinceLastResponse > time.Duration(config.Pulse.FailOverLimit)*time.Millisecond
	hostname := member.Hostname
	activeIPs := member.ActiveIPs
	member.mu.Unlock()

	h.logger.Debug("ACTIVE_CHECK: Active node health status", "hostname", hostname, "timeSinceLastResponse",
		timeSinceLastResponse, "failOverLimit", config.Pulse.FailOverLimit, "isUnreachable", isUnreachable)

	if isUnreachable {
		h.logger.Warn("ACTIVE_CHECK: Active node has been unreachable, initiating failover", "hostname", hostname,
			"timeSinceLastResponse", timeSinceLastResponse, "failOverLimit", config.Pulse.FailOverLimit)

		// Mark the active node as unknown
		member.mu.Lock()
		oldNodeID := member.ID
		activeIPsCopy := append([]string{}, activeIPs...)
		member.setStatusLocked(StatusUnknown)
		member.mu.Unlock()

		// Elect a new active node and transfer IPs
		h.logger.Info("ACTIVE_CHECK: Starting leader election due to failed active node", "failedNode", hostname)
		h.electNewActiveNode()

		// Transfer the failed node's IPs to the new active using server IP helpers
		newActive := h.findActiveNode()
		if newActive != nil && len(activeIPsCopy) > 0 {
			h.logger.Infof("Transferring %d IPs from failed active node to new active", len(activeIPsCopy))
			if h.server != nil {
				if err := h.server.OrchestrateIPFailover(oldNodeID, newActive.ID, activeIPsCopy); err != nil {
					h.logger.Errorf("Failed to transfer IPs to new active node: %v", err)
				} else {
					// Update member IP state
					newActive.mu.Lock()
					newActive.ActiveIPs = append([]string{}, activeIPsCopy...)
					newActive.mu.Unlock()

					member.mu.Lock()
					member.ActiveIPs = nil
					member.mu.Unlock()
				}
			}
		}
	}
}

// reconcileGraceCycles is the number of health-check cycles to wait after
// startup before making redistribution or consolidation decisions. It gives
// initial health checks and peer self-reports (which carry each node's
// ActiveIPs) time to converge so we don't redistribute IPs that a peer is
// actually still hosting, or demote a node whose reported status is still
// the stale one we started up with.
const reconcileGraceCycles = 10

// Demotion deadline sizing.
//
// MakePassive drops every configured floating address on the target and then
// verifies each one against its interfaces, so its cost scales with the size of
// the group, not with the cluster. A flat 10s was right when demotion only
// released the addresses recorded against a node; now, on the 201-address test
// topology, a healthy but loaded incumbent can legitimately need longer.
//
// Overrunning is not a neutral outcome. A DeadlineExceeded is deliberately read as
// "the peer is alive and may still own its IPs" — the conservative reading that
// keeps a wedged Active from being promoted over — so a deadline that is merely
// too short aborts promotions and consolidations that were safe.
const (
	demoteBaseTimeout  = 10 * time.Second
	demotePerIPTimeout = 100 * time.Millisecond
	demoteMaxTimeout   = 120 * time.Second
)

// DemotionTimeoutFor sizes a MakePassive deadline to the number of floating IPs
// the target has to release and verify. Capped, so a huge or misconfigured group
// cannot produce an effectively unbounded wait.
func DemotionTimeoutFor(ipCount int) time.Duration {
	if ipCount < 0 {
		ipCount = 0
	}
	timeout := demoteBaseTimeout + time.Duration(ipCount)*demotePerIPTimeout
	if timeout > demoteMaxTimeout {
		return demoteMaxTimeout
	}
	return timeout
}

// localNodeID reads this node's UUID through the config-pointer accessor.
//
// Config() is documented as possibly returning nil, and GetLocalNodeUUID calls
// ClusterCheck, which dereferences c.Nodes — so chaining the two panics on a nil
// config. Every other reader in this file takes the pointer into a local and
// guards it; three vote/tie-break sites chained instead, which read as an
// oversight rather than a considered exception. Folding the guard into one
// accessor makes it impossible to forget at a fourth site.
func (h *HealthChecker) localNodeID() (string, error) {
	cfg := h.members.Config()
	if cfg == nil {
		return "", errors.New("member list has no config")
	}
	return cfg.GetLocalNodeUUID()
}

// localIsWitness reports whether this node is the cluster's Witness.
func (h *HealthChecker) localIsWitness() bool {
	id, err := h.localNodeID()
	if err != nil {
		return false
	}
	local := h.members.GetMemberByID(id)
	return local != nil && local.IsWitness()
}

// makePassiveTimeout bounds a demotion issued by the consolidation invariant,
// sized to the group it makes the target release.
func (h *HealthChecker) makePassiveTimeout() time.Duration {
	return demotionTimeoutForGroups(h.members.Config())
}

// demotionTimeoutForGroups is DemotionTimeoutFor every address in cfg.
func demotionTimeoutForGroups(cfg *config.Config) time.Duration {
	if cfg == nil {
		return DemotionTimeoutFor(0)
	}
	cfg.Lock()
	defer cfg.Unlock()
	total := 0
	for _, ips := range cfg.Groups {
		total += len(ips)
	}
	return DemotionTimeoutFor(total)
}

// peerView is what a reconciliation pass saw of one peer.
type peerView struct {
	status MemberStatus
	// at is that pass, and answeredAt the last one that saw the peer in any status
	// but Unknown; zero if none has.
	at, answeredAt time.Time
}

// peerCouldPromoteAfter is how long a peer has to have been out of sight before it
// may have promoted itself meanwhile.
//
// A peer that loses this node has to notice, dial it and wait out that dial, 3s,
// before it promotes. A peer that was only slow to answer one check is back in about
// 4s, the check's own 2s deadline included.
const peerCouldPromoteAfter = 5 * time.Second

// contestedAt is the last moment a peer now unable to hold floating IPs may have held
// them, going by the pass before: when it was last seen Active, or last out of sight if
// that lasted long enough for it to have promoted. Zero when there is no sign it did.
func (v peerView) contestedAt(now time.Time) time.Time {
	if v.status == StatusActive ||
		(v.status == StatusUnknown && now.Sub(v.answeredAt) >= peerCouldPromoteAfter) {
		return v.at
	}
	return time.Time{}
}

// announceOnPeerDemotion re-announces this node's floating IPs when a peer stops being able to
// hold them, so the segment stops pointing at a node that has just let them go.
//
// A gratuitous ARP is only ever sent by a bring-up and there is no periodic re-announce, so a
// node that has held an address continuously never announces it again. After a two-node split
// both nodes held the group and the one that promoted second announced last; when it is then
// demoted it drops those addresses without announcing anything — bring-down never does — and
// every ARP cache is left pointing at a node that no longer answers. The address is present on
// the survivor and reachable by nobody until the caches age out. See
// docs/adr/0002-two-node-availability-over-safety.md and docs/TEST-PLAN.md #80.
//
// Detected here, on the health-check pass, rather than at either end of the state broadcast.
// Both were tried and both are half of the answer: the ConfigSync receive hook fires only on a
// node that is TOLD of the demotion, and which node that is depends on node-ID ordering
// deciding who survives consolidation — measured across three runs, the surviving Active was
// the receiver once and the originator twice, so one announcement was made in three heals. The
// send side cannot diff reliably either, because callers apply the state to the member list
// before broadcasting it. This pass sees the settled view every tick whoever produced it, which
// is the property the other two placements lack.
//
// Ordering against the peer's release does not matter, which is what makes a tick-based
// detector sufficient: a bring-down never announces, so any announcement made after the peer's
// last bring-up is the last word on the segment regardless of when the release lands.
//
// Edge-triggered against the previous pass, and the server debounces on top of that. The
// trigger has to accept a peer arriving from Unknown, because that is what a healed partition
// produces — this node lost sight of the peer during the split, so its last known status was
// never Active — and that is also what a merely slow peer produces (defects #2/#26), which is
// why the debounce exists rather than a tighter condition here.
func (h *HealthChecker) announceOnPeerDemotion(members map[string]*Member) {
	if h.server == nil {
		return
	}
	cfg := h.members.Config()
	if cfg == nil {
		return
	}
	localID, err := cfg.GetLocalNodeUUID()
	if err != nil {
		return
	}

	now := time.Now()
	previous := h.lastPeerViews
	current := make(map[string]peerView, len(members))

	localIsActive := false
	var contestedAt time.Time
	demoted := make([]string, 0, 1)

	for id, member := range members {
		member.mu.Lock()
		status := member.Status
		member.mu.Unlock()

		if id == localID {
			localIsActive = status == StatusActive
			continue
		}
		prev, seen := previous[id]
		view := peerView{status: status, at: now, answeredAt: prev.answeredAt}
		if status != StatusUnknown {
			view.answeredAt = now
		}
		current[id] = view

		if status != StatusPassive && status != StatusMaintenance {
			continue
		}
		// A peer present in the previous view under a different status is the edge. A peer
		// not in it at all is this node's first pass, where there is no transition to react
		// to and announcing would fire on every daemon start.
		if seen && prev.status != status {
			demoted = append(demoted, id)
			if at := prev.contestedAt(now); at.After(contestedAt) {
				contestedAt = at
			}
		}
	}

	h.lastPeerViews = current

	if len(demoted) == 0 || !localIsActive {
		return
	}

	h.logger.Info("ACTIVE_CHECK: peer can no longer hold floating IPs, re-announcing",
		"demoted_peers", demoted)
	if err := h.server.AnnounceNodeIPs(localID, contestedAt); err != nil {
		// The addresses are up here either way; a failed announcement leaves the stale ARP
		// entries rather than creating a new fault, so the pass continues.
		h.logger.Error("ACTIVE_CHECK: failed to re-announce floating IPs after a peer was demoted",
			"error", err)
	}
}

// enforceSingleActive keeps the active-passive invariant that at most one node
// is Active. Consolidating only when the mode changes cannot hold it: anything
// that promotes a node afterwards — a late BringUpIP reaching a peer that still
// believes the cluster is active-active, an election racing the switch — leaves
// two Actives, and in active-passive every Active expects *all* the group IPs
// on its interfaces, so the two ARP-fight over every floating IP. Checking each
// cycle means such a promotion is undone on the next one.
//
// Only the coordinator acts, so peers can't issue conflicting demotions, and
// the survivor is ConsolidationTarget — the same choice SetMode makes — so the
// decision is stable across cycles and nodes. Demotion goes through the
// MakePassive RPC because that releases every group IP the node could host
// rather than only the ones recorded against it: a node promoted by election
// holds them all while its ActiveIPs is still empty.
//
// Returns true if any node was demoted.
func (h *HealthChecker) enforceSingleActive(members map[string]*Member) bool {
	if cycles, _ := h.reconcileCounters(); cycles < reconcileGraceCycles || h.server == nil {
		return false
	}

	var actives []*Member
	for _, member := range members {
		member.mu.Lock()
		isActive := member.Status == StatusActive
		member.mu.Unlock()
		if isActive {
			actives = append(actives, member)
		}
	}
	if len(actives) < 2 {
		return false
	}

	cfg := h.members.Config()
	if cfg == nil {
		return false
	}
	localID, err := cfg.GetLocalNodeUUID()
	if err != nil {
		return false
	}
	if clusterCoordinator(members, h.failoverGrace()) != localID {
		h.logger.Warnf("ACTIVE_CHECK: %d nodes are Active in active-passive mode; waiting for the coordinator to consolidate",
			len(actives))
		return false
	}

	// A record can be behind: the node that has just handed the group over is still down as
	// Active here when the one it went to says so. Going by that would take it straight back.
	denies := h.activesThatDenyIt(actives)
	if len(actives)-len(denies) < 2 {
		h.logger.Infof("ACTIVE_CHECK: %d nodes are recorded as Active and %d of them say they are not; nothing to consolidate",
			len(actives), len(denies))
		return false
	}
	denied := func(id string) bool { _, ok := denies[id]; return ok }
	actives = slices.DeleteFunc(actives, func(m *Member) bool { return denied(m.ID) })
	eligible := maps.Clone(members)
	maps.DeleteFunc(eligible, func(id string, _ *Member) bool { return denied(id) })

	target := ConsolidationTarget(eligible, h.server.GetLeaderID())
	if target == nil {
		h.logger.Error("ACTIVE_CHECK: no eligible node to consolidate floating IPs onto")
		return false
	}

	h.logger.Warnf("ACTIVE_CHECK: %d nodes are Active in active-passive mode, consolidating onto %s",
		len(actives), target.Hostname)

	// The demotions are issued serially, so the cost is makePassiveTimeout per
	// extra Active. A shared deadline caps the pass regardless of how many there
	// are; whatever is left over is picked up next cycle, since the invariant is
	// re-checked every time.
	deadline := time.Now().Add(reconcileBudget / 2)

	demoted := false
	for _, member := range actives {
		if member.ID == target.ID {
			continue
		}
		if time.Now().After(deadline) {
			h.logger.Warn("ACTIVE_CHECK: consolidation budget spent, remaining Actives will be demoted next cycle",
				"remaining_after", member.Hostname)
			break
		}

		ctx, cancel := context.WithTimeout(context.Background(), h.makePassiveTimeout())
		resp, err := h.server.MakePassive(ctx, &rpc.MakePassiveRequest{NodeId: member.ID})
		cancel()

		switch {
		case err != nil:
			h.logger.Error("ACTIVE_CHECK: failed to demote extra Active node",
				"hostname", member.Hostname, "error", err)
		case !resp.Success:
			h.logger.Error("ACTIVE_CHECK: demotion of extra Active node was rejected",
				"hostname", member.Hostname, "message", resp.Message)
		default:
			h.logger.Warn("ACTIVE_CHECK: demoted extra Active node", "hostname", member.Hostname)
			demoted = true
		}
	}

	if !demoted {
		return false
	}

	// Make the target announce what it already holds. Nothing moved onto it — it was
	// Active throughout — so no bring-up fires and, without this, it never announces.
	// Meanwhile the node just demoted has dropped addresses the segment has learned
	// from it, because its bring-up announced after the target's. Half the time, on
	// node-ID ordering alone, every ARP cache now points at a node that no longer
	// answers, and the group is dark on a healed cluster until the caches expire.
	// That is the recovery creating the outage the split-brain avoided
	// (docs/adr/0002-two-node-availability-over-safety.md).
	//
	// After the demotions, so the announcement is the last word on the segment, and
	// before the state broadcast, which is cheap and local by comparison. Synchronous
	// for that ordering: a fire-and-forget announcement can land before the release it
	// is meant to follow, and a discarded RPC result is what defect #5 cost.
	//
	// Bounded per interface by bringUpTimeoutFor (capped at bringUpMaxTimeout, 120s),
	// the same order as the single MakePassive above it, and this pass already runs
	// server calls of that length under the health-checker lock — see #79 for why the
	// lock held across them is a known and separately-tracked problem.
	//
	// Contested as of now: the node just demoted held these addresses until this
	// moment, so whatever the target announced earlier is no longer the last word.
	if err := h.server.AnnounceNodeIPs(target.ID, time.Now()); err != nil {
		// The addresses are up on the target either way; this leaves the stale ARP
		// entries in place rather than creating a new fault, so the pass continues.
		h.logger.Error("ACTIVE_CHECK: failed to re-announce floating IPs after consolidation",
			"target", target.Hostname, "error", err)
	}

	// Push the corrected state out so demoted nodes stop claiming IPs instead
	// of waiting to notice the change on their own.
	states := getMemberStatusMap()
	for id, member := range members {
		member.mu.Lock()
		states[id] = member.Status
		member.mu.Unlock()
	}
	// This is a decision, and nothing was decided for a node that was left out: by the record it
	// would be made Active, and by its answer, which is older, it could be demoted.
	for id := range denies {
		delete(states, id)
	}
	_ = h.server.BroadcastClusterState(states, h.server.GetClusterEpoch()+1, target.ID, nil)
	putMemberStatusMap(states)

	return true
}

// activesThatDenyIt asks the members that are recorded as Active, all at once, and returns the
// role of those that answer that they are Passive or in maintenance. One that does not answer, or
// does not say, may well be serving and is not among them.
func (h *HealthChecker) activesThatDenyIt(actives []*Member) map[string]MemberStatus {
	probes := make(chan memberProbe, len(actives))
	asked := 0
	for _, member := range actives {
		if member.IsLocal() {
			continue
		}
		asked++
		go func(member *Member) { probes <- h.probeMember(member, true, false) }(member)
	}
	denies := make(map[string]MemberStatus)
	for range asked {
		if probe := <-probes; probe.role == StatusPassive || probe.role == StatusMaintenance {
			denies[probe.member.ID] = probe.role
		}
	}
	return denies
}

// viewStableCycles is how many consecutive unchanged health-check cycles a node
// needs before it will act as active-active coordinator.
//
// Coordinator is a local decision — the lowest-ID node this node considers
// healthy — so it is only single-writer while every node agrees on who is
// healthy. Bulk IP work breaks that agreement: bringing up a hundred addresses
// makes a node slow enough to answer that peers mark it Unknown, and each peer
// that does then makes itself coordinator. On whitecrane all four nodes
// redistributed at once and left ~170 addresses claimed by more than one owner.
// Requiring a settled view means a node with a transient one stands down, and
// the flap resolves before anyone moves an address (docs/TEST-PLAN.md defects
// #2/#26).
const viewStableCycles = 3

// reconcileActiveActive keeps floating IPs assigned and balanced in
// active-active mode. Group IPs no longer hosted by any healthy node are
// redistributed, and IPs are moved onto underloaded nodes. Only the
// coordinator — the healthy node with the lowest ID — acts, so concurrent
// redistribution from multiple nodes can't race.
func (h *HealthChecker) reconcileActiveActive(members map[string]*Member) {
	cycles, stable := h.reconcileCounters()

	cfg := h.members.Config()
	if cfg == nil {
		return
	}
	// Whoever is Coordinator: the role can come to this node at any time.
	h.releaseRemovedFrom(cfg, members)
	localID, err := cfg.GetLocalNodeUUID()
	if err != nil {
		return
	}
	if clusterCoordinator(members, h.failoverGrace()) != localID {
		return
	}
	// The view was as stable as this before the daemon stood still, and is now as old as
	// that. Acting on it took the addresses back from the nodes that had taken them over.
	if h.server != nil && h.server.CatchingUp() {
		h.logger.Debug("ACTIVE_CHECK: this node was away, deferring reconciliation until it has caught up")
		return
	}
	if cycles < reconcileGraceCycles {
		h.placeWhatWasLostAtStart(members)
		return
	}
	if stable < viewStableCycles {
		h.logger.Debug("ACTIVE_CHECK: cluster view still settling, deferring reconciliation",
			"checksWithoutChange", stable)
		return
	}

	lostAlready := h.orphanedIPs(members)
	deduped := h.resolveDuplicateAssignments(members)
	redistributed, refused := h.redistributeOrphanedIPs(members)
	// Placing takes some 4 seconds, and a node that is back by then can have the role again.
	// Two that both move addresses undo each other's moves while they are being announced.
	//
	// Nor while addresses are lost that the vote did not pass for. Any new epoch in the middle
	// of a vote ends it, and it is repeated on the next pass, which a move holds up as long.
	moved := false
	if !refused && (!redistributed || clusterCoordinator(members, h.failoverGrace()) == localID) {
		moved = h.rebalanceActiveActive(members, lostAlready)
	}

	// Broadcast so peers converge on the new assignments quickly.
	if deduped || redistributed || moved {
		h.broadcastStatuses(members)
	}
}

// placeWhatWasLostAtStart redistributes orphaned addresses before the grace period is over, if
// every other member is up and says what it holds. That is what the grace period waits for. A
// Coordinator that restarts has let its own addresses go, and no other node places them while it
// is back: clients lost them for the whole grace period.
//
// With one member missing the whole period is waited out. Balancing always waits: nothing is
// down for that.
func (h *HealthChecker) placeWhatWasLostAtStart(members map[string]*Member) {
	for _, m := range members {
		if m.GetStatus() == StatusUnknown {
			return
		}
	}
	if h.server == nil || !h.server.LearnWhatOthersHold() {
		return
	}
	if placed, _ := h.placeOrphanedIPs(members); placed {
		h.broadcastStatuses(members)
	}
}

// broadcastStatuses tells every node the status of each of members, as a decision: at a
// new epoch, which overrides what they hold.
func (h *HealthChecker) broadcastStatuses(members map[string]*Member) {
	if h.server == nil {
		return
	}
	states := getMemberStatusMap()
	for id, m := range members {
		m.mu.Lock()
		states[id] = m.Status
		m.mu.Unlock()
	}
	_ = h.server.BroadcastClusterState(states, h.server.GetClusterEpoch()+1, h.getCurrentLeaderID(), nil)
	putMemberStatusMap(states)
}

// clusterCoordinator returns the ID of the node that should orchestrate
// cluster-wide IP decisions — active-active redistribution and active-passive
// consolidation: the healthy (Active or Passive) node with the lowest ID.
// Returns "" when no healthy node exists.
//
// grace is how long a node that has gone Unknown still counts. Handing the role
// over on a single missed check meant the busiest node lost it exactly when it
// mattered: moving fifty addresses takes long enough that peers marked the
// coordinator Unknown mid-batch, and the next node in ID order took over and
// re-placed addresses the first one was still holding (docs/TEST-PLAN.md
// defects #2/#26).
func clusterCoordinator(members map[string]*Member, grace time.Duration) string {
	coordinator := ""
	for id, member := range members {
		member.mu.Lock()
		healthy := member.Status == StatusActive || member.Status == StatusPassive ||
			(member.Status == StatusUnknown && time.Since(member.LastHCResponse) <= grace)
		member.mu.Unlock()
		if healthy && (coordinator == "" || id < coordinator) {
			coordinator = id
		}
	}
	return coordinator
}

// failoverGrace is how long a node may go without answering a health check
// before the cluster acts on its absence — the same limit active-passive
// failover already waits out before moving addresses.
func (h *HealthChecker) failoverGrace() time.Duration {
	cfg := h.members.Config()
	if cfg == nil {
		return 0
	}
	return time.Duration(cfg.Pulse.FailOverLimit) * time.Millisecond
}

// localIPPresence returns a presence check over this node's interfaces, building
// the inventory at most once and only if it is actually consulted.
//
// BuildIPInventory is a full netlink enumeration, and the common case is a pass
// with no duplicates at all, so it must not be built up front — nor once per
// address, which is what made demotion enumerate the interfaces hundreds of times
// before stillHeldIPs was changed to share one inventory.
func (h *HealthChecker) localIPPresence() ipPresenceFunc {
	if h.ipPresence != nil {
		return h.ipPresence
	}

	var (
		inv   *network.IPInventory
		err   error
		built bool
	)
	return func(ip string) (bool, string, error) {
		if !built {
			inv, err = network.BuildIPInventory()
			built = true
		}
		if err != nil {
			return false, "", err
		}
		return inv.Exists(ip)
	}
}

// pickDuplicateSurvivor decides which of two members recorded as holding the same
// address keeps it.
//
// Record order — whichever of the two sorts first by node ID — is a coin flip
// against reality. If the node that actually has the address up is the one that
// loses, the coordinator brings down a live address and leaves the record on a node
// that may not have it up at all, so the address is served by nobody until the next
// orphan sweep re-places it: one avoidable flap per duplicate.
//
// Only the local node's interfaces are readable — no RPC exposes a peer's — so the
// kernel decides whenever the local node is one of the two contenders, and record
// order remains the fallback when neither is local or the interfaces cannot be
// read. That covers the case that matters most in practice: the coordinator running
// this pass is usually itself one of the holders.
func pickDuplicateSurvivor(first, second *Member, ip string, present ipPresenceFunc) (winner, loser *Member) {
	for _, candidate := range []*Member{first, second} {
		if !candidate.IsLocal() {
			continue
		}
		other := first
		if candidate == first {
			other = second
		}

		ipOnly := ip
		if cidr, _ := utils.GetCIDR(ip); cidr != nil {
			ipOnly = cidr.String()
		}
		holds, _, err := present(ipOnly)
		if err != nil {
			// Presence could not be established, so it is no better evidence than
			// record order. Fall through to that.
			break
		}
		if holds {
			return candidate, other
		}
		// The local record is demonstrably stale: the peer is the better owner, and
		// dropping the local record costs nothing because nothing is up here.
		return other, candidate
	}
	return first, second
}

// resolveDuplicateAssignments finds IPs tracked by more than one healthy
// member and removes them everywhere but the surviving owner. Convergence races
// can transiently double-assign an IP; left alone that means two nodes
// ARP-fighting over the same address. Returns true if any duplicate was resolved.
func (h *HealthChecker) resolveDuplicateAssignments(members map[string]*Member) bool {
	resolved := false
	owners := make(map[string]*Member)
	present := h.localIPPresence()

	// Losing addresses are collected per node and released in one call each, after
	// every conflict is known: the survivor of a conflict can be a node already
	// visited, so the loser is not always the one currently being examined.
	surrender := make(map[string][]string)

	candidates := rebalanceCandidates(members)
	for _, node := range candidates {
		node.mu.Lock()
		ips := append([]string{}, node.ActiveIPs...)
		node.mu.Unlock()

		// A node listing the same IP twice is a bookkeeping duplicate, not a
		// conflict: the address is up once and belongs here. Treating it as a
		// conflict brought the node's own legitimate address down and left it
		// hosted by nobody until the next orphan sweep re-placed it — the same
		// address going missing cluster-wide that TC-6 kept measuring
		// (docs/TEST-PLAN.md defects #2/#26). Collapse the list instead.
		seenHere := make(map[string]bool, len(ips))
		deduped := false
		for _, ip := range ips {
			if seenHere[ip] {
				deduped = true
				continue
			}
			seenHere[ip] = true
		}
		if deduped {
			h.logger.Warnf("ACTIVE_CHECK: %s recorded the same IP more than once, collapsing its assignment list",
				node.Hostname)
			unique := make([]string, 0, len(seenHere))
			for _, ip := range ips {
				if seenHere[ip] {
					unique = append(unique, ip)
					delete(seenHere, ip)
				}
			}
			node.mu.Lock()
			node.ActiveIPs = unique
			node.mu.Unlock()
			ips = unique
			resolved = true
		}

		for _, ip := range ips {
			owner, seen := owners[ip]
			if !seen {
				owners[ip] = node
				continue
			}

			winner, loser := pickDuplicateSurvivor(owner, node, ip, present)
			owners[ip] = winner
			surrender[loser.ID] = append(surrender[loser.ID], ip)
			h.logger.Warnf("ACTIVE_CHECK: IP %s assigned to both %s and %s, keeping it on %s",
				ip, owner.Hostname, node.Hostname, winner.Hostname)
		}
	}

	// Released in one call per node. One BringDownIPs per address meant one RPC per
	// address to a remote node, each with the client's own 30s deadline, so a node
	// that had picked up a dozen duplicates could spend minutes here. Iterated in
	// candidate order rather than map order so the work is deterministic.
	for _, node := range candidates {
		ips := surrender[node.ID]
		if len(ips) == 0 {
			continue
		}

		node.mu.Lock()
		for _, ip := range ips {
			node.ActiveIPs = removeIPFromList(node.ActiveIPs, ip)
		}
		node.mu.Unlock()

		if err := node.BringDownIPs(ips); err != nil {
			h.logger.Error("ACTIVE_CHECK: failed to bring down duplicate IPs", "ips", ips,
				"hostname", node.Hostname, "error", err)
		}
		resolved = true
	}
	return resolved
}

// newAddressGrace is how long an address that has just been configured is left to the node it
// was given to. `add-ip` picks that node itself and tells it up to a quarter of a second
// later; until then nobody holds the address, and it looks like a lost one.
const newAddressGrace = 3 * time.Second

// noteConfigured records since when each address has been in the config.
func (h *HealthChecker) noteConfigured(cfg *config.Config) {
	cfg.Lock()
	var ips []string
	for _, group := range cfg.Groups {
		ips = append(ips, group...)
	}
	cfg.Unlock()

	h.configuredMu.Lock()
	defer h.configuredMu.Unlock()
	var added time.Time // what the first pass finds is not new
	if h.configuredSince != nil {
		added = time.Now()
	}
	since := make(map[string]time.Time, len(ips))
	for _, ip := range ips {
		known, ok := h.configuredSince[ip]
		if !ok {
			known = added
		}
		since[ip] = known
	}
	for ip := range h.configuredSince {
		if _, still := since[ip]; !still {
			if h.removedHeld == nil {
				h.removedHeld = make(map[string]time.Time)
			}
			h.removedHeld[ip] = time.Time{}
		}
	}
	for ip := range since {
		delete(h.removedHeld, ip)
	}
	h.configuredSince = since
}

// removedAddressGrace is how long this node goes on holding an address that is no longer in
// its config. One that is added again can be given to it just before the config says so.
const removedAddressGrace = 5 * time.Second

// unknownAddressGrace is the same for an address that this node has never had in its config. The
// config with it can be late, and an address that is released is not restored for a minute.
const unknownAddressGrace = 30 * time.Second

// bareAddress returns ip without its mask, in the one form that an address has.
func bareAddress(ip string) string {
	addr, _, _ := strings.Cut(ip, "/")
	if parsed, err := netip.ParseAddr(addr); err == nil {
		return parsed.String()
	}
	return addr
}

// releaseRemovedFrom is releaseRemoved for the config of this pass, which it notes first.
func (h *HealthChecker) releaseRemovedFrom(cfg *config.Config, members map[string]*Member) {
	if cfg == nil {
		return
	}
	h.noteConfigured(cfg)
	if localID, err := cfg.GetLocalNodeUUID(); err == nil {
		h.releaseRemoved(cfg, members[localID])
	}
}

// releaseRemoved takes down the addresses this node holds that have been removed from the
// config. `remove-ip` has them released first and removes them after that. A Coordinator that
// had not heard of the removal saw them as lost in between and placed them again, and as they
// are in no group any more, no enforce pass ever took them down.
//
// In active-passive as well: one node can add an address to a group while another deletes the
// group, and the address is then up on the Active and in no group (END-2747). This node need not
// have seen a config with it: it can be told to bring the address up first. What it holds was
// given to it by PulseHA, so the machine's other addresses are never among them.
func (h *HealthChecker) releaseRemoved(cfg *config.Config, local *Member) {
	if h.server == nil || local == nil {
		return
	}
	// As addresses, since a config can write one in another way than this node holds it.
	configured := make(map[string]bool)
	cfg.Lock()
	node := cfg.Nodes[local.ID]
	if node != nil {
		configured[bareAddress(node.IP)] = true // never the one it is reached at
	}
	for _, ips := range cfg.Groups {
		for _, ip := range ips {
			configured[bareAddress(ip)] = true
		}
	}
	cfg.Unlock()
	if node == nil {
		return // a config without this node does not say what it should hold
	}
	held := local.GetActiveIPs()

	h.configuredMu.Lock()
	if h.removedHeld == nil {
		h.removedHeld = make(map[string]time.Time)
	}
	for _, ip := range held {
		if _, noted := h.removedHeld[ip]; !noted && !configured[bareAddress(ip)] {
			h.removedHeld[ip] = time.Now().Add(unknownAddressGrace - removedAddressGrace)
		}
	}
	maps.DeleteFunc(h.removedHeld, func(ip string, _ time.Time) bool { return configured[bareAddress(ip)] })
	var release []string
	for ip, since := range h.removedHeld {
		switch {
		case !slices.Contains(held, ip):
			h.removedHeld[ip] = time.Time{}
		case since.IsZero():
			h.removedHeld[ip] = time.Now()
		case time.Since(since) >= removedAddressGrace:
			release = append(release, ip)
		}
	}
	h.configuredMu.Unlock()

	if len(release) > 0 {
		slices.Sort(release)
		h.logger.Warn("ACTIVE_CHECK: releasing addresses that were removed from the config", "ips", release)
		h.server.ReleaseRemoved(release)
	}
}

// justConfigured reports whether ip may still be on its way to the node it was given to.
func (h *HealthChecker) justConfigured(ip string) bool {
	h.configuredMu.Lock()
	defer h.configuredMu.Unlock()
	return time.Since(h.configuredSince[ip]) < newAddressGrace
}

// redistributeOrphanedIPs reassigns group IPs that no healthy node currently
// hosts — IPs stranded on failed nodes or lost entirely (e.g. a node
// rebooted and came back empty). Returns whether anything was redistributed, and whether
// the vote on it was lost.
//
// The members that are up are asked first. What this node has recorded of them is as old as
// their last broadcast, some seconds, and an address one of them was given since then was
// placed on a second node. The one that holds it votes against that, and is outvoted.
func (h *HealthChecker) redistributeOrphanedIPs(members map[string]*Member) (placed, refused bool) {
	if len(h.orphanedIPs(members)) == 0 {
		return false, false
	}
	if h.server != nil {
		h.server.LearnWhatOthersHold()
	}
	return h.placeOrphanedIPs(members)
}

// orphanedIPs returns the group IPs that no healthy node hosts, as far as this node knows.
func (h *HealthChecker) orphanedIPs(members map[string]*Member) []string {
	// Collect IPs hosted by healthy nodes; clear stranded assignments from
	// failed nodes so their IPs count as orphaned.
	//
	// A node only counts as failed once it has been silent for the failover
	// limit. Acting on the first missed check reclaimed addresses from a node
	// that was merely busy — and the node that gets busiest is the coordinator
	// part-way through a batch of moves, so its peers declared its addresses
	// orphaned and brought them up alongside the copies it was still serving
	// (docs/TEST-PLAN.md defects #2/#26).
	cfg := h.members.Config()
	if cfg == nil {
		return nil
	}
	grace := h.failoverGrace()
	hosted := make(map[string]bool)
	for _, member := range members {
		member.mu.Lock()
		switch {
		case member.Status == StatusActive || member.Status == StatusPassive,
			member.Status == StatusUnknown && time.Since(member.LastHCResponse) <= grace:
			for _, ip := range member.ActiveIPs {
				hosted[ip] = true
			}
		case member.Status == StatusUnknown:
			if len(member.ActiveIPs) > 0 {
				h.logger.Warnf("ACTIVE_CHECK: clearing %d IP(s) stranded on failed node %s (silent for %s)",
					len(member.ActiveIPs), member.Hostname, time.Since(member.LastHCResponse).Round(time.Second))
				member.ActiveIPs = nil
			}
		}
		member.mu.Unlock()
	}

	orphaned := slices.DeleteFunc(orphanedGroupIPs(cfg.Groups, hosted), h.justConfigured)
	// An address is orphaned when no node this one can see holds it. The Witness
	// can see further: what it says a peer is still serving is not orphaned, only
	// cut off from here, and taking it would make an overlap to rule on.
	if h.server != nil {
		if held := h.server.WitnessHeldBack(); len(held) > 0 {
			kept := orphaned[:0]
			for _, ip := range orphaned {
				if !held[ip] {
					kept = append(kept, ip)
				}
			}
			if dropped := len(orphaned) - len(kept); dropped > 0 {
				h.logger.Info("ACTIVE_CHECK: leaving addresses the Witness says are still served", "count", dropped)
			}
			orphaned = kept
		}
	}
	return orphaned
}

// placeOrphanedIPs is redistributeOrphanedIPs without asking the others first.
func (h *HealthChecker) placeOrphanedIPs(members map[string]*Member) (placed, refused bool) {
	orphaned := h.orphanedIPs(members)
	if len(orphaned) == 0 {
		return false, false
	}

	// Quorum-gate redistribution the same way partial IP failures are, so a
	// minority partition can't grab IPs the majority side still serves.
	approved, ok := h.approvedRedistribution(orphaned)
	if !ok {
		h.logger.Warn("ACTIVE_CHECK: quorum vote failed, not redistributing orphaned IPs")
		return false, true
	}
	orphaned = approved

	// The member that held these is gone, but the machine may not be: one that was
	// reset can still have them up, and nobody can order it to let go. Those stay
	// orphaned, so they are asked about again on the next pass.
	plan := h.members.PlanPlacement(orphaned)
	if h.server != nil && len(plan) > 0 {
		held := h.server.AddressesHeldByStranger(plan)
		for id, ips := range plan {
			plan[id] = slices.DeleteFunc(ips, func(ip string) bool { return held[ip] })
		}
		orphaned = slices.DeleteFunc(orphaned, func(ip string) bool { return held[ip] })
		if len(orphaned) == 0 {
			return false, false
		}
	}

	h.logger.Warnf("ACTIVE_CHECK: redistributing %d orphaned floating IP(s)", len(orphaned))
	if err := h.members.Place(plan, func() { h.broadcastStatuses(members) }); err != nil {
		h.logger.Error("ACTIVE_CHECK: failed to redistribute orphaned IPs", "error", err)
		return false, false
	}
	return true, false
}

// orphanedGroupIPs returns all configured group IPs not present in hosted,
// sorted for deterministic redistribution.
func orphanedGroupIPs(groups map[string][]string, hosted map[string]bool) []string {
	var orphaned []string
	for _, ips := range groups {
		for _, ip := range ips {
			if !hosted[ip] {
				orphaned = append(orphaned, ip)
			}
		}
	}
	sort.Strings(orphaned)
	return orphaned
}

// rebalanceActiveActive moves IPs from over-loaded nodes to under-loaded ones
// until the cluster is balanced (difference <= 1). This is what tops up
// freshly joined and failed-back nodes, which otherwise sit Active but empty
// forever. Returns true if any IP was moved.
//
// Moves are planned in one pass and applied a batch per node pair. Doing them
// one address at a time cost a full IP-failover round trip each — roughly one
// address every eleven seconds on the whitecrane cluster, so the ~150 moves a
// switch out of active-passive needs took about 27 minutes to converge
// (docs/TEST-PLAN.md defects #2/#26).
//
// It stops when an address is lost that is not one of lostAlready, those the pass began with.
// Placing takes some 4 seconds and so does every move, and only the next pass places it. Those
// it began with do not stop it: one that no node can take would for good.
func (h *HealthChecker) rebalanceActiveActive(members map[string]*Member, lostAlready []string) bool {
	if h.server == nil {
		return false
	}

	cfg := h.members.Config()
	if cfg == nil {
		return false
	}
	nodes := rebalanceCandidates(members)
	moves := planRebalanceMoves(nodes, cfg)
	if len(moves) == 0 {
		return false
	}

	moved := false
	for _, move := range moves {
		// The check for other holders before this, and each move, take long enough for the
		// mode to be switched. In active-passive the destination is Passive and drops what
		// it is sent, and the source has already let it go.
		if cfg := h.members.Config(); cfg == nil || cfg.Pulse.Mode != "active-active" {
			h.logger.Info("ACTIVE_CHECK: the cluster is no longer active-active, not rebalancing")
			break
		}
		lost := slices.DeleteFunc(h.orphanedIPs(members), func(ip string) bool { return slices.Contains(lostAlready, ip) })
		if len(lost) > 0 {
			h.logger.Info("ACTIVE_CHECK: addresses were lost meanwhile, not rebalancing before they are placed", "count", len(lost))
			break
		}
		src, dst := nodes[move.Src], nodes[move.Dst]

		// Re-read under the lock: the plan came from a snapshot, and a
		// concurrent ConfigSync self-report may have shrunk the source since.
		// The addresses must come from the batch's own group — an arbitrary tail
		// of ActiveIPs can belong to a group the destination cannot host.
		ips := rebalanceMoveIPs(src, cfg, move.Group, move.Count)
		if len(ips) == 0 {
			continue
		}

		h.logger.Infof("ACTIVE_CHECK: rebalancing %d IP(s) from %s to %s", len(ips), src.Hostname, dst.Hostname)
		if err := h.server.OrchestrateIPFailover(src.ID, dst.ID, ips); err != nil {
			h.logger.Error("ACTIVE_CHECK: rebalance move failed", "count", len(ips), "error", err)
			break
		}

		src.mu.Lock()
		for _, ip := range ips {
			src.ActiveIPs = removeIPFromList(src.ActiveIPs, ip)
		}
		src.mu.Unlock()

		// Skip what the destination already records. A concurrent coordinator,
		// or a self-report that landed mid-move, can have credited it already,
		// and a doubled entry is worse than a missing one: the dedup pass then
		// has to decide whether the address is a conflict.
		dst.mu.Lock()
		held := make(map[string]bool, len(dst.ActiveIPs))
		for _, ip := range dst.ActiveIPs {
			held[ip] = true
		}
		for _, ip := range ips {
			if !held[ip] {
				dst.ActiveIPs = append(dst.ActiveIPs, ip)
			}
		}
		dst.setStatusLocked(StatusActive)
		dst.mu.Unlock()
		moved = true
	}
	return moved
}

// rebalanceCandidates returns the healthy members eligible for rebalancing,
// sorted by ID so move planning is deterministic.
func rebalanceCandidates(members map[string]*Member) []*Member {
	var nodes []*Member
	for _, member := range members {
		member.mu.Lock()
		eligible := member.Status == StatusActive || member.Status == StatusPassive
		member.mu.Unlock()
		if eligible {
			nodes = append(nodes, member)
		}
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })
	return nodes
}

// planRebalanceMoves returns every IP move needed to balance nodes, batched per
// source/destination/group triple, or nothing when the assignment is already
// balanced (max-min <= 1). Nodes must be sorted by ID so ties resolve
// deterministically.
//
// Group eligibility constrains the plan in both directions: a destination can
// only receive groups assigned to it, and a source can only give up groups the
// destination will accept. Planning blind to that sent addresses to a node that
// could not bring them up, and rebalanceActiveActive abandons the whole pass on
// the first failed move — so a single node the group had been unassigned from
// stalled all rebalancing (docs/TEST-PLAN.md defect #40).
//
// A nil cfg plans group-blind, which is what a caller with no config to consult
// can safely assume.
func planRebalanceMoves(nodes []*Member, cfg *config.Config) []ipam.Move {
	var index map[string]string
	if cfg != nil {
		index = groupIndex(cfg.Groups)
	}

	snapshots := make([]ipam.Node, 0, len(nodes))
	for _, node := range nodes {
		node.mu.Lock()
		snapshot := ipam.Node{
			Hostname: node.Hostname,
			IPCount:  len(node.ActiveIPs),
			Capacity: node.Capacity,
			Groups:   nodeHostableGroups(cfg, node.ID),
		}
		if index != nil {
			held := make(map[string]int)
			for _, ip := range node.ActiveIPs {
				if group, ok := index[ip]; ok {
					held[group]++
				}
			}
			snapshot.Held = held
		}
		node.mu.Unlock()
		snapshots = append(snapshots, snapshot)
	}
	return ipam.PlanMoves(snapshots)
}

// rebalanceMoveIPs picks up to count addresses of the given group off node, for
// a planned move to hand to the destination. An empty group takes any address,
// which is what a group-blind plan asks for.
//
// Addresses are taken from the end of the list: the tail is the most recently
// assigned, so a rebalance gives back what it most recently took.
func rebalanceMoveIPs(node *Member, cfg *config.Config, group string, count int) []string {
	if count <= 0 {
		return nil
	}

	var index map[string]string
	if group != "" && cfg != nil {
		index = groupIndex(cfg.Groups)
	}

	node.mu.Lock()
	defer node.mu.Unlock()

	picked := make([]string, 0, count)
	for i := len(node.ActiveIPs) - 1; i >= 0 && len(picked) < count; i-- {
		ip := node.ActiveIPs[i]
		if index != nil && index[ip] != group {
			continue
		}
		picked = append(picked, ip)
	}
	return picked
}

// recoveredStatus returns the status a reachable node that was Unknown should
// return to.
//
// Every eligible node is Active in active-active, so recovering to Passive
// there is a demotion the mode has no concept of — and an expensive one. A
// non-Active node has its recorded assignments cleared on the next broadcast
// and every cluster floating IP stripped by the IP monitor, so the coordinator
// sees those addresses orphaned and re-places them, only for the node to go
// Active again on the next BringUpIP. That loop kept addresses moving between
// owners and briefly off the cluster entirely (docs/TEST-PLAN.md defects
// #2/#26). The auto-failback path already makes this distinction; this is the
// same decision with auto-failback off.
func recoveredStatus(mode string) MemberStatus {
	if mode == "active-active" {
		return StatusActive
	}
	return StatusPassive
}

// removeIPFromList returns ips with target removed.
func removeIPFromList(ips []string, target string) []string {
	out := ips[:0]
	for _, ip := range ips {
		if ip != target {
			out = append(out, ip)
		}
	}
	return out
}

// electNewActiveNode elects a new active node using deterministic backoff to prevent races
func (h *HealthChecker) electNewActiveNode() {
	h.logger.Info("ELECTION: Starting leader election process")

	cfg := h.members.Config()
	if cfg == nil {
		h.logger.Error("Failed to get local node ID for election: no config")
		return
	}
	localNodeID, err := cfg.GetLocalNodeUUID()
	if err != nil {
		h.logger.Error("Failed to get local node ID for election")
		return
	}

	// Step 1: Calculate deterministic backoff delay to prevent simultaneous elections
	backoffDelay, isCoordinator := h.calculateElectionBackoffWithRole(localNodeID)

	if !isCoordinator {
		// Non-coordinators are purely passive and never promote themselves
		// This follows industry standard (keepalived/VRRP) where backups only monitor
		// If coordinator fails, next health check cycle will elect new coordinator
		h.logger.Info("ELECTION: This node is not the coordinator, monitoring for active node appearance",
			"monitorDuration", backoffDelay+(10*time.Second))

		// Monitor for active node with polling
		deadline := time.Now().Add(backoffDelay + (10 * time.Second))
		pollInterval := 1 * time.Second

		for time.Now().Before(deadline) {
			time.Sleep(pollInterval)

			if h.findActiveNode() != nil {
				h.logger.Info("ELECTION: Active node appeared, election succeeded")
				return
			}
			// It can have become Active and been lost since the last look, or been lost before.
			if !h.leavesElectionToAnother(localNodeID) {
				h.logger.Info("ELECTION: The node this one left the election to is gone, starting over")
				return
			}
		}

		h.logger.Warn("ELECTION: No active node appeared within timeout. Coordinator may have failed during election. Next health check cycle will recalculate coordinator.")
		return
	}

	// Only coordinators reach this point
	h.logger.Info("ELECTION: This node is the coordinator, proceeding with election immediately")

	if backoffDelay > 0 {
		// Coordinator applies minimal delay to allow cluster state to stabilize
		h.logger.Infof("ELECTION: Coordinator applying brief stabilization delay: %v", backoffDelay)
		time.Sleep(backoffDelay)

		// Check if active node appeared during delay
		if h.findActiveNode() != nil {
			h.logger.Info("ELECTION: Active node appeared during stabilization, aborting election")
			return
		}
	}

	h.logger.Info("ELECTION: Coordinator proceeding with election")

	// Step 2: Select best candidate
	bestCandidate := h.selectBestCandidate()
	if bestCandidate == nil {
		h.logger.Error("ELECTION: No eligible candidates found")
		return
	}

	h.logger.Infof("ELECTION: Selected candidate: %s", bestCandidate.Hostname)

	// Every automatic path shares the vote gate and the non-forced RPC path.
	h.tryAutomaticPromotion(bestCandidate)
}

// leavesElectionToAnother reports whether an available node comes before localNodeID in the order
// calculateElectionBackoffWithRole goes by.
func (h *HealthChecker) leavesElectionToAnother(localNodeID string) bool {
	for id, m := range h.members.CandidatesSnapshot() {
		if id < localNodeID && m.GetStatus() == StatusPassive {
			return true
		}
	}
	return false
}

// findElectionCoordinator returns the ID of the node that should coordinate elections
func (h *HealthChecker) findElectionCoordinator() string {
	var coordinatorID string
	for nodeID, member := range h.members.CandidatesSnapshot() {
		member.mu.Lock()
		status := member.Status
		member.mu.Unlock()

		// Only consider available nodes
		if status == StatusPassive || status == StatusUnknown {
			if coordinatorID == "" || nodeID < coordinatorID {
				coordinatorID = nodeID
			}
		}
	}
	return coordinatorID
}

// nodesCarryingAddresses returns the nodes assigned at least one group that has an
// address in it.
func nodesCarryingAddresses(cfg *config.Config) map[string]bool {
	cfg.Lock()
	defer cfg.Unlock()

	carriers := make(map[string]bool)
	for id := range cfg.Nodes {
		for group := range nodeHostableGroups(cfg, id) {
			if len(cfg.Groups[group]) > 0 {
				carriers[id] = true
			}
		}
	}
	return carriers
}

// selectBestCandidate finds the best node to promote to active
func (h *HealthChecker) selectBestCandidate() *Member {
	var bestCandidate *Member
	var bestScore float64 = -1

	carriers := map[string]bool{}
	if cfg := h.members.Config(); cfg != nil && cfg.Pulse.Mode == "active-passive" {
		carriers = nodesCarryingAddresses(cfg)
	}

	for _, member := range h.members.CandidatesSnapshot() {
		member.mu.Lock()
		status := member.Status
		latencyStr := member.Latency
		lastResponse := member.LastHCResponse
		isLocal := member.IsLocal()
		member.mu.Unlock()

		// Skip if already active
		if status == StatusActive {
			continue
		}

		// Calculate score
		score := float64(0)

		// Base score by status.
		// StatusMaintenance hits the else branch and is skipped — never promoted.
		if status == StatusPassive {
			score += 50
		} else if status == StatusUnknown {
			score += 25
		} else {
			continue
		}

		// A node that carries floating IPs outranks any that carries none, which would be
		// Active and serve nothing. It is only a preference: with no such node to elect, as
		// before any group is assigned, one is still elected. An unreachable node gets no
		// credit, or it would be chosen over those that can be promoted.
		if status == StatusPassive && carriers[member.ID] {
			score += 100
		}

		// Small local preference
		if isLocal {
			score += 5
		}

		// Latency score
		if latencyStr != "N/A" && latencyStr != "" {
			if lat, err := time.ParseDuration(strings.TrimSuffix(latencyStr, "ms") + "ms"); err == nil {
				latencyScore := math.Max(0, 20-(float64(lat.Milliseconds())/50))
				score += latencyScore
			}
		}

		// Recent response bonus
		if !lastResponse.IsZero() {
			recency := time.Since(lastResponse)
			if recency < 5*time.Second {
				score += 10
			}
		}

		// Deterministic tie-breaker
		for i, b := range member.ID {
			if i >= 4 {
				break
			}
			score += float64(b) / 1000.0
		}

		h.logger.Debugf("Candidate %s: score=%.2f, status=%s",
			member.Hostname, score, StatusToString(status))

		if score > bestScore {
			bestCandidate = member
			bestScore = score
		}
	}

	return bestCandidate
}

// waitForCoordinatorElection waits for coordinator to complete election, with timeout fallback
func (h *HealthChecker) waitForCoordinatorElection() {
	timeout := time.After(15 * time.Second)
	checkInterval := time.NewTicker(2 * time.Second)
	defer checkInterval.Stop()

	for {
		select {
		case <-timeout:
			h.logger.Warn("Coordinator election timeout, using emergency fallback")
			h.emergencyFallback()
			return
		case <-checkInterval.C:
			// Check if coordinator succeeded
			for _, member := range h.members.MembersSnapshot() {
				member.mu.Lock()
				status := member.Status
				member.mu.Unlock()
				if status == StatusActive {
					h.logger.Debug("Coordinator election completed successfully")
					return
				}
			}
		}
	}
}

// attemptVotingElection tries the voting system with timeout
func (h *HealthChecker) attemptVotingElection(candidate *Member) bool {
	h.logger.Debug("Attempting voting-based election")

	if candidate == nil {
		return false
	}
	return h.initiateNodeStatusVote(candidate.ID, StatusActive)
}

// emergencyFallback handles the case where even coordinator fails
func (h *HealthChecker) emergencyFallback() {
	h.logger.Warn("Emergency fallback: checking if this node should coordinate")

	// Use the same deterministic coordination as main election
	cfg := h.members.Config()
	if cfg == nil {
		h.logger.Error("Emergency fallback: no config")
		return
	}
	localNodeID, err := cfg.GetLocalNodeUUID()
	if err != nil {
		h.logger.Error("Emergency fallback: Failed to get local node ID", "error", err)
		return
	}

	coordinatorID := h.findElectionCoordinator()
	if coordinatorID != localNodeID {
		h.logger.Info("Emergency fallback: Another node should coordinate", "coordinator", coordinatorID, "local",
			localNodeID)
		return
	}

	h.logger.Info("Emergency fallback: This node is coordinator, promoting best candidate")
	candidate := h.selectBestCandidate()
	h.tryAutomaticPromotion(candidate)
}

// findActiveNode returns the current active node
func (h *HealthChecker) findActiveNode() *Member {
	for _, member := range h.members.MembersSnapshot() {
		if member.GetStatus() == StatusActive {
			return member
		}
	}
	return nil
}

// checkClusterMembership makes a gRPC HealthCheck call to the remote node and validates
// that it shares the same cluster token. Returns false if the node is unreachable,
// rejects the token, or is running in a different cluster.
// membershipOf runs the deep membership check, through the test seam when one
// is installed.
func (h *HealthChecker) membershipOf(member *Member) (verdict membershipVerdict, role MemberStatus, handoffTo string) {
	if h.deepCheck != nil {
		verdict, role = h.deepCheck(member)
		return verdict, role, ""
	}
	return h.probeClusterMembership(member)
}

// membershipVerdict is what a deep membership check concluded, as distinct from
// whether it succeeded.
//
// The distinction is the whole point. This check used to return a bare bool, so
// seven unrelated causes collapsed into one false: an empty IP, a nil config, a
// missing local node id, a client that would not construct, a transport that
// would not connect, a gRPC deadline or Unavailable, a peer that does not have
// us in its memberlist, and a peer echoing a different cluster token.
//
// The caller latches a failure until the next *passing* deep check, five cycles
// later, and the latch exists to keep a node in a foreign cluster marked
// unreachable even when it answers a TCP dial. Only the last two causes are
// that. A two-second deadline on a loaded VM is not a foreign cluster, and
// latching it cost four further cycles of Unknown after the cause had gone --
// which is what made an lb_api CI pipeline report a node unknown on odd
// occasions.
type membershipVerdict int

const (
	// membershipUnverified: the check could not be completed. Says nothing
	// about the peer's cluster, so it must not latch.
	membershipUnverified membershipVerdict = iota
	// membershipConfirmed: the peer answered and agrees it is in this cluster.
	membershipConfirmed
	// membershipRejected: the peer answered, and it is not in this cluster --
	// it does not know this node, or it echoes a different cluster token. This
	// is the only conclusion worth latching.
	membershipRejected
)

func (v membershipVerdict) String() string {
	switch v {
	case membershipConfirmed:
		return "confirmed"
	case membershipRejected:
		return "rejected"
	default:
		return "unverified"
	}
}

func (h *HealthChecker) checkClusterMembership(member *Member) membershipVerdict {
	verdict, _, _ := h.probeClusterMembership(member)
	return verdict
}

func (h *HealthChecker) probeClusterMembership(member *Member) (verdict membershipVerdict, role MemberStatus, handoffTo string) {
	if member.IP == "" || member.Port == "" {
		return membershipUnverified, StatusUnknown, ""
	}

	cfg := h.members.Config()
	if cfg == nil {
		h.logger.Warn("checkClusterMembership: no config")
		return membershipUnverified, StatusUnknown, ""
	}
	localToken := cfg.Pulse.ClusterToken
	localNodeID, err := cfg.GetLocalNodeUUID()
	if err != nil {
		h.logger.Warnf("checkClusterMembership: failed to get local node ID: %v", err)
		return membershipUnverified, StatusUnknown, ""
	}

	remoteClient, err := client.New()
	if err != nil {
		h.logger.Warnf("checkClusterMembership: failed to create client: %v", err)
		return membershipUnverified, StatusUnknown, ""
	}
	defer remoteClient.Close()

	creds, err := clustertls.ClientCredentials(h.members.CertDir(), func() *config.Config { return cfg })
	if err != nil {
		h.logger.Warnf("checkClusterMembership: failed to build TLS credentials for %s: %v",
			member.Hostname, err)
		return membershipUnverified, StatusUnknown, ""
	}
	h.members.intercept(remoteClient, func() *config.Config { return cfg })
	if err := remoteClient.Connect(member.IP, member.Port, creds); err != nil {
		h.logger.Warnf("checkClusterMembership: failed to connect to %s (%s:%s): %v",
			member.Hostname, member.IP, member.Port, err)
		return membershipUnverified, StatusUnknown, ""
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	resp, err := remoteClient.Server().HealthCheck(ctx, &rpc.HealthCheckRequest{
		NodeId:       localNodeID,
		ClusterToken: localToken,
	})
	if err != nil {
		// Unverified, not rejected: a DeadlineExceeded from a loaded peer and an
		// Unavailable from a dead one are indistinguishable here, and neither is
		// a statement about which cluster the peer belongs to.
		h.logger.Warnf("checkClusterMembership: gRPC call to %s failed: %v", member.Hostname, err)
		return membershipUnverified, StatusUnknown, ""
	}

	// A peer echoing the token this node has just retired is a member that has
	// not yet received the rotation, not a node from another cluster (END-3614).
	// It refuses our request because our token is newer than its own, so this
	// comes before the refusal is read as a rejection: a rejection latches, and
	// for long enough with a slow hcs_interval to fail the peer over. Unverified
	// instead, which holds it Unknown and retries next cycle -- by when the
	// broadcast carrying the new token has normally landed.
	if localToken != "" && resp.ClusterToken != "" && resp.ClusterToken != localToken &&
		h.members.IsRetiredClusterToken(resp.ClusterToken, time.Now()) {
		h.logger.Infof("checkClusterMembership: %s still holds the cluster token this node replaced; "+
			"waiting for the new one to reach it", member.Hostname)
		return membershipUnverified, StatusUnknown, ""
	}

	if !resp.Success {
		// Rejected: the peer answered and does not have us in its memberlist,
		// which on an appliance whose node id is re-minted by `lbcli setup` is a
		// real and asymmetric condition worth latching.
		h.logger.Warnf("checkClusterMembership: %s rejected membership check: %s", member.Hostname, resp.Message)
		return membershipRejected, StatusUnknown, ""
	}

	// Verify the remote node echoes a matching token (detects split-cluster scenarios)
	if localToken != "" && resp.ClusterToken != "" && resp.ClusterToken != localToken {
		h.logger.Warnf("checkClusterMembership: %s is in a different cluster (token mismatch)", member.Hostname)
		return membershipRejected, StatusUnknown, ""
	}

	// Missing identity/role (old binaries) cannot authorize a role transition.
	role = StatusUnknown
	if resp.NodeId == member.ID {
		switch resp.Status {
		case rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE:
			role = StatusActive
		case rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE:
			role = StatusPassive
		case rpc.MemberStatusEnum_MEMBER_STATUS_MAINTENANCE:
			role = StatusMaintenance
		case rpc.MemberStatusEnum_MEMBER_STATUS_WITNESS:
			// Without this a Witness that answers is a peer whose role is
			// unknown, which is re-asked every cycle and held Unknown (#276's
			// path): it never reads as up, so it never reads as arbitrating.
			// Safe to accept from anyone, since setStatusLocked gives Witness
			// only to a member whose config makes it one (ADR-0008).
			role = StatusWitness
		}
	}
	return membershipConfirmed, role, resp.HandoffTo
}

// checkNodeConnectivity verifies basic node connectivity
func (h *HealthChecker) checkNodeConnectivity(member *Member) bool {
	// Use member's stored IP and Port directly (no config lookup needed)
	if member.IP == "" || member.Port == "" {
		h.logger.Warnf("Node %s has empty IP (%s) or Port (%s)", member.Hostname, member.IP, member.Port)
		return false
	}

	// Try to establish basic connection
	//
	// JoinHostPort rather than the FormatIPv6 + "%s:%s" idiom, for the same reason
	// as the two dial probes in internal/server/server.go: the two are equivalent
	// for every input, but `go vet` cannot see through the helper and reports every
	// "%s:%s" reaching net.Dial as broken for IPv6. This was the last such finding
	// in the tree, and one known-false finding is enough to bury a real one.
	address := net.JoinHostPort(utils.SanitizeIPv6(member.IP), member.Port)
	conn, err := net.DialTimeout("tcp", address, 500*time.Millisecond)
	if err == nil {
		err = conn.Close()
		if err != nil {
			h.logger.Warnf("Warning: Failed to close connection for %s (%s): %v",
				member.Hostname, address, err)
		}
		return true
	}
	h.logger.Warnf("Health check failed for %s (%s): %v", member.Hostname, address, err)
	return false
}

// checkMemberIPs checks all IPs assigned to a member
func (h *HealthChecker) checkMemberIPs(member *Member) []string {
	var failedIPs []string

	// Create channels for concurrent health checks
	results := make(chan HealthCheck, len(member.ActiveIPs))
	var wg sync.WaitGroup

	// Check each IP concurrently
	for _, ip := range member.ActiveIPs {
		wg.Add(1)
		go func(ip string) {
			defer wg.Done()
			result := h.checkIP(ip)
			results <- result
		}(ip)
	}

	// Wait for all checks to complete
	go func() {
		wg.Wait()
		close(results)
	}()

	// Collect results
	for result := range results {
		if !result.Available {
			failedIPs = append(failedIPs, result.IP)
		}
	}

	return failedIPs
}

// checkIP performs health check on a single IP
func (h *HealthChecker) checkIP(ip string) HealthCheck {
	start := time.Now()
	h.logger.Debugf("Starting health check for IP: %s", ip)

	// Try to ping the IP with retries
	var lastErr error
	// Reduce retries and timeout for testing
	for i := 0; i < 1; i++ {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:80", ip), 500*time.Millisecond)
		if err == nil {
			err = conn.Close()
			if err != nil {
				h.logger.Warnf("Warning: Failed to close connection for %s: %v", ip, err)
			}
			latency := time.Since(start)
			h.logger.Debugf("Health check successful for IP %s (latency: %v)", ip, latency)
			return HealthCheck{
				IP:        ip,
				Available: true,
				Latency:   latency,
				Error:     nil,
			}
		}
		lastErr = err
		h.logger.Debugf("IP check attempt %d to %s failed: %v", i+1, ip, err)
		time.Sleep(100 * time.Millisecond)
	}

	h.logger.Warnf("Health check failed for IP %s: %v", ip, lastErr)
	return HealthCheck{
		IP:        ip,
		Available: false,
		Latency:   0,
		Error:     lastErr,
	}
}

// initiateNodeStatusVote initiates a quorum vote for a node status change
// Returns true if the vote passes or if quorum voting is not applicable
func (h *HealthChecker) initiateNodeStatusVote(nodeID string, newStatus MemberStatus) bool {
	if newStatus != StatusActive {
		return true
	}
	candidate, ok := h.votedElectionCandidate(h.members.GetMemberByID(nodeID))
	return ok && candidate.ID == nodeID
}

// initiateIPRedistributionVote is the exact-proposal compatibility helper.
// Execution uses approvedRedistribution and consumes the recovered address set.
func (h *HealthChecker) initiateIPRedistributionVote(ips []string) bool {
	approved, ok := h.approvedRedistribution(ips)
	if !ok || len(approved) != len(ips) {
		return false
	}
	for _, ip := range ips {
		if !slices.Contains(approved, ip) {
			return false
		}
	}
	return true
}

// calculateElectionBackoff returns a deterministic delay to prevent simultaneous elections
// Lower node IDs (lexicographically) get shorter delays to ensure election ordering
// calculateElectionBackoffWithRole returns delay and whether this node is the election coordinator
func (h *HealthChecker) calculateElectionBackoffWithRole(localNodeID string) (time.Duration, bool) {
	h.logger.Debug("BACKOFF: Calculating election backoff delay and coordinator role")

	// Get list of all available nodes that could participate in election
	var availableNodes []string
	for _, member := range h.members.CandidatesSnapshot() {
		member.mu.Lock()
		status := member.Status
		nodeID := member.ID
		member.mu.Unlock()

		// Only consider nodes that could potentially become active and are reachable
		if status == StatusPassive {
			availableNodes = append(availableNodes, nodeID)
		}
	}

	if len(availableNodes) <= 1 {
		h.logger.Debug("BACKOFF: Only one available node, this node is coordinator")
		return 0, true
	}

	// Sort node IDs to ensure deterministic ordering
	sort.Strings(availableNodes)

	// Find our position in the sorted list
	position := -1
	for i, nodeID := range availableNodes {
		if nodeID == localNodeID {
			position = i
			break
		}
	}

	if position == -1 {
		h.logger.Warn("BACKOFF: Local node not found in available nodes list, using fallback")
		return 10 * time.Second, false
	}

	// Position 0 is the coordinator
	isCoordinator := (position == 0)

	// Calculate delay:
	// - Coordinator: 0s delay (proceeds immediately after quick stability check)
	// - Non-coordinators: position * 4 seconds (to give coordinator time to complete)
	var delay time.Duration
	if isCoordinator {
		delay = 0
	} else {
		delay = time.Duration(position) * 4 * time.Second
	}

	h.logger.Infof("BACKOFF: Node %s is position %d of %d available nodes, delay: %v, coordinator: %v",
		localNodeID, position+1, len(availableNodes), delay, isCoordinator)

	return delay, isCoordinator
}

// Helper function to convert MemberStatus to string
func statusToString(status MemberStatus) string {
	return StatusToString(status)
}

func (h *HealthChecker) tryAutomaticPromotion(candidate *Member) bool {
	if candidate == nil {
		return false
	}
	// Every automatic promotion comes through here, whatever decided on it.
	if h.localIsWitness() {
		return false
	}
	server := h.server
	if server == nil {
		h.logger.Debug("ELECTION: Server reference unavailable, skipping Promote RPC")
		return false
	}

	if h.findActiveNode() != nil {
		return false
	}

	// No automatic promotion from a node that is part of a handoff in progress
	// (GitHub #286). #266's guard is held by the node orchestrating a handoff and
	// by the node it demoted, and is enforced by voters, who probe the other
	// members and refuse while any reports a handoff. A cluster of fewer than three
	// takes no vote (ADR-0002), so on two nodes nothing read it: the demoted node,
	// usually the coordinator, saw no Active — the target's status is broadcast only
	// once its transfer finishes — and elected itself ~0.3s after its MakePassive,
	// in 2 of 3 handoffs on the lab pair. Read here, before any vote, it holds at
	// every cluster size. The guard lapses after handoffWindow and clears once
	// another member is seen Active, so a handoff that dies part-way does not block
	// elections for good.
	if target := server.HandoffInProgress(); target != "" {
		h.logger.Info("ELECTION: holding off; this node is part of a handoff in progress",
			"handoff_to", target, "candidate", candidate.Hostname)
		return false
	}

	recovered, authorized := h.votedElectionCandidate(candidate)
	if !authorized || h.findActiveNode() != nil {
		h.logger.Warn("ELECTION: Automatic promotion not authorized", "candidate", candidate.ID)
		return false
	}
	candidate = recovered

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	resp, err := server.Promote(ctx, &rpc.PromoteRequest{
		NodeId:      candidate.ID,
		ForceDemote: false,
	})
	if err != nil {
		h.logger.Warn("ELECTION: Promote RPC failed", "candidate", candidate.Hostname, "error", err)
		return false
	}
	if resp == nil || !resp.Success {
		message := "unknown"
		if resp != nil {
			message = resp.Message
		}
		h.logger.Warn("ELECTION: Promote RPC returned failure", "candidate", candidate.Hostname, "message", message)
		return false
	}

	h.logger.Info("ELECTION: Promotion accepted; awaiting completion", "candidate", candidate.Hostname)
	return true
}
