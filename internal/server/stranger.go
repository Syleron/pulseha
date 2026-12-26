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
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/syleron/pulseha/internal/clustertls"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/network"
	"github.com/syleron/pulseha/packages/pulselock"
	"github.com/syleron/pulseha/rpc"
)

// addressProbeWorkers is how many addresses are asked about at once before a
// promotion past a stranger. A free address costs the probe its full second, so
// asking in turn would hold a 200-address group dark for over three minutes.
const addressProbeWorkers = 32

// errFloatingIPAnswered is clusterAddressHeldElsewhere's positive answer.
var errFloatingIPAnswered = errors.New("a floating IP is still answered for")

// strangerAt reports why the daemon answering at member id's address is not that
// member but a node from another cluster, or nil when that is not established.
//
// It exists for a machine that was reset, or whose address was reused, while the
// config here still lists the member. Promotion safety reads "something answers
// there and will not confirm a release" as a live incumbent, which is right for a
// wedged or diverged member and wrong for a stranger: a stranger never confirms,
// so the cluster could not elect for as long as it ran.
//
// The proof has to be identity, never the mismatch alone. A member that missed a
// token rotation, or that removed this node while it was away, refuses in just
// the same way and may be the Active. So a refusal counts only when it comes with
// a node id other than the one the config lists here, or from a certificate no
// member holds. A build too old to send the id proves nothing, and blocks the
// promotion as it always has.
func (s *Server) strangerAt(cfg *config.Config, id string, reply *rpc.HealthCheckResponse, err error,
	unnamed *atomic.Bool) error {

	if err != nil {
		if unnamed != nil && unnamed.Load() {
			return fmt.Errorf("the node at %s's address holds a certificate this cluster does not name", id)
		}
		refusal := status.Convert(err)
		if refusal.Code() != codes.PermissionDenied {
			return nil
		}
		for _, detail := range refusal.Details() {
			if from, ok := detail.(*rpc.HealthCheckResponse); ok && from.NodeId != "" && from.NodeId != id {
				return fmt.Errorf("%s's address answers as node %s, whose cluster does not name this node",
					id, from.NodeId)
			}
		}
		return nil
	}

	if reply == nil || reply.Success || reply.NodeId == "" || reply.NodeId == id {
		return nil
	}
	if reply.ClusterToken == "" || tokensEqual(reply.ClusterToken, cfg.Pulse.ClusterToken) ||
		s.memberList.IsRetiredClusterToken(reply.ClusterToken, time.Now()) {
		return nil
	}
	return fmt.Errorf("%s's address answers as node %s in a different cluster", id, reply.NodeId)
}

// configFromAnotherCluster reports whether a full config payload belongs to a
// cluster this node is not in. It is the receiving half of the same situation:
// the old cluster still lists this machine's address, so it goes on sending its
// config there. Adopting it hands a node that was deliberately reset the old
// cluster's token and members, and leaves the two half-merged under a node id
// neither side agrees on.
//
// Both conditions, because each alone is ordinary. A different token is what a
// rotation looks like to a member that has not received it yet, and a rotation
// always names the members it is for. A config that does not name this node is
// what a removed member sees, on a token it still shares. A node with no token
// has no cluster to be protected from, which is every node in the act of joining.
//
// Only a permissive cluster depends on this. Under `required` the sender is
// refused by its certificate before it gets here.
func configFromAnotherCluster(cur *config.Config, payload []byte) bool {
	if cur.Pulse.ClusterToken == "" || cur.Pulse.LocalNode == "" {
		return false
	}
	var incoming struct {
		Pulse struct {
			ClusterToken string `json:"cluster_token"`
		} `json:"pulseha"`
		Nodes map[string]json.RawMessage `json:"nodes"`
	}
	if err := json.Unmarshal(payload, &incoming); err != nil {
		return false // the handler's own unmarshal reports this one
	}
	if incoming.Pulse.ClusterToken == "" || tokensEqual(incoming.Pulse.ClusterToken, cur.Pulse.ClusterToken) {
		return false
	}
	_, named := incoming.Nodes[cur.Pulse.LocalNode]
	return !named
}

// noteUnnamedCertificate makes creds record whether the peer it is used against
// presented a certificate the cluster does not name. gRPC flattens a handshake
// failure to text, so this is the only place the reason survives as a value.
//
// Nil credentials are the permissive phase, where nobody presents anything; the
// result is then nil and strangerAt reads it as "not established".
func noteUnnamedCertificate(creds *tls.Config) *atomic.Bool {
	if creds == nil || creds.VerifyPeerCertificate == nil {
		return nil
	}
	unnamed := &atomic.Bool{}
	verify := creds.VerifyPeerCertificate
	creds.VerifyPeerCertificate = func(raw [][]byte, chains [][]*x509.Certificate) error {
		err := verify(raw, chains)
		if errors.Is(err, clustertls.ErrPeerNotNamed) {
			unnamed.Store(true)
		}
		return err
	}
	return unnamed
}

// clusterAddressHeldElsewhere asks the segment whether any host answers for a
// floating IP this node carries, and names the first that does.
//
// Only for a promotion past a stranger. An ordinary failover must not ask: its
// previous holder is expected to answer until the announcement lands (see
// network.AddressHeldElsewhere). A stranger is different, because the machine is
// up and nobody can order it to let go.
//
// Only a positive answer counts. An address that could not be asked about does
// not hold the promotion: with arping missing it would otherwise leave the group
// dark for good, which is the worse of the two (ADR-0002). It is logged, whatever
// the reason: the probe failed, ctx ran out, the interface is not here, the
// address is IPv6, which arping cannot ask about, or this node carries none of the
// group it is promoting somebody for.
func (s *Server) clusterAddressHeldElsewhere(ctx context.Context) error {
	check := s.probeAddedIP
	if check == nil {
		check = func(iface, ip string) (string, bool, error) {
			// AddressHeldElsewhere reads this as "nothing to ask" and says free.
			if exists, _ := network.InterfaceExist(iface); !exists {
				return "", false, fmt.Errorf("no interface %s on this node", iface)
			}
			return network.AddressHeldElsewhere(iface, ip)
		}
	}

	type target struct{ iface, ip string }
	var targets []target
	configured, ipv6 := 0, 0
	s.RLock()
	for _, ips := range s.config.Groups {
		configured += len(ips)
	}
	if local := s.config.Nodes[s.config.Pulse.LocalNode]; local != nil {
		for iface, groups := range local.IPGroups {
			for _, group := range groups {
				for _, ip := range s.config.Groups[group] {
					address, _, _ := strings.Cut(ip, "/")
					if parsed := net.ParseIP(address); parsed != nil && parsed.To4() == nil {
						ipv6++
						continue
					}
					targets = append(targets, target{iface, address})
				}
			}
		}
	}
	s.RUnlock()

	ctx, stop := context.WithCancel(ctx)
	defer stop()

	var (
		wg      sync.WaitGroup
		mu      pulselock.Mutex
		found   error
		unknown int
		lastErr error
	)
	queue := make(chan target)
	for range min(addressProbeWorkers, len(targets)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range queue {
				holder, held, err := check(t.iface, t.ip)
				mu.Lock()
				switch {
				case err != nil:
					unknown, lastErr = unknown+1, err
				case held && found == nil:
					found = fmt.Errorf("%w: %s on %s by %s", errFloatingIPAnswered, t.ip, t.iface, holder)
					stop()
				}
				mu.Unlock()
			}
		}()
	}
	asked := 0
feed:
	for _, t := range targets {
		select {
		case queue <- t:
			asked++
		case <-ctx.Done():
			break feed
		}
	}
	close(queue)
	wg.Wait()

	nothingCarried := configured > 0 && len(targets)+ipv6 == 0
	if found == nil && (unknown > 0 || asked < len(targets) || ipv6 > 0 || nothingCarried) {
		s.logger.Warn("Could not check every floating IP for another holder before promoting; one may end up on two hosts",
			"configured", configured, "carried_here", len(targets)+ipv6, "not_asked", len(targets)-asked,
			"ipv6", ipv6, "failed", unknown, "error", lastErr)
	}
	return found
}
