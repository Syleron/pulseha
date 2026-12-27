package server

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

// maintenanceCluster is three real servers that reach each other over loopback and
// hold the same config at the same version, with node-a Active. node-b starts parked
// in Maintenance, as a node that has just joined does, when parked is set.
func maintenanceCluster(t *testing.T, parked bool) map[string]*Server {
	t.Helper()
	ids := []string{"node-a", "node-b", "node-c"}
	cluster := map[string]*Server{}
	for i, id := range ids {
		peers := append(append([]string{}, ids[:i]...), ids[i+1:]...)
		s, _ := newConfigSyncTestServer(t, id, peers...)
		s.broadcastTrigger = make(chan struct{}, 1)
		cluster[id] = s
	}
	// Each server's own cleanup waits only for itself and then puts config.CONFIG_LOCATION
	// back, which another one may still be saving to. Runs once the listeners below are
	// stopped, so nothing new starts.
	t.Cleanup(func() {
		for _, s := range cluster {
			s.awaitConfigRepairs()
		}
		for _, s := range cluster {
			s.awaitAsyncReconfigures()
		}
	})
	for _, id := range ids {
		ip, port := serveServer(t, cluster[id])
		for _, s := range cluster {
			pointAt(s, id, ip, port)
		}
	}
	for _, s := range cluster {
		s.config.Nodes["node-b"].Maintenance = parked
		s.memberList.UpdateConfig(s.config)
		for _, id := range ids {
			status := membership.StatusPassive
			switch {
			case id == "node-a":
				status = membership.StatusActive
			case id == "node-b" && parked:
				status = membership.StatusMaintenance
			}
			s.memberList.GetMemberByID(id).SetStatus(status)
		}
		setStamp(s, 5, "node-a")
	}
	return cluster
}

// maintenanceAlone is node-b with peers that refuse connections. Servers here share one
// config path, so a test that reads or moves the file has to be the only one writing it.
func maintenanceAlone(t *testing.T) *Server {
	t.Helper()
	s, _ := newConfigSyncTestServer(t, "node-b", "node-a", "node-c")
	for id, port := range map[string]string{"node-a": "1", "node-c": "2"} {
		pointAt(s, id, "127.0.0.1", port)
	}
	s.memberList.GetMemberByID("node-b").SetStatus(membership.StatusPassive)
	setStamp(s, 5, "node-a")
	return s
}

// broadcastIfAsked does what the broadcaster goroutine would: one pass if a mutation
// asked for it, and nothing if none did.
func broadcastIfAsked(s *Server) {
	select {
	case <-s.broadcastTrigger:
		s.broadcastConfigToPeersOnce()
	default:
	}
}

func maintenanceFlag(t *testing.T, s *Server, id string) bool {
	t.Helper()
	node := copyConfig(t, s).Nodes[id]
	if node == nil {
		t.Fatalf("no entry for %s", id)
	}
	return node.Maintenance
}

// The flag was saved on the node it describes and sent to nobody. Every other node went
// on holding the value from the join, and since the flag is part of the config's
// fingerprint they reported the config as diverged from then on.
func TestMaintenanceReachesEveryNodesConfig(t *testing.T) {
	for _, enable := range []bool{true, false} {
		for _, asked := range []string{"node-a", "node-b"} {
			name := map[bool]string{true: "enter", false: "leave"}[enable] + " asked of " + asked
			t.Run(name, func(t *testing.T) {
				cluster := maintenanceCluster(t, !enable)

				resp, err := cluster[asked].SetMaintenance(context.Background(),
					&rpc.SetMaintenanceRequest{NodeId: "node-b", Enable: enable})
				if err != nil || !resp.Success {
					t.Fatalf("SetMaintenance = %+v, %v", resp, err)
				}
				broadcastIfAsked(cluster["node-b"])

				want := configStamp{version: 6, origin: "node-b"}
				status := membership.StatusPassive
				if enable {
					status = membership.StatusMaintenance
				}
				hash := hashOfServer(t, cluster["node-b"])
				for id, s := range cluster {
					if got := maintenanceFlag(t, s, "node-b"); got != enable {
						t.Errorf("%s holds maintenance = %v for node-b, want %v", id, got, enable)
					}
					if got := heldStamp(s); got != want {
						t.Errorf("%s holds version %+v, want %+v", id, got, want)
					}
					if got := hashOfServer(t, s); got != hash {
						t.Errorf("%s's config still differs from node-b's", id)
					}
					if got := s.memberList.GetMemberByID("node-b").GetStatus(); got != status {
						t.Errorf("%s has node-b as %s, want %s", id,
							membership.StatusToString(got), membership.StatusToString(status))
					}
				}
			})
		}
	}
}

// A node that missed the config broadcast hears of the new version on the status one that
// follows it, and fetches the config itself.
func TestANodeThatMissedAMaintenanceChangePullsIt(t *testing.T) {
	cluster := maintenanceCluster(t, true)
	if resp, err := cluster["node-b"].SetMaintenance(context.Background(), &rpc.SetMaintenanceRequest{}); err != nil || !resp.Success {
		t.Fatalf("SetMaintenance = %+v, %v", resp, err)
	}

	// No broadcast pass is run here, so what node-c learns it went and got.
	c := cluster["node-c"]
	c.awaitConfigRepairs()
	if maintenanceFlag(t, c, "node-b") {
		t.Error("node-c still holds node-b in Maintenance")
	}
	if got, want := heldStamp(c), (configStamp{version: 6, origin: "node-b"}); got != want {
		t.Errorf("node-c holds version %+v, want %+v", got, want)
	}
}

// Clusters that ran an older build hold the difference already, at one version, so
// nothing about it looks out of date. Repeating the command puts it right.
func TestRepeatingAMaintenanceCommandPublishesItAgain(t *testing.T) {
	for _, enable := range []bool{true, false} {
		t.Run(map[bool]string{true: "enable", false: "disable"}[enable], func(t *testing.T) {
			cluster := maintenanceCluster(t, enable)
			for _, id := range []string{"node-a", "node-c"} {
				cluster[id].config.Nodes["node-b"].Maintenance = !enable
			}

			resp, err := cluster["node-b"].SetMaintenance(context.Background(), &rpc.SetMaintenanceRequest{Enable: enable})
			if err != nil || !resp.Success {
				t.Fatalf("SetMaintenance = %+v, %v", resp, err)
			}
			broadcastIfAsked(cluster["node-b"])

			for id, s := range cluster {
				if got := maintenanceFlag(t, s, "node-b"); got != enable {
					t.Errorf("%s holds maintenance = %v for node-b, want %v", id, got, enable)
				}
			}
		})
	}
}

// The flag is this node's own to say, so a config that carries it differently is
// corrected, and the correction published: kept only here, no other node would learn it.
func TestThisNodesMaintenanceSurvivesAConfigThatDiffers(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mine, incoming bool
		published      bool
	}{
		{"left here, parked there", false, true, true},
		{"parked here, left there", true, false, true},
		{"parked in both", true, true, false},
		{"left in both", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newConfigSyncTestServer(t, "node-c", "node-a", "node-b")
			s.config.Nodes["node-c"].Maintenance = tc.mine
			setStamp(s, 1, "node-c")
			sent := copyConfig(t, s)
			sent.Nodes["node-c"].Maintenance = tc.incoming
			sent.Nodes["node-b"].Maintenance = true

			from := configStamp{version: 2, origin: "node-a"}
			applyConfigPayload(t, s, sent, nil, "node-a", from)
			s.awaitAsyncReconfigures()

			if got := maintenanceFlag(t, s, "node-c"); got != tc.mine {
				t.Errorf("own flag = %v, want %v kept", got, tc.mine)
			}
			if !maintenanceFlag(t, s, "node-b") {
				t.Error("node-b's flag was not taken from the config")
			}
			want := from
			if tc.published {
				want = configStamp{version: 3, origin: "node-c"}
			}
			if stamp := heldStamp(s); stamp != want {
				t.Errorf("stamp = %+v, want %+v", stamp, want)
			}
		})
	}
}

// A node that has just joined has no entry of its own yet. It takes the one the cluster
// made for it, parked, and does not publish itself out of Maintenance.
func TestAJoiningNodeStaysParked(t *testing.T) {
	s, _ := newConfigSyncTestServer(t, "node-c", "node-a", "node-b")
	sent := copyConfig(t, s)
	sent.Nodes["node-c"].Maintenance = true
	s.config.Nodes = map[string]*config.Node{}

	from := configStamp{version: 4, origin: "node-a"}
	applyConfigPayload(t, s, sent, nil, "node-a", from)
	s.awaitAsyncReconfigures()

	if !maintenanceFlag(t, s, "node-c") {
		t.Error("the joining node is not parked in Maintenance")
	}
	if stamp := heldStamp(s); stamp != from {
		t.Errorf("stamp = %+v, want the incoming %+v: nothing of this node's differed", stamp, from)
	}
}

// The saved file has to hold the flag and the version made for it, or the node starts
// again with a clock it cannot trust.
func TestMaintenanceIsSavedWithItsVersion(t *testing.T) {
	s := maintenanceAlone(t)
	if resp, err := s.SetMaintenance(context.Background(), &rpc.SetMaintenanceRequest{Enable: true}); err != nil || !resp.Success {
		t.Fatalf("SetMaintenance = %+v, %v", resp, err)
	}

	raw, err := os.ReadFile(config.CONFIG_LOCATION)
	if err != nil {
		t.Fatal(err)
	}
	var saved config.Config
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if !saved.Nodes["node-b"].Maintenance {
		t.Error("the flag is not in the saved config")
	}
	hash, err := sharedConfigHash(&saved)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Stamp.Version != 6 || saved.Stamp.Content != hash {
		t.Errorf("saved stamp = %+v, want version 6 for the content saved with it (%s)", saved.Stamp, hash)
	}
}

// The flag is in force and published either way, but the operator has to know that a
// restart would bring the old one back.
func TestMaintenanceSaysWhenItCouldNotBeSaved(t *testing.T) {
	s := maintenanceAlone(t)
	config.CONFIG_LOCATION = filepath.Join(t.TempDir(), "missing", "config.json")
	for _, enable := range []bool{true, false} {
		resp, err := s.SetMaintenance(context.Background(), &rpc.SetMaintenanceRequest{Enable: enable})
		if err != nil || !resp.Success || !strings.Contains(resp.Message, "not saved") {
			t.Errorf("SetMaintenance(%v) = %+v, %v; want success that says it was not saved", enable, resp, err)
		}
		if maintenanceFlag(t, s, "node-b") != enable {
			t.Errorf("the flag is not %v", enable)
		}
	}
}

// `cluster join` ends by telling the operator to assign the new node its groups and then
// take it out of maintenance, and both are asked of one node, one straight after the
// other. The node taken out publishes on top of the config it holds, so a change that had
// not reached it yet was published away: the versions tie, and the higher id wins.
func TestMaintenanceKeepsAChangeMadeAroundIt(t *testing.T) {
	for _, mode := range []string{"active-active", "active-passive"} {
		for _, first := range []string{"change", "maintenance"} {
			t.Run(mode+", "+first+" first", func(t *testing.T) {
				cluster := maintenanceCluster(t, true)
				for _, s := range cluster {
					s.config.Pulse.Mode = mode
				}
				a := cluster["node-a"]
				change := func() {
					if resp, err := a.SetCapacity(context.Background(), &rpc.SetCapacityRequest{NodeId: "node-b", Capacity: 7}); err != nil || !resp.Success {
						t.Fatalf("SetCapacity = %+v, %v", resp, err)
					}
				}
				if first == "change" {
					change()
				}
				if resp, err := a.SetMaintenance(context.Background(), &rpc.SetMaintenanceRequest{NodeId: "node-b"}); err != nil || !resp.Success {
					t.Fatalf("SetMaintenance = %+v, %v", resp, err)
				}
				if first != "change" {
					change()
				}
				// Only now do the broadcasters get their turn.
				broadcastIfAsked(a)
				broadcastIfAsked(cluster["node-b"])

				for id, s := range cluster {
					s.awaitConfigRepairs()
					node := copyConfig(t, s).Nodes["node-b"]
					if node.Capacity != 7 {
						t.Errorf("%s lost the change made on node-a", id)
					}
					if node.Maintenance {
						t.Errorf("%s still holds node-b in Maintenance", id)
					}
				}
			})
		}
	}
}

// fullDiskPeer cannot store a config, and records whether it was asked for anything else.
type fullDiskPeer struct {
	rpc.UnimplementedServerServer
	asked atomic.Bool
}

func (p *fullDiskPeer) ConfigSync(context.Context, *rpc.ConfigSyncRequest) (*rpc.ConfigSyncResponse, error) {
	return &rpc.ConfigSyncResponse{Message: "failed to save synchronized configuration: no space left on device"}, nil
}

func (p *fullDiskPeer) SetMaintenance(context.Context, *rpc.SetMaintenanceRequest) (*rpc.SetMaintenanceResponse, error) {
	p.asked.Store(true)
	return &rpc.SetMaintenanceResponse{Success: true}, nil
}

// A target that cannot take this node's config would publish without it, so it is not
// asked, and the operator is told what does work.
func TestMaintenanceOfANodeThatCannotStoreAConfigSaysWhatToDo(t *testing.T) {
	s := maintenanceAlone(t)
	peer := &fullDiskPeer{}
	host, port, err := net.SplitHostPort(serveVoter(t, peer))
	if err != nil {
		t.Fatal(err)
	}
	pointAt(s, "node-a", host, port)

	resp, err := s.SetMaintenance(context.Background(), &rpc.SetMaintenanceRequest{NodeId: "node-a", Enable: true})
	if err != nil || resp.Success || !strings.Contains(resp.Message, "no space left") || !strings.Contains(resp.Message, "run the command on that node") {
		t.Errorf("SetMaintenance = %+v, %v; want a refusal with the reason and what to do", resp, err)
	}
	if peer.asked.Load() {
		t.Error("the target was asked although it could not take this node's config")
	}
}

// A sync reloads the config from disk in the background, and a command can edit the one
// in memory meanwhile. The reload saw only that the config was still the same object, and
// put the old values back under the version made for the new ones.
func TestAReloadKeepsAChangeMadeWhileItRan(t *testing.T) {
	s := maintenanceAlone(t)

	s.RLock()
	done := make(chan error, 1)
	go func() { done <- s.Reconfigure() }()
	// It has read the config once it is waiting to install it, which shuts new readers out.
	for deadline := time.Now().Add(10 * time.Second); s.TryRLock(); time.Sleep(time.Millisecond) {
		s.RUnlock()
		if time.Now().After(deadline) {
			s.RUnlock()
			t.Fatal("the reload never got as far as installing the config")
		}
	}
	s.config.Lock()
	s.config.Nodes["node-b"].Maintenance = true
	s.config.Unlock()
	s.nextConfigStamp("node-b")
	s.RUnlock()
	<-done // It cannot bind this address, which is after the part under test.

	if !maintenanceFlag(t, s, "node-b") {
		t.Error("the reload undid a change made while it ran")
	}
}

// A node that is behind the cluster must not publish: its config would be refused, or
// win a tie against a change it never saw. Refused before anything has moved.
func TestMaintenanceWaitsForACurrentConfig(t *testing.T) {
	for _, enable := range []bool{true, false} {
		t.Run(map[bool]string{true: "enter", false: "leave"}[enable], func(t *testing.T) {
			s := maintenanceCluster(t, !enable)["node-b"]
			before := s.memberList.GetMemberByID("node-b").GetStatus()
			s.markConfigStale(configStaleSuperseded)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			resp, err := s.SetMaintenance(ctx, &rpc.SetMaintenanceRequest{Enable: enable})
			if err != nil || resp.Success || !strings.Contains(resp.Message, "not current") {
				t.Fatalf("SetMaintenance = %+v, %v; want a refusal that says the config is not current", resp, err)
			}
			if got := s.memberList.GetMemberByID("node-b").GetStatus(); got != before {
				t.Errorf("status = %s, want it left as %s", membership.StatusToString(got), membership.StatusToString(before))
			}
			if maintenanceFlag(t, s, "node-b") == enable {
				t.Error("the flag changed on a refused request")
			}
			if stamp := heldStamp(s); stamp.version != 5 {
				t.Errorf("version = %d, want 5", stamp.version)
			}
		})
	}
}

// node-b sees no other node available and refuses. node-a, which passed the request on,
// recorded node-b as in Maintenance all the same and told the cluster so.
func TestARefusedMaintenanceRequestChangesNothingOnTheNodeAsked(t *testing.T) {
	cluster := maintenanceCluster(t, false)
	for _, id := range []string{"node-a", "node-c"} {
		cluster["node-b"].memberList.GetMemberByID(id).SetStatus(membership.StatusUnknown)
	}

	resp, err := cluster["node-a"].SetMaintenance(context.Background(),
		&rpc.SetMaintenanceRequest{NodeId: "node-b", Enable: true})
	if err != nil || resp.Success {
		t.Fatalf("SetMaintenance = %+v, %v; want node-b's refusal", resp, err)
	}
	for id, s := range cluster {
		if got := s.memberList.GetMemberByID("node-b").GetStatus(); got != membership.StatusPassive {
			t.Errorf("%s has node-b as %s after a refused request", id, membership.StatusToString(got))
		}
		if maintenanceFlag(t, s, "node-b") {
			t.Errorf("%s holds node-b in Maintenance after a refused request", id)
		}
	}
}

// Asked for while the certificate guard already holds the node in Maintenance, the
// operator's request used to be answered "already" and forgotten, so the guard letting
// go put the node back in service.
func TestMaintenanceAskedForUnderTheIdentityGuardOutlastsIt(t *testing.T) {
	s := maintenanceCluster(t, false)["node-b"]
	member := s.memberList.GetMemberByID("node-b")
	member.SetStatus(membership.StatusMaintenance)
	s.identityGuardHeld = true

	if resp, err := s.SetMaintenance(context.Background(), &rpc.SetMaintenanceRequest{Enable: true}); err != nil || !resp.Success {
		t.Fatalf("SetMaintenance = %+v, %v", resp, err)
	}
	s.releaseIdentityGuard()

	if got := member.GetStatus(); got != membership.StatusMaintenance {
		t.Errorf("status = %s once the guard let go, want Maintenance", membership.StatusToString(got))
	}
	if !maintenanceFlag(t, s, "node-b") {
		t.Error("the operator's request was not recorded")
	}
}
