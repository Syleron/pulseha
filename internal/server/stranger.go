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
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/syleron/pulseha/internal/client"
	"github.com/syleron/pulseha/internal/clustertls"
	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/network"
	"github.com/syleron/pulseha/packages/pulselock"
	"github.com/syleron/pulseha/packages/utils"
	"github.com/syleron/pulseha/rpc"
)

// addressProbeWorkers is how many addresses are asked about at once before they are
// placed past a stranger. A free address costs the probe its full second, so
// asking in turn would hold a 200-address group dark for over three minutes.
const addressProbeWorkers = 32

const notAllChecked = "Could not check every floating IP for another holder; one may end up on two hosts"

// errFloatingIPAnswered is addressHeldAgainst's positive answer.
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

// addressOn is a floating IP, without its mask, and the interface it goes on.
type addressOn struct{ iface, ip string }

func withoutMask(ip string) string {
	address, _, _ := strings.Cut(ip, "/")
	return address
}

// carriedAddresses lists the floating IPs nodeID carries, and how many the cluster
// has in all.
func (s *Server) carriedAddresses(cfg *config.Config, nodeID string) (carried []addressOn, configured int) {
	s.RLock()
	defer s.RUnlock()
	for _, ips := range cfg.Groups {
		configured += len(ips)
	}
	node := cfg.Nodes[nodeID]
	if node == nil {
		return nil, configured
	}
	for iface, groups := range node.IPGroups {
		for _, group := range groups {
			for _, ip := range cfg.Groups[group] {
				carried = append(carried, addressOn{iface, withoutMask(ip)})
			}
		}
	}
	return carried, configured
}

// addressHeldAgainst reports a host that still answers for a floating IP targetID is
// about to take, or nil.
//
// Only for a promotion past a stranger (addressHeldPastActive is the same with an
// Active to take over from). An ordinary failover must not ask: its
// previous holder is expected to answer until the announcement lands (see
// network.AddressHeldElsewhere). A stranger is different, because the machine is
// up and nobody can order it to let go.
//
// The target is asked, not this node's own segments. The target is where the
// addresses go up, and this node may be on other segments or carry none of the
// group. The target does check for itself once it is told to promote, but by then
// this node is already placing the addresses on it. Whatever the target could not
// check, or all of it if it did not answer, is asked about from here: this node's
// segments are then the best evidence there is.
//
// Only a positive answer counts. An address nobody could ask about does not hold
// the promotion: with arping missing it would otherwise leave the group dark for
// good, which is the worse of the two (ADR-0002). It is logged, whatever the
// reason: the probe failed, ctx ran out, the interface is not there, or the target
// carries none of the group.
func (s *Server) addressHeldAgainst(ctx context.Context, cfg *config.Config, targetID string) error {
	targets, configured := s.carriedAddresses(cfg, targetID)
	if len(targets) == 0 {
		if configured > 0 {
			s.logger.Warn("Could not check every floating IP for another holder before promoting; the node being promoted carries none",
				"target", targetID, "configured", configured)
		}
		return nil
	}
	return s.anyHeldAgainst(ctx, cfg, targetID, targets)
}

// addressHeldPastActive is addressHeldAgainst for a handover from activeID, a live
// Active that does not carry every address targetID is about to take.
//
// The Active being up says nothing about the addresses it does not carry. A node
// that carries none of the group can be the Active while a stranger still holds
// them, and taking over from it is then a promotion past that stranger. Those the
// Active does carry are not asked about: it answers for them, and lets go next.
func (s *Server) addressHeldPastActive(ctx context.Context, cfg *config.Config, activeID, targetID string) error {
	held, _ := s.carriedAddresses(cfg, activeID)
	targets, _ := s.carriedAddresses(cfg, targetID)
	targets = slices.DeleteFunc(targets, func(t addressOn) bool {
		return slices.ContainsFunc(held, func(h addressOn) bool { return h.ip == t.ip })
	})
	if len(targets) == 0 {
		return nil
	}
	why := s.findStranger(ctx, cfg, activeID, targetID)
	if why == nil {
		return nil
	}
	if err := s.anyHeldAgainst(ctx, cfg, targetID, targets); err != nil {
		return fmt.Errorf("%w, and %w", why, err)
	}
	return nil
}

// findStranger asks the machines at the addresses of the unreachable members who
// they are, and reports one that is a stranger. except are not asked.
func (s *Server) findStranger(ctx context.Context, cfg *config.Config, except ...string) error {
	var unreachable []string
	for id, m := range s.memberList.CandidatesSnapshot() {
		if m.GetStatus() == membership.StatusUnknown && !slices.Contains(except, id) {
			unreachable = append(unreachable, id)
		}
	}
	for _, why := range s.strangersAmong(ctx, cfg, unreachable, len(votingMembers(cfg)) < 3) {
		return why
	}
	return nil
}

// strangersAmong asks the machines at the addresses of ids who they are, all at once,
// and returns why each that is a stranger is one, by member id.
//
// passUnavailable makes the two-node exception confirmPeerReleasedIPs makes (ADR-0002):
// a machine whose certificate this node refuses is then not taken for a stranger.
func (s *Server) strangersAmong(ctx context.Context, cfg *config.Config, ids []string, passUnavailable bool) map[string]error {
	strangers := make(map[string]error)
	var mu pulselock.Mutex
	var wg sync.WaitGroup
	for _, id := range ids {
		node := cfg.Nodes[id]
		if node == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if why := s.strangerAtAddressOf(ctx, cfg, id, node, passUnavailable); why != nil {
				mu.Lock()
				defer mu.Unlock()
				strangers[id] = why
			}
		}()
	}
	wg.Wait()
	return strangers
}

// strangerAtAddressOf is strangersAmong for one member.
func (s *Server) strangerAtAddressOf(ctx context.Context, cfg *config.Config, id string, node *config.Node, passUnavailable bool) error {
	// Most are simply down, and a machine that drops packets would otherwise hold
	// this up for the whole health-check timeout.
	probe, err := net.DialTimeout("tcp", net.JoinHostPort(utils.SanitizeIPv6(node.IP), node.Port), incumbentDialTimeout)
	if err != nil {
		return nil
	}
	_ = probe.Close()

	c, err := client.New()
	if err != nil {
		return nil
	}
	defer c.Close()
	unnamed, err := s.dialPeerNotingStranger(c, node.IP, node.Port)
	if err != nil {
		return nil
	}
	reply, err := s.askPeerHealth(ctx, c, cfg)
	if passUnavailable && status.Code(err) == codes.Unavailable {
		return nil
	}
	return s.strangerAt(cfg, id, reply, err, unnamed)
}

// anyHeldAgainst is addressHeldAgainst for targets, which targetID carries.
func (s *Server) anyHeldAgainst(ctx context.Context, cfg *config.Config, targetID string, targets []addressOn) error {
	if found := s.askWhoHolds(ctx, cfg, targetID, targets); found.holder != "" {
		return fmt.Errorf("%w: %s", errFloatingIPAnswered, found.holder)
	}
	return nil
}

// AddressesHeldByStranger is the same question for active-active, where the addresses
// of a failed node are shared out: which of those in plan, node id to addresses, does
// another host still answer for. Nobody is asked unless an unreachable member's
// address turns out to be a stranger's.
//
// It says which, rather than whether, because the rest can go up.
func (s *Server) AddressesHeldByStranger(plan map[string][]string) map[string]bool {
	ctx, cancel := context.WithTimeout(context.Background(), s.demotionTimeout())
	defer cancel()
	cfg := s.currentConfig()
	why := s.findStranger(ctx, cfg)
	if why == nil {
		return nil
	}

	held := make(map[string]bool)
	var mu pulselock.Mutex
	var wg sync.WaitGroup
	for id, ips := range plan {
		carried, _ := s.carriedAddresses(cfg, id)
		spelled := make(map[string]string, len(ips)) // without its mask, as planned
		for _, ip := range ips {
			spelled[withoutMask(ip)] = ip
		}
		targets := slices.DeleteFunc(carried, func(t addressOn) bool { return spelled[t.ip] == "" })
		if len(targets) == 0 {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			found := s.askWhoHolds(ctx, cfg, id, targets)
			if found.holder == "" {
				return
			}
			s.logger.Error("Not placing floating IPs that another host still answers for",
				"node", id, "count", len(found.held), "error", why, "holder", found.holder)
			mu.Lock()
			defer mu.Unlock()
			for _, address := range found.held {
				held[spelled[address]] = true
			}
		}()
	}
	wg.Wait()
	return held
}

// addressReport is what asking about a set of addresses established.
type addressReport struct {
	held      []string // those another host answered for
	holder    string   // the first of them, its interface and the MAC, or ""
	unchecked []string // those nobody could ask about
	reason    error    // why, for the last of them
}

// askWhoHolds asks who holds targets, which are about to go up on targetID: from
// there, and from here for whatever could not be asked about there. What nobody could
// ask about is logged.
func (s *Server) askWhoHolds(ctx context.Context, cfg *config.Config, targetID string, targets []addressOn) addressReport {
	found := s.askMember(ctx, cfg, targetID, targets)
	if targetID != cfg.Pulse.LocalNode && len(found.unchecked) > 0 {
		s.logger.Warn("The node taking floating IPs could not check whether another host holds them; checking from this node instead",
			"target", targetID, "unchecked", len(found.unchecked), "error", found.reason)
		here := s.probeUnchecked(ctx, cfg, found.unchecked, found.reason)
		here.held = append(here.held, found.held...)
		here.holder = cmp.Or(found.holder, here.holder)
		found = here
	}
	if len(found.unchecked) > 0 {
		s.logger.Warn(notAllChecked,
			"target", targetID, "carried", len(targets), "unchecked", len(found.unchecked), "error", found.reason)
	}
	return found
}

// askMember asks about targets from member id's interfaces, this node's own included.
func (s *Server) askMember(ctx context.Context, cfg *config.Config, id string, targets []addressOn) addressReport {
	if id == cfg.Pulse.LocalNode {
		return s.probeAddresses(ctx, targets)
	}
	found := s.askForAddressHolder(ctx, cfg, id, targets)
	if found.holder != "" {
		found.holder += ", as seen from " + id
	}
	return found
}

// probeUnchecked asks from this node about the addresses another could not check.
// Those this node does not carry stay unchecked, for the reason already given.
func (s *Server) probeUnchecked(ctx context.Context, cfg *config.Config, ips []string, reason error) addressReport {
	carried, _ := s.carriedAddresses(cfg, cfg.Pulse.LocalNode)
	here := slices.DeleteFunc(carried, func(a addressOn) bool { return !slices.Contains(ips, a.ip) })
	found := s.probeAddresses(ctx, here)
	if found.reason == nil {
		found.reason = reason
	}
	for _, ip := range ips {
		if !slices.ContainsFunc(here, func(a addressOn) bool { return a.ip == ip }) {
			found.unchecked = append(found.unchecked, ip)
		}
	}
	return found
}

// askForAddressHolder has targetID ask about targets. If it does not answer, all of
// them are unchecked.
//
// It gets half the time that is left, so that a target that hangs does not use up
// what this node needs to ask for itself.
func (s *Server) askForAddressHolder(ctx context.Context, cfg *config.Config, targetID string,
	targets []addressOn) addressReport {

	wait := s.demotionTimeout() / 2
	if deadline, ok := ctx.Deadline(); ok {
		wait = time.Until(deadline) / 2
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	req := &rpc.FindAddressHolderRequest{InitiatorId: cfg.Pulse.LocalNode, ClusterToken: cfg.Pulse.ClusterToken}
	byIface := make(map[string]*rpc.InterfaceAddresses)
	for _, t := range targets {
		if byIface[t.iface] == nil {
			byIface[t.iface] = &rpc.InterfaceAddresses{Iface: t.iface}
			req.Addresses = append(req.Addresses, byIface[t.iface])
		}
		byIface[t.iface].Ips = append(byIface[t.iface].Ips, t.ip)
	}

	resp, err := func() (*rpc.FindAddressHolderResponse, error) {
		c, err := client.New()
		if err != nil {
			return nil, err
		}
		defer c.Close()
		node := cfg.Nodes[targetID]
		if err := s.dialPeer(c, node.IP, node.Port); err != nil {
			return nil, err
		}
		return c.Server().FindAddressHolder(ctx, req)
	}()
	if err != nil {
		return addressReport{unchecked: addressesOf(targets), reason: err}
	}
	found := addressReport{held: resp.HeldIps, holder: resp.Holder, unchecked: resp.UncheckedIps}
	if found.holder != "" && len(found.held) == 0 {
		// An earlier build stops at the first and names it only in holder. It says
		// nothing of any other it found held, so all the rest are unchecked.
		address, _, _ := strings.Cut(found.holder, " ")
		found.held = []string{address}
		found.unchecked = slices.DeleteFunc(addressesOf(targets), func(ip string) bool { return ip == address })
		resp.Reason = cmp.Or(resp.Reason, "on a build that reports only the first holder")
	}
	if len(found.unchecked) > 0 {
		found.reason = fmt.Errorf("%s: %s", targetID, resp.Reason)
	}
	return found
}

func addressesOf(on []addressOn) []string {
	ips := make([]string, len(on))
	for i, a := range on {
		ips[i] = a.ip
	}
	return ips
}

// FindAddressHolder answers a member that is about to promote this node.
func (s *Server) FindAddressHolder(ctx context.Context, req *rpc.FindAddressHolderRequest) (*rpc.FindAddressHolderResponse, error) {
	cfg, err := s.voteConfig()
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	if err := verifyMember(ctx, cfg, req.InitiatorId, req.ClusterToken); err != nil {
		return nil, err
	}
	var targets []addressOn
	for _, on := range req.Addresses {
		for _, ip := range on.Ips {
			targets = append(targets, addressOn{on.Iface, ip})
		}
	}
	found := s.probeAddresses(ctx, targets)
	resp := &rpc.FindAddressHolderResponse{Holder: found.holder, HeldIps: found.held, UncheckedIps: found.unchecked}
	if found.reason != nil {
		resp.Reason = found.reason.Error()
	}
	return resp, nil
}

// probeAddresses asks the segments of this node's interfaces whether another host
// answers for any of targets.
func (s *Server) probeAddresses(ctx context.Context, targets []addressOn) (found addressReport) {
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

	var (
		wg sync.WaitGroup
		mu pulselock.Mutex
	)
	queue := make(chan addressOn)
	for range min(addressProbeWorkers, len(targets)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range queue {
				mac, held, err := check(t.iface, t.ip)
				mu.Lock()
				switch {
				case err != nil:
					found.unchecked, found.reason = append(found.unchecked, t.ip), err
				case held:
					found.held = append(found.held, t.ip)
					if found.holder == "" {
						found.holder = fmt.Sprintf("%s on %s by %s", t.ip, t.iface, mac)
					}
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

	if asked < len(targets) {
		found.unchecked, found.reason = append(found.unchecked, addressesOf(targets[asked:])...), ctx.Err()
	}
	return found
}
