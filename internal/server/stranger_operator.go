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
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
)

// removalCheckLimit bounds the check before a removal. pulsectl waits 30s in all, and
// the removal itself may take 15 of them.
const removalCheckLimit = 12 * time.Second

// whyNotRemove reports why removing member id would put a floating IP on two hosts, or
// nil if it would not, as far as can be told.
//
// While a member is listed, a stranger at its address is asked about before anything
// it may still hold is placed. Removing the member ends that: nobody looks there again,
// and the next election or redistribution takes the addresses. So the removal waits
// until the machine has let go. A member that is down, or up and still a member, is
// removed as it always was.
func (s *Server) whyNotRemove(ctx context.Context, id string) error {
	cfg := s.currentConfig()
	node := cfg.Nodes[id]
	if node == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, min(s.demotionTimeout(), removalCheckLimit))
	defer cancel()
	why := s.strangerAtAddressOf(ctx, cfg, id, node)
	if why == nil {
		return nil
	}
	return s.stillHeldBy(ctx, cfg, why, s.unservedAddresses(cfg, id), s.membersToAsk(cfg, cfg.Pulse.LocalNode, id))
}

// whyNotConsolidate is the same question for a switch to active-passive, which puts
// every address on one node: those of a member that was reset too, though active-active
// has been leaving them alone.
func (s *Server) whyNotConsolidate(ctx context.Context) error {
	cfg := s.currentConfig()
	_, electedNode := s.convergenceMetadata()
	target := membership.ConsolidationTarget(s.memberList.MembersSnapshot(), electedNode)
	if target == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, s.demotionTimeout())
	defer cancel()
	why := s.findStranger(ctx, cfg)
	if why == nil {
		return nil
	}
	carried, _ := s.carriedAddresses(cfg, target.ID)
	taking := addressesOf(carried)
	unserved := slices.DeleteFunc(s.unservedAddresses(cfg, ""), func(ip string) bool { return !slices.Contains(taking, ip) })
	return s.stillHeldBy(ctx, cfg, why, unserved, s.membersToAsk(cfg, target.ID, ""))
}

// unservedAddresses lists, without their masks, the floating IPs no healthy member
// other than leaving serves. The rest need no asking about: the member serving one
// answers for it, and would be taken for another holder.
func (s *Server) unservedAddresses(cfg *config.Config, leaving string) []string {
	s.RLock()
	activePassive := cfg.Pulse.Mode == "active-passive"
	var all []string
	for _, ips := range cfg.Groups {
		for _, ip := range ips {
			address, _, _ := strings.Cut(ip, "/")
			all = append(all, address)
		}
	}
	s.RUnlock()

	served := make(map[string]bool)
	for id, m := range s.memberList.MembersSnapshot() {
		claim := m.Claim()
		if id == leaving || claim.Status == membership.StatusUnknown {
			continue
		}
		for _, ip := range claim.ActiveIPs {
			address, _, _ := strings.Cut(ip, "/")
			served[address] = true
		}
		// An elected Active's claim can be without addresses. It has all it carries.
		if activePassive && claim.Status == membership.StatusActive {
			carried, _ := s.carriedAddresses(cfg, id)
			for _, on := range carried {
				served[on.ip] = true
			}
		}
	}
	return slices.DeleteFunc(all, func(ip string) bool { return served[ip] })
}

// membersToAsk lists the healthy members, first before the rest, without leaving.
func (s *Server) membersToAsk(cfg *config.Config, first, leaving string) []string {
	ask := []string{first}
	for id, m := range s.memberList.MembersSnapshot() {
		if id != first && id != leaving && cfg.Nodes[id] != nil && m.GetStatus() != membership.StatusUnknown {
			ask = append(ask, id)
		}
	}
	slices.Sort(ask[1:])
	return ask
}

// stillHeldBy asks members in turn whether another host answers for ips, each about
// those it carries that no member before it could check, and returns an error naming
// those that are held. An address nobody could check does not count as held (ADR-0002),
// and is logged. One that no member carries cannot be placed, so it is not asked about.
func (s *Server) stillHeldBy(ctx context.Context, cfg *config.Config, why error, ips, members []string) error {
	var held, unchecked []string
	var reason error
	left := ips
	for _, id := range members {
		carried, _ := s.carriedAddresses(cfg, id)
		targets := slices.DeleteFunc(carried, func(t addressOn) bool { return !slices.Contains(left, t.ip) })
		if len(targets) == 0 {
			continue
		}
		var found addressReport
		if id == cfg.Pulse.LocalNode {
			found = s.probeAddresses(ctx, targets)
		} else {
			found = s.askForAddressHolder(ctx, cfg, id, targets)
		}
		held = append(held, found.held...)
		asked := addressesOf(targets)
		done := func(ip string) bool { return slices.Contains(asked, ip) && !slices.Contains(found.unchecked, ip) }
		left = slices.DeleteFunc(slices.Clone(left), done)
		unchecked = append(slices.DeleteFunc(unchecked, done), found.unchecked...)
		if found.reason != nil {
			reason = found.reason
		}
	}
	if len(held) > 0 {
		slices.Sort(held)
		return fmt.Errorf("%w, and that machine or another still answers for %s", why, strings.Join(slices.Compact(held), ", "))
	}
	if len(unchecked) > 0 {
		slices.Sort(unchecked)
		s.logger.Warn("Could not check every floating IP for another holder; one may end up on two hosts",
			"unchecked", len(slices.Compact(unchecked)), "stranger", why, "error", reason)
	}
	return nil
}
