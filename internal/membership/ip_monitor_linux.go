//go:build linux

package membership

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/network"
	"github.com/syleron/pulseha/packages/utils"
	"github.com/vishvananda/netlink"
)

// startMonitorLoop uses netlink address subscription for event-driven reconciliation
func (m *IPMonitor) monitorLoop(stop <-chan struct{}) {
	updates := make(chan netlink.AddrUpdate, 32)
	if err := netlink.AddrSubscribe(updates, stop); err != nil {
		m.logger.Error("IP monitor: failed to subscribe to netlink addr updates", "error", err)
		return
	}

	m.logger.Info("IP monitor: netlink address subscription active")

	for {
		select {
		case <-stop:
			return
		case upd, ok := <-updates:
			if !ok {
				return
			}

			link, err := netlink.LinkByIndex(upd.LinkIndex)
			if err != nil || link == nil {
				continue
			}
			iface := link.Attrs().Name

			// Snapshot expected IPs for this interface and build monitored interfaces list
			m.RLock()
			expected := make([]string, len(m.expectedIPs[iface]))
			copy(expected, m.expectedIPs[iface])
			// Build list of interfaces that PulseHA manages (have groups assigned)
			monitoredInterfaces := make(map[string]bool)
			for ifn, ips := range m.expectedIPs {
				if len(ips) > 0 {
					monitoredInterfaces[ifn] = true
				}
			}
			// Also capture expected set across all interfaces to resolve correct iface
			allExpected := make(map[string]string) // ip(without mask)->iface
			for ifn, ips := range m.expectedIPs {
				for _, e := range ips {
					ipOnly := e
					if strings.Contains(e, "/") {
						ipOnly = strings.Split(e, "/")[0]
					}
					allExpected[ipOnly] = ifn
				}
			}
			m.RUnlock()

			// Skip interfaces that PulseHA is not configured to manage
			if !monitoredInterfaces[iface] {
				continue
			}

			changedIP := upd.LinkAddress.IP.String()
			// Construct netlink.Addr from update
			addrStr := upd.LinkAddress.String()
			addrObj, perr := netlink.ParseAddr(addrStr)
			if perr != nil {
				continue
			}

			// Evaluate local role
			watchCfg := m.members.Config()
			if watchCfg == nil {
				continue
			}
			localID, err := watchCfg.GetLocalNodeUUID()
			if err != nil {
				continue
			}
			localMember := m.members.GetMemberByID(localID)
			if localMember == nil {
				continue
			}
			// One read per event, for the same reason as in enforceExpectations.
			localClaim := localMember.Claim()

			if upd.NewAddr {
				// Address added
				if localClaim.Status != StatusActive {
					// Drop any VIP additions while passive
					_ = netlink.AddrDel(link, addrObj)
					m.logger.Info("IP monitor: dropped IP on passive node", "ip", changedIP, "iface", iface)
					continue
				}
				// Active: Move to correct interface if it's not already there
				if correctIface, ok := allExpected[changedIP]; ok && correctIface != iface {
					// Move to correct interface
					_ = netlink.AddrDel(link, addrObj)
					if targetLink, e := netlink.LinkByName(correctIface); e == nil {
						_ = netlink.AddrAdd(targetLink, addrObj)
					}
					m.logger.Info("IP monitor: moved IP to correct interface", "ip", changedIP, "from", iface, "to", correctIface)
					continue
				}
				// An IPv4 address that is not a floating IP arriving on an interface
				// PulseHA manages is, in practice, NetworkManager re-adding the
				// interface's static — the second half of the sequence that leaves
				// a floating IP primary over it (docs/TEST-PLAN.md defect #116).
				// The enforce pass is what repairs that, and a trigger here makes
				// the repair take the pass's latency rather than up to a tick of
				// health checks sourced from the wrong address. Triggers coalesce,
				// so the burst of adds a profile re-apply produces costs one pass.
				if _, floating := allExpected[changedIP]; !floating && upd.LinkAddress.IP.To4() != nil {
					m.logger.Debug("IP monitor: an address that is not a floating IP was added on a managed interface; running the enforce pass",
						"ip", changedIP, "iface", iface)
					m.TriggerEnforce()
				}
				continue
			}

			// Address removed: restore expected IPs ONLY if we're currently Active
			if len(expected) == 0 {
				m.logger.Debug("IP monitor: no expected IPs for removed address", "removedIP", changedIP, "iface", iface)
				continue
			}

			// Re-check current node status before attempting restore
			restoreCfg := m.members.Config()
			if restoreCfg == nil {
				m.logger.Debug("IP monitor: no config for restore check")
				continue
			}
			localID, err2 := restoreCfg.GetLocalNodeUUID()
			if err2 != nil {
				m.logger.Debug("IP monitor: failed to get local node ID for restore check", "error", err2)
				continue
			}
			currentMember := m.members.GetMemberByID(localID)
			if currentMember == nil {
				m.logger.Debug("IP monitor: local member not found for restore check")
				continue
			}
			currentClaim := currentMember.Claim()

			if currentClaim.Status != StatusActive {
				m.logger.Info("IP monitor: IP removed but node is not Active, NOT restoring", "ip", changedIP, "status", currentClaim.Status, "iface", iface)
				continue
			}

			// If an expected IP was removed and we're Active, immediately restore
			for _, exp := range expected {
				ipOnly := exp
				if strings.Contains(exp, "/") {
					ipOnly = strings.Split(exp, "/")[0]
				}
				if ipOnly == changedIP {
					// A release this node was told to perform is not an address
					// that has gone missing, even while the expectation set still
					// derives it from a config that has not caught up
					// (docs/TEST-PLAN.md defect #60).
					if m.restoreSuppressed(iface, exp) {
						m.logger.Info("IP monitor: expected IP was released on request; not restoring", "ip", exp, "iface", iface)
						break
					}
					// The enforce pass's own delete, with the add already behind it
					// by the time this event is read (defect #116).
					if m.reseatSuppressed(iface, exp) {
						m.logger.Debug("IP monitor: expected IP is being reseated as a secondary address; not restoring", "ip", exp, "iface", iface)
						break
					}
					m.logger.Warn("IP monitor: expected IP removed from Active node; restoring", "ip", exp, "iface", iface, "status", currentClaim.Status)
					m.restoreIP(iface, exp)
					break
				}
			}
		}
	}
}

// restoreIP attempts to restore an IP that was unexpectedly removed on Linux
func (m *IPMonitor) restoreIP(iface string, ip string) {
	m.logger.Debug("IP monitor restore: starting restore", "iface", iface, "ip", ip)

	link, err := netlink.LinkByName(iface)
	if err != nil {
		m.logger.Error("IP monitor restore: failed to get link", "iface", iface, "error", err)
		return
	}
	m.logger.Debug("IP monitor restore: got netlink interface", "iface", iface)

	// Determine CIDR if missing
	cidr := ip
	if !strings.Contains(ip, "/") {
		if strings.Contains(ip, ":") {
			cidr = ip + "/128"
		} else {
			cidr = ip + "/32"
		}
		m.logger.Debug("IP monitor restore: added CIDR notation", "originalIP", ip, "cidr", cidr)
	}

	addr, err := netlink.ParseAddr(cidr)
	if err != nil {
		m.logger.Error("IP monitor restore: failed to parse addr", "cidr", cidr, "error", err)
		return
	}
	m.logger.Debug("IP monitor restore: parsed address", "cidr", cidr)

	// Deliberately does not announce, unlike every other path that places an
	// address (docs/TEST-PLAN.md defect #33). This runs on the watcher goroutine,
	// whose netlink channel is 32 deep with no overflow handling, and an arping
	// costs about four seconds — so announcing here would drop address events
	// during exactly the churn that produces them, and a dropped removal is an
	// expected address never restored. That is #4/#8's failure, which is why every
	// announcement in this codebase is batched off a loop like this one.
	//
	// The cost of the silence is small here and only here: the address was taken
	// off this node and is going straight back onto it, so neighbours' ARP entries
	// still point at this node's MAC. A placement that genuinely moves an address
	// between nodes goes through the enforce pass or a bring-up RPC, both of which
	// announce.
	if err := netlink.AddrAdd(link, addr); err != nil {
		// The watcher restores on the removal event, so by the time it gets here
		// another writer may already have put the address back — an add that
		// fails with `file exists` did nothing because there was nothing left to
		// do (docs/TEST-PLAN.md defect #45).
		if network.AddrAddSatisfied(err, func() bool {
			ipOnly, _ := utils.GetCIDR(cidr)
			if ipOnly == nil {
				return false
			}
			ex, eIface, cerr := network.CheckIfIPExists(ipOnly.String())
			return cerr == nil && ex && eIface == iface
		}) {
			m.logger.Debug("IP monitor restore: expected IP was already back", "cidr", cidr, "iface", iface, "error", err)
			return
		}
		m.logger.Error("IP monitor restore: failed to add addr", "cidr", cidr, "iface", iface, "error", err)
		return
	}
	m.logger.Info("IP monitor restore: successfully restored expected IP", "iface", iface, "ip", ip)
}

// periodicReconcile runs a lightweight reconcile loop to enforce expected IPs
func (m *IPMonitor) periodicReconcile(stop <-chan struct{}) {
	// Run every 30s; exit on stop
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			// Through the same gate as every other caller rather than calling the
			// pass directly, which is how a tick came to run beside a triggered
			// pass on a converging cluster — two dumps, two placement loops over
			// the same missing set, two GARP batches (docs/TEST-PLAN.md defect
			// #63). A tick landing on a pass in flight now queues the follow-up
			// this loop exists to provide, and the pass it queues is the same pass.
			m.TriggerEnforce()
		}
	}
}

// enforceExpectations ensures that the current local role and expectedIPs are reflected on interfaces
func (m *IPMonitor) enforceExpectations() {
	m.logger.Debug("ENFORCE: Starting enforceExpectations")

	// One config snapshot for the whole pass. The mode is consulted three times and
	// the node entry and groups once each, so reading them through separate bare
	// dereferences let a ConfigSync landing mid-tick send the pass down the
	// active-active branch while it resolved groups from the config that replaced it.
	cfg := m.members.Config()
	if cfg == nil {
		m.logger.Error("ENFORCE: no config")
		return
	}

	// Determine local role
	localID, err := cfg.GetLocalNodeUUID()
	if err != nil {
		m.logger.Error("ENFORCE: Failed to get local node ID", "error", err)
		return
	}
	member := m.members.GetMemberByID(localID)
	if member == nil {
		m.logger.Error("ENFORCE: Local member not found", "nodeID", localID)
		return
	}

	// One read of what this node asserts, for the whole pass.
	//
	// This used to read claim.Status directly, eight times, unlocked -- a data
	// race against every writer of it, and the reason `make testrace` went red as
	// soon as ./tests/unit/... entered a CI target (docs/TEST-PLAN.md #90): the
	// file is Linux-only, so it never compiled on a macOS -race run.
	//
	// Reading it once is not just about the lock. A pass that re-read the field
	// could decide "not Active, remove every floating IP" and then, further down,
	// log and act as though it were Active, because a demotion or promotion landed
	// in between -- deciding twice about one pass. That is the mismatch Claim
	// exists to prevent.
	claim := member.Claim()

	m.logger.Info("ENFORCE: Current node status and expectations", "nodeID", localID, "status", StatusToString(claim.Status))

	m.RLock()
	expectations := make(map[string][]string, len(m.expectedIPs))
	for iface, ips := range m.expectedIPs {
		cpy := make([]string, len(ips))
		copy(cpy, ips)
		expectations[iface] = cpy
	}
	m.RUnlock()

	// The cached set is not trustworthy on its own in either mode: several code
	// paths write it, and nothing else recomputes it downward. In active-active the
	// case that matters is a node that was the sole active-passive Active before a
	// mode switch — it keeps the whole group until something recomputes it, then
	// re-adds all 201 addresses every tick and the cluster never converges
	// (docs/TEST-PLAN.md defects #2/#26).
	//
	// The mode gate that used to be here is what made #105 permanent rather than
	// momentary. On a steady active-passive Active, nothing recomputes this set at
	// all: RefreshLocalMonitorExpectedIPs fires only on a role transition, and
	// Add/RemoveExpectedIPs are incremental. So one stale writer — there, a VIP
	// reconcile acting on a config snapshot older than a `remove-ip` — left an
	// address expected for the life of the daemon, and the netlink watcher restored
	// it every time an operator deleted it by hand. deriveExpectedIPs has been
	// mode-aware since #2/#26 (whole group in active-passive, assigned subset in
	// active-active), so the derivation was already correct here; only the gate was
	// wrong.
	//
	// Recomputing does not undo a release in flight: the config-derived setters
	// deliberately leave the released record alone, so an address whose expectation
	// comes back inside the grace window is still left down by restorableIPs (#60).
	if claim.Status == StatusActive {
		expectations = m.deriveExpectedIPs(localID, member)
		m.UpdateExpectedIPsAll(expectations)
	}

	m.logger.Info("ENFORCE: Current expectations", "expectations", expectations)

	// Build snapshot of current interface assignments to avoid repeated netlink allocations during checks.
	ipInventory, invErr := network.BuildIPInventory()
	if invErr != nil {
		m.logger.Error("ENFORCE: Failed to build IP inventory snapshot", "error", invErr)
	}

	// Before the role branch, because it is not about the role: an address nothing
	// accounts for is this node's to clean up whether it is Active or Passive, and
	// both branches below return without reaching the other's code.
	//
	// Skipped outright when the inventory dump failed. Every other pass treats a
	// failed dump as "assume the worst and act"; this one must not, because acting
	// blind here means removing addresses chosen from no evidence.
	if cfg.Pulse.NMAddressOwnership && ipInventory != nil {
		m.reclaimUnownedFloatingIPs(cfg, localID, ipInventory)
	}

	// Passive/Unknown/Maintenance: remove all floating IPs; Active: ensure missing are added
	if claim.Status != StatusActive {
		m.logger.Info("ENFORCE: Node is not Active, removing floating IPs", "status", StatusToString(claim.Status))

		// In active-active a non-Active status is a transient, not a demotion:
		// every eligible node is Active, so this is a missed health check or a
		// peer's stale broadcast. Dropping every cluster floating IP over one of
		// those took fifty addresses off a node that was only busy, and they were
		// off the cluster entirely until the coordinator noticed and re-placed
		// them (docs/TEST-PLAN.md defects #2/#26, #14). Release only what this
		// node is not assigned; if it really has failed, the coordinator reclaims
		// the rest after the failover limit and that path brings them down.
		if cfg.Pulse.Mode == "active-active" {
			m.releaseUnassignedIPs(localID)
			m.logger.Info("ENFORCE: Completed cleanup for non-Active active-active node")
			return
		}

		// CRITICAL: Passive nodes must remove ALL cluster floating IPs, not just expected IPs
		// This prevents split-brain IP conflicts when a node loses active status
		allClusterIPs := clusterFloatingIPsByInterface(cfg, localID) // iface -> IPs

		m.logger.Info("ENFORCE: Passive node checking all cluster IPs for cleanup", "clusterIPs", allClusterIPs)

		// Remove any cluster floating IPs found on this passive node
		for iface, ips := range allClusterIPs {
			m.logger.Debug("ENFORCE: Checking interface for cleanup", "iface", iface, "clusterIPs", ips)
			for _, ip := range ips {
				ipOnly, _ := utils.GetCIDR(ip)
				if ipOnly == nil {
					m.logger.Debug("ENFORCE: Skipping invalid IP", "ip", ip)
					continue
				}
				var exists bool
				var foundIface string
				if ipInventory != nil {
					exists, foundIface, _ = ipInventory.Exists(ipOnly.String())
				} else {
					exists, foundIface, _ = network.CheckIfIPExists(ipOnly.String())
				}
				m.logger.Debug("ENFORCE: IP existence check", "ip", ipOnly.String(), "exists", exists, "foundIface", foundIface, "targetIface", iface)
				if exists && foundIface == iface {
					m.logger.Warn("ENFORCE: Removing stale floating IP from passive node", "ip", ip, "iface", iface, "status", StatusToString(claim.Status))
					if err := network.BringIPdown(iface, ip); err != nil {
						m.logger.Error("ENFORCE: Failed to remove floating IP from passive node", "ip", ip, "iface", iface, "error", err)
					} else {
						m.logger.Info("ENFORCE: Successfully removed floating IP from passive node", "ip", ip, "iface", iface)
					}
				} else {
					m.logger.Debug("ENFORCE: IP not found on target interface (nothing to remove)", "ip", ip, "exists", exists, "foundIface", foundIface)
				}
			}
		}
		m.logger.Info("ENFORCE: Completed cleanup for passive node")
		return
	}

	// Active node: bring up missing IPs
	m.logger.Info("ENFORCE: Node is Active, ensuring expected IPs are present", "status", StatusToString(claim.Status))

	// Whether this node is still the Active, read fresh rather than from the
	// pass's claim snapshot (GitHub #281). Placing a large group and announcing it
	// takes ~16s for 118 addresses, and a demotion's cleanup is queued behind this
	// pass, so a node demoted mid-pass kept every address until the pass finished.
	// Once it is no longer Active the pass starts nothing new: no further
	// interface is placed, no further announcement begins, and it returns so the
	// queued cleanup runs.
	stillActive := func() bool { return m.localIsActive(localID) }
	abandoned := func() {
		m.logger.Info("ENFORCE: this node is no longer Active; abandoning the rest of this pass so its release can run")
	}
	var toPlace []interfaceIPs
	for _, iface := range slices.Sorted(maps.Keys(expectations)) {
		ips := expectations[iface]
		if !stillActive() {
			abandoned()
			return
		}
		var missing []string
		m.logger.Debug("ENFORCE: Checking interface for missing IPs", "iface", iface, "expectedIPs", ips)
		for _, ip := range ips {
			ipOnly, _ := utils.GetCIDR(ip)
			if ipOnly == nil {
				m.logger.Debug("ENFORCE: Skipping invalid IP", "ip", ip)
				continue
			}
			var exists bool
			var eIface string
			if ipInventory != nil {
				exists, eIface, _ = ipInventory.Exists(ipOnly.String())
			} else {
				exists, eIface, _ = network.CheckIfIPExists(ipOnly.String())
			}
			m.logger.Debug("ENFORCE: IP existence check for Active node", "ip", ipOnly.String(), "exists", exists, "foundIface", eIface, "targetIface", iface)
			if !exists || eIface != iface {
				missing = append(missing, ip)
				m.logger.Debug("ENFORCE: IP is missing and needs to be brought up", "ip", ip, "exists", exists, "foundIface", eIface)
			}
		}
		// An address this node was told to release is missing on purpose. The
		// expectation it is missing against is derived from the config, which on
		// the node that has just released is the thing still lagging, so without
		// this the pass hands the address straight back (docs/TEST-PLAN.md
		// defect #60).
		missing, released := m.restorableIPs(iface, missing)
		if len(released) > 0 {
			m.logger.Info("ENFORCE: not restoring floating IPs this node was told to release",
				"iface", iface, "count", len(released), "ips", released)
		}
		if len(missing) == 0 {
			m.logger.Debug("ENFORCE: No missing IPs for interface", "iface", iface)
			m.recordHeldIPs(localID, iface, ips, m.heldOnInterface)
			continue
		}
		m.logger.Info("ENFORCE: Bringing up missing IPs on Active node", "iface", iface, "missingIPs", missing, "status", StatusToString(claim.Status))
		toPlace = append(toPlace, interfaceIPs{Iface: iface, IPs: missing})
	}

	// This pass placed addresses and announced none of them, which run 30
	// caught doing it for the ones that mattered most: node-1's final 72 of
	// a 288-address group came up here, live under a holder that had never
	// announced them (docs/TEST-PLAN.md defect #33, residual half).
	attempts, announced, finished := placeMissingFloatingIPs(toPlace, stillActive,
		func(iface, ip string) error {
			m.logger.Info("ENFORCE: About to bring up IP on Active node", "ip", ip, "iface", iface, "status", StatusToString(claim.Status))
			return network.BringIPup(iface, ip)
		}, func(iface string, placed []string) ([]string, error) {
			// Before the announcement, which takes seconds: these are serving.
			m.recordHeldIPs(localID, iface, expectations[iface], m.heldOnInterface)
			return network.SendGARPBatchWhile(iface, placed, stillActive)
		})

	for _, attempt := range attempts {
		if attempt.Err != nil {
			m.logger.Error("ENFORCE: Failed to bring up IP on Active node", "ip", attempt.IP, "iface", attempt.Iface, "error", attempt.Err)
		} else {
			m.logger.Info("ENFORCE: Successfully brought up IP on Active node", "ip", attempt.IP, "iface", attempt.Iface)
		}
	}
	if !finished {
		abandoned()
		return
	}
	for _, on := range announced {
		// The addresses are up and serving whether or not the announcement
		// landed, so this is a warning and never changes what the pass did.
		if on.Err != nil {
			m.logger.Warn("ENFORCE: failed to announce some placed IPs", "iface", on.Iface, "error", on.Err)
		}
		if len(on.Skipped) > 0 {
			// On this logger rather than packages/network's, which nothing calls
			// SetLevel on — a line reported there cannot reach the journal at any
			// logging_level (#61's lesson, #33's positive control).
			if !stillActive() {
				m.logger.Info("ENFORCE: stopped announcing; this node is no longer Active",
					"iface", on.Iface, "skipped", len(on.Skipped), "of", len(on.IPs))
			} else {
				m.logger.Debug("ENFORCE: skipped announcing addresses this node no longer holds",
					"iface", on.Iface, "count", len(on.Skipped), "of", len(on.IPs))
			}
		}
	}

	// Every expected address is up; now make sure none of them is the address the
	// kernel prefers over the interface's own (docs/TEST-PLAN.md defect #116).
	// After the placement loop rather than before it, so an address this pass has
	// just added — a secondary, since the static was there first — is not read in
	// a stale listing. The whole configured set is what counts as floating here,
	// not just the expected one: see clusterFloatingIPsByInterface.
	if !stillActive() {
		m.logger.Info("ENFORCE: this node is no longer Active; skipping the reseat so its release can run")
		return
	}
	floatingByIface := clusterFloatingIPsByInterface(cfg, localID)
	for iface, ips := range expectations {
		m.keepFloatingIPsSecondary(iface, append(floatingByIface[iface], ips...))
	}

	// An Active node must also give up what is no longer its to hold. The Active
	// branch only ever added, so a node that handed addresses to a peer kept
	// serving them: after a mode switch the former sole Active sat at 172
	// addresses against an expectation of 50, every one of the surplus also up on
	// its new owner (docs/TEST-PLAN.md defects #2/#26).
	//
	// This keys off the expectation set, which it recomputes from the config. An
	// earlier attempt at this pass was reverted because that record could not be trusted — a node listed one address while
	// serving a hundred the coordinator had given it, so the pass tore down
	// legitimate traffic. What made the record reliable was fixing its writers:
	// the mode switch now seeds the owner's assignments on every node, and a busy
	// coordinator is no longer declared failed and its addresses re-placed behind
	// its back.
	//
	// The active-active gate that used to be here is #107. surplusFloatingIPs
	// scans every *configured* group rather than only the assigned ones — that is
	// #40's fix and the whole reason `group unassign` is recoverable — but in
	// active-passive nothing ever called it, so an unassigned group's addresses
	// stayed up on the Active node with no pass able to take them down. The gate's
	// stated reason was that the expectation set could not be trusted in
	// active-passive, and since #105 it is derived from the config on every tick
	// in both modes, which is the same footing active-active stands on.
	m.releaseUnassignedIPs(localID)

	m.logger.Debug("ENFORCE: Completed enforceExpectations")
}

// heldOnInterface returns those of ips that are on iface now.
func (m *IPMonitor) heldOnInterface(iface string, ips []string) []string {
	inventory, err := network.BuildIPInventory()
	if err != nil {
		m.logger.Warn("ENFORCE: could not read the interfaces to record what this node holds", "error", err)
		return nil
	}
	var held []string
	for _, ip := range ips {
		ipOnly, _ := utils.GetCIDR(ip)
		if ipOnly == nil {
			continue
		}
		if exists, on, err := inventory.Exists(ipOnly.String()); err == nil && exists && on == iface {
			held = append(held, ip)
		}
	}
	return held
}

// keepFloatingIPsSecondary reseats the floating IPs on iface that have become the
// primary address of their subnet behind the interface's own address.
//
// How a floating IP gets there, and why it matters, is the comment at the top of
// packages/network/primary.go. In short: NetworkManager re-applying a profile
// deletes and re-adds the static, promote_secondaries hands primary to the
// floating IP in the gap, and from then on every health check on that subnet is
// sourced from the floating IP — which in DR mode the real servers answer to
// themselves. The static has to be first, and only a delete and re-add of the
// floating IP puts it there.
//
// The watcher is told about each address immediately before its delete, and only
// about an address that is actually being reseated, because the delete is one it
// would otherwise restore with a warning. Telling it about the whole floating set
// up front, as this first did, suppressed its restore of every floating IP for
// reseatGraceWindow after every pass. An address whose re-add failed has its protection
// cleared and is placed again here, once, the way the pass places any missing
// address; the next pass covers it after that.
func (m *IPMonitor) keepFloatingIPsSecondary(iface string, floating []string) {
	if len(floating) == 0 {
		return
	}
	reseated, err := network.ReseatFloatingIPs(iface, floating, func(ip string) {
		m.markReseating(iface, []string{ip})
	})
	for _, ip := range reseated {
		m.logger.Warn("ENFORCE: floating IP had become the primary address of its subnet; "+
			"reseated it behind the interface's own address",
			"ip", ip, "iface", iface)
	}
	if err == nil {
		return
	}
	m.logger.Error("ENFORCE: could not keep every floating IP secondary", "iface", iface, "error", err)
	// Whichever addresses the reseat left down are among the floating set; the
	// cheap, correct move is to let the restore paths see them again and to try
	// each one once now.
	m.clearReseating(iface, floating)
	for _, ip := range floating {
		ipOnly, _ := utils.GetCIDR(ip)
		if ipOnly == nil {
			continue
		}
		if exists, on, cerr := network.CheckIfIPExists(ipOnly.String()); cerr == nil && exists && on == iface {
			continue
		}
		if upErr := network.BringIPup(iface, ip); upErr != nil {
			m.logger.Error("ENFORCE: failed to re-place a floating IP after its reseat", "ip", ip, "iface", iface, "error", upErr)
		}
	}
}

// releaseUnassignedIPs brings down cluster floating IPs this node is holding but
// is not expected to hold. Only configured group IPs are considered, so the
// node's own addresses are never touched.
//
// The decision is surplusFloatingIPs'; this supplies where each address actually
// is and applies the result. A node the config has no entry for is left alone:
// its expectation set would be empty for want of configuration, not because it
// should be serving nothing, and acting on that would tear down live traffic on
// a cluster mid-sync.
func (m *IPMonitor) releaseUnassignedIPs(localID string) {
	cfg := m.members.Config()
	if cfg == nil {
		return
	}

	// Under the config's own lock, and copied: cfg.Nodes and cfg.Groups are maps
	// the join handler writes under this same lock, and the pass below outlives
	// the critical section. Reading them bare is #87, and ungating this call is
	// what would have made it reachable in active-passive — the same way removing
	// the re-derive's gate did.
	configured, known := m.configuredGroupsFor(cfg, localID)
	if !known {
		return
	}

	// Deliberately a fresh inventory rather than the one enforceExpectations
	// built at the top of the tick. The Active branch's bring-up loop runs
	// between the two, so that snapshot can be seconds old and every address it
	// moved is one this pass would try to release from where it no longer is
	// (docs/TEST-PLAN.md defect #41).
	inventory, invErr := network.BuildIPInventory()
	if invErr != nil {
		m.logger.Error("ENFORCE: failed to build the IP inventory for the release pass",
			"error", invErr)
		return
	}

	locate := func(ip string) (string, bool) {
		ipOnly, _ := utils.GetCIDR(ip)
		if ipOnly == nil {
			return "", false
		}
		exists, foundIface, _ := inventory.Exists(ipOnly.String())
		return foundIface, exists
	}

	// A live check, not a read of the inventory above: this runs immediately
	// before each bring-down and its whole purpose is to be newer.
	stillHeld := func(iface, ip string) bool {
		ipOnly, _ := utils.GetCIDR(ip)
		if ipOnly == nil {
			return false
		}
		exists, foundIface, err := network.CheckIfIPExists(ipOnly.String())
		return err == nil && exists && foundIface == iface
	}

	// Worked out after the inventory, not handed in from the top of the pass. A claim is
	// recorded before its address goes up, so every address the inventory shows is
	// accounted for here; against older expectations one that went up during the pass
	// would look unassigned.
	member := m.members.GetMemberByID(localID)
	if member == nil {
		return
	}
	claimed := member.GetActiveIPs()
	expectations := m.deriveExpectedIPs(localID, member)
	if expectations == nil {
		return // the config lost this node since the check above
	}

	surplus := surplusFloatingIPs(configured, expectations, locate)
	for iface, ips := range surplus {
		m.logger.Warn("ENFORCE: releasing floating IPs this node is no longer assigned",
			"iface", iface, "count", len(ips))
		// The stored set can predate an unassign that arrived during this pass, and the
		// watcher restores from it.
		m.ForgetExpectedIPs(iface, ips)
	}

	expected := func(iface, ip string) bool {
		return slices.Contains(m.deriveExpectedIPs(localID, member)[iface], ip)
	}
	bringUp := func(iface, ip string) error {
		if !m.localIsActive(localID) {
			return errors.New("this node is no longer Active")
		}
		return network.BringIPup(iface, ip)
	}
	attempts := releaseSurplusFloatingIPs(surplus, stillHeld, expected, network.BringIPdown, bringUp)
	for _, attempt := range attempts {
		switch {
		case attempt.Kept && attempt.Err != nil:
			// It is in the expectations, so a later pass brings it up.
			m.logger.Error("ENFORCE: failed to put back a floating IP this node was given while releasing it",
				"ip", attempt.IP, "iface", attempt.Iface, "error", attempt.Err)
		case attempt.Kept:
			m.logger.Info("ENFORCE: keeping a floating IP this node was given meanwhile",
				"ip", attempt.IP, "iface", attempt.Iface)
		case attempt.Vanished:
			// Nothing to do and nothing wrong: the address left before this pass
			// reached it, which is the state the pass was trying to produce.
			m.logger.Debug("ENFORCE: unassigned floating IP had already gone",
				"ip", attempt.IP, "iface", attempt.Iface)
		case attempt.Err != nil:
			m.logger.Error("ENFORCE: failed to release unassigned floating IP",
				"ip", attempt.IP, "iface", attempt.Iface, "error", attempt.Err)
		}
	}

	// The bring-downs above went straight to the kernel, so nothing has told this
	// node's own assignment list that the addresses are gone. Without this the
	// list only ever grows: a released address is still reported as held and
	// still counted as this node's load (docs/TEST-PLAN.md defect #58).
	//
	// Only what was on it when the surplus was chosen, and is still not expected: one
	// that was added since is an address this node has just been given.
	released := releasedForBookkeeping(slices.DeleteFunc(attempts, func(a releaseAttempt) bool {
		return !slices.Contains(claimed, a.IP) || expected(a.Iface, a.IP)
	}))
	if len(released) > 0 {
		if localMember := m.members.GetMemberByID(localID); localMember != nil {
			localMember.RemoveActiveIPs(released)
			m.logger.Info("ENFORCE: dropped released floating IPs from this node's assignments",
				"count", len(released))
		}
	}
}

// reclaimUnownedFloatingIPs releases addresses this node is holding on a
// PulseHA-managed interface that neither a floating IP group nor a
// NetworkManager connection profile accounts for.
//
// Off unless pulseha.nm_address_ownership is set on this node. It exists because
// the allowlist rule PulseHA is otherwise built on — only ever touch an address
// some group names — cannot recover from its own mistakes: the moment an address
// leaves the config it falls outside every set any pass computes, which is
// docs/TEST-PLAN.md #59, #104 and #105 in three different handlers. Ownership by
// exclusion can recover from all three.
//
// The order of work is deliberate. Candidates are computed from the config and
// the inventory the pass already has, and nmcli is consulted only if that leaves
// anything to decide — so a converged node, where every address is either a
// configured floating IP or the node's own, runs no subprocesses at all.
func (m *IPMonitor) reclaimUnownedFloatingIPs(cfg *config.Config, localID string, inventory *network.IPInventory) {
	// One locked snapshot of everything this pass reads from the config, and the
	// lock is dropped before any of the slow work below — nmcli is a subprocess
	// and a bring-down is a syscall, neither of which belongs inside a lock the
	// join handler needs (#87's race, #89's discipline).
	managed, groups, protected, ok := m.reclaimInputs(cfg, localID)
	if !ok {
		return
	}

	candidates := reclaimCandidates(managed, groups, protected, inventory.AddressesOn)
	if len(candidates) == 0 {
		return
	}

	ifaces := make([]string, 0, len(managed))
	for iface := range managed {
		ifaces = append(ifaces, iface)
	}
	view, err := network.BuildNMView(ifaces)
	if err != nil {
		// No NetworkManager to ask means no way to tell a strand from a static
		// address, so the setting simply does not apply on this host. Warn rather
		// than stay silent: the operator turned something on that is not running.
		m.logger.Warn("RECLAIM: nm_address_ownership is set but NetworkManager cannot be queried; "+
			"no address will be reclaimed", "error", err, "candidates", candidates)
		return
	}

	reclaim, skipped := reclaimableIPs(candidates, view)
	for _, reason := range skipped {
		m.logger.Debug("RECLAIM: leaving an address alone", "reason", reason)
	}
	if len(reclaim) == 0 {
		return
	}

	for iface, addrs := range reclaim {
		for _, addr := range addrs {
			// Warn, not Info. This removes an address from a live interface on the
			// strength of an inference, and the line that says so is the one an
			// operator needs to find if the inference was ever wrong.
			m.logger.Warn("RECLAIM: releasing an address no group and no NetworkManager "+
				"profile accounts for", "ip", addr, "iface", iface)

			// A bare address, deliberately: the mask the kernel holds it under is
			// not knowable from the config here, and #104's EADDRNOTAVAIL is what a
			// guessed prefix produces.
			if _, err := network.BringIPdownClassified(iface, addressWithHeldPrefix(iface, addr)); err != nil {
				m.logger.Error("RECLAIM: failed to release the address", "ip", addr, "iface", iface, "error", err)
			}
		}
	}
}

// addressWithHeldPrefix returns addr with the prefix length the kernel is
// actually holding it under on iface, so the delete matches.
//
// A delete whose prefix length disagrees with the kernel's is refused with
// EADDRNOTAVAIL and the address stays up — the misclassification behind #104 —
// and this caller, unlike every other release path, has no configured entry to
// take the mask from. It has to ask the kernel. A lookup that fails falls back to
// the bare address, which netlink takes as a host route and is the one form that
// cannot be wrong about a mask it does not know.
func addressWithHeldPrefix(iface, addr string) string {
	link, err := net.InterfaceByName(iface)
	if err != nil {
		return addr
	}
	addrs, err := link.Addrs()
	if err != nil {
		return addr
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP.String() != addr {
			continue
		}
		ones, _ := ipNet.Mask.Size()
		return fmt.Sprintf("%s/%d", addr, ones)
	}
	return addr
}

// reclaimInputs copies what the reclaim pass needs out of the config under the
// config's own lock — the lock the join handler writes cfg.Nodes under.
//
// Copied rather than referenced: the maps returned outlive the critical section,
// and handing the caller a reference to a live config map is the same race with
// a longer fuse. It reports false when this node has no interface PulseHA
// manages, which is also the "nothing to do" answer.
func (m *IPMonitor) reclaimInputs(cfg *config.Config, localID string) (
	managed map[string][]string, groups map[string][]string, protected map[string]bool, ok bool) {

	cfg.Lock()
	defer cfg.Unlock()

	nodeCfg, found := cfg.Nodes[localID]
	if !found || nodeCfg == nil || len(nodeCfg.IPGroups) == 0 {
		return nil, nil, nil, false
	}

	managed = make(map[string][]string, len(nodeCfg.IPGroups))
	for iface, assigned := range nodeCfg.IPGroups {
		managed[iface] = append([]string(nil), assigned...)
	}

	groups = make(map[string][]string, len(cfg.Groups))
	for name, ips := range cfg.Groups {
		groups[name] = append([]string(nil), ips...)
	}

	endpoints := make(map[string]*nodeEndpoint, len(cfg.Nodes))
	for id, node := range cfg.Nodes {
		if node != nil {
			endpoints[id] = &nodeEndpoint{IP: node.IP}
		}
	}
	return managed, groups, reclaimProtectedSet(endpoints), true
}

// configuredGroupsFor copies every configured group under the config's own lock,
// reporting false when the config has no entry for this node.
//
// That case is left alone deliberately and the distinction matters: a node the
// config does not describe has an empty expectation set for want of
// configuration, not because it should be serving nothing, and releasing on that
// basis would tear down live traffic on a cluster mid-sync.
func (m *IPMonitor) configuredGroupsFor(cfg *config.Config, localID string) (map[string][]string, bool) {
	cfg.Lock()
	defer cfg.Unlock()

	if localNodeCfg, ok := cfg.Nodes[localID]; !ok || localNodeCfg == nil {
		return nil, false
	}

	groups := make(map[string][]string, len(cfg.Groups))
	for name, ips := range cfg.Groups {
		groups[name] = append([]string(nil), ips...)
	}
	return groups, true
}
