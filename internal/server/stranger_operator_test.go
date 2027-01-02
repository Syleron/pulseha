package server

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
	"google.golang.org/grpc"
)

type probeFunc = func(iface, ip string) (string, bool, error)

func answersFor(held ...string) probeFunc {
	return func(_, ip string) (string, bool, error) {
		return "02:42:ac:11:00:02", slices.Contains(held, ip), nil
	}
}

func cannotAsk(string, string) (string, bool, error) { return "", false, errors.New("no arping") }

// newResetMemberCluster is a cluster of a, which is under test, b, and c, whose machine
// was reset. a and b carry group, whose addresses are 10.0.0.1 and 10.0.0.2.
func newResetMemberCluster(t *testing.T, mode string, a, b membership.Claim, here, there probeFunc, reset bool) *Server {
	t.Helper()
	t.Setenv("PULSEHA_TEST", "true")
	prev := config.CONFIG_LOCATION
	config.CONFIG_LOCATION = filepath.Join(t.TempDir(), "config.json")
	t.Cleanup(func() { config.CONFIG_LOCATION = prev })

	s, peer := newVotingServer(t, "a"), newVotingServer(t, "b")
	t.Cleanup(s.ipMonitor.Stop)
	for _, srv := range []*Server{s, peer} {
		srv.config.Pulse.Mode = mode
		srv.config.Groups = map[string][]string{"group": {"10.0.0.1/24", "10.0.0.2/24"}}
		// Over the kernel's limit, so nothing is ever brought up on this machine.
		for _, id := range []string{"a", "b"} {
			srv.config.Nodes[id].IPGroups = map[string][]string{"pulseha-no-such-" + id: {"group"}}
		}
	}
	s.probeAddedIP, peer.probeAddedIP = here, there
	// A call that b is still handling saves its config, after the path above is put back.
	setVoterAddress(t, s, "b", serveVoterWith(t, peer, grpc.WaitForHandlers(true)))
	if reset {
		putResetNodeAt(t, s, "c", "c-reset", resetPlaintext)
	}
	s.memberList.GetMemberByID("a").SetClaim(a)
	s.memberList.GetMemberByID("b").SetClaim(b)
	s.memberList.GetMemberByID("c").SetStatus(membership.StatusUnknown)
	return s
}

// Found on three lab nodes: `node remove` of one that was reset, and still had its
// address up, put that address on a second machine at once, and reported success.
func TestANodeIsNotRemovedWhileItsResetMachineHoldsAnAddress(t *testing.T) {
	const one, two = "10.0.0.1", "10.0.0.2"
	passive := membership.Claim{Status: membership.StatusPassive}
	active := func(ips ...string) membership.Claim {
		return membership.Claim{Status: membership.StatusActive, ActiveIPs: ips}
	}

	for _, tc := range []struct {
		name        string
		mode        string
		a, b        membership.Claim
		here, there probeFunc
		up          bool // c is down rather than reset
		c           membership.Claim
		held        []string
	}{
		{name: "nobody Active, held", mode: "active-passive", a: passive, b: passive, here: answersFor(one, two), held: []string{one, two}},
		{name: "the reset is not noticed yet", mode: "active-active", a: active(one + "/24"), b: active(), here: answersFor(one, two), c: active(two + "/24"), held: []string{two}},
		{name: "nobody Active, free", mode: "active-passive", a: passive, b: passive, here: answersFor()},
		{name: "on record for a member that is down", mode: "active-active", a: active(one + "/24"), b: membership.Claim{Status: membership.StatusUnknown, ActiveIPs: []string{two + "/24"}}, here: answersFor(one, two), held: []string{two}},
		// The Active answers for all it carries, and is not another holder.
		{name: "served by an elected Active", mode: "active-passive", a: passive, b: active(), here: answersFor(one, two)},
		{name: "one left with the reset machine", mode: "active-active", a: active(one + "/24"), b: active(), here: answersFor(one, two), held: []string{two}},
		{name: "all served", mode: "active-active", a: active(one + "/24"), b: active(two + "/24"), here: answersFor(one, two)},
		{name: "only the other can tell", mode: "active-passive", a: passive, b: passive, here: cannotAsk, there: answersFor(two), held: []string{two}},
		{name: "nobody can tell", mode: "active-passive", a: passive, b: passive, here: cannotAsk, there: cannotAsk},
		// Proxy ARP answers for everything; a member that is only down is not asked about.
		{name: "not reset", mode: "active-passive", a: passive, b: passive, here: answersFor(one, two), up: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newResetMemberCluster(t, tc.mode, tc.a, tc.b, tc.here, tc.there, !tc.up)
			s.memberList.GetMemberByID("c").SetClaim(tc.c)

			err := s.whyNotRemove(context.Background(), "c")

			if (err != nil) != (len(tc.held) > 0) {
				t.Fatalf("err = %v, want held %v", err, tc.held)
			}
			for _, ip := range []string{one, two} {
				if err != nil && strings.Contains(err.Error(), ip) != slices.Contains(tc.held, ip) {
					t.Errorf("err = %v, want it to name %v", err, tc.held)
				}
			}
		})
	}
}

func TestRemovingAResetNodeCanBeForced(t *testing.T) {
	passive := membership.Claim{Status: membership.StatusPassive}
	s := newResetMemberCluster(t, "active-passive", passive, passive, answersFor("10.0.0.1"), answersFor(), true)

	resp, err := s.Leave(context.Background(), &rpc.LeaveRequest{NodeId: "c"})
	if err != nil || resp.Success || !strings.Contains(resp.Message, "10.0.0.1") || !strings.Contains(resp.Message, "--force") {
		t.Errorf("Leave = %v, %v; want a refusal naming the address and --force", resp, err)
	}
	if s.memberList.GetMemberByID("c") == nil || s.config.Nodes["c"] == nil {
		t.Fatal("c was removed although the removal was refused")
	}

	resp, err = s.Leave(context.Background(), &rpc.LeaveRequest{NodeId: "c", Force: true})
	if err != nil || !resp.Success {
		t.Fatalf("forced Leave = %v, %v", resp, err)
	}
	if s.memberList.GetMemberByID("c") != nil {
		t.Error("c is still a member after a forced removal")
	}
}

// Found on the lab nodes too. Active-active left the reset machine's address alone, and
// the switch then gave the whole group to one node.
func TestTheModeIsNotSwitchedOntoAnAddressAResetMachineHolds(t *testing.T) {
	one := membership.Claim{Status: membership.StatusActive, ActiveIPs: []string{"10.0.0.1/24"}}
	none := membership.Claim{Status: membership.StatusActive}

	for _, tc := range []struct {
		name    string
		probe   probeFunc
		carried bool // whether the node taking the group carries it
		refused bool
	}{
		{"held", answersFor("10.0.0.1", "10.0.0.2"), true, true},
		{"free", answersFor("10.0.0.1"), true, false},
		{"held, but not to be placed", answersFor("10.0.0.1", "10.0.0.2"), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newResetMemberCluster(t, "active-active", one, none, tc.probe, answersFor("10.0.0.2"), true)
			// What it held is still on record until it has been silent for long enough.
			s.memberList.GetMemberByID("c").SetClaim(membership.Claim{Status: membership.StatusUnknown, ActiveIPs: []string{"10.0.0.2/24"}})
			if !tc.carried {
				s.config.Nodes["a"].IPGroups = nil
			}

			resp, err := s.SetMode(context.Background(), &rpc.SetModeRequest{Mode: "active-passive"})

			if err != nil || resp.Success == tc.refused {
				t.Fatalf("SetMode = %v, %v; want refused %v", resp, err, tc.refused)
			}
			if tc.refused && (!strings.Contains(resp.Message, "10.0.0.2") || strings.Contains(resp.Message, "10.0.0.1 ") ||
				s.currentConfig().Pulse.Mode != "active-active") {
				t.Errorf("message %q, mode %s", resp.Message, s.currentConfig().Pulse.Mode)
			}
		})
	}
}

// With no node Active the switch placed the whole group itself, without asking.
func TestSwitchingToActiveActiveWithNoActivePlacesNothingItself(t *testing.T) {
	passive := membership.Claim{Status: membership.StatusPassive}
	s := newResetMemberCluster(t, "active-passive", passive, passive, answersFor("10.0.0.1"), answersFor(), true)

	resp, err := s.SetMode(context.Background(), &rpc.SetModeRequest{Mode: "active-active"})

	if err != nil || !resp.Success {
		t.Fatalf("SetMode = %v, %v", resp, err)
	}
	for _, id := range []string{"a", "b"} {
		if claim := s.memberList.GetMemberByID(id).Claim(); claim.Status != membership.StatusPassive || len(claim.ActiveIPs) != 0 {
			t.Errorf("%s was given %v by the switch", id, claim)
		}
	}
}

// A check cut short leaves everything unchecked, which on its own does not refuse.
func TestAnInterruptedCheckChangesNothing(t *testing.T) {
	passive := membership.Claim{Status: membership.StatusPassive}
	active := membership.Claim{Status: membership.StatusActive}
	// The operator gives up while the first address is being asked about.
	giveUp := func(cancel func()) probeFunc {
		return func(string, string) (string, bool, error) {
			cancel()
			return "", false, context.Canceled
		}
	}

	t.Run("removal", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		s := newResetMemberCluster(t, "active-passive", passive, passive, giveUp(cancel), cannotAsk, true)
		if resp, err := s.Leave(ctx, &rpc.LeaveRequest{NodeId: "c"}); err != nil || resp.Success {
			t.Errorf("Leave = %v, %v; want a refusal", resp, err)
		}
		if s.memberList.GetMemberByID("c") == nil {
			t.Error("c was removed")
		}
	})
	t.Run("mode switch", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		s := newResetMemberCluster(t, "active-active", active, active, giveUp(cancel), cannotAsk, true)
		if resp, err := s.SetMode(ctx, &rpc.SetModeRequest{Mode: "active-passive"}); err != nil || resp.Success {
			t.Errorf("SetMode = %v, %v; want a refusal", resp, err)
		}
		if mode := s.currentConfig().Pulse.Mode; mode != "active-active" {
			t.Errorf("mode = %s", mode)
		}
	})
}

// A reset takes a few seconds to be noticed. Until then the member still counts as
// Active, with its addresses, and can be the node the switch would choose.
func TestTheModeSwitchDoesNotTrustAnUnnoticedReset(t *testing.T) {
	const one, two = "10.0.0.1/24", "10.0.0.2/24"
	active := func(ips ...string) membership.Claim {
		return membership.Claim{Status: membership.StatusActive, ActiveIPs: ips}
	}
	for _, tc := range []struct {
		name    string
		a, c    membership.Claim
		probe   probeFunc
		message string
	}{
		{"it still holds one", active(one), active(two), answersFor("10.0.0.2"), "10.0.0.2"},
		{"it would be given the group", active(), active(one, two), answersFor(), "Try again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newResetMemberCluster(t, "active-active", tc.a, active(), tc.probe, answersFor(), true)
			s.memberList.GetMemberByID("c").SetClaim(tc.c)

			resp, err := s.SetMode(context.Background(), &rpc.SetModeRequest{Mode: "active-passive"})

			if err != nil || resp.Success || !strings.Contains(resp.Message, tc.message) {
				t.Errorf("SetMode = %v, %v; want a refusal with %q", resp, err, tc.message)
			}
		})
	}
}

// The node that gets the group has to be the one that was asked about it.
func TestTheModeIsNotSwitchedIfAnotherNodeWouldNowTakeTheGroup(t *testing.T) {
	active := func(ips ...string) membership.Claim {
		return membership.Claim{Status: membership.StatusActive, ActiveIPs: ips}
	}
	var s *Server
	moveToB := func(string, string) (string, bool, error) {
		s.memberList.GetMemberByID("a").SetClaim(active())
		s.memberList.GetMemberByID("b").SetClaim(active("10.0.0.1/24"))
		return "", false, nil
	}
	s = newResetMemberCluster(t, "active-active", active("10.0.0.1/24"), active(), moveToB, answersFor(), true)

	resp, err := s.SetMode(context.Background(), &rpc.SetModeRequest{Mode: "active-passive"})

	if err != nil || resp.Success || s.currentConfig().Pulse.Mode != "active-active" {
		t.Errorf("SetMode = %v, %v, mode %s; want a refusal", resp, err, s.currentConfig().Pulse.Mode)
	}
}

// Failing over past such a peer is not held up (ADR-0002), but a removal can wait.
func TestATwoNodeClusterDoesNotRemoveAReimagedPeerThatHoldsAnAddress(t *testing.T) {
	passive := membership.Claim{Status: membership.StatusPassive}
	s := newResetMemberCluster(t, "active-passive", passive, passive, answersFor("10.0.0.1"), answersFor(), false)
	delete(s.config.Nodes, "b")
	s.memberList.ForgetMember("b")
	putResetNodeAt(t, s, "c", "c-reset", resetNewCertificate)

	if why := s.findStranger(context.Background(), s.config); why != nil {
		t.Errorf("a failover would be held up: %v", why)
	}
	if err := s.whyNotRemove(context.Background(), "c"); err == nil || !strings.Contains(err.Error(), "10.0.0.1") {
		t.Errorf("err = %v, want it to name the held address", err)
	}
}

// With two reset machines nobody can tell from here which one holds it, so the
// refusal must not send the operator only to the one being removed.
func TestTheRefusalNamesEveryResetMachine(t *testing.T) {
	passive := membership.Claim{Status: membership.StatusPassive}
	s := newResetMemberCluster(t, "active-passive", passive, passive, answersFor("10.0.0.1"), answersFor(), true)
	putResetNodeAt(t, s, "b", "b-reset", resetPlaintext)

	err := s.whyNotRemove(context.Background(), "c")

	for _, want := range []string{"b-reset", "c-reset", "10.0.0.1", "02:42:ac:11:00:02"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to mention %s", err, want)
		}
	}
}
