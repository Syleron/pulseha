package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	log "github.com/charmbracelet/log"
	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

// A member's machine was reset and now runs a cluster of its own on the address
// this cluster still lists for it. It answers there, and it is not the member.
//
// How a reset node presents itself depends on what the reset left behind, and
// each shape reaches this node as a different failure, so each is built here
// from a real Server behind a real listener rather than from a canned reply.
type resetKind int

const (
	// Both clusters are permissive: the tokens differ.
	resetPlaintext resetKind = iota
	// Both require TLS and the reset kept the certificate, as `leave` followed
	// by `create` does: the handshake succeeds and the peer refuses this node.
	resetKeptCertificate
	// Both require TLS and the machine was reimaged: this node refuses the
	// certificate it is shown.
	resetNewCertificate
)

var resetKinds = map[string]resetKind{
	"permissive":           resetPlaintext,
	"kept its certificate": resetKeptCertificate,
	"has a new one":        resetNewCertificate,
}

// putResetNodeAt replaces the peer s knows as peerID with a node that calls
// itself newID in a cluster of one.
func putResetNodeAt(t *testing.T, s *Server, peerID, newID string, kind resetKind) *Server {
	t.Helper()

	cfg := &config.Config{
		Pulse:  config.Local{Mode: "active-passive", LocalNode: newID, ClusterToken: "token-of-another-cluster"},
		Groups: map[string][]string{},
		Nodes:  map[string]*config.Node{newID: {Hostname: "reset", IP: "127.0.0.1", Port: "1"}},
	}
	logger := log.New(io.Discard)
	ml := membership.NewMemberList(cfg, logger)
	if err := ml.AddMemberQuiet(newID); err != nil {
		t.Fatal(err)
	}
	ml.GetMemberByID(newID).SetStatus(membership.StatusActive)
	foreign := &Server{config: cfg, logger: logger, memberList: ml}

	var addr string
	if kind == resetPlaintext {
		addr = serveVoter(t, foreign)
	} else {
		s.certDir, foreign.certDir = t.TempDir(), t.TempDir()
		s.config.Pulse.TLSMode, cfg.Pulse.TLSMode = config.TLSModeRequired, config.TLSModeRequired
		s.config.Nodes[s.config.Pulse.LocalNode].TLSCert = mintIdentityInto(t, s.certDir, "local")

		held := mintIdentityInto(t, foreign.certDir, "peer")
		s.config.Nodes[peerID].TLSCert = held
		if kind == resetNewCertificate {
			held = mintIdentityInto(t, foreign.certDir, "peer-reimaged")
		}
		cfg.Nodes[newID].TLSCert = held
		addr = serveWithAuthorisation(t, foreign)
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	s.config.Nodes[peerID].IP, s.config.Nodes[peerID].Port = host, port
	return foreign
}

// Two nodes, one reset, and the surviving daemon restarts. Nothing else can
// serve, so the survivor has to.
func TestASurvivorPromotesWhenAResetNodeAnswersAtItsPeersAddress(t *testing.T) {
	for name, kind := range resetKinds {
		t.Run(name, func(t *testing.T) {
			s, _ := newSelfPromotionServer(t, rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE)
			putResetNodeAt(t, s, selfPromotePeer, "node-a-reset", kind)

			s.performPromotionAsync(selfPromoteLocal, nil, false)

			if got := s.memberList.GetMemberByID(selfPromoteLocal).GetStatus(); got != membership.StatusActive {
				t.Errorf("local status = %v, want Active: a node from another cluster blocked the promotion", got)
			}
		})
	}
}

// Three or more: a voter must not count a node from another cluster as an
// incumbent whose role it could not establish.
func TestAResetNodeDoesNotCostAnElectionItsVotes(t *testing.T) {
	for name, kind := range resetKinds {
		t.Run(name, func(t *testing.T) {
			s := newVotingServer(t, "b")
			s.config.Pulse.Mode = "active-passive"
			putResetNodeAt(t, s, "c", "c-reset", kind)
			s.memberList.GetMemberByID("c").SetStatus(membership.StatusUnknown)

			if err := s.checkElectionIncumbents(context.Background(), s.config, "a"); err != nil {
				t.Errorf("vote refused: %v", err)
			}
		})
	}
}

// The member may have been serving moments before its address answered as
// somebody else, and a voter honours that the same way it does for a peer that
// has gone quiet.
func TestAResetNodeStillWaitsOutTheMembersRecentActivity(t *testing.T) {
	for name, kind := range resetKinds {
		t.Run(name, func(t *testing.T) {
			s := newVotingServer(t, "b")
			putResetNodeAt(t, s, "c", "c-reset", kind)
			m := s.memberList.GetMemberByID("c")
			m.ObserveRole(membership.StatusActive, time.Now())
			m.SetStatus(membership.StatusUnknown)

			if err := s.checkElectionIncumbents(context.Background(), s.config, "a"); err == nil {
				t.Error("vote granted while the member had just reported Active")
			}
		})
	}
}

// The negative control, and the case that must never be relaxed. A member that
// missed a token rotation, or that has itself removed this node, also refuses
// it -- but it answers as the node the config names, and it may be the Active.
func TestAMemberThatRefusesThisNodeIsNotTakenForAStranger(t *testing.T) {
	for _, name := range []string{"permissive", "kept its certificate"} {
		kind := resetKinds[name]
		t.Run("promotion/"+name, func(t *testing.T) {
			s, _ := newSelfPromotionServer(t, rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE)
			putResetNodeAt(t, s, selfPromotePeer, selfPromotePeer, kind)

			// Whether the member agrees to release is its own answer to give.
			// What it must not be is passed over without having given one.
			released, provablyDown, err := s.confirmPeerReleasedIPs(context.Background(), selfPromotePeer, selfPromoteLocal, false)

			if !released && provablyDown {
				t.Errorf("a live member was passed over without releasing (err %v)", err)
			}
		})
		t.Run("vote/"+name, func(t *testing.T) {
			s := newVotingServer(t, "b")
			putResetNodeAt(t, s, "c", "c", kind)

			if err := s.checkElectionIncumbents(context.Background(), s.config, "a"); err == nil {
				t.Error("vote granted over a live member whose role is not known")
			}
		})
	}
}

// A two-node cluster whose peer was reimaged could already fail over, and must
// not lose that to a network that answers ARP for every address.
func TestATwoNodeSurvivorOfAReimagedPeerIsNotHeldUpByTheProbe(t *testing.T) {
	s, _ := newSelfPromotionServer(t, rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE)
	s.config.Groups["group"] = []string{"10.0.0.1/32"}
	s.config.Nodes[selfPromoteLocal].IPGroups = map[string][]string{"eth0": {"group"}}
	putResetNodeAt(t, s, selfPromotePeer, "node-a-reset", resetNewCertificate)
	s.probeAddedIP = func(string, string) (string, bool, error) { return "02:42:ac:11:00:02", true, nil }

	if _, provablyDown, err := s.confirmPeerReleasedIPs(context.Background(), selfPromotePeer, selfPromoteLocal, false); !provablyDown {
		t.Errorf("provablyDown = false (err %v), want true", err)
	}
}

// A reset does not prove the machine let go of the addresses it was carrying,
// so the segment is asked before they are claimed.
func TestAStrangerIsOnlyPassedOverIfNobodyAnswersForTheAddresses(t *testing.T) {
	for name, kind := range resetKinds {
		for _, tc := range []struct {
			name  string
			probe func(iface, ip string) (string, bool, error)
			clear bool
		}{
			{"free", func(string, string) (string, bool, error) { return "", false, nil }, true},
			{"held", func(_, ip string) (string, bool, error) {
				return "02:42:ac:11:00:02", ip == "10.0.0.2", nil
			}, false},
			// A probe that cannot run is not evidence of a holder, and refusing
			// on it would leave the group dark for as long as arping is missing.
			{"could not tell", func(string, string) (string, bool, error) {
				return "", false, errors.New("no arping")
			}, true},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				s := newVotingServer(t, "a")
				s.config.Nodes["a"].IPGroups = map[string][]string{"eth0": {"group"}}
				putResetNodeAt(t, s, "c", "c-reset", kind)
				s.probeAddedIP = tc.probe

				released, provablyDown, err := s.confirmPeerReleasedIPs(context.Background(), "c", "a", false)

				if released {
					t.Error("released = true; a stranger cannot release on the member's behalf")
				}
				if provablyDown != tc.clear {
					t.Errorf("provablyDown = %v (err %v), want %v", provablyDown, err, tc.clear)
				}
			})
		}
	}
}

// A large group is asked about in full, and at a cost the failover can bear: a
// free address costs its whole one-second listen, so asking in turn would keep
// 200 addresses dark for minutes.
func TestEveryAddressOfALargeGroupIsAskedAboutConcurrently(t *testing.T) {
	s := newVotingServer(t, "a")
	s.config.Nodes["a"].IPGroups = map[string][]string{"eth0": {"group"}}
	s.config.Groups["group"] = nil
	for i := range 200 {
		s.config.Groups["group"] = append(s.config.Groups["group"], fmt.Sprintf("10.0.1.%d/24", i))
	}
	const listen = 20 * time.Millisecond
	var asked atomic.Int32
	s.probeAddedIP = func(string, string) (string, bool, error) {
		asked.Add(1)
		time.Sleep(listen)
		return "", false, nil
	}

	start := time.Now()
	if err := s.addressHeldAgainst(context.Background(), s.config, "a"); err != nil {
		t.Fatalf("held = %v, want none", err)
	}
	if got := asked.Load(); got != 200 {
		t.Errorf("asked about %d addresses, want 200", got)
	}
	if took := time.Since(start); took > 200*listen/4 {
		t.Errorf("took %s; one at a time would be %s", took, 200*listen)
	}
}

func TestAHeldIPv6AddressStopsThePromotion(t *testing.T) {
	s := newVotingServer(t, "a")
	s.config.Nodes["a"].IPGroups = map[string][]string{"eth0": {"group"}}
	s.config.Groups["group"] = []string{"10.0.0.1/24", "2001:db8::1/64"}
	s.probeAddedIP = func(_, ip string) (string, bool, error) {
		return "02:42:ac:11:00:02", ip == "2001:db8::1", nil
	}
	err := s.addressHeldAgainst(context.Background(), s.config, "a")
	if !errors.Is(err, errFloatingIPAnswered) || !strings.Contains(err.Error(), "2001:db8::1 on eth0 by 02:42:ac:11:00:02") {
		t.Fatalf("held = %v, want the IPv6 address reported", err)
	}
}

// Found on a lab pair, not by the tests above: between two permissive clusters
// the old one's config broadcast overwrote the reset node's config, token
// included. The two then agreed on the token, the reset node stopped looking
// like a stranger, and the next promotion was blocked again.
func TestAResetNodeIsNotAbsorbedByTheClusterItLeft(t *testing.T) {
	s, _ := newSelfPromotionServer(t, rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE)
	foreign := putResetNodeAt(t, s, selfPromotePeer, "node-a-reset", resetPlaintext)
	s.adoptConfigStamp(configStamp{version: 10, origin: selfPromoteLocal})

	s.broadcastConfigToPeersOnce()

	held := foreign.currentConfig()
	if held.Pulse.ClusterToken != "token-of-another-cluster" || len(held.Nodes) != 1 {
		t.Errorf("the reset node adopted another cluster's config: token changed = %v, nodes = %d",
			held.Pulse.ClusterToken != "token-of-another-cluster", len(held.Nodes))
	}
	s.performPromotionAsync(selfPromoteLocal, nil, false)
	if got := s.memberList.GetMemberByID(selfPromoteLocal).GetStatus(); got != membership.StatusActive {
		t.Errorf("local status = %v, want Active after the config broadcast", got)
	}
}

// What decides is both halves: a token this node does not hold, on a config that
// does not list it. Either alone is something a member legitimately receives.
func TestOnlyAConfigFromAnotherClusterIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name          string
		held, carried string
		namesReceiver bool
		foreign       bool
	}{
		{"another cluster", "mine", "theirs", false, true},
		{"a rotated token", "mine", "rotated", true, false},
		{"removed from the cluster", "mine", "mine", false, false},
		{"a node with no cluster yet", "", "theirs", false, false},
		{"a payload with no token", "mine", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cur := &config.Config{Pulse: config.Local{LocalNode: "me", ClusterToken: tc.held}}
			incoming := &config.Config{
				Pulse: config.Local{ClusterToken: tc.carried},
				Nodes: map[string]*config.Node{"other": {Hostname: "other"}},
			}
			if tc.namesReceiver {
				incoming.Nodes["me"] = &config.Node{Hostname: "me"}
			}
			payload, err := json.Marshal(incoming)
			if err != nil {
				t.Fatal(err)
			}
			if got := configFromAnotherCluster(cur, payload); got != tc.foreign {
				t.Errorf("configFromAnotherCluster = %v, want %v", got, tc.foreign)
			}
		})
	}
}

// Found on three lab nodes. The address probe takes about a second and elections
// run every second, so a second promotion can be probing while the first one's
// target takes the addresses.
//
// newOverlappingPromotion is that second promotion, on node "a" with "c" reset:
// during its probe, onProbe makes the first one land.
func newOverlappingPromotion(t *testing.T, onProbe func(s *Server) (holder string, held bool)) *Server {
	t.Helper()
	t.Setenv("PULSEHA_TEST", "true")
	prev := config.CONFIG_LOCATION
	config.CONFIG_LOCATION = filepath.Join(t.TempDir(), "config.json")
	t.Cleanup(func() { config.CONFIG_LOCATION = prev })

	s := newVotingServer(t, "a")
	s.config.Pulse.Mode = "active-passive"
	s.config.Groups["group"] = []string{"10.0.0.1/32"}
	s.config.Nodes["a"].IPGroups = map[string][]string{"eth-none": {"group"}}
	putResetNodeAt(t, s, "c", "c-reset", resetPlaintext)
	s.memberList.GetMemberByID("c").SetStatus(membership.StatusUnknown)
	s.probeAddedIP = func(string, string) (string, bool, error) {
		holder, held := onProbe(s)
		return holder, held, nil
	}
	return s
}

// The address is held because the cluster's own new Active holds it. Broadcasting
// the states from before that, at a fresh epoch, demoted the node that had just
// been promoted and dropped the addresses it had just brought up.
func TestAPromotionRefusedByTheProbeDoesNotUndoAnotherThatLanded(t *testing.T) {
	s := newOverlappingPromotion(t, func(s *Server) (string, bool) {
		s.memberList.GetMemberByID("b").SetStatus(membership.StatusActive)
		return "02:42:ac:11:00:03", true
	})
	before := s.GetClusterEpoch()

	s.performPromotionAsync("a", nil, false)

	if got := s.memberList.GetMemberByID("b").GetStatus(); got != membership.StatusActive {
		t.Errorf("the node promoted meanwhile is %v here, want Active", got)
	}
	if after := s.GetClusterEpoch(); after != before {
		t.Errorf("cluster epoch %d -> %d: the refused promotion broadcast over the one that landed", before, after)
	}
}

// The probe can also finish just before the other promotion places its first
// address, in which case it finds nothing and only the member's status says so.
func TestAPromotionStandsDownIfAnotherLandedWhileItWasProbing(t *testing.T) {
	s := newOverlappingPromotion(t, func(s *Server) (string, bool) {
		s.memberList.GetMemberByID("b").SetStatus(membership.StatusActive)
		return "", false
	})

	s.performPromotionAsync("a", nil, false)

	if got := s.memberList.GetMemberByID("a").GetStatus(); got == membership.StatusActive {
		t.Error("promoted itself although another member had become Active")
	}
}

// The refusal itself, with nobody else Active to explain the address being held:
// the reset machine still carries it, so promoting would put it on two hosts.
func TestAPromotionStopsAtAnAddressTheResetMachineStillHolds(t *testing.T) {
	held := func(string, string) (string, bool, error) { return "02:42:ac:11:00:02", true, nil }
	for name, kind := range resetKinds {
		t.Run("three nodes/"+name, func(t *testing.T) {
			s := newOverlappingPromotion(t, nil)
			putResetNodeAt(t, s, "c", "c-reset", kind)
			s.probeAddedIP = held

			s.performPromotionAsync("a", nil, false)

			if got := s.memberList.GetMemberByID("a").GetStatus(); got == membership.StatusActive {
				t.Error("promoted over an address another host answers for")
			}
		})
		if kind == resetNewCertificate {
			continue // TestATwoNodeSurvivorOfAReimagedPeerIsNotHeldUpByTheProbe
		}
		t.Run("two nodes/"+name, func(t *testing.T) {
			s, _ := newSelfPromotionServer(t, rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE)
			s.config.Groups["group"] = []string{"10.0.0.1/32"}
			s.config.Nodes[selfPromoteLocal].IPGroups = map[string][]string{"eth-none": {"group"}}
			putResetNodeAt(t, s, selfPromotePeer, "node-a-reset", kind)
			s.probeAddedIP = held

			s.performPromotionAsync(selfPromoteLocal, nil, false)

			if got := s.memberList.GetMemberByID(selfPromoteLocal).GetStatus(); got == membership.StatusActive {
				t.Error("promoted over an address another host answers for")
			}
		})
	}
}

// An operator's force is for exactly this. It also must not stop half way: "b" is
// the real Active, not yet known here, and may be demoted before the reset
// machine is reached. Map order decides which comes first, so this repeats.
func TestAForcedPromotionPastAHeldAddressDoesNotLeaveNobodyActive(t *testing.T) {
	for name, kind := range resetKinds {
		t.Run(name, func(t *testing.T) {
			for i := range 6 {
				s := newOverlappingPromotion(t, nil)
				putResetNodeAt(t, s, "c", "c-reset", kind)
				s.probeAddedIP = func(string, string) (string, bool, error) { return "02:42:ac:11:00:02", true, nil }
				if kind == resetPlaintext {
					active := &incumbentPeer{id: "b", token: "vote-test-secret", role: rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE}
					setVoterAddress(t, s, "b", serveVoter(t, active))
					s.memberList.GetMemberByID("b").SetStatus(membership.StatusUnknown)
				}

				s.performPromotionAsync("a", nil, true)

				if got := s.memberList.GetMemberByID("a").GetStatus(); got != membership.StatusActive {
					t.Fatalf("run %d: local status = %v, want Active", i, got)
				}
			}
		})
	}
}

// What a refusal must carry before it says anything about who is there.
func TestARefusalThatDoesNotIdentifyAStrangerProvesNothing(t *testing.T) {
	s := newVotingServer(t, "b")
	s.memberList.RetireClusterToken("just-retired", time.Now().Add(time.Hour))
	for name, reply := range map[string]*rpc.HealthCheckResponse{
		"a build that sends no node id":        {ClusterToken: "other"},
		"a token this cluster just retired":    {ClusterToken: "just-retired", NodeId: "c2"},
		"this cluster's own token":             {ClusterToken: s.config.Pulse.ClusterToken, NodeId: "c2"},
		"no token":                             {NodeId: "c2"},
		"the member, on a token it rotated to": {ClusterToken: "other", NodeId: "c"},
	} {
		if why := s.strangerAt(s.config, "c", reply, nil, nil); why != nil {
			t.Errorf("%s: taken for a stranger: %v", name, why)
		}
	}
	if s.strangerAt(s.config, "c", &rpc.HealthCheckResponse{ClusterToken: "other", NodeId: "c2"}, nil, nil) == nil {
		t.Error("the control was not taken for a stranger")
	}
}

// An address nobody could ask about does not hold the promotion, but the
// operator is told that it was not checked.
func TestAddressesThatCannotBeCheckedAreLogged(t *testing.T) {
	free := func(string, string) (string, bool, error) { return "", false, nil }
	for _, tc := range []struct {
		name     string
		ips      []string
		ipGroups map[string][]string
		probe    func(string, string) (string, bool, error)
		warned   bool
	}{
		{"all checked", []string{"10.0.0.1/24"}, map[string][]string{"eth0": {"group"}}, free, false},
		{"IPv6 checked too", []string{"10.0.0.1/24", "2001:db8::1/64"}, map[string][]string{"eth0": {"group"}}, free, false},
		{"probe failed", []string{"2001:db8::1/64"}, map[string][]string{"eth0": {"group"}}, func(string, string) (string, bool, error) {
			return "", false, errors.New("the interface is down")
		}, true},
		{"group not carried here", []string{"10.0.0.1/24"}, nil, free, true},
		{"no such interface", []string{"10.0.0.1/24"}, map[string][]string{"eth-none": {"group"}}, nil, true},
		{"nothing configured", nil, nil, free, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newVotingServer(t, "a")
			var out bytes.Buffer
			s.logger = log.New(&out)
			s.config.Groups = map[string][]string{"group": tc.ips}
			s.config.Nodes["a"].IPGroups = tc.ipGroups
			s.probeAddedIP = tc.probe

			if err := s.addressHeldAgainst(context.Background(), s.config, "a"); err != nil {
				t.Fatalf("held = %v, want the promotion to go on", err)
			}
			if warned := bytes.Contains(out.Bytes(), []byte("Could not check every floating IP")); warned != tc.warned {
				t.Errorf("warned = %v, want %v: %s", warned, tc.warned, out.String())
			}
		})
	}

	t.Run("time ran out", func(t *testing.T) {
		s := newVotingServer(t, "a")
		s.config.Nodes["a"].IPGroups = map[string][]string{"eth0": {"group"}}
		s.probeAddedIP = free
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		targets, _ := s.carriedAddresses(s.config, "a")
		found := s.probeAddresses(ctx, targets)
		holder, unchecked, reason := found.holder, found.unchecked, found.reason
		if holder != "" || len(unchecked)+1 < len(targets) || !errors.Is(reason, context.Canceled) {
			t.Errorf("held = %q, unchecked = %v (%v); running out of time is not an answer", holder, unchecked, reason)
		}
	})
}

// The node being promoted is where the addresses go up, so its segment is the one
// that counts. The node promoting it may be on another, or carry none of the group.
func TestTheNodeBeingPromotedIsAskedWhoHoldsItsAddresses(t *testing.T) {
	const mac = "02:42:ac:11:00:02"
	type answer int
	const (
		free answer = iota
		held
		cannotTell
		hangs
		oldBuild
	)
	for _, tc := range []struct {
		name        string
		target      string
		here, there answer // asked from each node
		holder      string // what the refusal says, or "" if the promotion goes on
		warned      string
	}{
		{"held where it is going", "b", free, held, "10.0.0.1 on eth1 by " + mac + ", as seen from b", ""},
		{"held only where it is not going", "b", held, free, "", ""},
		{"free", "b", free, free, "", ""},
		{"the target cannot tell, held", "b", held, cannotTell, "10.0.0.1 on eth-none by " + mac, "checking from this node"},
		{"the target cannot tell, free", "b", free, cannotTell, "", "checking from this node"},
		{"neither can tell", "b", cannotTell, cannotTell, "", "Could not check every"},
		{"the target hangs, held", "b", held, hangs, "10.0.0.1 on eth-none by " + mac, "checking from this node"},
		{"an older build, held", "b", held, oldBuild, "10.0.0.1 on eth-none by " + mac, "checking from this node"},
		{"promoting itself, held", "a", held, free, "10.0.0.1 on eth-none by " + mac, ""},
		{"promoting itself, held elsewhere", "a", free, held, "", ""},
	} {
		for _, tls := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/tls %v", tc.name, tls), func(t *testing.T) {
				done := make(chan struct{})
				t.Cleanup(func() { close(done) })
				probe := func(a answer) func(string, string) (string, bool, error) {
					return func(string, string) (string, bool, error) {
						switch a {
						case cannotTell:
							return "", false, errors.New("no arping")
						case hangs:
							<-done
						}
						return mac, a == held, nil
					}
				}
				s := newOverlappingPromotion(t, nil)
				var out bytes.Buffer
				s.logger = log.New(&out)
				s.config.Nodes["b"].IPGroups = map[string][]string{"eth1": {"group"}}
				s.probeAddedIP = probe(tc.here)

				// Its config is behind: it has not heard of the group it is to be given.
				there := newVotingServer(t, "b")
				there.config.Groups = map[string][]string{}
				there.probeAddedIP = probe(tc.there)
				serve := serveVoter
				if tls {
					putResetNodeAt(t, s, "c", "c-reset", resetKeptCertificate)
					there.certDir = t.TempDir()
					there.config.Pulse.TLSMode = config.TLSModeRequired
					cert := mintIdentityInto(t, there.certDir, "b")
					s.config.Nodes["b"].TLSCert, there.config.Nodes["b"].TLSCert = cert, cert
					there.config.Nodes["a"].TLSCert = s.config.Nodes["a"].TLSCert
					serve = func(t *testing.T, _ rpc.ServerServer) string { return serveWithAuthorisation(t, there) }
				}
				var peer rpc.ServerServer = there
				if tc.there == oldBuild {
					if tls {
						t.Skip("the TLS helper serves a whole Server")
					}
					peer = rpc.UnimplementedServerServer{}
				}
				// At the target's address either way: a node must not ask itself over the wire.
				setVoterAddress(t, s, tc.target, serve(t, peer))

				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_, provablyDown, err := s.confirmPeerReleasedIPs(ctx, "c", tc.target, false)
				if provablyDown != (tc.holder == "") || errors.Is(err, errFloatingIPAnswered) != (tc.holder != "") {
					t.Fatalf("provablyDown = %v, err = %v, want holder %q", provablyDown, err, tc.holder)
				}
				if tc.holder != "" && !strings.HasSuffix(err.Error(), tc.holder) {
					t.Errorf("err = %v, want it to end %q", err, tc.holder)
				}
				if warned := strings.Contains(out.String(), "heck"); warned != (tc.warned != "") || !strings.Contains(out.String(), tc.warned) {
					t.Errorf("logged %q, want %q", out.String(), tc.warned)
				}

				if tc.holder != "" && tc.there != hangs {
					before := s.GetClusterEpoch()
					s.performPromotionAsync(tc.target, nil, false)
					if got := s.memberList.GetMemberByID(tc.target).GetStatus(); got == membership.StatusActive {
						t.Error("promoted over a machine that still holds the address")
					}
					if after := s.GetClusterEpoch(); after != before {
						t.Errorf("cluster epoch %d -> %d for a promotion that did not happen", before, after)
					}
				}
			})
		}
	}
}

// What the target could not check is asked about here, and what neither could is
// what the operator is told of.
func TestOnlyWhatTheTargetCouldNotCheckIsAskedAboutHere(t *testing.T) {
	s := newVotingServer(t, "a")
	s.config.Groups = map[string][]string{"both": {"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"}, "theirs": {"10.0.0.4/24"}}
	s.config.Nodes["a"].IPGroups = map[string][]string{"eth0": {"both"}}
	var asked []string
	var mu sync.Mutex
	s.probeAddedIP = func(_, ip string) (string, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, ip)
		if ip == "10.0.0.3" {
			return "", false, errors.New("lost")
		}
		return "", false, nil
	}

	found := s.probeUnchecked(context.Background(), s.config,
		[]string{"10.0.0.2", "10.0.0.3", "10.0.0.4"}, errors.New("no arping"))
	holder, left, reason := found.holder, found.unchecked, found.reason

	slices.Sort(asked)
	if holder != "" || !slices.Equal(asked, []string{"10.0.0.2", "10.0.0.3"}) {
		t.Errorf("holder = %q, asked about %v", holder, asked)
	}
	if !slices.Equal(left, []string{"10.0.0.3", "10.0.0.4"}) || reason == nil || reason.Error() != "lost" {
		t.Errorf("left unchecked %v (%v)", left, reason)
	}
}

// Anybody who can reach the port could otherwise make a node probe its segments.
func TestOnlyAMemberMayAskWhoHoldsAnAddress(t *testing.T) {
	for _, tc := range []struct {
		name, id, token string
		answered        bool
	}{
		{"a member", "a", "vote-test-secret", true},
		{"not a member", "x", "vote-test-secret", false},
		{"no name", "", "vote-test-secret", false},
		{"wrong token", "a", "other", false},
		{"no token", "a", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newVotingServer(t, "b")
			probed := atomic.Bool{}
			s.probeAddedIP = func(string, string) (string, bool, error) { probed.Store(true); return "", false, nil }

			_, err := s.FindAddressHolder(context.Background(), &rpc.FindAddressHolderRequest{InitiatorId: tc.id, ClusterToken: tc.token,
				Addresses: []*rpc.InterfaceAddresses{{Iface: "eth0", Ips: []string{"10.0.0.1"}}}})
			if (err == nil) != tc.answered || probed.Load() != tc.answered {
				t.Errorf("err = %v, probed = %v, want answered %v", err, probed.Load(), tc.answered)
			}
		})
	}
}
