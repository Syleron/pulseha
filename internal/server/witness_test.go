package server

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

// A Witness can never become Active, and forcing it does not change that.
func TestPromoteRefusesTheWitness(t *testing.T) {
	for _, force := range []bool{false, true} {
		s := newVotingServer(t, "a")
		s.config.Nodes["c"].Witness = true
		s.memberList.UpdateConfig(s.config)

		resp, err := s.Promote(context.Background(), &rpc.PromoteRequest{NodeId: "c", ForceDemote: force})
		if err != nil || resp.Success || !strings.Contains(resp.Message, "Witness") {
			t.Fatalf("Promote(witness, force=%v) = %+v, %v; want a refusal naming the Witness", force, resp, err)
		}
		if got := s.memberList.GetMemberByID("c").GetStatus(); got != membership.StatusWitness {
			t.Fatalf("Witness status after refused promotion = %s", membership.StatusToString(got))
		}
	}
}

// Status carries the role, so a consumer can tell a Witness that is down from a
// node that has failed.
func TestStatusReportsTheWitnessRole(t *testing.T) {
	s := newVotingServer(t, "a")
	s.config.Nodes["c"].Witness = true
	s.memberList.UpdateConfig(s.config)
	s.memberList.GetMemberByID("c").SetStatus(membership.StatusUnknown)

	resp, err := s.GetClusterStatus(context.Background(), &rpc.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range resp.Members {
		if want := m.NodeId == "c"; m.Witness != want {
			t.Errorf("member %s witness = %v, want %v", m.NodeId, m.Witness, want)
		}
	}
}

func TestWitnessJoinRefusalRules(t *testing.T) {
	pair := func() map[string]*config.Node {
		return map[string]*config.Node{"a": {}, "b": {}}
	}
	withWitness := func() map[string]*config.Node {
		n := pair()
		n["w"] = &config.Node{Witness: true}
		return n
	}
	trio := func() map[string]*config.Node {
		n := pair()
		n["c"] = &config.Node{}
		return n
	}
	for _, tc := range []struct {
		name    string
		nodes   map[string]*config.Node
		id      string
		witness bool
		old     bool // the joiner's build predates the Witness
		refused string
	}{
		{"a Witness joins a pair", pair(), "w", true, false, ""},
		{"a Witness joins a single node", map[string]*config.Node{"a": {}}, "w", true, false, ""},
		{"a second Witness", withWitness(), "w2", true, false, "already has a Witness"},
		{"a Witness rejoins under its own ID", withWitness(), "w", true, false, ""},
		{"a Witness for three nodes", trio(), "w", true, false, "two-node cluster"},
		{"a third node beside a Witness", withWitness(), "c", false, false, "remove the Witness"},
		{"a second node beside a Witness", map[string]*config.Node{"a": {}, "w": {Witness: true}}, "b", false, false, ""},
		{"an ordinary third node", pair(), "c", false, false, ""},
		{"a second node on an older build beside a Witness", map[string]*config.Node{"a": {}, "w": {Witness: true}}, "b", false, true, "predates"},
		{"a second node on an older build, no Witness", map[string]*config.Node{"a": {}}, "b", false, true, ""},
		{"an older build rejoins a cluster with a Witness", withWitness(), "b", false, true, "predates"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &rpc.JoinRequest{NodeId: tc.id, Witness: tc.witness, WitnessProtocolVersion: witnessProtocolVersion}
			if tc.old {
				req.WitnessProtocolVersion = 0
			}
			got := witnessJoinRefusal(tc.nodes, req)
			if tc.refused == "" && got != "" {
				t.Errorf("refused: %q", got)
			}
			if tc.refused != "" && !strings.Contains(got, tc.refused) {
				t.Errorf("refusal = %q, want it to say %q", got, tc.refused)
			}
		})
	}
}

// witnessVersionPeer answers health checks reporting a fixed Witness protocol
// version, standing in for a member on a given build.
type witnessVersionPeer struct {
	rpc.UnimplementedServerServer
	version int32
}

func (p *witnessVersionPeer) HealthCheck(context.Context, *rpc.HealthCheckRequest) (*rpc.HealthCheckResponse, error) {
	return &rpc.HealthCheckResponse{Success: true, WitnessProtocolVersion: p.version}, nil
}

func joinAsWitness(t *testing.T, s *Server) *rpc.JoinResponse {
	t.Helper()
	resp, err := s.HandleNodeJoin(context.Background(), &rpc.JoinRequest{
		Hostname: "witness-box",
		NodeId:   "w",
		BindIp:   "10.20.70.99",
		BindPort: "9083",
		Token:    "irrelevant",
		Witness:  true,
	})
	if err != nil {
		t.Fatalf("HandleNodeJoin: %v", err)
	}
	return resp
}

func TestAWitnessJoinIsRecordedAsAWitness(t *testing.T) {
	s := newRemoveIPTestServer(t, serveVoter(t, &witnessVersionPeer{version: witnessProtocolVersion}))
	if resp := joinAsWitness(t, s); !resp.Success {
		t.Fatalf("Witness join refused: %s", resp.Message)
	}
	s.config.Lock()
	node := *s.config.Nodes["w"]
	s.config.Unlock()
	if !node.Witness || node.Maintenance {
		t.Errorf("config entry = witness %v, maintenance %v; want a Witness that is not parked", node.Witness, node.Maintenance)
	}
	m := s.memberList.GetMemberByID("w")
	if !m.IsWitness() || m.GetStatus() != membership.StatusUnknown {
		t.Errorf("member: role %v, status %s; want the role, Unknown until it answers",
			m.IsWitness(), membership.StatusToString(m.GetStatus()))
	}
}

// An older binary counts every config entry, so to it a pair with a Witness is
// three. A Witness join must not reach a cluster with one in it, and must not
// reach one it cannot ask either.
func TestAWitnessJoinIsRefusedUnlessEveryPeerUnderstandsIt(t *testing.T) {
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := closed.Addr().String()
	closed.Close()

	for _, tc := range []struct {
		name, peer, want string
	}{
		{"an older peer", serveVoter(t, &witnessVersionPeer{version: 0}), "predates the Witness"},
		{"a peer that cannot be asked", unreachable, "cannot confirm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRemoveIPTestServer(t, tc.peer)
			before := s.memberList.GetMemberCount()
			resp := joinAsWitness(t, s)
			if resp.Success || !strings.Contains(resp.Message, tc.want) {
				t.Fatalf("join = %+v, want refused saying %q", resp, tc.want)
			}
			if s.memberList.GetMemberCount() != before {
				t.Error("refused Witness join left a member behind")
			}
			s.config.Lock()
			_, recorded := s.config.Nodes["w"]
			s.config.Unlock()
			if recorded {
				t.Error("refused Witness join left a config entry behind")
			}
		})
	}
}

func TestHealthCheckReportsTheWitnessProtocolVersion(t *testing.T) {
	s := newVotingServer(t, "a")
	resp, err := s.HealthCheck(context.Background(), &rpc.HealthCheckRequest{NodeId: "b"})
	if err != nil || !resp.Success {
		t.Fatalf("HealthCheck = %+v, %v", resp, err)
	}
	if resp.WitnessProtocolVersion != witnessProtocolVersion {
		t.Errorf("witness_protocol_version = %d, want %d", resp.WitnessProtocolVersion, witnessProtocolVersion)
	}
}

// Neither a floating IP group nor Maintenance applies to a Witness.
func TestTheWitnessTakesNoGroupAndNoMaintenance(t *testing.T) {
	s := newVotingServer(t, "a")
	s.config.Nodes["c"].Witness = true
	s.memberList.UpdateConfig(s.config)

	assign, err := s.AssignGroupToNode(context.Background(),
		&rpc.AssignGroupRequest{GroupName: "group", NodeId: "c", Interface: "eth0"})
	if err != nil || assign.Success || !strings.Contains(assign.Message, "Witness") {
		t.Errorf("AssignGroupToNode(witness) = %+v, %v; want a refusal naming the Witness", assign, err)
	}
	if len(s.config.Nodes["c"].IPGroups["eth0"]) != 0 {
		t.Error("the Witness was given a group")
	}

	maint, err := s.SetMaintenance(context.Background(), &rpc.SetMaintenanceRequest{NodeId: "c", Enable: true})
	if err != nil || maint.Success || !strings.Contains(maint.Message, "Witness") {
		t.Errorf("SetMaintenance(witness) = %+v, %v; want a refusal naming the Witness", maint, err)
	}
}

// The Witness holds no floating IPs, so a machine that was reset at the Witness's address
// is not one a removal, a mode switch or a promotion has to wait on, whoever answers for
// the addresses. Each of those looks for a stranger among the candidates only.
func TestAResetWitnessBoxHoldsNothingUp(t *testing.T) {
	passive := membership.Claim{Status: membership.StatusPassive}
	answers := answersFor("10.0.0.1", "10.0.0.2")
	for _, witness := range []bool{false, true} { // false: the same box as a node does hold them up
		s := newResetMemberCluster(t, "active-active", passive, passive, answers, answers, true)
		s.config.Nodes["c"].Witness = witness
		s.memberList.UpdateConfig(s.config)
		s.memberList.GetMemberByID("c").SetStatus(membership.StatusUnknown)
		ctx := context.Background()

		if err := s.whyNotRemove(ctx, "c"); (err == nil) != witness {
			t.Errorf("witness %v: whyNotRemove = %v", witness, err)
		}
		if _, err := s.whyNotConsolidate(ctx); (err == nil) != witness {
			t.Errorf("witness %v: whyNotConsolidate = %v", witness, err)
		}
		if err := s.findStranger(ctx, s.config); (err == nil) != witness {
			t.Errorf("witness %v: findStranger = %v", witness, err)
		}
	}
}

// A machine that was reset leaves its old entry behind and comes back under a new id.
// The join replaces that entry, so it is not a third node, or a second Witness.
func TestAResetMachineRejoinsAClusterWithAWitness(t *testing.T) {
	for _, tc := range []struct {
		name, hostname, ip string
		witness            bool
		old                string // the entry it replaces; "" is a machine the cluster does not know
	}{
		{"a node, by hostname", "host-b", "192.0.2.9", false, "b"},
		{"a node, by address", "renamed", "127.0.0.1", false, "b"},
		{"the Witness", "host-c", "192.0.2.9", true, "c"},
		{"a node nobody knows", "host-d", "192.0.2.9", false, ""},
		{"a Witness nobody knows", "host-d", "192.0.2.9", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// b answers the version check that a Witness joining makes of it.
			s := newConfigSavingServer(t, "a", serveVoter(t, &witnessVersionPeer{version: witnessProtocolVersion}))
			resp, err := s.HandleNodeJoin(context.Background(), &rpc.JoinRequest{
				Hostname: tc.hostname, NodeId: "new", BindIp: tc.ip, BindPort: s.config.Nodes["b"].Port,
				Witness: tc.witness, WitnessProtocolVersion: witnessProtocolVersion,
			})
			if err != nil {
				t.Fatal(err)
			}
			if resp.Success != (tc.old != "") {
				t.Fatalf("join = %v %q", resp.Success, resp.Message)
			}
			if tc.old == "" {
				return
			}
			s.config.Lock()
			defer s.config.Unlock()
			if s.config.Nodes[tc.old] != nil || s.config.Nodes["new"].IsWitness() != tc.witness ||
				config.CountedNodeCount(s.config.Nodes) != 2 || len(s.config.Nodes) != 3 {
				t.Errorf("after the rejoin the cluster is %v, want the pair and one Witness", s.config.Nodes)
			}
		})
	}
}

// newConfigSavingServer is local in a pair, a and b, with c as its Witness, every host
// named apart from its id, b served at bAddr, and its config saved out of the way.
func newConfigSavingServer(t *testing.T, local, bAddr string) *Server {
	t.Helper()
	t.Setenv("PULSEHA_TEST", "true")
	prev := config.CONFIG_LOCATION
	config.CONFIG_LOCATION = filepath.Join(t.TempDir(), "config.json")
	t.Cleanup(func() { config.CONFIG_LOCATION = prev })

	s := newVotingServer(t, local)
	t.Cleanup(s.Stop)
	for id, node := range s.config.Nodes {
		node.Hostname = "host-" + id
	}
	setVoterAddress(t, s, "b", bAddr)
	// An endpoint each, or they would be taken for one machine.
	s.config.Nodes["a"].Port, s.config.Nodes["c"].Port = "1", "2"
	s.config.Nodes["c"].Witness = true
	s.memberList.UpdateConfig(s.config)
	return s
}

// The role and the witness_address are this node's own to say. A config that carries
// either differently -- one that lost to a node publishing at the same moment, or came
// through a build that drops both -- is corrected, and the correction published: kept
// only here, no other member would ever learn it (GitHub #268).
func TestThisNodesWitnessSettingsSurviveAConfigThatLacksThem(t *testing.T) {
	const addr = "192.0.2.50:9084"
	for _, tc := range []struct {
		name      string
		mine      config.Node
		incoming  config.Node
		published bool
	}{
		{"address missing", config.Node{WitnessAddress: addr}, config.Node{}, true},
		{"address cleared here", config.Node{}, config.Node{WitnessAddress: addr}, true},
		{"role missing", config.Node{Witness: true}, config.Node{}, true},
		{"role invented", config.Node{}, config.Node{Witness: true}, true},
		{"carried as they are", config.Node{WitnessAddress: addr, Witness: true}, config.Node{WitnessAddress: addr, Witness: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ml := newConfigSyncTestServer(t, "node-c", "node-a", "node-b")
			mine := s.config.Nodes["node-c"]
			mine.Witness, mine.WitnessAddress = tc.mine.Witness, tc.mine.WitnessAddress
			ml.UpdateConfig(s.config)
			setStamp(s, 1, "node-c")
			sent := copyConfig(t, s)
			sent.Nodes["node-c"].Witness, sent.Nodes["node-c"].WitnessAddress = tc.incoming.Witness, tc.incoming.WitnessAddress

			from := configStamp{version: 2, origin: "node-a"}
			applyConfigPayload(t, s, sent, nil, "node-a", from)
			s.awaitAsyncReconfigures()

			got := copyConfig(t, s).Nodes["node-c"]
			if got.Witness != tc.mine.Witness || got.WitnessAddress != tc.mine.WitnessAddress {
				t.Errorf("own entry = witness %v at %q, want %v at %q", got.Witness, got.WitnessAddress, tc.mine.Witness, tc.mine.WitnessAddress)
			}
			if role := s.memberList.GetMemberByID("node-c").IsWitness(); role != tc.mine.Witness {
				t.Errorf("member's role = %v, want %v", role, tc.mine.Witness)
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
