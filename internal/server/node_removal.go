// PulseHA - HA Cluster Daemon
// Copyright (C) 2017-2021  Andrew Zak <andrew@linux.com>
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published
// by the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/syleron/pulseha/internal/client"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/network"
	"github.com/syleron/pulseha/packages/pulselock"
	"github.com/syleron/pulseha/packages/utils"
	"github.com/syleron/pulseha/rpc"
)

// How a node is removed (docs/adr/0009):
//
//  1. A majority of the nodes that will be left must answer, so that a cut-off minority
//     cannot vote the rest out of its cluster.
//  2. The node lets go of its addresses first, by entering maintenance.
//  3. The newest config any of them holds is fetched, so that the removal goes on top of a
//     change that was made on another node a moment ago.
//  4. The removal is one config change with a version, and is sent to every node at once.
//  5. Nobody places addresses for it. The coordinator finds them unserved and does that,
//     as after a drain or a failure.
//  6. The removed node is sent the same config, and leaves. One that cannot be reached is
//     told when it calls a node that is left. See removed_notice.go.

// maxRemovedNodes bounds Config.Removed. Only a node that was away for all of the later
// changes can miss one, and it then keeps the node as a member until it is removed again.
const maxRemovedNodes = 64

// removalDeliveryLimit bounds sending the changed config round. The broadcaster goes on
// trying a member that does not take it in time, but not the node that was removed.
const removalDeliveryLimit = 8 * time.Second

// leavingClusterMessage answers a config that says this node was removed.
const leavingClusterMessage = "this node was removed from the cluster and is leaving it"

// recordChange returns removed with a removal or a join of id on top of what is known of it.
func recordChange(removed []config.RemovedNode, id string, removal bool) []config.RemovedNode {
	change := changeOf(removed, id) + 1
	if isRemoval(change) != removal {
		change++
	}
	return mergeRemoved(removed, []config.RemovedNode{{ID: id, Change: change}})
}

// mergeRemoved returns what either list knows, latest last. What was held is kept because a
// build without the field sends configs that lack it.
func mergeRemoved(held, incoming []config.RemovedNode) []config.RemovedNode {
	merged := slices.Clone(held)
	for _, r := range incoming {
		if r.ID == "" || r.Change <= changeOf(merged, r.ID) {
			continue
		}
		merged = slices.DeleteFunc(merged, func(old config.RemovedNode) bool { return old.ID == r.ID })
		merged = append(merged, r)
	}
	return merged[max(0, len(merged)-maxRemovedNodes):]
}

// removedAt returns the count of id's removal, 0 if it is not removed.
func (s *Server) removedAt(id string) int {
	cfg := s.currentConfig()
	if cfg == nil || id == "" {
		return 0
	}
	if change := changeOf(cfg.Removed, id); isRemoval(change) {
		return change
	}
	return 0
}

// commitNodeRemoval takes a node out of this node's config and member list, as a new version
// that goes to every peer. It returns the config as it is sent: this node can be told to leave
// as well, and then no longer has it.
//
// The change is made to a copy, which then takes the config's place, because the nodes are read
// without a lock in many places. HandleNodeJoin and leaveCluster do the same.
func (s *Server) commitNodeRemoval(id string) (payload []byte, err error) {
	// Before the server lock: the member list has locks of its own.
	states := s.memberStatesForBroadcast()
	delete(states, id)
	if err := func() error {
		s.Lock()
		defer s.Unlock()
		next := s.config.Clone()
		if next.Nodes[id] == nil {
			return fmt.Errorf("node not found with ID: %s", id)
		}
		delete(next.Nodes, id)
		next.Removed = recordChange(next.Removed, id, true)
		if err := next.Save(); err != nil {
			return fmt.Errorf("failed to save config: %w", err)
		}
		s.config = next
		s.markConfigDirty()
		payload, err = buildFullConfigPayload(next, states, s.clusterEpoch, s.leaderID, next.Pulse.LocalNode, s.loadConfigStamp())
		if err != nil { // the change is made, and the broadcaster sends it as well
			s.logger.Error("Could not build the config to send after a removal", "error", err)
		}
		return nil
	}(); err != nil {
		return nil, err
	}
	s.memberList.UpdateConfig(s.currentConfig())
	s.memberList.ForgetMember(id)
	return payload, nil
}

// forgetPeer drops what is kept about a node that is no longer a member: its connection,
// and its say in which config the cluster agrees on.
func (s *Server) forgetPeer(id string) {
	s.peerHashMu.Lock()
	delete(s.peerHashes, id)
	s.peerHashMu.Unlock()

	s.clientMutex.Lock()
	defer s.clientMutex.Unlock()
	if c := s.peerClients[id]; c != nil {
		c.Close()
	}
	delete(s.peerClients, id)
}

// Remove takes a node out of this node's config when a build that sends removals this way
// asks for it. Its addresses are not placed here; see the top of this file.
//
// That build changes its own config without a version, so this node publishes the change. One
// that was made here without a version could be undone by the next config from elsewhere, or
// undo that one.
func (s *Server) Remove(ctx context.Context, req *rpc.RemoveRequest) (*rpc.RemoveResponse, error) {
	s.logger.Infof("Received remove request for node ID: %s", req.NodeId)
	cfg := s.currentConfig()
	switch {
	case req.NodeId == "":
		return &rpc.RemoveResponse{Success: false, Message: "node_id is required"}, nil
	case req.NodeId == cfg.Pulse.LocalNode:
		return &rpc.RemoveResponse{Success: false, Message: "a node does not remove itself; it leaves"}, nil
	case s.removedAt(req.NodeId) > 0:
		return &rpc.RemoveResponse{Success: true, Message: fmt.Sprintf("Node %s is already removed", req.NodeId)}, nil
	}
	if _, err := s.commitNodeRemoval(req.NodeId); err != nil {
		s.logger.Error("Failed to remove node", "node_id", req.NodeId, "error", err)
		return &rpc.RemoveResponse{Success: false, Message: err.Error()}, nil
	}
	s.forgetPeer(req.NodeId)
	return &rpc.RemoveResponse{Success: true, Message: fmt.Sprintf("Successfully removed node %s from the cluster", req.NodeId)}, nil
}

// CoordinateRemoval removes the node that asks, which is leaving. It is not drained first:
// it drops its addresses as soon as it has the answer, before anyone places them.
func (s *Server) CoordinateRemoval(ctx context.Context, req *rpc.CoordinateRemovalRequest) (*rpc.CoordinateRemovalResponse, error) {
	s.logger.Info("Received coordinated removal request", "node_id", req.NodeId)
	if req.NodeId == "" {
		return &rpc.CoordinateRemovalResponse{Success: false, Message: "node_id is required"}, nil
	}
	return s.removeNode(ctx, req.NodeId, false, false), nil
}

// removeNode removes a node other than this one from the cluster. With drain it is taken
// out of service first, and one that cannot be is only removed with force.
func (s *Server) removeNode(ctx context.Context, id string, drain, force bool) *rpc.CoordinateRemovalResponse {
	refuse := func(format string, args ...any) *rpc.CoordinateRemovalResponse {
		message := fmt.Sprintf(format, args...)
		s.logger.Warn("Node not removed", "node_id", id, "reason", message)
		return &rpc.CoordinateRemovalResponse{Success: false, Message: message}
	}
	// See AddIPToGroup for the gate (#123).
	if err := s.awaitConfigCurrent(ctx); err != nil {
		return refuse("%v", err)
	}
	already := func() *rpc.CoordinateRemovalResponse {
		return &rpc.CoordinateRemovalResponse{Success: true, Message: fmt.Sprintf("Node %s is already removed", id)}
	}
	if s.removedAt(id) > 0 {
		return already()
	}
	cfg := s.currentConfig()
	cfg.Lock()
	nodes := maps.Clone(cfg.Nodes)
	cfg.Unlock()
	localID := cfg.Pulse.LocalNode
	leaving := nodes[id]
	if leaving == nil {
		return refuse("Node not found with ID: %s", id)
	}
	if id == localID {
		return refuse("a node does not remove itself; use cluster leave")
	}

	// The Witness holds the config, so it is told, but it is not counted (ADR-0008).
	peers := maps.Clone(nodes)
	delete(peers, id)
	delete(peers, localID)
	remaining := config.CountedNodeCount(nodes)
	if !leaving.IsWitness() {
		remaining--
	}
	required := remaining/2 + 1
	reachable, up := s.askForRemoval(ctx, cfg, peers, id, leaving)
	answered := 0
	for peer := range reachable {
		if !peers[peer].IsWitness() {
			answered++
		}
	}
	if !nodes[localID].IsWitness() {
		answered++
	}
	if answered < required {
		return refuse("Quorum not met: only %d of %d required nodes can be reached", answered, required)
	}

	// A daemon that is stopped or stuck keeps its addresses up, and the others would bring
	// them up too. It is not the same as a node that is down: the machine takes connections.
	if up == nil && drain && !force && !leaving.IsWitness() && s.isStuck(ctx, cfg, leaving) {
		return refuse("not removed: the node is running but does not answer, so its floating IPs may still be up. " +
			"Stop PulseHA on it first, or use --force")
	}

	told := maps.Clone(reachable)
	if up != nil {
		told[id] = leaving
	}
	drained := false
	giveUp := func(why error) *rpc.CoordinateRemovalResponse {
		if s.removedAt(id) > 0 { // on another node, meanwhile
			return already()
		}
		if !drained {
			return refuse("%v", why)
		}
		// It has kept that to itself so far.
		stays, err := s.SetMaintenance(context.WithoutCancel(ctx), &rpc.SetMaintenanceRequest{NodeId: id, Enable: true})
		if err != nil || !stays.Success {
			s.logger.Warn("Could not have the node publish that it is in maintenance", "node_id", id, "response", stays, "error", err)
		}
		return refuse("%v; the node is in maintenance", why)
	}
	if up != nil && drain && !leaving.IsWitness() {
		// A node on an older build publishes its maintenance, on top of what this node sends it.
		s.adoptNewestConfig(told)
		if err := s.drainForRemoval(ctx, id, up); err == nil {
			drained = up.Success
		} else if !force {
			return refuse("not removed: %v. To remove the node anyway, use --force", err)
		} else {
			s.logger.Warn("Removing a node that was not taken out of service first", "node_id", id, "error", err)
		}
	}

	// This node may be handing out addresses as the coordinator, and to the node that goes.
	if err := s.awaitConfigCurrent(ctx); err != nil {
		return giveUp(err)
	}
	// The last thing before the change: what is not in this node's config by now is lost to
	// the version that the removal gets.
	s.adoptNewestConfig(told)
	payload, err := s.commitNodeRemoval(id)
	if err != nil {
		return giveUp(err)
	}
	s.logger.Info("Node removed from the config; telling every node", "node_id", id, "version", s.loadConfigStamp().version)

	took, left := s.deliverRemoval(ctx, id, payload, told)
	s.forgetPeer(id)

	// A vote is for one epoch and one set of voters, so the next one needs a new epoch.
	states := getStatusMap()
	for member, m := range s.memberList.MembersSnapshot() {
		states[member] = m.GetStatus()
	}
	_ = s.broadcastObservedNextEpoch(states)
	putStatusMap(states)

	var missed []string
	for peer := range peers {
		if !took[peer] {
			missed = append(missed, peer)
		}
	}
	slices.Sort(missed)
	message := fmt.Sprintf("Node %s removed from the cluster", id)
	if len(missed) > 0 {
		message += fmt.Sprintf("; not reached yet, and told when they answer: %s", strings.Join(missed, ", "))
	}
	if drain && !left {
		if up == nil {
			message += "; it did not answer. It leaves by itself when it next reaches a node of the cluster. " +
				"If it runs an older build, run `pulsectl cluster leave` on it before it is used again"
		} else {
			message += "; it was not able to leave by itself. Run `pulsectl cluster leave` on it, or reset it"
		}
	}
	return &rpc.CoordinateRemovalResponse{Success: true, Message: message,
		UpdatedNodes: int32(len(took) + 1), FailedNodes: missed}
}

// askForRemoval asks every peer, and the node to be removed, for its health. It returns
// the peers that answered as members of this cluster, and the answer of the node that is
// to go, nil if none came. The connections it opens are the ones used afterwards: once the
// node is out of the config, its certificate is no longer accepted for a new one.
func (s *Server) askForRemoval(ctx context.Context, cfg *config.Config, peers map[string]*config.Node,
	id string, leaving *config.Node) (reachable map[string]*config.Node, up *rpc.HealthCheckResponse) {

	reachable = make(map[string]*config.Node)
	var mu pulselock.Mutex
	var asked sync.WaitGroup
	ask := func(peer string, node *config.Node) {
		asked.Go(func() {
			c, err := s.getPeerClient(peer, node)
			if err != nil {
				return
			}
			reply, err := s.askPeerHealth(ctx, c, cfg)
			if err != nil || reply == nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if peer == id {
				up = reply
			} else if reply.Success {
				reachable[peer] = node
			}
		})
	}
	for peer, node := range peers {
		if node != nil {
			ask(peer, node)
		}
	}
	ask(id, leaving)
	asked.Wait()
	return reachable, up
}

// isStuck reports whether a daemon at node's address takes connections and says nothing on
// them. It gets a connection of its own: one that failed before does not try again for a
// while, and that looks like a node that is down.
func (s *Server) isStuck(ctx context.Context, cfg *config.Config, node *config.Node) bool {
	probe, err := net.DialTimeout("tcp", net.JoinHostPort(utils.SanitizeIPv6(node.IP), node.Port), incumbentDialTimeout)
	if err != nil {
		return false
	}
	_ = probe.Close()
	c, err := client.New()
	if err != nil {
		return false
	}
	defer c.Close()
	if err := s.dialPeer(c, node.IP, node.Port); err != nil {
		return false
	}
	_, err = s.askPeerHealth(ctx, c, cfg)
	return status.Code(err) == codes.DeadlineExceeded
}

// adoptNewestConfig takes over the newest config that nodes hold, if it is newer than this
// node's. A node that does not give its config is left out: this is to not lose a change, and
// a removal does not wait for every node.
func (s *Server) adoptNewestConfig(nodes map[string]*config.Node) {
	newest := fetchedConfig{stamp: s.loadConfigStamp()}
	for _, got := range s.fetchConfigs(nodes) {
		if got.err != nil {
			s.logger.Warn("Could not see whether a node holds a newer config", "node", got.from, "error", got.err)
		} else if !got.stamp.isEmpty() && configIsNewer(got.stamp, newest.stamp) {
			newest = got
		}
	}
	if newest.payload == nil {
		return
	}
	if err := s.applyPulledConfig(newest.from, newest.payload); err != nil {
		s.logger.Warn("Could not take over a newer config", "node", newest.from, "version", newest.stamp.version, "error", err)
	}
}

// drainForRemoval puts the node into maintenance, which makes it let go of its addresses.
// up is how it answered.
func (s *Server) drainForRemoval(ctx context.Context, id string, up *rpc.HealthCheckResponse) error {
	if err := s.strangerAt(s.currentConfig(), id, up, nil, nil); err != nil {
		return nil // another machine; whyNotRemove has asked about its addresses
	}
	if !up.Success {
		return fmt.Errorf("the node is running but does not answer as a member (%s), so it cannot be told to release its floating IPs", up.Message)
	}
	resp, err := s.SetMaintenance(ctx, &rpc.SetMaintenanceRequest{NodeId: id, Enable: true, Leaving: true})
	if err != nil {
		return err
	}
	if !resp.Success {
		return errors.New(resp.Message)
	}
	return nil
}

// deliverRemoval sends payload, the config that no longer has id, to nodes, all at once.
// It returns the ones that took it, and whether the removed node said it is leaving.
func (s *Server) deliverRemoval(ctx context.Context, id string, payload []byte, nodes map[string]*config.Node) (took map[string]bool, left bool) {
	took = make(map[string]bool)
	if payload == nil {
		return took, false
	}
	// Not the caller's: the removal is made, and giving up now would only delay it elsewhere.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removalDeliveryLimit)
	defer cancel()
	var mu pulselock.Mutex
	var sent sync.WaitGroup
	for peer, node := range nodes {
		sent.Go(func() {
			c, err := s.getPeerClient(peer, node)
			if err != nil {
				s.logger.Warn("Could not tell a node about a removal", "node", peer, "error", err)
				return
			}
			resp, err := c.Server().ConfigSync(ctx, &rpc.ConfigSyncRequest{Config: payload})
			if err != nil || !resp.Success {
				s.logger.Warn("A node did not take the config after a removal", "node", peer, "response", resp, "error", err)
				return
			}
			if peer == id {
				mu.Lock()
				defer mu.Unlock()
				left = resp.Message == leavingClusterMessage
				return
			}
			// A build that does not know Config.Removed has kept the node. One that does
			// answers that it is gone already.
			gone, err := c.Server().Remove(ctx, &rpc.RemoveRequest{NodeId: id})
			if err != nil || !gone.Success {
				s.logger.Warn("A node did not remove the node", "node", peer, "response", gone, "error", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			took[peer] = true
		})
	}
	sent.Wait()
	return took, left
}

// leaveAsLocalNode takes this node out of the cluster: a peer removes it, and then it
// drops its addresses and its cluster config.
func (s *Server) leaveAsLocalNode() (*rpc.LeaveResponse, error) {
	s.logger.Info("Leaving cluster as local node")
	cfg := s.currentConfig()
	cfg.Lock()
	peers := maps.Clone(cfg.Nodes)
	cfg.Unlock()
	delete(peers, cfg.Pulse.LocalNode)
	if len(peers) == 0 {
		s.logger.Info("Last node in cluster - no coordination needed")
	} else if err := s.askToBeRemoved(cfg.Pulse.LocalNode, peers); err != nil {
		return &rpc.LeaveResponse{Success: false, Message: fmt.Sprintf("Failed to coordinate cluster removal: %v", err)}, nil
	}
	s.leaveCluster()
	return &rpc.LeaveResponse{Success: true, Message: "Successfully left the cluster"}, nil
}

// askToBeRemoved asks the peers in turn to remove this node, until one has.
//
// If they are all gone, or do not accept this node as a member, there is nobody left to ask
// and it returns nil: it was removed before, or its peer left at the same moment.
func (s *Server) askToBeRemoved(localID string, peers map[string]*config.Node) error {
	err := errors.New("no peers available to coordinate removal")
	refused, other := false, false
	for _, id := range slices.Sorted(maps.Keys(peers)) {
		if peers[id] == nil {
			continue
		}
		s.logger.Info("Requesting cluster-coordinated removal", "coordinator", id)
		resp, rpcErr := s.askPeerToRemove(id, peers[id], localID)
		if rpcErr == nil && resp.Success {
			s.logger.Info("Cluster-coordinated removal successful", "coordinator", id, "updated_nodes", resp.UpdatedNodes)
			return nil
		}
		if rpcErr == nil {
			rpcErr = fmt.Errorf("removal rejected: %s", resp.Message)
		}
		if removalNotice(rpcErr) != nil {
			return nil
		}
		s.logger.Warn("Failed to coordinate removal with peer", "peer", id, "error", rpcErr)
		err = rpcErr
		if s.currentConfig().Nodes[id] == nil {
			// It has left as well, or this node has, told by that peer before it could
			// answer. What it answers does not matter.
			continue
		}
		if status.Code(rpcErr) == codes.PermissionDenied {
			refused = true
		} else {
			other = true
		}
	}
	if alone := !refused && !other; alone && len(s.currentConfig().Nodes) <= 1 {
		return nil
	}
	if refused && !other {
		s.logger.Warn("No node of the cluster accepts this one as a member; leaving without them. "+
			"If they still list it, run `pulsectl node remove` there", "error", err)
		return nil
	}
	return err
}

// askPeerToRemove asks one peer. The connection is not one of those that are kept: those are
// closed when the peer is removed itself, which would end this call without an answer.
func (s *Server) askPeerToRemove(id string, peer *config.Node, localID string) (*rpc.CoordinateRemovalResponse, error) {
	c, err := client.New()
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if err := s.dialPeer(c, peer.IP, peer.Port); err != nil {
		return nil, fmt.Errorf("could not connect to %s: %w", id, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), peerRoleProbeTimeout+configPullTimeout+removalDeliveryLimit+10*time.Second)
	defer cancel()
	return c.Server().CoordinateRemoval(ctx, &rpc.CoordinateRemovalRequest{NodeId: localID})
}

// leaveCluster drops this node's floating IPs and its cluster config, and stops serving
// the cluster. The command socket stays, so the node can join or create a cluster again.
//
// It can be called twice at once: by the command, and by the config that a peer sends when
// it has removed this node. The second finds nothing left to do.
func (s *Server) leaveCluster() {
	// The reconfigure a config starts would put back the listener and the health checks.
	s.reconfigureMu.Lock()
	defer s.reconfigureMu.Unlock()
	// Peers can still call until the listener is stopped, below. What they give this node
	// now, an address or a member, would outlast the cluster here.
	s.dropping.Store(true)
	defer s.dropping.Store(false)

	s.RLock()
	in := s.config.Pulse.LocalNode != ""
	carried := make(map[string][]string)
	if node := s.config.Nodes[s.config.Pulse.LocalNode]; node != nil {
		for iface, groups := range node.IPGroups {
			for _, group := range groups {
				carried[iface] = append(carried[iface], s.config.Groups[group]...)
			}
		}
	}
	s.RUnlock()
	if !in {
		return
	}

	if s.healthCheck != nil {
		s.healthCheck.Stop()
	}
	if s.ipMonitor != nil {
		s.ipMonitor.Stop()
	}
	// What it was still sharing out as the coordinator would come up after the drop below.
	_ = s.memberList.AwaitPlacement(context.Background())
	release := s.releaseIP
	if release == nil {
		release = network.BringIPdown
	}
	for iface, ips := range carried {
		for _, ip := range ips {
			_ = release(iface, ip)
		}
	}

	// Another config is put in place, and the one in use is not emptied: what others are
	// reading it for, without the lock, would end the daemon.
	s.Lock()
	next := s.config.Clone()
	left := next.Pulse.LocalNode
	s.leftAs.Store(&left)
	next.Nodes, next.Groups, next.Removed = make(map[string]*config.Node), make(map[string][]string), nil
	next.AssignmentChanges = nil
	next.Pulse.LocalNode, next.Pulse.ClusterToken = "", ""
	s.config = next
	serving := s.grpcServer
	s.grpcServer, s.grpcServerTLS = nil, false
	s.Unlock()
	// After the config is replaced, for clearMembersIfLeft.
	s.memberList.UpdateConfig(next)
	s.memberList.Clear()
	// Not under the lock: the file write would stall everything else on this daemon.
	if err := next.Save(); err != nil {
		s.logger.Warn("Failed to save config after leave", "error", err)
	}
	s.closePeerClients()
	if serving != nil {
		s.stopServing(serving, leaveServingLimit)
	}
	// One that was coming up when this began, and got there after the drop above.
	for iface, ips := range carried {
		for _, ip := range stillUp(iface, ips) {
			s.logger.Warn("A floating IP came up while leaving; releasing it", "iface", iface, "ip", ip)
			_ = release(iface, ip)
		}
	}
	s.logger.Info("Left the cluster")
}

// stillUp returns which of ips are up on iface.
func stillUp(iface string, ips []string) (up []string) {
	inventory, err := network.BuildIPInventory()
	if err != nil {
		return nil // no netlink, and so nothing that could release them either
	}
	heldOn := ipInventoryLookup(inventory)
	for _, ip := range ips {
		if held, on := heldOn(ip); held && on == iface {
			up = append(up, ip)
		}
	}
	return up
}

// leaveServingLimit is how long a node that leaves waits for the calls it is answering.
var leaveServingLimit = 5 * time.Second

// stopServing stops a listener. The calls in progress are waited for up to limit, and then
// cut off. Without a limit a call that waits for the caller of this, such as a join while this
// node is told to join as well, would keep both waiting for good.
func (s *Server) stopServing(srv *grpc.Server, limit time.Duration) {
	done := make(chan struct{})
	go func() {
		srv.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-time.After(limit):
	}
	s.logger.Warn("Calls from other nodes did not finish; cutting them off", "after", limit)
	// Not waited for: GracefulStop keeps the server's lock while it waits for a call whose
	// caller has gone, and Stop needs that lock.
	go srv.Stop()
	select {
	case <-done:
	case <-time.After(time.Second):
	}
}

// clearMembersIfLeft empties the member list if this node has left. It is for what fills the
// list from a config it took a moment ago: leaveCluster replaces the config and then clears the
// list, so either it clears what was added, or this sees that the node has left.
func (s *Server) clearMembersIfLeft() {
	if cfg := s.currentConfig(); s.leftAs.Load() != nil && cfg.Pulse.LocalNode == "" && len(cfg.Nodes) == 0 {
		s.memberList.UpdateConfig(cfg)
		s.memberList.Clear()
	}
}
