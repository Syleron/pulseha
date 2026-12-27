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
	"fmt"
	"maps"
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
//
// The two-node exception is not made here or below. It keeps a failover from being held
// up, and an operator can overrule this.
func (s *Server) whyNotRemove(ctx context.Context, id string) error {
	cfg := s.currentConfig()
	checking, cancel := context.WithTimeout(ctx, min(s.demotionTimeout(), removalCheckLimit))
	defer cancel()
	strangers := s.strangersAmong(checking, cfg, s.otherMembers(cfg), false)
	if strangers[id] != nil {
		if err := s.stillHeldPast(checking, cfg, strangers, s.unservedAddresses(cfg, strangers), cfg.Pulse.LocalNode); err != nil {
			return err
		}
	}
	return interrupted(ctx)
}

// whyNotConsolidate is the same question for a switch to active-passive, which puts
// every address on one node: those of a member that was reset too, though active-active
// has been leaving them alone. It returns the node it asked about, which has to be the
// one that gets them.
func (s *Server) whyNotConsolidate(ctx context.Context) (target *membership.Member, why error) {
	cfg := s.currentConfig()
	_, electedNode := s.convergenceMetadata()
	target = membership.ConsolidationTarget(s.memberList.CandidatesSnapshot(), electedNode)
	if target == nil {
		return nil, nil
	}
	checking, cancel := context.WithTimeout(ctx, s.demotionTimeout())
	defer cancel()
	// All of them, not only those marked Unknown: a reset takes a few seconds to be
	// noticed, and until then the member's claim still stands.
	strangers := s.strangersAmong(checking, cfg, s.otherMembers(cfg), false)
	if err := strangers[target.ID]; err != nil {
		return target, fmt.Errorf("it would put every floating IP there, but %w. Try again once that node is shown as Unknown", err)
	}
	if len(strangers) > 0 {
		carried, _ := s.carriedAddresses(cfg, target.ID)
		taking := addressesOf(carried)
		unserved := slices.DeleteFunc(s.unservedAddresses(cfg, strangers), func(ip string) bool { return !slices.Contains(taking, ip) })
		if err := s.stillHeldPast(checking, cfg, strangers, unserved, target.ID); err != nil {
			return target, err
		}
	}
	return target, interrupted(ctx)
}

// interrupted returns an error if ctx, the caller's own, is done. The check then ends
// early with everything unchecked, which on its own would let the change go ahead after
// the operator gave up on it. Running out of the time allowed for the check does not
// count.
func interrupted(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("the command ended before it was known whether another machine holds the floating IPs: %w", err)
	}
	return nil
}

func (s *Server) otherMembers(cfg *config.Config) []string {
	var others []string
	for id := range s.memberList.CandidatesSnapshot() {
		if id != cfg.Pulse.LocalNode {
			others = append(others, id)
		}
	}
	return others
}

// unservedAddresses lists, without their masks, the floating IPs no healthy member
// serves. The rest need no asking about: the member serving one answers for it, and
// would be taken for another holder. What is on record for a stranger does not count.
func (s *Server) unservedAddresses(cfg *config.Config, strangers map[string]error) []string {
	s.RLock()
	activePassive := cfg.Pulse.Mode == "active-passive"
	var all []string
	for _, ips := range cfg.Groups {
		for _, ip := range ips {
			all = append(all, withoutMask(ip))
		}
	}
	s.RUnlock()

	served := make(map[string]bool)
	for id, m := range s.memberList.CandidatesSnapshot() {
		claim := m.Claim()
		if strangers[id] != nil || claim.Status == membership.StatusUnknown {
			continue
		}
		for _, ip := range claim.ActiveIPs {
			served[withoutMask(ip)] = true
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

// stillHeldPast asks the healthy members whether another host answers for ips, and
// returns an error naming those that are held. They are asked in turn, askFirst before
// the rest, each about those it carries that no member before it could check.
//
// An address nobody could check does not count as held (ADR-0002), and is logged. One
// that no member carries cannot be placed, so it is not asked about.
func (s *Server) stillHeldPast(ctx context.Context, cfg *config.Config, strangers map[string]error, ips []string, askFirst string) error {
	var rest []string
	for id, m := range s.memberList.CandidatesSnapshot() {
		if id != askFirst && strangers[id] == nil && cfg.Nodes[id] != nil && m.GetStatus() != membership.StatusUnknown {
			rest = append(rest, id)
		}
	}
	slices.Sort(rest)

	var held, unchecked []string
	var holder string
	var reason error
	left := ips
	for _, id := range append([]string{askFirst}, rest...) {
		carried, _ := s.carriedAddresses(cfg, id)
		targets := slices.DeleteFunc(carried, func(t addressOn) bool { return !slices.Contains(left, t.ip) })
		if len(targets) == 0 {
			continue
		}
		found := s.askMember(ctx, cfg, id, targets)
		held = append(held, found.held...)
		holder = cmp.Or(holder, found.holder)
		asked := addressesOf(targets)
		done := func(ip string) bool { return slices.Contains(asked, ip) && !slices.Contains(found.unchecked, ip) }
		left = slices.DeleteFunc(slices.Clone(left), done)
		unchecked = append(slices.DeleteFunc(unchecked, done), found.unchecked...)
		if found.reason != nil {
			reason = found.reason
		}
	}

	var why []string
	for _, id := range slices.Sorted(maps.Keys(strangers)) {
		why = append(why, strangers[id].Error())
	}
	if len(unchecked) > 0 {
		slices.Sort(unchecked)
		s.logger.Warn(notAllChecked, "unchecked", len(slices.Compact(unchecked)), "stranger", strings.Join(why, "; "), "error", reason)
	}
	if len(held) == 0 {
		return nil
	}
	slices.Sort(held)
	return fmt.Errorf("%s; and another machine still answers for %s (%s). Take them down on the machine that holds them first, "+
		"or they would be up on two", strings.Join(why, "; "), strings.Join(slices.Compact(held), ", "), holder)
}
