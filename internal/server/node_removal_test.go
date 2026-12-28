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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

// memberPeer is a member that answers as it should, and notes what it was asked in order.
type memberPeer struct {
	rpc.UnimplementedServerServer
	id        string
	stuck     bool // cannot be taken out of service
	oldBuild  bool // does not know Config.Removed
	otherHome bool // was reset: answers as another node, in another cluster

	mu    sync.Mutex
	asked []string
	last  config.Config
	at    int64
}

func (p *memberPeer) note(what string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !slices.Contains(p.asked, what) { // the broadcaster sends configs again
		p.asked = append(p.asked, what)
	}
}

func (p *memberPeer) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.asked)
}

func (p *memberPeer) HealthCheck(context.Context, *rpc.HealthCheckRequest) (*rpc.HealthCheckResponse, error) {
	if p.otherHome {
		return &rpc.HealthCheckResponse{NodeId: "elsewhere", ClusterToken: "another-cluster"}, nil
	}
	return &rpc.HealthCheckResponse{Success: true, NodeId: p.id, ClusterToken: "vote-test-secret"}, nil
}

func (p *memberPeer) SetMaintenance(context.Context, *rpc.SetMaintenanceRequest) (*rpc.SetMaintenanceResponse, error) {
	p.note("maintenance")
	return &rpc.SetMaintenanceResponse{Success: !p.stuck, Message: "maintenance answer"}, nil
}

func (p *memberPeer) ConfigSync(_ context.Context, req *rpc.ConfigSyncRequest) (*rpc.ConfigSyncResponse, error) {
	var full struct {
		config.Config
		Version int64            `json:"config_version"`
		Local   *json.RawMessage `json:"pulseha"`
	}
	if err := json.Unmarshal(req.Config, &full); err != nil || full.Nodes == nil {
		return &rpc.ConfigSyncResponse{Success: true}, nil // member states only
	}
	p.mu.Lock()
	p.last, p.at = config.Config{Nodes: full.Nodes, Removed: full.Removed}, full.Version
	p.mu.Unlock()
	if namesRemoved(&config.Config{Nodes: full.Nodes, Removed: full.Removed}, p.id) && !p.oldBuild {
		p.note("told to leave")
		return &rpc.ConfigSyncResponse{Success: true, Message: leavingClusterMessage}, nil
	}
	if len(full.Removed) > 0 {
		p.note("config")
	}
	return &rpc.ConfigSyncResponse{Success: true}, nil
}

func (p *memberPeer) Remove(_ context.Context, req *rpc.RemoveRequest) (*rpc.RemoveResponse, error) {
	p.note("remove " + req.NodeId)
	return &rpc.RemoveResponse{Success: true}, nil
}

// newRemovalServer is node "a" of a, b and c, which can save its config. Nobody else runs.
func newRemovalServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("PULSEHA_TEST", "true")
	prev := config.CONFIG_LOCATION
	config.CONFIG_LOCATION = filepath.Join(t.TempDir(), "config.json")
	s := newVotingServer(t, "a")
	t.Cleanup(func() {
		s.asyncReconfigures.Wait()
		s.Lock() // applying a config opens the listener
		listener := s.grpcServer
		s.Unlock()
		if listener != nil {
			listener.Stop()
		}
		s.ipMonitor.Stop()
		s.healthCheck.Stop()
		config.CONFIG_LOCATION = prev
	})
	s.config.Pulse.HealthCheckInterval, s.config.Pulse.FailOverInterval, s.config.Pulse.FailOverLimit = 1000, 5000, 10000
	for i, id := range []string{"a", "b", "c"} { // nodes that share an address are taken for one
		s.config.Nodes[id].Port = fmt.Sprint(i + 1)
	}
	s.config.Nodes["a"].IPGroups = map[string][]string{"pulseha-no-such-a": {"group"}}
	return s
}

func serveMember(t *testing.T, s *Server, p *memberPeer) *memberPeer {
	t.Helper()
	setVoterAddress(t, s, p.id, serveVoter(t, p))
	return p
}

func nodeIDs(cfg *config.Config) string {
	return strings.Join(config.CountedNodeIDs(cfg.Nodes), ",")
}

func removeC(t *testing.T, s *Server, force bool) *rpc.LeaveResponse {
	t.Helper()
	r, err := s.Leave(t.Context(), &rpc.LeaveRequest{NodeId: "c", Force: force})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// On dev each node was asked in turn to delete the node, at no config version, and the
// removed node was not told: it went on serving addresses that others then brought up too.
func TestRemovingANodeIsOneConfigChangeForEveryNode(t *testing.T) {
	s := newRemovalServer(t)
	b, c := serveMember(t, s, &memberPeer{id: "b"}), serveMember(t, s, &memberPeer{id: "c"})
	before := s.loadConfigStamp().version

	r := removeC(t, s, false)
	if !r.Success || r.Message != "Node c removed from the cluster" {
		t.Fatalf("%+v", r)
	}
	if got := c.seen(); !slices.Equal(got, []string{"maintenance", "told to leave"}) {
		t.Errorf("the removed node was asked %v; it has to let go of its addresses, then be told to leave", got)
	}
	if got := b.seen(); !slices.Equal(got, []string{"config", "remove c"}) {
		t.Errorf("the other node was asked %v", got)
	}
	stamp := s.loadConfigStamp().version
	b.mu.Lock()
	defer b.mu.Unlock()
	if stamp <= before || b.at != stamp || nodeIDs(&b.last) != "a,b" || !slices.Equal(b.last.Removed, []string{"c"}) {
		t.Errorf("sent version %d (held %d, was %d) with nodes %s, removed %v", b.at, stamp, before, nodeIDs(&b.last), b.last.Removed)
	}
	if nodeIDs(s.currentConfig()) != "a,b" || s.memberList.GetMemberByID("c") != nil {
		t.Errorf("this node still has it: %s", nodeIDs(s.currentConfig()))
	}
	onDisk := &config.Config{}
	data, err := os.ReadFile(config.CONFIG_LOCATION)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, onDisk); err != nil || nodeIDs(onDisk) != "a,b" || !slices.Equal(onDisk.Removed, []string{"c"}) {
		t.Errorf("saved nodes %s, removed %v, err %v", nodeIDs(onDisk), onDisk.Removed, err)
	}
}

func TestRemovalIsRefusedWithNothingChanged(t *testing.T) {
	for name, tc := range map[string]struct {
		b, c  *memberPeer
		force bool
		want  string // in the refusal; none if it is to go through
	}{
		"most of the rest cannot be reached":        {c: &memberPeer{id: "c"}, want: "Quorum not met"},
		"nor with force":                            {c: &memberPeer{id: "c"}, force: true, want: "Quorum not met"},
		"it cannot be taken out of service":         {b: &memberPeer{id: "b"}, c: &memberPeer{id: "c", stuck: true}, want: "--force"},
		"it cannot be taken out of service, forced": {b: &memberPeer{id: "b"}, c: &memberPeer{id: "c", stuck: true}, force: true},
		"it is down": {b: &memberPeer{id: "b"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRemovalServer(t)
			for _, p := range []*memberPeer{tc.b, tc.c} {
				if p != nil {
					serveMember(t, s, p)
				}
			}
			before := s.loadConfigStamp().version
			r := removeC(t, s, tc.force)
			if tc.want == "" {
				if !r.Success || nodeIDs(s.currentConfig()) != "a,b" {
					t.Fatalf("%+v, nodes %s", r, nodeIDs(s.currentConfig()))
				}
				if tc.c == nil && !strings.Contains(r.Message, "cluster leave") {
					t.Errorf("does not say what to do with the node: %s", r.Message)
				}
				return
			}
			if r.Success || !strings.Contains(r.Message, tc.want) {
				t.Errorf("%+v, want a refusal with %q", r, tc.want)
			}
			if nodeIDs(s.currentConfig()) != "a,b,c" || s.memberList.GetMemberByID("c") == nil || len(s.currentConfig().Removed) > 0 ||
				s.loadConfigStamp().version != before {
				t.Errorf("refused, but changed: nodes %s", nodeIDs(s.currentConfig()))
			}
			if tc.want == "Quorum not met" && len(tc.c.seen()) > 0 {
				t.Errorf("taken out of service for a removal that was refused: %v", tc.c.seen())
			}
		})
	}
}

// The machine at the address is another cluster's now. It is not this cluster's to drain,
// and it must not be sent anything that makes it leave its own.
func TestRemovingANodeThatWasResetLeavesTheMachineAlone(t *testing.T) {
	s := newRemovalServer(t)
	serveMember(t, s, &memberPeer{id: "b"})
	c := serveMember(t, s, &memberPeer{id: "c", otherHome: true})
	s.probeAddedIP = answersFor()
	if r := removeC(t, s, false); !r.Success || nodeIDs(s.currentConfig()) != "a,b" {
		t.Fatalf("%+v", r)
	}
	if slices.Contains(c.seen(), "maintenance") {
		t.Errorf("asked %v", c.seen())
	}
}

func TestAFailedSaveRemovesNothing(t *testing.T) {
	s := newRemovalServer(t)
	config.CONFIG_LOCATION = filepath.Join(t.TempDir(), "no", "such", "dir", "config.json")
	s.config.Pulse.HealthCheckInterval = -1 // and does not validate, wherever it is written
	held, before := s.config, s.loadConfigStamp().version
	if err := s.commitNodeRemoval("c", true); err == nil {
		t.Fatal("reported as saved")
	}
	if s.config != held || nodeIDs(held) != "a,b,c" || len(held.Removed) > 0 || s.memberList.GetMemberByID("c") == nil ||
		s.loadConfigStamp().version != before {
		t.Errorf("changed: nodes %s, removed %v", nodeIDs(s.config), s.config.Removed)
	}
}

// What an older build sends. It is asked again for a removal this node has already.
func TestTheRemoveCall(t *testing.T) {
	s := newRemovalServer(t)
	remove := func(id string) *rpc.RemoveResponse {
		r, err := s.Remove(t.Context(), &rpc.RemoveRequest{NodeId: id})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	before := s.loadConfigStamp().version
	for _, id := range []string{"", "a", "never-heard-of"} {
		if r := remove(id); r.Success || nodeIDs(s.currentConfig()) != "a,b,c" {
			t.Errorf("%q: %+v, nodes %s", id, r, nodeIDs(s.currentConfig()))
		}
	}
	for range 2 {
		if r := remove("c"); !r.Success || nodeIDs(s.currentConfig()) != "a,b" {
			t.Errorf("%+v, nodes %s", r, nodeIDs(s.currentConfig()))
		}
	}
	// Whoever coordinates it publishes it. Two versions of one removal would compete.
	if s.loadConfigStamp().version != before {
		t.Error("published it as well")
	}
	if m := s.memberList.GetMemberByID("a"); len(m.GetActiveIPs()) > 0 {
		t.Errorf("placed addresses here: %v", m.GetActiveIPs())
	}
}

// syncFrom sends s the config it holds, as edited, from another node at a version.
func syncFrom(t *testing.T, s *Server, sender string, version int64, edit func(*config.Config)) *rpc.ConfigSyncResponse {
	t.Helper()
	data, err := json.Marshal(s.currentConfig())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	if err := json.Unmarshal(data, cfg); err != nil {
		t.Fatal(err)
	}
	edit(cfg)
	payload, err := buildFullConfigPayload(cfg, map[string]membership.MemberStatus{}, 1, "", sender, configStamp{version: version, origin: sender})
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.ConfigSync(t.Context(), &rpc.ConfigSyncRequest{Config: payload})
	if err != nil {
		t.Fatal(err)
	}
	s.asyncReconfigures.Wait()
	return r
}

func TestAConfigRemovesOnlyTheNodesItNames(t *testing.T) {
	s := newRemovalServer(t)
	without := func(removed ...string) func(*config.Config) {
		return func(cfg *config.Config) {
			delete(cfg.Nodes, "c")
			cfg.Removed = removed
		}
	}
	if r := syncFrom(t, s, "b", 5, without()); !r.Success || nodeIDs(s.currentConfig()) != "a,b,c" {
		t.Fatalf("a node the sender had not heard of was dropped: %+v, nodes %s", r, nodeIDs(s.currentConfig()))
	}
	if syncFrom(t, s, "b", 4, without("c")); nodeIDs(s.currentConfig()) != "a,b,c" {
		t.Fatal("removed by a config older than the one held")
	}
	s.peerHashMu.Lock()
	s.peerHashes = map[string]peerHash{"c": {hash: "x", seen: time.Now()}}
	s.peerHashMu.Unlock()
	if r := syncFrom(t, s, "b", 6, without("c")); !r.Success || nodeIDs(s.currentConfig()) != "a,b" || s.memberList.GetMemberByID("c") != nil {
		t.Fatalf("not removed: %+v, nodes %s", r, nodeIDs(s.currentConfig()))
	}
	s.peerHashMu.Lock()
	_, votes := s.peerHashes["c"]
	s.peerHashMu.Unlock()
	if votes {
		t.Error("the removed node still has a say in which config is right")
	}

	// It runs an older build, or was down, and sends what it had.
	back := func(cfg *config.Config) {
		cfg.Nodes["c"], cfg.Removed = &config.Node{Hostname: "c", IP: "127.0.0.1", Port: "3"}, nil
	}
	if r := syncFrom(t, s, "c", 7, back); r.Success || !strings.HasPrefix(r.Message, permanentRejectionPrefix) || nodeIDs(s.currentConfig()) != "a,b" {
		t.Errorf("it put itself back: %+v, nodes %s", r, nodeIDs(s.currentConfig()))
	}
	// A build without the field drops it from what it sends.
	if syncFrom(t, s, "b", 7, without()); !slices.Equal(s.currentConfig().Removed, []string{"c"}) {
		t.Errorf("forgot the removal: %v", s.currentConfig().Removed)
	}
	// It joined again, through b.
	if r := syncFrom(t, s, "b", 8, back); !r.Success || nodeIDs(s.currentConfig()) != "a,b,c" || len(s.currentConfig().Removed) > 0 {
		t.Errorf("%+v, nodes %s, removed %v", r, nodeIDs(s.currentConfig()), s.currentConfig().Removed)
	}
	if r := syncFrom(t, s, "c", 9, func(*config.Config) {}); !r.Success {
		t.Errorf("still refused after it joined again: %+v", r)
	}
}

func TestANodeThatWasRemovedLeaves(t *testing.T) {
	gone := func(cfg *config.Config) {
		delete(cfg.Nodes, "a")
		cfg.Removed = []string{"a"}
	}
	s := newRemovalServer(t)
	var mu sync.Mutex
	var released []string
	s.releaseIP = func(iface, ip string) error {
		mu.Lock()
		defer mu.Unlock()
		released = append(released, iface+" "+ip)
		return nil
	}
	if syncFrom(t, s, "b", 5, func(*config.Config) {}); nodeIDs(s.currentConfig()) != "a,b,c" {
		t.Fatal("precondition")
	}
	// It joined again since, at version 5. This is what someone sent before that.
	if r := syncFrom(t, s, "b", 4, gone); r.Message == leavingClusterMessage || nodeIDs(s.currentConfig()) != "a,b,c" || len(released) > 0 {
		t.Fatalf("an old removal sent it away: %+v", r)
	}
	if r := syncFrom(t, s, "b", 6, gone); !r.Success || r.Message != leavingClusterMessage {
		t.Fatalf("%+v", r)
	}
	if want := []string{"pulseha-no-such-a 10.0.0.1/32", "pulseha-no-such-a 10.0.0.2/32"}; !slices.Equal(released, want) {
		t.Errorf("released %v, want %v", released, want)
	}
	cfg := s.currentConfig()
	if len(cfg.Nodes) > 0 || len(cfg.Groups) > 0 || cfg.Pulse.LocalNode != "" || cfg.Pulse.ClusterToken != "" || len(s.memberList.MembersSnapshot()) > 0 {
		t.Errorf("still in the cluster: %+v", cfg)
	}
	// By the command as well, at the same moment.
	s.leaveCluster()
	if len(released) != 2 {
		t.Errorf("released twice: %v", released)
	}
}

func TestAJoinTakesTheNodeOffTheRemovedList(t *testing.T) {
	s := newRemovalServer(t)
	if err := s.commitNodeRemoval("c", true); err != nil {
		t.Fatal(err)
	}
	r, err := s.HandleNodeJoin(t.Context(), &rpc.JoinRequest{NodeId: "c", Hostname: "c", BindIp: "127.0.0.1", BindPort: "3", Token: "vote-test-secret"})
	if err != nil || !r.Success {
		t.Fatal(r, err)
	}
	if cfg := s.currentConfig(); cfg.Nodes["c"] == nil || len(cfg.Removed) > 0 || s.wasRemoved("c") {
		t.Errorf("nodes %s, removed %v", nodeIDs(cfg), cfg.Removed)
	}
}

// Both put a new config in place. A join that wrote into the one it had in hand lost the new
// node, or changed the node map while something else read it, which ends the daemon.
func TestAJoinDuringARemovalIsKept(t *testing.T) {
	const removals = 8
	for round := range 25 {
		s := newRemovalServer(t)
		for i := range removals {
			id := fmt.Sprintf("old%d", i)
			s.config.Nodes[id] = &config.Node{Hostname: id, IP: "127.0.0.2", Port: fmt.Sprint(1000 + i)}
		}
		var both sync.WaitGroup
		both.Go(func() {
			for i := range removals {
				if err := s.commitNodeRemoval(fmt.Sprintf("old%d", i), true); err != nil {
					t.Error(err)
				}
			}
		})
		both.Go(func() {
			time.Sleep(time.Duration(round) * 100 * time.Microsecond)
			r, err := s.HandleNodeJoin(t.Context(), &rpc.JoinRequest{NodeId: "new", Hostname: "new", BindIp: "127.0.0.3", BindPort: "1", Token: "vote-test-secret"})
			if err != nil || !r.Success {
				t.Error(r, err)
			}
		})
		both.Wait()
		if got := nodeIDs(s.currentConfig()); got != "a,b,c,new" {
			t.Fatalf("round %d: the config has %s", round, got)
		}
	}
}

func TestTheRemovedListIsBoundedAndNotPartOfTheFingerprint(t *testing.T) {
	var held []string
	for i := range maxRemovedNodes {
		held = append(held, fmt.Sprint(i))
	}
	nodes := map[string]*config.Node{"5": {}}
	got := mergeRemoved(held, []string{"7", "new", "newer"}, nodes)
	if len(got) != maxRemovedNodes || slices.Contains(got, "0") || slices.Contains(got, "5") || !slices.Equal(got[len(got)-2:], []string{"new", "newer"}) {
		t.Errorf("got %v", got)
	}
	if namesRemoved(&config.Config{Nodes: nodes, Removed: []string{"5", ""}}, "5") || namesRemoved(&config.Config{Removed: []string{""}}, "") {
		t.Error("a node that is a member again, or has no id, counts as removed")
	}
	cfg := &config.Config{Nodes: nodes}
	without, err := sharedConfigHash(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Removed = []string{"x"}
	if with, _ := sharedConfigHash(cfg); with != without {
		t.Error("two nodes with the same config, one of them on a build without the list, look diverged")
	}
}

// placingPeer is given an address while it is being asked for its health.
type placingPeer struct {
	busyPeer
	once  sync.Once
	place func()
}

func (p *placingPeer) HealthCheck(context.Context, *rpc.HealthCheckRequest) (*rpc.HealthCheckResponse, error) {
	p.once.Do(func() {
		go p.place()
		<-p.asked
	})
	return &rpc.HealthCheckResponse{Success: true, NodeId: "b", ClusterToken: "vote-test-secret"}, nil
}

// The coordinator may give addresses to the node that asks to go. They would come up there
// after it had dropped the ones it knew of.
func TestARemovalWaitsForAPlacement(t *testing.T) {
	s := newRemovalServer(t)
	delete(s.config.Nodes, "c") // a node that is down holds the command up by itself
	placed := make(chan error, 1)
	b := &placingPeer{busyPeer: busyPeer{asked: make(chan struct{}, 4), finish: make(chan struct{})}}
	b.place = func() { placed <- s.memberList.Place(map[string][]string{"b": {"10.0.0.1/32"}}, func() {}) }
	setVoterAddress(t, s, "b", serveVoter(t, b))
	s.config.Nodes["b"].IPGroups = map[string][]string{"eth0": {"group"}}

	done := make(chan *rpc.CoordinateRemovalResponse, 1)
	go func() {
		r, _ := s.CoordinateRemoval(context.Background(), &rpc.CoordinateRemovalRequest{NodeId: "b"})
		done <- r
	}()
	time.Sleep(500 * time.Millisecond)
	if s.currentConfig().Nodes["b"] == nil {
		t.Error("removed in the middle of the placement")
	}
	close(b.finish)
	if err := <-placed; err != nil {
		t.Error(err)
	}
	select {
	case r := <-done:
		if !r.Success || s.currentConfig().Nodes["b"] != nil {
			t.Errorf("%+v", r)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("never finished")
	}
}

// The peer tells the leaving node, by config, before it answers the leaving node's command.
func TestLeavingWhileAPeerSendsTheRemoval(t *testing.T) {
	s := newRemovalServer(t)
	b := &leavingPeer{memberPeer: memberPeer{id: "b"}}
	b.during = func() {
		if r := syncFrom(t, s, "b", 9, func(cfg *config.Config) {
			delete(cfg.Nodes, "a")
			cfg.Removed = []string{"a"}
		}); r.Message != leavingClusterMessage {
			t.Errorf("%+v", r)
		}
	}
	setVoterAddress(t, s, "b", serveVoter(t, b))
	done := make(chan *rpc.LeaveResponse, 1)
	go func() {
		r, _ := s.Leave(context.Background(), &rpc.LeaveRequest{NodeId: "a"})
		done <- r
	}()
	select {
	case r := <-done:
		if r == nil || !r.Success || s.currentConfig().Pulse.LocalNode != "" {
			t.Errorf("%+v", r)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("cluster leave did not return")
	}
}

type leavingPeer struct {
	memberPeer
	during func()
}

func (p *leavingPeer) CoordinateRemoval(context.Context, *rpc.CoordinateRemovalRequest) (*rpc.CoordinateRemovalResponse, error) {
	p.during()
	return &rpc.CoordinateRemovalResponse{Success: true}, nil
}
