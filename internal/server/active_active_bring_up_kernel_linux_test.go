package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/network"
	"github.com/syleron/pulseha/rpc"
	"github.com/vishvananda/netlink"
)

// Found on three lab nodes: a surviving node given a failed node's address took it
// down again within milliseconds, every time, because the monitor pass BringUpIP
// wakes did not yet find the address among this node's assignments.
func TestActiveActiveBringUpKernel(t *testing.T) {
	if os.Getenv("PULSEHA_TRANSFER_KERNEL_TEST") != "1" {
		t.Skip("requires isolated NET_ADMIN Linux container")
	}
	const iface = "aa-up"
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

	for _, was := range []membership.MemberStatus{membership.StatusActive, membership.StatusPassive} {
		t.Run(membership.StatusToString(was), func(t *testing.T) {
			s := newVotingServer(t, "a")
			t.Cleanup(s.ipMonitor.Stop)
			var ips []string
			for i := range 2 {
				ips = append(ips, fmt.Sprintf("10.254.%d.%d/24", 50+int(was), i+1))
			}
			s.config.Groups = map[string][]string{"group": ips}
			s.config.Nodes["a"].IPGroups = map[string][]string{iface: {"group"}}
			local := s.memberList.GetMemberByID("a")
			local.SetClaim(membership.Claim{Status: was})
			// With its netlink watcher, which drops what is added to a node that is not Active.
			if err := s.ipMonitor.Start(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(200 * time.Millisecond)

			// One that cannot be confirmed is taken back, and so is becoming Active for it.
			s.ipVerificationSnapshot = func() (ipStateLookup, error) { return nil, errors.New("no netlink") }
			if resp, err := s.BringUpIP(context.Background(), &rpc.UpIpRequest{Iface: iface, Ips: ips[:1]}); err != nil || resp.Success {
				t.Errorf("an unconfirmed address: %v %v", resp, err)
			}
			if got := local.Claim(); got.Status != was || len(got.ActiveIPs) != 0 {
				t.Errorf("after it failed: claim = %v", got)
			}
			s.ipVerificationSnapshot = nil

			for _, ip := range ips {
				resp, err := s.BringUpIP(context.Background(), &rpc.UpIpRequest{Iface: iface, Ips: []string{ip}})
				if err != nil || len(resp.VerifiedIps) != 1 {
					t.Errorf("bringing up %s: %v %v", ip, resp, err)
				}
			}
			time.Sleep(500 * time.Millisecond) // any pass still running

			for _, ip := range ips {
				if held, _, err := network.CheckIfIPExists(ip); err != nil || !held {
					t.Errorf("%s was taken down again (%v)", ip, err)
				}
				if !slices.Contains(local.GetActiveIPs(), ip) {
					t.Errorf("%s is not in the node's claim", ip)
				}
			}

			// The node's own release pass is all there is when an unassign cannot reach it.
			// It arrives while a pass is running, after that pass worked out what to expect:
			// on the lab nodes the watcher then put the released address straight back.
			s.logger.SetOutput(&onLogLine{match: "ENFORCE: Current expectations", do: func() {
				s.config.Lock()
				defer s.config.Unlock()
				s.config.Nodes["a"].IPGroups = map[string][]string{iface: {}}
			}})
			s.ipMonitor.TriggerEnforce()
			time.Sleep(500 * time.Millisecond)
			for _, ip := range ips {
				if held, _, err := network.CheckIfIPExists(ip); err != nil || held {
					t.Errorf("%s is still up after its group was unassigned (%v)", ip, err)
				}
			}
		})
	}
	t.Run("an address removed meanwhile", func(t *testing.T) { removeWhileBringingUp(t, iface) })
	t.Run("an address that comes up while leaving", func(t *testing.T) { leaveWhileBringingUp(t, iface) })
}

// Found in review: an address that was being brought up when this node left came up after the
// others had been dropped, and nothing took it down.
func leaveWhileBringingUp(t *testing.T, iface string) {
	s := newRemovalServer(t)
	ips := []string{"10.254.70.1/24", "10.254.70.2/24"}
	s.config.Groups = map[string][]string{"group": ips}
	s.config.Nodes["a"].IPGroups = map[string][]string{iface: {"group"}}
	first := true
	s.releaseIP = func(iface, ip string) error {
		err := network.BringIPdown(iface, ip)
		if ip == ips[1] && first {
			first = false
			if err := network.BringIPup(iface, ips[0]); err != nil {
				t.Error(err)
			}
		}
		return err
	}
	s.leaveCluster()
	for _, ip := range ips {
		if held, _, err := network.CheckIfIPExists(ip); err != nil || held || first {
			t.Errorf("%s is up after leaving (%v)", ip, err)
		}
	}
}

// Found in review, 20 times out of 20: removed in the middle of this node bringing up its
// share, an address was not up yet, so the command said it was gone. It then came up, in no
// group, and nothing ever took it down.
func removeWhileBringingUp(t *testing.T, iface string) {
	prevLocation := config.CONFIG_LOCATION
	config.CONFIG_LOCATION = filepath.Join(t.TempDir(), "config.json")
	t.Cleanup(func() { config.CONFIG_LOCATION = prevLocation })
	s := newVotingServer(t, "a")
	t.Cleanup(s.ipMonitor.Stop)
	var ips []string
	for i := range 50 {
		ips = append(ips, fmt.Sprintf("10.254.60.%d/24", i+1))
	}
	last := ips[len(ips)-1]
	s.config.Groups = map[string][]string{"group": slices.Clone(ips)}
	s.config.Pulse.HealthCheckInterval, s.config.Pulse.FailOverInterval = 1000, 5000
	s.config.Pulse.FailOverLimit = 10000
	s.config.Nodes["a"].IPGroups = map[string][]string{iface: {"group"}}
	s.memberList.GetMemberByID("a").SetStatus(membership.StatusActive)

	placed := make(chan error, 1)
	go func() {
		placed <- s.memberList.Place(map[string][]string{"a": slices.Clone(ips)}, func() {})
	}()
	for deadline := time.Now().Add(5 * time.Second); ; {
		if held, _, _ := network.CheckIfIPExists(ips[0]); held {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first address never came up")
		}
	}
	resp, err := s.RemoveIPFromGroup(t.Context(), &rpc.RemoveIPFromGroupRequest{GroupName: "group", Ip: last})
	if err != nil || !resp.Success {
		t.Errorf("remove-ip: %v %v", resp, err)
	}
	if err := <-placed; err != nil {
		t.Error(err)
	}
	if held, _, err := network.CheckIfIPExists(last); err != nil || held {
		t.Errorf("%s is up after it was removed (%v)", last, err)
	}
	if held, _, err := network.CheckIfIPExists(ips[1]); err != nil || !held {
		t.Errorf("%s is not up (%v)", ips[1], err)
	}
}

// onLogLine is a log output that runs do the first time a line contains match.
type onLogLine struct {
	match string
	once  sync.Once
	do    func()
}

func (o *onLogLine) Write(line []byte) (int, error) {
	if bytes.Contains(line, []byte(o.match)) {
		o.once.Do(o.do)
	}
	return len(line), nil
}
