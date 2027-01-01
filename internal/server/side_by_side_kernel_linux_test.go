package server

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/network"
	"github.com/vishvananda/netlink"
)

// A takeover on real interfaces: none waits for another's announcement, which takes about four
// seconds, nor for one that the node does not have.
func TestEveryInterfaceComesUpAtOnceKernel(t *testing.T) {
	if os.Getenv("PULSEHA_TRANSFER_KERNEL_TEST") != "1" {
		t.Skip("requires isolated NET_ADMIN Linux container")
	}
	// The missing one is the first in order.
	addresses := map[string]string{"side-1": "10.254.81.1/24", "side-2": "10.254.82.1/24", "side-3": "10.254.83.1/24"}
	for iface := range addresses {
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
	}
	const missing = "10.254.80.1/24"
	node := func(t *testing.T) *Server {
		s := newVotingServer(t, "a")
		t.Cleanup(func() {
			s.ipMonitor.Stop()
			for iface, ip := range addresses {
				_ = network.BringIPdown(iface, ip)
			}
		})
		s.config.Pulse.Mode = "active-passive"
		s.config.Nodes = map[string]*config.Node{"a": s.config.Nodes["a"]}
		s.config.Groups = map[string][]string{"gone": {missing}}
		s.config.Nodes["a"].IPGroups = map[string][]string{"side-0": {"gone"}}
		for iface, ip := range addresses {
			s.config.Groups[iface] = []string{ip}
			s.config.Nodes["a"].IPGroups[iface] = []string{iface}
		}
		for _, id := range []string{"b", "c"} {
			s.memberList.ForgetMember(id)
		}
		s.memberList.GetMemberByID("a").SetClaim(membership.Claim{Status: membership.StatusActive})
		return s
	}
	check := func(t *testing.T) {
		t.Helper()
		waitFor(t, 2*time.Second, func() bool {
			for iface, ip := range addresses {
				if up, on, err := network.CheckIfIPExists(ip); err != nil || !up || on != iface {
					return false
				}
			}
			return true
		}, "an interface waited for another")
	}

	t.Run("by the enforce pass", func(t *testing.T) {
		s := node(t)
		s.ipMonitor.TriggerEnforce()
		check(t)
	})
	t.Run("by a transfer", func(t *testing.T) {
		s := node(t)
		monitor := s.ipMonitor
		s.ipMonitor = nil // the enforce pass would bring them up as well
		defer func() { s.ipMonitor = monitor }()
		ips := []string{missing}
		for _, ip := range addresses {
			ips = append(ips, ip)
		}
		done := make(chan error, 1)
		go func() { done <- s.OrchestrateIPFailover("", "a", ips) }()
		check(t)
		if err := <-done; err == nil || !strings.Contains(err.Error(), "side-0") || strings.Contains(err.Error(), "side-1") {
			t.Errorf("reported %v, want only the missing interface", err)
		}
		if got := s.memberList.GetMemberByID("a").GetActiveIPs(); len(got) != len(addresses) {
			t.Errorf("the node is recorded with %v", got)
		}
	})
}
