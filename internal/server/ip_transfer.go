package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"

	"github.com/syleron/pulseha/internal/client"
	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/network"
	"github.com/syleron/pulseha/rpc"
)

const ipVerificationVersion = 1

func canonicalTransferIPs(ips []string) ([]string, error) {
	out := make([]string, 0, len(ips))
	seen := map[string]bool{}
	for _, ip := range ips {
		p, err := netip.ParsePrefix(ip)
		if err != nil {
			a, e := netip.ParseAddr(ip)
			if e != nil {
				return nil, fmt.Errorf("invalid address %q", ip)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		key := p.String()
		if !seen[key] {
			out = append(out, key)
			seen[key] = true
		}
	}
	return out, nil
}

// Read a fresh inventory AFTER the operation. Release means absent on every
// interface; acquisition means present on the requested interface. A successful
// syscall, a stale preflight snapshot, or a failed inventory is not confirmation.
func verifyIPBatch(iface string, ips []string, up bool, lookup func(string) (bool, string, error)) (verified, failed []string) {
	for _, ip := range ips {
		p, err := netip.ParsePrefix(ip)
		if err != nil || lookup == nil {
			failed = append(failed, ip)
			continue
		}
		held, where, err := lookup(p.Addr().String())
		if err == nil && ((!up && !held) || (up && held && where == iface)) {
			verified = append(verified, ip)
		} else {
			failed = append(failed, ip)
		}
	}
	return
}

type ipStateLookup func(string) (bool, string, error)

func (s *Server) verifyLocalIPBatch(iface string, ips []string, up bool) ([]string, []string) {
	lookup, err := s.localAddresses()
	if err != nil {
		return nil, append([]string(nil), ips...)
	}
	return verifyIPBatch(iface, ips, up, lookup)
}

// localAddresses reads which addresses are on this node's interfaces now.
func (s *Server) localAddresses() (ipStateLookup, error) {
	if s.ipVerificationSnapshot != nil {
		return s.ipVerificationSnapshot()
	}
	inv, err := network.BuildIPInventory()
	if err != nil {
		return nil, err
	}
	return inv.Exists, nil
}

// Validate the complete partition of requested addresses before trusting even a
// partial result. Old peers' Success=true is not a verification acknowledgement.
func validatedIPResult(ips []string, success bool, version uint32, verified, failed []string, message string) ([]string, error) {
	want, err := canonicalTransferIPs(ips)
	if err != nil {
		return nil, err
	}
	if version != ipVerificationVersion {
		return nil, fmt.Errorf("peer does not provide verified IP results (version %d)", version)
	}
	expected := map[string]bool{}
	seen := map[string]bool{}
	for _, ip := range want {
		expected[ip] = true
	}
	for _, group := range [][]string{verified, failed} {
		for _, ip := range group {
			c, e := canonicalTransferIPs([]string{ip})
			if e != nil || len(c) != 1 || !expected[c[0]] || seen[c[0]] {
				return nil, fmt.Errorf("invalid or duplicate IP result %q", ip)
			}
			seen[c[0]] = true
		}
	}
	if len(seen) != len(expected) {
		return nil, errors.New("peer omitted requested IP results")
	}
	confirmed, _ := canonicalTransferIPs(verified)
	if !success || len(failed) > 0 {
		return confirmed, fmt.Errorf("IP operation incomplete: %s (%d unverified)", message, len(failed))
	}
	return confirmed, nil
}

// Record only addresses confirmed by the handler, even when another address in
// the batch failed. Never roll back a partial acquisition by blindly reactivating
// the source: that can put the same address on both nodes.
func (s *Server) recordVerifiedIPs(nodeID string, ips []string, up bool) {
	if len(ips) == 0 {
		return
	}
	m := s.memberList.GetMemberByID(nodeID)
	if m == nil {
		return
	}
	if !up {
		absent := map[netip.Addr]bool{}
		for _, ip := range ips {
			p, err := netip.ParsePrefix(ip)
			if err == nil {
				absent[p.Addr()] = true
			}
		}
		m.UpdateClaim(func(c membership.Claim) (membership.Claim, bool) {
			remaining := make([]string, 0, len(c.ActiveIPs))
			for _, ip := range c.ActiveIPs {
				normalized, err := canonicalTransferIPs([]string{ip})
				if err != nil {
					remaining = append(remaining, ip)
					continue
				}
				p, _ := netip.ParsePrefix(normalized[0])
				if !absent[p.Addr()] {
					remaining = append(remaining, ip)
				}
			}
			c.ActiveIPs = remaining
			return c, true
		})
		return
	}
	m.UpdateClaim(func(c membership.Claim) (membership.Claim, bool) { return c.WithAddresses(ips...), true })
}

func (s *Server) transferIPBatch(ctx context.Context, cfg *config.Config, nodeID, iface string, ips []string, up bool) error {
	node := cfg.Nodes[nodeID]
	if node == nil {
		return fmt.Errorf("node configuration not found: %s", nodeID)
	}
	var remote rpc.ServerClient
	if nodeID != cfg.Pulse.LocalNode {
		c, err := client.New()
		if err != nil {
			return err
		}
		defer c.Close()
		if err = s.dialPeer(c, node.IP, node.Port); err != nil {
			return err
		}
		remote = c.Server()
	}
	var verified []string
	var err error
	if up {
		req := &rpc.UpIpRequest{Iface: iface, Ips: ips}
		var resp *rpc.UpIpResponse
		if remote != nil {
			resp, err = remote.BringUpIP(ctx, req)
		} else {
			resp, err = s.BringUpIP(ctx, req)
		}
		if err != nil {
			return err
		}
		if resp == nil {
			return errors.New("empty bring-up response")
		}
		verified, err = validatedIPResult(ips, resp.Success, resp.VerificationVersion, resp.VerifiedIps, resp.FailedIps, resp.Message)
	} else {
		req := &rpc.DownIpRequest{Iface: iface, Ips: ips}
		var resp *rpc.DownIpResponse
		if remote != nil {
			resp, err = remote.BringDownIP(ctx, req)
		} else {
			resp, err = s.BringDownIP(ctx, req)
		}
		if err != nil {
			return err
		}
		if resp == nil {
			return errors.New("empty bring-down response")
		}
		verified, err = validatedIPResult(ips, resp.Success, resp.VerificationVersion, resp.VerifiedIps, resp.FailedIps, resp.Message)
	}
	s.recordVerifiedIPs(nodeID, verified, up)
	return err
}

// releaseInterfaces takes plan's addresses off a node, one interface after another in a fixed
// order. It stops at the first that is not confirmed: nothing may be acquired then, and the less
// has been taken down the better.
func (s *Server) releaseInterfaces(cfg *config.Config, nodeID string, plan map[string][]string) error {
	for _, iface := range slices.Sorted(maps.Keys(plan)) {
		ctx, cancel := context.WithTimeout(context.Background(), membership.DemotionTimeoutFor(len(plan[iface])))
		err := s.transferIPBatch(ctx, cfg, nodeID, iface, plan[iface], false)
		cancel()
		if err != nil {
			return fmt.Errorf("node %s interface %s: %w", nodeID, iface, err)
		}
	}
	return nil
}

// acquireInterfaces brings plan's addresses up on a node, on every interface at once. One that
// fails does not hold back the others: nobody else has their addresses either. A retry verifies
// again what is up already.
func (s *Server) acquireInterfaces(cfg *config.Config, nodeID string, plan map[string][]string) error {
	// They share the node's limit on announcements, so each is given the time for all of them.
	total := 0
	for _, ips := range plan {
		total += len(ips)
	}
	ctx, cancel := context.WithTimeout(context.Background(), bringUpTimeoutFor(total))
	defer cancel()
	err := membership.OnEachInterface(plan, func(iface string, ips []string) error {
		return s.transferIPBatch(ctx, cfg, nodeID, iface, ips, true)
	})
	if err != nil {
		return fmt.Errorf("node %s: %w", nodeID, err)
	}
	return nil
}

// planIPTransfer rejects incomplete or ambiguous configuration before any node
// is mutated. A request must map every address to exactly one interface per node.
func planIPTransfer(cfg *config.Config, nodeID string, ips []string) (map[string][]string, error) {
	node := cfg.Nodes[nodeID]
	if node == nil {
		return nil, fmt.Errorf("node configuration not found: %s", nodeID)
	}
	plan := map[string][]string{}
	for _, ip := range ips {
		matches := map[string]bool{}
		for iface, groups := range node.IPGroups {
			for _, g := range groups {
				configured, err := canonicalTransferIPs(cfg.Groups[g])
				if err != nil {
					return nil, err
				}
				for _, candidate := range configured {
					if candidate == ip && iface != "" {
						matches[iface] = true
					}
				}
			}
		}
		if len(matches) != 1 {
			return nil, &unplannableError{ip: ip, interfaces: len(matches), nodeID: nodeID}
		}
		for iface := range matches {
			plan[iface] = append(plan[iface], ip)
		}
	}
	return plan, nil
}

// unplannableError is the refusal of an address that has no one interface on a node.
type unplannableError struct {
	ip         string
	interfaces int
	nodeID     string
}

func (e *unplannableError) Error() string {
	return fmt.Sprintf("address %s maps to %d interfaces on node %s", e.ip, e.interfaces, e.nodeID)
}

// transferForPromotion moves the floating IPs to a node that has just become Active. source is
// the node that was Active, or empty.
//
// One that the new Active has no single interface for is left out and logged, and the others are moved.
// OrchestrateIPFailover refuses the whole list for it, and the group then came up only with the
// enforce pass, half a minute later (END-3918).
//
// One that only the source has no single interface for is acquired without asking the source to release
// it. That node has been demoted by now, which took down every floating IP of every group.
func (s *Server) transferForPromotion(source, target string, ips []string) error {
	cfg := s.currentConfig()
	requested, err := canonicalTransferIPs(ips)
	if err != nil {
		return err
	}
	var fromSource, onlyTarget, left, reasons []string
	for _, ip := range requested {
		var unplannable *unplannableError
		if _, err := planIPTransfer(cfg, target, []string{ip}); errors.As(err, &unplannable) {
			left, reasons = append(left, ip), append(reasons, err.Error())
			continue
		} else if err != nil {
			return fmt.Errorf("destination preflight: %w", err)
		}
		if source != "" && source != target {
			if _, err := planIPTransfer(cfg, source, []string{ip}); errors.As(err, &unplannable) {
				onlyTarget = append(onlyTarget, ip)
				continue
			}
		}
		fromSource = append(fromSource, ip)
	}
	if len(left) > 0 {
		s.logger.Warn("PROMOTE_ASYNC: the new Active cannot host some floating IPs; moving the others",
			"node_id", target, "ips", left, "reasons", reasons)
	}
	return s.orchestrateIPFailover(source, target, fromSource, onlyTarget)
}
