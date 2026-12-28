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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/network"
	"github.com/syleron/pulseha/packages/pulselock"
	"github.com/syleron/pulseha/rpc"
)

// How a node is removed (docs/adr/0009):
//
//  1. A majority of the nodes that will be left must answer, so that a cut-off minority
//     cannot vote the rest out of its cluster.
//  2. The node lets go of its addresses first, by entering maintenance.
//  3. The removal is one config change with a version, and is sent to every node at once.
//  4. Nobody places addresses for it. The coordinator finds them unserved and does that,
//     as after a drain or a failure.
//  5. The removed node is sent the same config, and leaves.

// maxRemovedNodes bounds Config.Removed. Only a node that was away for all of the later
// removals can miss one, and it is then kept as a member until it is removed again.
const maxRemovedNodes = 64

// removalDeliveryLimit bounds sending the changed config round. The broadcaster goes on
// trying a node that does not take it in time.
const removalDeliveryLimit = 8 * time.Second

// leavingClusterMessage answers a config that says this node was removed.
const leavingClusterMessage = "this node was removed from the cluster and is leaving it"

// namesRemoved reports whether cfg says id was removed. A node it also lists has joined
// again since.
func namesRemoved(cfg *config.Config, id string) bool {
	return id != "" && cfg.Nodes[id] == nil && slices.Contains(cfg.Removed, id)
}

// mergeRemoved returns the ids in either list that nodes does not have, held first. What
// was held is kept because a build without the field sends configs that lack it.
func mergeRemoved(held, incoming []string, nodes map[string]*config.Node) []string {
	var merged []string
	for _, id := range slices.Concat(held, incoming) {
		if nodes[id] == nil && !slices.Contains(merged, id) {
			merged = append(merged, id)
		}
	}
	return merged[max(0, len(merged)-maxRemovedNodes):]
}

func (s *Server) wasRemoved(id string) bool {
	if id == "" {
		return false
	}
	cfg := s.currentConfig()
	if cfg == nil {
		return false
	}
	cfg.Lock()
	defer cfg.Unlock()
	return namesRemoved(cfg, id)
}

// copyOfConfig returns a copy of the config with a node map of its own. Adding or removing
// a node is done to a copy, which then takes the config's place: the nodes are read without
// a lock in many places. The caller holds the server lock until it has.
func (s *Server) copyOfConfig() *config.Config {
	s.config.Lock()
	defer s.config.Unlock()
	next := &config.Config{Pulse: s.config.Pulse, Groups: s.config.Groups, Nodes: maps.Clone(s.config.Nodes),
		Plugins: s.config.Plugins, Removed: s.config.Removed, Stamp: s.config.Stamp}
	if next.Nodes == nil {
		next.Nodes = make(map[string]*config.Node)
	}
	return next
}

// commitNodeRemoval takes a node out of this node's config and member list. With publish
// it is a new version of the config, sent to every peer.
func (s *Server) commitNodeRemoval(id string, publish bool) error {
	if err := func() error {
		s.Lock()
		defer s.Unlock()
		next := s.copyOfConfig()
		if next.Nodes[id] == nil {
			return fmt.Errorf("node not found with ID: %s", id)
		}
		delete(next.Nodes, id)
		next.Removed = mergeRemoved(next.Removed, []string{id}, next.Nodes)
		if err := next.Save(); err != nil {
			return fmt.Errorf("failed to save config: %w", err)
		}
		s.config = next
		if publish {
			s.markConfigDirty()
		}
		return nil
	}(); err != nil {
		return err
	}
	s.memberList.UpdateConfig(s.currentConfig())
	s.memberList.ForgetMember(id)
	return nil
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
func (s *Server) Remove(ctx context.Context, req *rpc.RemoveRequest) (*rpc.RemoveResponse, error) {
	s.logger.Infof("Received remove request for node ID: %s", req.NodeId)
	cfg := s.currentConfig()
	switch {
	case req.NodeId == "":
		return &rpc.RemoveResponse{Success: false, Message: "node_id is required"}, nil
	case req.NodeId == cfg.Pulse.LocalNode:
		return &rpc.RemoveResponse{Success: false, Message: "a node does not remove itself; it leaves"}, nil
	case s.wasRemoved(req.NodeId):
		return &rpc.RemoveResponse{Success: true, Message: fmt.Sprintf("Node %s is already removed", req.NodeId)}, nil
	}
	if err := s.commitNodeRemoval(req.NodeId, false); err != nil {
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
	if s.wasRemoved(id) {
		return &rpc.CoordinateRemovalResponse{Success: true, Message: fmt.Sprintf("Node %s is already removed", id)}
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

	drained := false
	if up != nil && drain && !leaving.IsWitness() {
		if err := s.drainForRemoval(ctx, id, up); err != nil {
			if !force {
				return refuse("not removed: %v. To remove the node anyway, use --force", err)
			}
			s.logger.Warn("Removing a node that was not taken out of service first", "node_id", id, "error", err)
		}
		drained = true
		// It published its maintenance as a new version, which the removal goes on top of.
		if err := s.awaitConfigCurrent(ctx); err != nil {
			return refuse("%v; the node is in maintenance", err)
		}
	}

	// This node may be handing out addresses as the coordinator, and to the node that goes.
	if err := s.memberList.AwaitPlacement(ctx); err != nil {
		return refuse("addresses are still being placed: %v", err)
	}
	if err := s.commitNodeRemoval(id, true); err != nil {
		if drained {
			return refuse("%v; the node is in maintenance", err)
		}
		return refuse("%v", err)
	}
	s.logger.Info("Node removed from the config; telling every node", "node_id", id, "version", s.loadConfigStamp().version)

	told := reachable
	if up != nil {
		told = maps.Clone(reachable)
		told[id] = leaving
	}
	took, left := s.deliverRemoval(ctx, id, told)
	s.forgetPeer(id)

	// A vote is for one epoch and one set of voters, so the next one needs a new epoch.
	states := getStatusMap()
	for member, m := range s.memberList.MembersSnapshot() {
		states[member] = m.GetStatus()
	}
	_ = s.broadcastNextEpoch(states)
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
			message += "; it did not answer, so it still holds the old config. Run `pulsectl cluster leave` on it, or reset it, before it is used again"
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

// drainForRemoval puts the node into maintenance, which makes it let go of its addresses.
// up is how it answered.
func (s *Server) drainForRemoval(ctx context.Context, id string, up *rpc.HealthCheckResponse) error {
	if err := s.strangerAt(s.currentConfig(), id, up, nil, nil); err != nil {
		return nil // another machine; whyNotRemove has asked about its addresses
	}
	if !up.Success {
		return fmt.Errorf("the node is running but does not answer as a member (%s), so it cannot be told to release its floating IPs", up.Message)
	}
	resp, err := s.SetMaintenance(ctx, &rpc.SetMaintenanceRequest{NodeId: id, Enable: true})
	if err != nil {
		return err
	}
	if !resp.Success {
		return errors.New(resp.Message)
	}
	return nil
}

// deliverRemoval sends this node's config, which no longer has id, to nodes, all at once.
// It returns the ones that took it, and whether the removed node said it is leaving.
func (s *Server) deliverRemoval(ctx context.Context, id string, nodes map[string]*config.Node) (took map[string]bool, left bool) {
	s.RLock()
	localID := s.config.Pulse.LocalNode
	payload, err := buildFullConfigPayload(s.config, s.memberStatesForBroadcast(), s.clusterEpoch, s.leaderID, localID, s.loadConfigStamp())
	s.RUnlock()
	took = make(map[string]bool)
	if err != nil {
		s.logger.Error("Could not build the config to send after a removal", "error", err)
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
func (s *Server) askToBeRemoved(localID string, peers map[string]*config.Node) error {
	err := errors.New("no peers available to coordinate removal")
	for _, id := range slices.Sorted(maps.Keys(peers)) {
		if peers[id] == nil {
			continue
		}
		s.logger.Info("Requesting cluster-coordinated removal", "coordinator", id)
		c, dialErr := s.getPeerClient(id, peers[id])
		if dialErr != nil {
			err = dialErr
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), peerRoleProbeTimeout+removalDeliveryLimit+10*time.Second)
		resp, rpcErr := c.Server().CoordinateRemoval(ctx, &rpc.CoordinateRemovalRequest{NodeId: localID})
		cancel()
		if rpcErr == nil && resp.Success {
			s.logger.Info("Cluster-coordinated removal successful", "coordinator", id, "updated_nodes", resp.UpdatedNodes)
			return nil
		}
		if rpcErr == nil {
			rpcErr = fmt.Errorf("removal rejected: %s", resp.Message)
		}
		// The peer that removed this node may have told it so before it could answer.
		if s.currentConfig().Pulse.LocalNode == "" {
			return nil
		}
		s.logger.Warn("Failed to coordinate removal with peer", "peer", id, "error", rpcErr)
		err = rpcErr
	}
	return err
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
	s.memberList.Clear()

	// The locks cover the assignments and not the file write, which would
	// stall everything else on this daemon.
	s.Lock()
	s.config.Lock()
	s.config.Nodes = make(map[string]*config.Node)
	s.config.Groups = make(map[string][]string)
	s.config.Removed = nil
	s.config.Pulse.LocalNode = ""
	s.config.Pulse.ClusterToken = ""
	s.config.Unlock()
	serving := s.grpcServer
	s.grpcServer, s.grpcServerTLS = nil, false
	s.Unlock()
	if err := s.config.Save(); err != nil {
		s.logger.Warn("Failed to save config after leave", "error", err)
	}
	s.closePeerClients()
	if serving != nil {
		serving.GracefulStop()
	}
	s.logger.Info("Left the cluster")
}
