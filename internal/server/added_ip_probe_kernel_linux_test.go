package server

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/syleron/pulseha/packages/network"
	"github.com/syleron/pulseha/rpc"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// The unit tests replace the probe, so they cannot show that the argv is one
// arping accepts, that an address in use is answered for, or that the exit
// codes mean what interpretDuplicateProbe reads into them. This does, on a veth
// pair: one end stands in for the segment the cluster's interface is on, the
// other for the host that already has the address.
//
// Opt-in, on the same terms as TestIPTransferKernel: an isolated Linux
// container with NET_ADMIN, NET_RAW and arping. Never touches a host interface.
func TestDuplicateAddressProbeKernel(t *testing.T) {
	if os.Getenv("PULSEHA_TRANSFER_KERNEL_TEST") != "1" {
		t.Skip("requires isolated NET_ADMIN Linux container")
	}

	const (
		ours   = "dup-ours"
		theirs = "dup-theirs"
		taken  = "10.254.41.1"
		free   = "10.254.41.2"
	)
	link := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: ours}, PeerName: theirs}
	if err := netlink.LinkAdd(link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = netlink.LinkDel(link) })
	peer, err := netlink.LinkByName(theirs)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []netlink.Link{link, peer} {
		if err := netlink.LinkSetUp(l); err != nil {
			t.Fatal(err)
		}
	}
	if err := network.BringIPup(theirs, taken+"/24"); err != nil {
		t.Fatal(err)
	}

	// The interface asking holds no address at all, which is the ordinary state
	// of one that carries only floating IPs. The probe has to work from there.
	holder, held, err := network.ProbeAddress(ours, taken+"/24")
	if err != nil {
		t.Fatalf("probe of an address in use: %v", err)
	}
	if !held {
		t.Fatal("an address the other end holds was reported free")
	}
	if want := strings.ToLower(peer.Attrs().HardwareAddr.String()); holder != want {
		t.Errorf("holder = %q, want the other end's MAC %q", holder, want)
	}

	holder, held, err = network.ProbeAddress(ours, free+"/24")
	if err != nil {
		t.Fatalf("probe of a free address: %v", err)
	}
	if held || holder != "" {
		t.Fatalf("a free address was reported in use by %q", holder)
	}

	probeIPv6Kernel(t, ours, theirs, strings.ToLower(peer.Attrs().HardwareAddr.String()))

	// Both ends are in this namespace, so the taken address is one this node
	// holds, and that is not "elsewhere" whatever the wire says.
	if _, held, err := network.AddressHeldElsewhere(ours, taken+"/24"); err != nil || held {
		t.Fatalf("an address this node holds was reported held elsewhere: held=%v err=%v", held, err)
	}

	// And through the RPC. The handler's probe consults this node's own
	// addresses first, which in a shared namespace would hide the other end, so
	// the wire probe is put in its place directly.
	s := newAddIPTestServer(t)
	s.config.Nodes[s.config.Pulse.LocalNode].IPGroups = map[string][]string{ours: {"group1"}}
	s.probeAddedIP = network.ProbeAddress
	s.placeAddedIP = func(string, string) (bool, string) { return false, "" }

	resp, err := s.AddIPToGroup(context.Background(), &rpc.AddIPToGroupRequest{GroupName: "group1", Ip: taken + "/24", VerifyUnused: true})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || slices.Contains(s.config.Groups["group1"], taken+"/24") {
		t.Fatalf("an address in use was added: success=%v message=%q", resp.Success, resp.Message)
	}

	resp, err = s.AddIPToGroup(context.Background(), &rpc.AddIPToGroupRequest{GroupName: "group1", Ip: free + "/24", VerifyUnused: true})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Success || !slices.Contains(s.config.Groups["group1"], free+"/24") {
		t.Fatalf("a free address was refused: success=%v message=%q", resp.Success, resp.Message)
	}
}

// probeIPv6Kernel is the same question asked with neighbour discovery, first with
// link-local addresses at both ends and then with none, which is how the appliance's
// interfaces are.
func probeIPv6Kernel(t *testing.T, ours, theirs, theirMAC string) {
	t.Helper()
	const free = "fd00:254:41::ff"
	for i, linkLocal := range []bool{true, false} {
		if !linkLocal {
			for _, iface := range []string{ours, theirs} {
				link, err := netlink.LinkByName(iface)
				if err != nil {
					t.Fatal(err)
				}
				addrs, err := netlink.AddrList(link, netlink.FAMILY_V6)
				if err != nil || len(addrs) == 0 {
					t.Fatalf("%s had no link-local address to remove, so the first round did not use one: %v", iface, err)
				}
				for _, addr := range addrs {
					if err := netlink.AddrDel(link, &addr); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		taken := fmt.Sprintf("fd00:254:41::%d", i+1)
		if err := network.BringIPup(theirs, taken+"/64"); err != nil {
			t.Fatal(err)
		}
		// Asked while the other end is still bringing the address up. It does not
		// answer yet, and the question must not cost it the address.
		if flags := ipv6Flags(t, theirs, taken); flags&unix.IFA_F_TENTATIVE == 0 {
			t.Fatalf("link-local %v: the address was up at once (flags %#x), so this asked nothing", linkLocal, flags)
		}
		var holder string
		var held bool
		var err error
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && !held; {
			if holder, held, err = network.ProbeAddress(ours, taken+"/64"); err != nil {
				t.Fatal(err)
			}
		}
		if flags := ipv6Flags(t, theirs, taken); flags&unix.IFA_F_DADFAILED != 0 {
			t.Fatalf("link-local %v: asking made the other end give its address up (flags %#x)", linkLocal, flags)
		}
		if !held || holder != theirMAC {
			t.Fatalf("link-local %v: held=%v by %q, want the other end's MAC %q", linkLocal, held, holder, theirMAC)
		}
		start := time.Now()
		if holder, held, err := network.ProbeAddress(ours, free+"/64"); err != nil || held {
			t.Fatalf("link-local %v: a free address: holder=%q held=%v err=%v", linkLocal, holder, held, err)
		}
		if took := time.Since(start); took < 900*time.Millisecond || took > 3*time.Second {
			t.Errorf("listened for %s, want about a second", took)
		}
	}
	if _, _, err := network.ProbeAddress("lo", free+"/64"); err == nil {
		t.Error("an interface that cannot ask reported an answer")
	}
}

func ipv6Flags(t *testing.T, iface, ip string) int {
	t.Helper()
	link, err := netlink.LinkByName(iface)
	if err != nil {
		t.Fatal(err)
	}
	addrs, err := netlink.AddrList(link, netlink.FAMILY_V6)
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range addrs {
		if addr.IP.String() == ip {
			return addr.Flags
		}
	}
	t.Fatalf("%s is not on %s", ip, iface)
	return 0
}
