package server

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/network"
	"github.com/syleron/pulseha/rpc"
	"github.com/vishvananda/netlink"
)

// END-3918 on real interfaces: what the Active serves is what it says it holds, however the
// address came up, and an address it has no interface for does not hold the others back.
func TestHeldAddressesAreRecordedKernel(t *testing.T) {
	if os.Getenv("PULSEHA_TRANSFER_KERNEL_TEST") != "1" {
		t.Skip("requires isolated NET_ADMIN Linux container")
	}
	const iface = "held-up"
	link := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: iface}, PeerName: iface + "p"}
	if err := netlink.LinkAdd(link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = netlink.LinkDel(link) })
	for _, name := range []string{iface, iface + "p"} {
		l, err := netlink.LinkByName(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := netlink.LinkSetUp(l); err != nil {
			t.Fatal(err)
		}
	}

	const first, second, lone = "10.254.90.1/24", "10.254.90.2/24", "10.254.91.1/24"
	hosted := []string{first, second}
	node := func(t *testing.T) (*Server, *membership.Member) {
		s := newVotingServer(t, "a")
		t.Cleanup(func() {
			s.ipMonitor.Stop()
			for _, ip := range []string{first, second, lone} {
				_ = network.BringIPdown(iface, ip)
			}
		})
		s.config.Pulse.Mode = "active-passive"
		s.config.Groups = map[string][]string{"group": hosted, "lone": {lone}}
		s.config.Nodes = map[string]*config.Node{"a": s.config.Nodes["a"]}
		s.config.Nodes["a"].IPGroups = map[string][]string{iface: {"group"}}
		for _, id := range []string{"b", "c"} {
			s.memberList.ForgetMember(id)
		}
		return s, s.memberList.GetMemberByID("a")
	}
	check := func(t *testing.T, member *membership.Member) {
		t.Helper()
		got := member.GetActiveIPs()
		slices.Sort(got)
		if !slices.Equal(got, hosted) {
			t.Errorf("the node says it holds %v, want %v", got, hosted)
		}
		for _, ip := range hosted {
			if up, on, err := network.CheckIfIPExists(ip); err != nil || !up || on != iface {
				t.Errorf("%s is not up (%v)", ip, err)
			}
		}
		if up, _, err := network.CheckIfIPExists(lone); err != nil || up {
			t.Errorf("%s, which the node cannot host, is up (%v)", lone, err)
		}
	}

	t.Run("brought up by the enforce pass", func(t *testing.T) {
		s, member := node(t)
		member.SetClaim(membership.Claim{Status: membership.StatusActive})
		s.ipMonitor.TriggerEnforce()
		waitFor(t, 2*time.Second, func() bool { return len(member.GetActiveIPs()) == 2 }, "nothing was recorded before the announcement was over")
		check(t, member)
	})
	t.Run("found up by the enforce pass", func(t *testing.T) {
		s, member := node(t)
		member.SetClaim(membership.Claim{Status: membership.StatusActive})
		for _, ip := range hosted {
			if err := network.BringIPup(iface, ip); err != nil {
				t.Fatal(err)
			}
		}
		s.ipMonitor.TriggerEnforce()
		waitFor(t, 2*time.Second, func() bool { return len(member.GetActiveIPs()) == 2 }, "nothing was recorded")
		check(t, member)
	})
	t.Run("one that fails to come up", func(t *testing.T) {
		s, member := node(t)
		member.SetClaim(membership.Claim{Status: membership.StatusActive})
		s.config.Nodes["a"].IPGroups = map[string][]string{iface: {"group"}, "no-such-if": {"lone"}}
		s.ipMonitor.TriggerEnforce()
		waitFor(t, 2*time.Second, func() bool { return len(member.GetActiveIPs()) >= 2 }, "nothing was recorded")
		time.Sleep(time.Second)
		check(t, member)
	})
	t.Run("promoted with one it cannot host", func(t *testing.T) {
		s, member := node(t)
		transferred := false
		s.afterPromotionTransfer = func() { transferred = true }
		member.SetClaim(membership.Claim{Status: membership.StatusPassive})
		s.performPromotionAsync("a", nil, false)
		if !transferred {
			t.Error("the transfer did not complete")
		}
		check(t, member)
	})
	demoteFrom := func(t *testing.T, groups map[string][]string, held ...string) {
		t.Helper()
		s, member := node(t)
		if groups != nil {
			s.config.Nodes["a"].IPGroups = groups
		}
		member.SetClaim(membership.Claim{Status: membership.StatusActive, ActiveIPs: hosted})
		for _, ip := range held {
			if err := network.BringIPup(iface, ip); err != nil {
				t.Fatal(err)
			}
		}
		resp, err := s.MakePassive(context.Background(), &rpc.MakePassiveRequest{NodeId: "a"})
		if err != nil || !resp.Success {
			t.Errorf("the demotion was refused: %v, %v", resp, err)
		}
		if got := member.GetStatus(); got != membership.StatusPassive {
			t.Errorf("the node is %s after the demotion", membership.StatusToString(got))
		}
		for _, ip := range held {
			if up, _, err := network.CheckIfIPExists(ip); err != nil || up {
				t.Errorf("%s is still up (%v)", ip, err)
			}
		}
	}
	demote := func(t *testing.T, held ...string) { t.Helper(); demoteFrom(t, nil, held...) }
	missing := map[string][]string{iface: {"group"}, "no-such-if": {"lone"}}
	t.Run("demoted with an interface missing", func(t *testing.T) { demoteFrom(t, missing, first, second) })
	t.Run("demoted with an address on another interface than its own", func(t *testing.T) { demoteFrom(t, missing, first, second, lone) })
	t.Run("demoted with one it cannot host", func(t *testing.T) { demote(t, first, second) })
	t.Run("demoted holding one it can no longer host", func(t *testing.T) { demote(t, first, second, lone) })
}
