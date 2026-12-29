package server

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"sync"
	"testing"

	log "github.com/charmbracelet/log"
	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
	"google.golang.org/grpc"
)

// incumbentPeer answers the health check with a chosen role and records every
// MakePassive it is sent.
type incumbentPeer struct {
	rpc.UnimplementedServerServer

	id    string
	token string
	role  rpc.MemberStatusEnum

	mu          sync.Mutex
	makePassive int
	handoffTo   string

	// onMakePassive runs while a release is being asked for, before it is confirmed.
	onMakePassive func()
}

func (p *incumbentPeer) HealthCheck(_ context.Context, _ *rpc.HealthCheckRequest) (*rpc.HealthCheckResponse, error) {
	return &rpc.HealthCheckResponse{Success: true, ClusterToken: p.token, NodeId: p.id, Status: p.role}, nil
}

func (p *incumbentPeer) MakePassive(_ context.Context, req *rpc.MakePassiveRequest) (*rpc.MakePassiveResponse, error) {
	p.mu.Lock()
	p.makePassive++
	p.handoffTo = req.HandoffTo
	p.mu.Unlock()
	if p.onMakePassive != nil {
		p.onMakePassive()
	}
	return &rpc.MakePassiveResponse{Success: true, Message: "released"}, nil
}

func (p *incumbentPeer) demotions() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.makePassive
}

const (
	selfPromoteLocal = "node-b"
	selfPromotePeer  = "node-a"
	selfPromoteToken = "token-276"
)

// newSelfPromotionServer is node-4 one second after its restart in #276: a
// two-node active-passive cluster, the local node Passive, and the peer — which
// is in fact Active and answering — still Unknown because its role has not been
// learned yet.
func newSelfPromotionServer(t *testing.T, role rpc.MemberStatusEnum) (*Server, *incumbentPeer) {
	t.Helper()
	t.Setenv("PULSEHA_TEST", "true")
	prevLocation := config.CONFIG_LOCATION
	config.CONFIG_LOCATION = filepath.Join(t.TempDir(), "config.json")
	t.Cleanup(func() { config.CONFIG_LOCATION = prevLocation })

	peer := &incumbentPeer{id: selfPromotePeer, token: selfPromoteToken, role: role}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	rpc.RegisterServerServer(srv, peer)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	host, port, _ := net.SplitHostPort(ln.Addr().String())

	cfg := &config.Config{
		Pulse: config.Local{
			Mode:                "active-passive",
			LocalNode:           selfPromoteLocal,
			ClusterToken:        selfPromoteToken,
			HealthCheckInterval: 1000,
			FailOverInterval:    5000,
			FailOverLimit:       10000,
		},
		Groups: map[string][]string{},
		Nodes: map[string]*config.Node{
			selfPromoteLocal: {Hostname: "node-4", IP: "127.0.0.1", Port: "1"},
			selfPromotePeer:  {Hostname: "node-5", IP: host, Port: port},
		},
	}

	logger := log.New(io.Discard)
	ml := membership.NewMemberList(cfg, logger)
	for id, st := range map[string]membership.MemberStatus{
		selfPromoteLocal: membership.StatusPassive,
		selfPromotePeer:  membership.StatusUnknown,
	} {
		if err := ml.AddMemberQuiet(id); err != nil {
			t.Fatalf("AddMemberQuiet(%s): %v", id, err)
		}
		ml.GetMemberByID(id).SetStatus(st)
	}
	return &Server{config: cfg, logger: logger, memberList: ml}, peer
}

// Regression for GitHub #276, link 2. Step 1b of performPromotionAsync treated an
// Unknown peer as unreachable and told it to go Passive "to confirm it released".
// On a restart that peer was the healthy Active: it answered and released all
// 118 addresses to a node one second into its life. A peer that answers and says
// it is Active is the Active; the election was wrong, not the incumbent.
func TestStep1bDoesNotDemoteAnIncumbentThatReportsActive(t *testing.T) {
	s, peer := newSelfPromotionServer(t, rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE)

	released, _, err := s.confirmPeerReleasedIPs(context.Background(), selfPromotePeer, selfPromoteLocal, false)

	if released {
		t.Error("released = true for a peer that reports itself Active")
	}
	if !errors.Is(err, errIncumbentIsActive) {
		t.Errorf("err = %v, want errIncumbentIsActive", err)
	}
	if n := peer.demotions(); n != 0 {
		t.Errorf("sent %d MakePassive to a reachable Active, want 0", n)
	}
}

// The path Step 1b exists for still works: an incumbent that answers but is not
// Active is asked to release, and its confirmation counts.
func TestStep1bStillConfirmsTheReleaseOfAnIncumbentThatIsNotActive(t *testing.T) {
	for _, role := range []rpc.MemberStatusEnum{
		rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE,
		rpc.MemberStatusEnum_MEMBER_STATUS_UNKNOWN,
	} {
		s, peer := newSelfPromotionServer(t, role)

		released, _, err := s.confirmPeerReleasedIPs(context.Background(), selfPromotePeer, selfPromoteLocal, false)

		if !released || err != nil {
			t.Errorf("role %v: released=%v err=%v, want a confirmed release", role, released, err)
		}
		if n := peer.demotions(); n != 1 {
			t.Errorf("role %v: sent %d MakePassive, want 1", role, n)
		}
	}
}

// The whole of link 2, end to end: the election-driven self-promotion aborts,
// the local node stays Passive, and the peer is recorded as the Active it said
// it was — so the next health check finds an Active and does not elect again.
func TestASelfPromotionOverAReachableActiveAborts(t *testing.T) {
	s, peer := newSelfPromotionServer(t, rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE)

	s.performPromotionAsync(selfPromoteLocal, nil, false)

	if got := s.memberList.GetMemberByID(selfPromoteLocal).GetStatus(); got == membership.StatusActive {
		t.Error("the local node promoted itself over a reachable Active")
	}
	if got := s.memberList.GetMemberByID(selfPromotePeer).GetStatus(); got != membership.StatusActive {
		t.Errorf("peer status after the abort = %v, want Active: it told us so", got)
	}
	if n := peer.demotions(); n != 0 {
		t.Errorf("sent %d MakePassive to the reachable Active, want 0", n)
	}
}

// Regression for GitHub #276, link 4. A promotion whose node was demoted while
// its address transfer ran still broadcast itself Active when the transfer
// finished — 11s after the demotion, at a fresh epoch — and re-asserted a
// promotion the cluster had already overruled.
func TestAPromotionOverruledDuringItsTransferDoesNotBroadcastItselfActive(t *testing.T) {
	s, _ := newSelfPromotionServer(t, rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE)
	local := s.memberList.GetMemberByID(selfPromoteLocal)
	s.afterPromotionTransfer = func() {
		// The ConfigSync demotion landing while the transfer was still running.
		local.SetStatus(membership.StatusPassive)
	}
	before := s.GetClusterEpoch()

	s.performPromotionAsync(selfPromoteLocal, nil, false)

	if after := s.GetClusterEpoch(); after != before {
		t.Errorf("cluster epoch %d -> %d: the overruled promotion broadcast its final state", before, after)
	}
	if got := local.GetStatus(); got == membership.StatusActive {
		t.Error("local node is Active again after its promotion was overruled")
	}
}

// Its negative control: a promotion nobody overruled still broadcasts.
func TestAPromotionThatStillStandsBroadcastsItsFinalState(t *testing.T) {
	s, _ := newSelfPromotionServer(t, rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE)
	before := s.GetClusterEpoch()

	s.performPromotionAsync(selfPromoteLocal, nil, false)

	if after := s.GetClusterEpoch(); after <= before {
		t.Errorf("cluster epoch %d -> %d: a standing promotion must broadcast its final state", before, after)
	}
	if got := s.memberList.GetMemberByID(selfPromoteLocal).GetStatus(); got != membership.StatusActive {
		t.Errorf("local status = %v, want Active", got)
	}
}

// A frozen Active answers nobody, so the node taking over keeps asking it to release, and
// the first request to get through is the one that lands as it is let run. It released, saw
// no Active, and elected itself while the other was still bringing the group up: 3.7s with
// every address on both nodes. The release says whom it is for, and the node taking over
// does not let the other's view of it undo the promotion.
func TestAReleaseByANodeThatWokeUpIsAHandoff(t *testing.T) {
	t.Run("it reads Passive", func(t *testing.T) { releaseIsAHandoff(t, rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE, false) })
	t.Run("it is Active, and the promotion forced", func(t *testing.T) {
		releaseIsAHandoff(t, rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE, true)
	})
}

func releaseIsAHandoff(t *testing.T, role rpc.MemberStatusEnum, force bool) {
	s, peer := newSelfPromotionServer(t, role)
	during, receiving := "", false
	s.afterPromotionTransfer = func() {
		during, receiving = s.HandoffInProgress(), s.receivingHandoff(selfPromoteLocal)
	}

	s.performPromotionAsync(selfPromoteLocal, nil, force)

	peer.mu.Lock()
	defer peer.mu.Unlock()
	if peer.handoffTo != selfPromoteLocal {
		t.Errorf("asked to release for %q; want %q, or it elects itself", peer.handoffTo, selfPromoteLocal)
	}
	if during != selfPromoteLocal || !receiving {
		t.Errorf("during the transfer: handoff to %q, receiving %v; want it guarded", during, receiving)
	}
	if after := s.HandoffInProgress(); after != "" {
		t.Errorf("still a handoff to %q after the promotion", after)
	}
}

// A node that is let run again answers what has been waiting for it in any order. Its answer to
// a health check, that it is Active, was recorded just before it released. The node taking over
// then stood down for an Active that no longer was one, while that one kept its promise not to
// elect itself: nobody was Active for 32s, until the promise lapsed (docs/TEST-PLAN.md #134).
func TestAnIncumbentIsNotTheActiveOnceItHasReleased(t *testing.T) {
	s, peer := newSelfPromotionServer(t, rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE)
	incumbent, local := s.memberList.GetMemberByID(selfPromotePeer), s.memberList.GetMemberByID(selfPromoteLocal)
	peer.onMakePassive = func() { incumbent.SetStatus(membership.StatusActive) }

	s.performPromotionAsync(selfPromoteLocal, nil, false)

	if n := peer.demotions(); n != 1 {
		t.Fatalf("the incumbent was asked to release %d times, want once", n)
	}
	if got := local.GetStatus(); got != membership.StatusActive {
		t.Errorf("the node taking over is %s, want Active: the incumbent has released to it", membership.StatusToString(got))
	}
	if got := incumbent.GetStatus(); got != membership.StatusPassive {
		t.Errorf("the incumbent is recorded as %s after it released, want Passive", membership.StatusToString(got))
	}
}

// Only the one that released: another that became Active meanwhile is a reason to stand down.
func TestAPromotionStillStandsDownForAnotherActive(t *testing.T) {
	s, peer := newSelfPromotionServer(t, rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE)
	const other = "node-c"
	s.config.Nodes[other] = &config.Node{Hostname: "node-6", IP: "127.0.0.1", Port: "2"}
	if err := s.memberList.AddMemberQuiet(other); err != nil {
		t.Fatal(err)
	}
	third := s.memberList.GetMemberByID(other)
	third.SetStatus(membership.StatusPassive)
	peer.onMakePassive = func() { third.SetStatus(membership.StatusActive) }

	s.performPromotionAsync(selfPromoteLocal, nil, false)

	if got := s.memberList.GetMemberByID(selfPromoteLocal).GetStatus(); got != membership.StatusPassive {
		t.Errorf("local status = %s, want Passive: another node became Active", membership.StatusToString(got))
	}
}
