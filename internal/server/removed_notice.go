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
	"strconv"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/syleron/pulseha/internal/clustertls"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

// A node that was down, cut off or frozen when it was removed was not told, and still has
// its floating IPs up if it was serving. The nodes that are left do not call it any more, so
// it finds out when it calls one of them: every call says who makes it, and a node that was
// removed is refused with a detail that says so. It then leaves. See docs/adr/0009.
//
// This works with tls_mode=required, where nothing the other nodes send reaches it and
// nothing it sends is accepted: the refusal is an answer on a connection it opened itself, to
// a node whose certificate it knows.

const (
	callerIDKey     = "pulseha-node"
	callerChangeKey = "pulseha-change" // config.RemovedNode.Change, as the caller holds it for itself
)

// changeOf returns how many times id was removed and joined again, as far as cfg knows.
func changeOf(removed []config.RemovedNode, id string) int {
	for _, r := range removed {
		if r.ID == id {
			return r.Change
		}
	}
	return 0
}

// isRemoval reports whether change is a removal, not a join after one.
func isRemoval(change int) bool { return change%2 == 1 }

// asThisNode puts this node's id on the calls to a peer, and has this node leave if the peer
// answers that it was removed. snapshot is where to read the config, because a call can be
// made with the member list locked.
func (s *Server) asThisNode(snapshot clustertls.Snapshot) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn,
		invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {

		id, change := "", 0
		if cfg := snapshot(); cfg != nil {
			id, _ = cfg.GetLocalNodeUUID()
			change = changeOf(cfg.Removed, id)
		}
		if id != "" {
			ctx = metadata.AppendToOutgoingContext(ctx, callerIDKey, id, callerChangeKey, strconv.Itoa(change))
		}
		err := invoke(ctx, method, req, reply, cc, opts...)
		if notice := removalNotice(err); notice != nil && notice.NodeId == id {
			s.leaveSoon(id, int(notice.Change), "a node of the cluster refused this one")
		}
		return err
	}
}

// removalNotice returns what a refusal says about the caller's removal, nil if nothing.
func removalNotice(err error) *rpc.NodeRemoved {
	if status.Code(err) != codes.PermissionDenied {
		return nil
	}
	for _, detail := range status.Convert(err).Details() {
		if notice, ok := detail.(*rpc.NodeRemoved); ok {
			return notice
		}
	}
	return nil
}

// refuseRemoved refuses a call from a node that was removed, and tells it so. One that has
// joined again presents a higher count than the removal this node knows of.
func (s *Server) refuseRemoved(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	ids, changes := md.Get(callerIDKey), md.Get(callerChangeKey)
	cfg := s.clusterSnapshot()()
	if info.FullMethod == joinMethod || len(ids) != 1 || len(changes) != 1 || cfg == nil {
		return handler(ctx, req)
	}
	held := changeOf(cfg.Removed, ids[0])
	presented, err := strconv.Atoi(changes[0])
	if err != nil || !isRemoval(held) || presented >= held {
		return handler(ctx, req)
	}
	s.logger.Debug("Refusing a node that was removed from the cluster", "node_id", ids[0], "method", info.FullMethod)
	refusal := status.New(codes.PermissionDenied, "the caller was removed from this cluster")
	if named, err := refusal.WithDetails(&rpc.NodeRemoved{NodeId: ids[0], Change: int32(held)}); err == nil {
		refusal = named
	}
	return nil, refusal.Err()
}

// leaveSoon leaves the cluster if change is a removal of id, this node, that it has not heard
// of. It does not hold up the caller, which leaveCluster may have to wait for.
func (s *Server) leaveSoon(id string, change int, why string) {
	if !isRemoval(change) || !s.leaving.CompareAndSwap(false, true) {
		return
	}
	s.asyncReconfigures.Add(1)
	go func() {
		defer s.asyncReconfigures.Done()
		defer s.leaving.Store(false)
		// It may have left, and joined again, since the call was made.
		if cfg := s.currentConfig(); cfg.Pulse.LocalNode != id || change <= changeOf(cfg.Removed, id) {
			return
		}
		s.logger.Warn("This node was removed from the cluster; leaving it", "node_id", id, "reason", why)
		s.leaveCluster()
	}()
}
