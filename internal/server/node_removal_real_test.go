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
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

// Removal between servers that are all real, on loopback. What two nodes do to each other's
// config at the same moment does not show against a stand-in peer.

type realNode struct {
	*Server
	mu       sync.Mutex
	released []string
}

// silence ends what makes the node send configs.
func (n *realNode) silence() {
	n.healthCheck.Stop()
	n.stopConfigBroadcaster()
}

// finish waits for the configs the node is applying, with no more of them coming in.
func (n *realNode) finish() {
	n.Lock()
	serving := n.grpcServer
	n.Unlock()
	if serving != nil {
		serving.GracefulStop()
	}
	n.configRepairs.Wait()
	n.asyncReconfigures.Wait()
}

type realCluster struct {
	t     *testing.T
	nodes map[string]*realNode
	cfg   *config.Config
	certs map[string]string // where each node keeps its certificate
}

// newRealCluster runs a server for each of ids. The ones in down are members too, but are not
// started; startNode does that, with the config the cluster began with.
func newRealCluster(t *testing.T, mode string, ids []string, down ...string) *realCluster {
	t.Helper()
	t.Setenv("PULSEHA_TEST", "true")
	c := &realCluster{t: t, nodes: map[string]*realNode{}, certs: map[string]string{}, cfg: &config.Config{
		Pulse: config.Local{ClusterToken: "secret", Mode: "active-active", TLSMode: mode,
			HealthCheckInterval: 200, FailOverInterval: 5000, FailOverLimit: 20000},
		Groups: map[string][]string{"group": {"10.0.0.1/32", "10.0.0.2/32"}}, Nodes: map[string]*config.Node{}}}
	var held []net.Listener // all at once, or one port is given out twice
	for _, id := range slices.Concat(ids, down) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, ln)
		c.certs[id] = t.TempDir()
		c.cfg.Nodes[id] = &config.Node{Hostname: "host-" + id, IP: "127.0.0.1", Port: fmt.Sprint(ln.Addr().(*net.TCPAddr).Port),
			TLSCert: mintIdentityInto(t, c.certs[id], id), IPGroups: map[string][]string{"pulseha-no-such-" + id: {"group"}}}
	}
	for _, ln := range held {
		ln.Close()
	}
	t.Cleanup(func() {
		// Nothing that a node still sends may be applied by one that is stopping. Applying a
		// config starts the health checks and the listener again, so this is done twice.
		for range 2 {
			for _, n := range c.nodes {
				n.silence()
			}
			for _, n := range c.nodes {
				n.finish()
			}
		}
		var stopping sync.WaitGroup
		for _, n := range c.nodes {
			stopping.Go(func() {
				n.silence()
				n.finish()
				n.Stop()
			})
		}
		stopping.Wait()
	})
	var starting sync.WaitGroup
	started := make([]*realNode, len(ids))
	for i, id := range ids {
		starting.Go(func() { started[i] = c.newNode(id) })
	}
	starting.Wait()
	for i, id := range ids {
		if started[i] == nil {
			t.FailNow()
		}
		c.nodes[id] = started[i]
	}
	for _, from := range ids {
		for _, to := range ids {
			if from != to && !eventually(func() bool { return c.nodes[from].reaches(to) }) {
				t.Fatalf("%s does not reach %s", from, to)
			}
		}
	}
	return c
}

func (n *realNode) reaches(id string) bool {
	cfg := n.currentConfig()
	peer, err := n.getPeerClient(id, cfg.Nodes[id])
	if err != nil {
		return false
	}
	reply, err := n.askPeerHealth(context.Background(), peer, cfg)
	return err == nil && reply.Success
}

func (c *realCluster) startNode(id string) *realNode {
	c.t.Helper()
	n := c.newNode(id)
	if n == nil {
		c.t.FailNow()
	}
	c.nodes[id] = n
	return n
}

func (c *realCluster) newNode(id string) *realNode {
	c.t.Helper()
	cfg := &config.Config{Pulse: c.cfg.Pulse, Groups: map[string][]string{}, Nodes: map[string]*config.Node{},
		Stamp: config.Stamp{Version: 5, Origin: "a"}}
	cfg.Pulse.LocalNode = id
	for name, ips := range c.cfg.Groups {
		cfg.Groups[name] = slices.Clone(ips)
	}
	for node, entry := range c.cfg.Nodes {
		own := *entry
		own.IPGroups = map[string][]string{"pulseha-no-such-" + node: {"group"}}
		cfg.Nodes[node] = &own
	}
	hash, err := sharedConfigHash(cfg)
	if err != nil {
		c.t.Error(err)
		return nil
	}
	cfg.Stamp.Content = hash

	logger := log.New(io.Discard)
	ml := membership.NewMemberList(cfg, logger)
	n := &realNode{Server: NewServer(cfg, logger, ml, membership.NewHealthChecker(ml, logger))}
	n.voteStatePath = filepath.Join(c.t.TempDir(), "votes.json")
	n.SetCertDir(c.certs[id])
	n.releaseIP = func(iface, ip string) error {
		n.mu.Lock()
		defer n.mu.Unlock()
		if on := iface + " " + ip; !slices.Contains(n.released, on) {
			n.released = append(n.released, on)
		}
		return nil
	}
	if err := n.Start(); err != nil {
		c.t.Error(err)
		return nil
	}
	return n
}

func (c *realCluster) remove(from, id string, force bool) *rpc.LeaveResponse {
	c.t.Helper()
	r, err := c.nodes[from].Leave(context.Background(), &rpc.LeaveRequest{NodeId: id, Force: force})
	if err != nil {
		c.t.Error(err)
	}
	return r
}

func (c *realCluster) addGroup(on, name string) {
	c.t.Helper()
	if r, err := c.nodes[on].CreateGroup(context.Background(), &rpc.CreateGroupRequest{Name: name}); err != nil || !r.Success {
		c.t.Errorf("creating %s on %s: %+v, %v", name, on, r, err)
	}
}

func (n *realNode) state() string {
	n.RLock()
	defer n.RUnlock()
	var groups []string
	for name := range n.config.Groups {
		groups = append(groups, name)
	}
	slices.Sort(groups)
	return nodeIDs(n.config) + " " + strings.Join(groups, ",")
}

// settle waits until every node of ids holds want, the members and then the groups.
func (c *realCluster) settle(what, want string, ids ...string) {
	c.t.Helper()
	for _, id := range ids {
		if !eventually(func() bool { return c.nodes[id].state() == want }) {
			c.t.Fatalf("%s: %s has %q, want %q", what, id, c.nodes[id].state(), want)
		}
	}
}

func (c *realCluster) hasLeft(what string, ids ...string) {
	c.t.Helper()
	for _, id := range ids {
		if n := c.nodes[id]; !eventually(func() bool { return n.currentConfig().Pulse.LocalNode == "" }) || n.state() != " " {
			c.t.Fatalf("%s: %s has not left: %q as %q", what, id, n.state(), n.currentConfig().Pulse.LocalNode)
		}
	}
}

func eventually(done func() bool) bool {
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if done() {
			return true
		}
	}
	return done()
}

// The removal has a version of its own. On top of a config that lacked the change it undid
// the change, which had been answered as made.
func TestAChangeMadeElsewhereAroundARemovalIsKept(t *testing.T) {
	c := newRealCluster(t, "", []string{"a", "b", "c"}, "x0", "x1", "x2")
	c.nodes["a"].stopConfigBroadcaster() // what it changes is not on its way to the others yet
	left, groups := []string{"a", "b", "c"}, []string{"group"}
	for i := range 3 {
		name := fmt.Sprintf("new%d", i)
		groups = append(groups, name)
		c.addGroup("a", name)
		// Of two versions with the same number the higher id wins, so b's would.
		if r := c.remove("b", fmt.Sprintf("x%d", i), true); !r.Success {
			t.Fatalf("%+v", r)
		}
		var rest []string
		for j := i + 1; j < 3; j++ {
			rest = append(rest, fmt.Sprintf("x%d", j))
		}
		c.settle(name, strings.Join(slices.Concat(left, rest), ",")+" "+strings.Join(groups, ","), "a", "b", "c")
	}
}

// drainedPeer creates a group on another node while it is being taken out of service.
type drainedPeer struct {
	memberPeer
	during func()
}

func (p *drainedPeer) SetMaintenance(ctx context.Context, req *rpc.SetMaintenanceRequest) (*rpc.SetMaintenanceResponse, error) {
	if !req.Leaving {
		p.note("published")
	}
	p.during()
	return p.memberPeer.SetMaintenance(ctx, req)
}

func TestAChangeMadeDuringTheDrainIsKept(t *testing.T) {
	c := newRealCluster(t, "", []string{"a", "b"}, "x")
	x := &drainedPeer{memberPeer: memberPeer{id: "x"}}
	x.during = func() {
		x.mu.Lock()
		_, sent := x.last.Groups["early"]
		x.mu.Unlock()
		if !sent { // an older build publishes what it holds
			t.Error("the node to be removed did not have the change made before the removal")
		}
		c.addGroup("b", "new")
	}
	serveAt(t, c.cfg.Nodes["x"], x)
	if !eventually(func() bool {
		return c.nodes["a"].reaches("x") && c.nodes["a"].memberList.GetMemberByID("b").GetStatus() != membership.StatusUnknown
	}) {
		t.Fatal("a does not see the others")
	}
	c.nodes["b"].stopConfigBroadcaster()
	c.addGroup("b", "early")
	if r := c.remove("a", "x", false); !r.Success {
		t.Fatalf("%+v", r)
	}
	c.settle("group", "a,b early,group,new", "a", "b")
	if slices.Contains(x.seen(), "published") {
		t.Error("the node was asked to publish that it is in maintenance; its version competes with a change made elsewhere")
	}
}

func serveAt(t *testing.T, node *config.Node, impl rpc.ServerServer) {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(node.IP, node.Port))
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	rpc.RegisterServerServer(g, impl)
	go g.Serve(ln)
	t.Cleanup(g.Stop)
}

// Each publishes a version with one of the two removals in it, and only one of them wins.
func TestTwoRemovalsOnDifferentNodesBothHold(t *testing.T) {
	for _, mode := range []string{"", config.TLSModeRequired} {
		c := newRealCluster(t, mode, []string{"a", "b", "c", "d"}, "x", "y")
		var both sync.WaitGroup
		both.Go(func() { c.remove("a", "c", true) })
		both.Go(func() { c.remove("b", "d", true) })
		both.Wait()
		c.settle("running", "a,b,x,y group", "a", "b")
		c.hasLeft("running", "c", "d")
		both.Go(func() { c.remove("a", "x", true) })
		both.Go(func() { c.remove("b", "y", true) })
		both.Wait()
		c.settle("down", "a,b group", "a", "b")
	}
}

// Each asks the other to remove it, and is told to leave while it waits for the answer.
func TestBothNodesOfAPairLeaveAtOnce(t *testing.T) {
	for _, mode := range []string{"", config.TLSModeRequired} {
		for range 4 {
			c := newRealCluster(t, mode, []string{"a", "b"})
			var both sync.WaitGroup
			for _, id := range []string{"a", "b"} {
				both.Go(func() {
					if r := c.remove(id, id, false); !r.Success {
						t.Errorf("%s: %+v", id, r)
					}
				})
			}
			both.Wait()
			c.hasLeft("leave", "a", "b")
			for id, n := range c.nodes {
				if n.mu.Lock(); len(n.released) != 2 {
					t.Errorf("%s released %v", id, n.released)
				}
				n.mu.Unlock()
			}
		}
	}
}

// The other node's config does not have the join, and can be newer than the one that has it.
// Whether the group is kept is not looked at: two changes at once compete, whatever they are.
func TestANodeThatJoinsAgainStaysWhenTheConfigChangesElsewhere(t *testing.T) {
	c := newRealCluster(t, "", []string{"a", "b", "c"})
	for i := range 3 {
		if r := c.remove("a", "c", true); !r.Success {
			t.Fatalf("%+v", r)
		}
		c.hasLeft("remove", "c")
		name := fmt.Sprintf("new%d", i)
		var both sync.WaitGroup
		both.Go(func() {
			r, err := c.nodes["c"].InitiateJoin(context.Background(), &rpc.InitiateJoinRequest{TargetHost: "127.0.0.1", TargetPort: c.cfg.Nodes["a"].Port,
				Token: "secret", NodeId: "c", BindIp: "127.0.0.1", BindPort: c.cfg.Nodes["c"].Port})
			if err != nil || !r.Success {
				t.Errorf("%+v, %v", r, err)
			}
		})
		both.Go(func() { c.addGroup("b", name) })
		both.Wait()
		if !eventually(func() bool {
			return c.nodes["a"].state() == c.nodes["b"].state() && c.nodes["b"].state() == c.nodes["c"].state()
		}) || !strings.HasPrefix(c.nodes["a"].state(), "a,b,c ") {
			t.Fatalf("a %q, b %q, c %q", c.nodes["a"].state(), c.nodes["b"].state(), c.nodes["c"].state())
		}
	}
}

// It was down, or cut off, and has the config and the addresses of before.
func TestANodeThatMissedItsRemovalIsToldAndLeaves(t *testing.T) {
	for _, mode := range []string{"", config.TLSModeRequired} {
		t.Run("tls_mode="+mode, func(t *testing.T) {
			c := newRealCluster(t, mode, []string{"a", "b"}, "c", "d")
			for _, id := range []string{"c", "d"} {
				if r := c.remove("a", id, false); !r.Success || !strings.Contains(r.Message, "leaves by itself") {
					t.Fatalf("%+v", r)
				}
			}
			c.settle("removed", "a,b group", "a", "b")
			n := c.startNode("c")
			c.hasLeft("back", "c")
			if n.mu.Lock(); len(n.released) != 2 {
				t.Errorf("released %v", n.released)
			}
			n.mu.Unlock()

			// By the command, whichever is first.
			d := c.startNode("d")
			if r, err := d.Leave(context.Background(), &rpc.LeaveRequest{NodeId: "d"}); err != nil || !r.Success && d.currentConfig().Pulse.LocalNode != "" {
				t.Errorf("%+v, %v", r, err)
			}
			c.hasLeft("command", "d")
			c.settle("after", "a,b group", "a", "b")
		})
	}
}

// Its machine takes the connection, and nothing answers. Its addresses are still up.
func TestAFrozenNodeIsOnlyRemovedWithForce(t *testing.T) {
	c := newRealCluster(t, "", []string{"a", "b"}, "x", "y")
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", c.cfg.Nodes["x"].Port))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if r := c.remove("a", "x", false); r.Success || !strings.Contains(r.Message, "--force") || c.nodes["a"].state() != "a,b,x,y group" {
		t.Errorf("%+v, %s", r, c.nodes["a"].state())
	}
	// Something else is at the address of the other, and hangs up.
	other, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", c.cfg.Nodes["y"].Port))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	go func() {
		for {
			conn, err := other.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	if r := c.remove("a", "y", false); !r.Success {
		t.Errorf("one that is not stuck: %+v", r)
	}
	if r := c.remove("a", "x", true); !r.Success {
		t.Errorf("with force: %+v", r)
	}
	c.settle("both", "a,b group", "a", "b")
}

// removingPeer says that it has removed the caller, which is busy and does not leave at once.
type removingPeer struct {
	memberPeer
	caller *Server
}

func (p *removingPeer) CoordinateRemoval(context.Context, *rpc.CoordinateRemovalRequest) (*rpc.CoordinateRemovalResponse, error) {
	busy := make(chan struct{})
	go func() {
		p.caller.reconfigureMu.Lock()
		defer p.caller.reconfigureMu.Unlock()
		close(busy)
		time.Sleep(300 * time.Millisecond)
	}()
	<-busy
	refusal, err := status.New(codes.PermissionDenied, "removed").WithDetails(&rpc.NodeRemoved{NodeId: "a", Change: 1})
	if err != nil {
		return nil, err
	}
	return nil, refusal.Err()
}

// unnamedPeer does not accept the caller's certificate, on a build that does not say why.
type unnamedPeer struct{ memberPeer }

func (p *unnamedPeer) CoordinateRemoval(context.Context, *rpc.CoordinateRemovalRequest) (*rpc.CoordinateRemovalResponse, error) {
	return nil, status.Error(codes.PermissionDenied, "not named")
}

func TestLeavingWhenNoNodeAcceptsThisOne(t *testing.T) {
	for name, tc := range map[string]struct {
		b, c  rpc.ServerServer
		leave bool
	}{
		"told by one, the other is stuck":    {b: &removingPeer{memberPeer: memberPeer{id: "b"}}, c: &memberPeer{id: "c"}, leave: true},
		"refused by both":                    {b: &unnamedPeer{memberPeer{id: "b"}}, c: &unnamedPeer{memberPeer{id: "c"}}, leave: true},
		"refused by one, the other is stuck": {b: &unnamedPeer{memberPeer{id: "b"}}, c: &memberPeer{id: "c"}}, // does not implement the call
	} {
		t.Run(name, func(t *testing.T) {
			s := newRemovalServer(t)
			if p, ok := tc.b.(*removingPeer); ok {
				p.caller = s
			}
			setVoterAddress(t, s, "b", serveVoter(t, tc.b))
			setVoterAddress(t, s, "c", serveVoter(t, tc.c))
			r, err := s.Leave(t.Context(), &rpc.LeaveRequest{NodeId: "a"})
			if err != nil || r.Success != tc.leave || (s.currentConfig().Pulse.LocalNode == "") != tc.leave {
				t.Errorf("%+v, %v", r, err)
			}
		})
	}
}

// Other goroutines read the config without the lock. Emptied under them, it ended the daemon.
func TestLeavingWhileTheConfigIsRead(t *testing.T) {
	for range 20 {
		s := newRemovalServer(t)
		for i := range 40 {
			s.config.Nodes[fmt.Sprint("n", i)] = &config.Node{Hostname: fmt.Sprint("n", i), IP: "127.0.0.1", Port: fmt.Sprint(100 + i)}
		}
		stop := make(chan struct{})
		var reading sync.WaitGroup
		for range 4 {
			reading.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
						_, _ = sharedConfigHash(s.memberList.Config())
					}
				}
			})
		}
		s.leaveCluster()
		close(stop)
		reading.Wait()
	}
}

// Sent before this node had left, and handled after it had.
func TestAConfigThatArrivesAfterLeavingIsNotAdopted(t *testing.T) {
	s := newRemovalServer(t)
	late := [][]byte{configPayload(t, s, "b", 9, func(cfg *config.Config) {
		delete(cfg.Nodes, "a")
		cfg.Removed = removedOnce("a")
	}), configPayload(t, s, "b", 9, func(cfg *config.Config) { // someone else's removal
		delete(cfg.Nodes, "c")
		cfg.Removed = removedOnce("c")
	})}
	s.leaveCluster()
	for _, payload := range late {
		r, err := s.ConfigSync(t.Context(), &rpc.ConfigSyncRequest{Config: payload})
		if err != nil || r.Message != leavingClusterMessage || len(s.currentConfig().Nodes) > 0 {
			t.Errorf("%+v, %v, nodes %s", r, err, nodeIDs(s.currentConfig()))
		}
	}
}

// Who is a member follows the counts, and a config that is newer but had not heard is put
// right, and sent on as the next version.
func TestAConfigThatHadNotHeardIsPutRight(t *testing.T) {
	s := newRemovalServer(t)
	if _, err := s.commitNodeRemoval("c"); err != nil {
		t.Fatal(err)
	}
	at := s.loadConfigStamp().version
	listed := func(cfg *config.Config) {
		cfg.Nodes["c"], cfg.Removed = &config.Node{Hostname: "c", IP: "127.0.0.1", Port: "3"}, nil
		cfg.Groups["new"] = []string{}
	}
	hasNew := func() bool { _, ok := s.currentConfig().Groups["new"]; return ok }
	if r := syncFrom(t, s, "b", at+1, listed); !r.Success || nodeIDs(s.currentConfig()) != "a,b" || !hasNew() ||
		s.loadConfigStamp().version != at+2 {
		t.Fatalf("%+v, nodes %s, version %d after %d", r, nodeIDs(s.currentConfig()), s.loadConfigStamp().version, at+1)
	}

	joined := syncFrom(t, s, "b", at+3, func(cfg *config.Config) {
		listed(cfg)
		cfg.Removed = []config.RemovedNode{{ID: "c", Change: 2}}
	})
	if !joined.Success || nodeIDs(s.currentConfig()) != "a,b,c" || s.loadConfigStamp().version != at+3 {
		t.Fatalf("joined again: %+v, nodes %s, version %d", joined, nodeIDs(s.currentConfig()), s.loadConfigStamp().version)
	}
	if r := syncFrom(t, s, "b", at+4, func(cfg *config.Config) {
		delete(cfg.Nodes, "c")
		cfg.Removed = []config.RemovedNode{{ID: "c", Change: 1}}
	}); !r.Success || nodeIDs(s.currentConfig()) != "a,b,c" || s.loadConfigStamp().version != at+5 {
		t.Fatalf("a removal from before the join: %+v, nodes %s, version %d", r, nodeIDs(s.currentConfig()), s.loadConfigStamp().version)
	}
}

// Refused after the node was taken out of service, and the node had not told anyone.
func TestARemovalThatFailsAfterTheDrainPublishesTheMaintenance(t *testing.T) {
	s := newRemovalServer(t)
	serveMember(t, s, &memberPeer{id: "b"})
	c := &drainedPeer{memberPeer: memberPeer{id: "c"}, during: func() { // from here on this node cannot save
		_ = os.Remove(config.CONFIG_LOCATION)
		if err := os.Mkdir(config.CONFIG_LOCATION, 0o700); err != nil {
			t.Error(err)
		}
	}}
	setVoterAddress(t, s, "c", serveVoter(t, c))
	r := removeC(t, s, false)
	if r.Success || !strings.Contains(r.Message, "the node is in maintenance") {
		t.Errorf("%+v", r)
	}
	if !slices.Contains(c.seen(), "published") {
		t.Errorf("the others do not know it is in maintenance: %v", c.seen())
	}
}

// Every call between nodes says who makes it, and how often it was removed and joined again.
func TestWhichCallersAreRefusedAsRemoved(t *testing.T) {
	s := newRemovalServer(t)
	for name, tc := range map[string]struct {
		held    int
		says    []string // the id and its count
		method  string
		refused bool
	}{
		"has not heard of it":           {held: 1, says: []string{"c", "0"}, refused: true},
		"has not heard of a second one": {held: 3, says: []string{"c", "2"}, refused: true},
		"joined again":                  {held: 2, says: []string{"c", "2"}},
		"joined again, not known here":  {held: 1, says: []string{"c", "2"}},
		"another node":                  {held: 1, says: []string{"b", "0"}},
		"an older build":                {held: 1},
		"asks to join":                  {held: 1, says: []string{"c", "0"}, method: joinMethod},
		"says something it cannot say":  {held: 1, says: []string{"c", "x"}},
	} {
		t.Run(name, func(t *testing.T) {
			s.config.Removed = []config.RemovedNode{{ID: "c", Change: tc.held}}
			ctx := t.Context()
			if tc.says != nil {
				ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(callerIDKey, tc.says[0], callerChangeKey, tc.says[1]))
			}
			_, err := s.refuseRemoved(ctx, nil, &grpc.UnaryServerInfo{FullMethod: tc.method},
				func(context.Context, any) (any, error) { return nil, nil })
			notice := removalNotice(err)
			if tc.refused != (notice != nil) || tc.refused != (err != nil) || notice != nil && (notice.NodeId != "c" || int(notice.Change) != tc.held) {
				t.Errorf("%v, %v", err, notice)
			}
		})
	}
}
