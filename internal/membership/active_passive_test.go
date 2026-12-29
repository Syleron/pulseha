package membership

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	log "github.com/charmbracelet/log"
	"github.com/syleron/pulseha/internal/quorum"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

// stubServer is a ServerReference that records the orchestration calls the
// health checker makes, and applies demotions to the member list the way the
// real MakePassive RPC does.
type stubServer struct {
	members *MemberList

	// quorum is what GetQuorumManager hands back. nil by default, which is what
	// every existing test wants.
	quorum       *quorum.QuorumManager
	vote         func(string) error
	promotions   []*rpc.PromoteRequest
	promoteFails bool

	leaderID         string
	epoch            int64
	demoted          []string
	broadcastLeader  string
	broadcastEpoch   int64
	broadcastStates  map[string]MemberStatus
	decided          int // broadcasts that were not of what was observed
	makePassiveFails bool
	configReconciles int

	// heldByStranger answers AddressesHeldByStranger, and planned is what it was
	// asked about.
	heldByStranger map[string]bool
	planned        map[string][]string

	// onFailover, when set, is called for each OrchestrateIPFailover.
	onFailover func(to string, ips []string)

	// makePassiveDelay stalls each demotion, standing in for the slow peer that
	// made consolidation take tens of seconds on the health-check tick. Set before
	// the pass starts and not written afterwards.
	makePassiveDelay time.Duration

	// announced records, in order, the nodes asked to re-announce their floating
	// IPs, and announceFails makes that request fail. Ordering against demoted
	// matters: an announcement that lands before the demotions is the last word on
	// nothing, because the demoted node's own bring-up already announced later.
	announced []string
	// contestedAt is what each of those was told about another holder.
	contestedAt   []time.Time
	heldBack      map[string]bool
	catchingUp    bool
	announceFails bool

	// handoff is what HandoffInProgress reports: the target of a handoff this
	// node is part of, or "" for none.
	handoff string
	// othersAnswer is what LearnWhatOthersHold reports, and asked how often it was called.
	othersAnswer bool
	asked        int
	onAsk        func() // what they answer
	released     []string

	// sequence interleaves demotions and announcements in call order, because
	// consolidation's correctness depends on which came last: an announcement made
	// before the demotions is overwritten on the segment by the demoted node's own
	// earlier bring-up, which is the fault being fixed rather than the fix.
	sequence []string
}

// GetQuorumManager returns nil unless a test supplies one. attemptVotingElection
// skips the vote entirely when it is nil, so a test that means to exercise the
// vote has to set this or it silently measures the fallback instead -- see
// degraded_election_test.go.
func (s *stubServer) GetQuorumManager() *quorum.QuorumManager { return s.quorum }

func (s *stubServer) OrchestrateIPFailover(oldNodeID, newNodeID string, ips []string) error {
	if s.onFailover != nil {
		s.onFailover(newNodeID, ips)
	}
	return nil
}

func (s *stubServer) GetClusterEpoch() int64 { return s.epoch }

func (s *stubServer) BroadcastClusterState(memberStates map[string]MemberStatus, epoch int64,
	leaderID string, leases map[string]string) error {
	s.decided++
	s.broadcastLeader = leaderID
	s.broadcastEpoch = epoch
	s.broadcastStates = make(map[string]MemberStatus, len(memberStates))
	for id, st := range memberStates {
		s.broadcastStates[id] = st
	}
	return nil
}

func (s *stubServer) BroadcastObservedStates(states map[string]MemberStatus, epoch int64, leaderID string) error {
	s.decided--
	return s.BroadcastClusterState(states, epoch, leaderID, nil)
}

func (s *stubServer) GetLeaderID() string             { return s.leaderID }
func (s *stubServer) GetLeaderLeaseUntil() time.Time  { return time.Time{} }
func (s *stubServer) RefreshLocalMonitorExpectedIPs() {}

func (s *stubServer) RequestConfigReconcile() { s.configReconciles++ }

func (s *stubServer) HandoffInProgress() string { return s.handoff }

func (s *stubServer) ReleaseRemoved(ips []string) { s.released = append(s.released, ips...) }

func (s *stubServer) LearnWhatOthersHold() bool {
	s.asked++
	if s.onAsk != nil {
		s.onAsk()
	}
	return s.othersAnswer
}

func (s *stubServer) AddressesHeldByStranger(plan map[string][]string) map[string]bool {
	s.planned = plan
	return s.heldByStranger
}

func (s *stubServer) BroadcastVoteRequest(sessionID string, voteType, subject, description string,
	timeoutSeconds int64) error {
	if s.quorum != nil {
		if err := s.quorum.BindSessionEpoch(sessionID, s.epoch+1); err != nil {
			return err
		}
	}
	if s.vote != nil {
		return s.vote(sessionID)
	}
	return nil
}

func (s *stubServer) Promote(ctx context.Context, req *rpc.PromoteRequest) (*rpc.PromoteResponse, error) {
	s.promotions = append(s.promotions, req)
	return &rpc.PromoteResponse{Success: !s.promoteFails}, nil
}

func (s *stubServer) MakePassive(ctx context.Context, req *rpc.MakePassiveRequest) (*rpc.MakePassiveResponse, error) {
	if s.makePassiveDelay > 0 {
		select {
		case <-time.After(s.makePassiveDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if s.makePassiveFails {
		return &rpc.MakePassiveResponse{Success: false, Message: "node unreachable"}, nil
	}
	s.demoted = append(s.demoted, req.NodeId)
	s.sequence = append(s.sequence, "demote:"+req.NodeId)
	if member := s.members.GetMemberByID(req.NodeId); member != nil {
		member.mu.Lock()
		member.Status = StatusPassive
		member.ActiveIPs = nil
		member.mu.Unlock()
	}
	return &rpc.MakePassiveResponse{Success: true}, nil
}

// heldBack is what WitnessHeldBack hands back; nil by default, as for a
// cluster with no Witness.
func (s *stubServer) WitnessHeldBack() map[string]bool { return s.heldBack }

func (s *stubServer) CatchingUp() bool { return s.catchingUp }

func (s *stubServer) AnnounceNodeIPs(nodeID string, contestedAt time.Time) error {
	if s.announceFails {
		return errors.New("announce failed")
	}
	s.announced = append(s.announced, nodeID)
	s.contestedAt = append(s.contestedAt, contestedAt)
	s.sequence = append(s.sequence, "announce:"+nodeID)
	return nil
}

// newAPTestChecker wires a health checker past its startup grace period with a
// stub server, so consolidation decisions are exercised directly.
func newAPTestChecker(localNodeID string, members ...*Member) (*HealthChecker, *stubServer) {
	cfg := &config.Config{
		Pulse:  config.Local{Mode: "active-passive", LocalNode: localNodeID},
		Groups: map[string][]string{"group1": {"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"}},
		Nodes:  map[string]*config.Node{},
	}
	for _, m := range members {
		cfg.Nodes[m.ID] = &config.Node{Hostname: m.Hostname}
	}

	ml := newAATestMemberList(cfg, members...)
	h := NewHealthChecker(ml, log.New(io.Discard))
	h.reconcileCycles = reconcileGraceCycles

	stub := &stubServer{members: ml}
	h.server = stub
	return h, stub
}

// Regression: an active-passive cluster must never settle on two Active nodes.
// SetMode demoting at switch time can't hold the invariant on its own — a late
// BringUpIP re-promotes a node afterwards — so the health checker enforces it
// every cycle.
func TestEnforceSingleActive(t *testing.T) {
	t.Run("demotes every Active but the consolidation target", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24"})
		b := newAATestMember("node-b", "host-b", StatusActive, []string{"10.0.0.2/24", "10.0.0.3/24"})
		c := newAATestMember("node-c", "host-c", StatusPassive, nil)
		h, stub := newAPTestChecker("node-a", a, b, c)

		if !h.enforceSingleActive(h.members.Members) {
			t.Fatal("expected consolidation to report a demotion")
		}

		// node-b is the most loaded Active, so it keeps the IPs and node-a goes.
		if len(stub.demoted) != 1 || stub.demoted[0] != "node-a" {
			t.Errorf("expected only node-a demoted, got %v", stub.demoted)
		}
		if a.Status != StatusPassive {
			t.Errorf("expected node-a Passive, got %s", StatusToString(a.Status))
		}
		if b.Status != StatusActive {
			t.Errorf("expected node-b to stay Active, got %s", StatusToString(b.Status))
		}
		if stub.broadcastLeader != "node-b" {
			t.Errorf("expected the surviving Active broadcast as leader, got %q", stub.broadcastLeader)
		}
		if stub.broadcastStates["node-a"] != StatusPassive {
			t.Errorf("expected the broadcast to carry node-a as Passive, got %v", stub.broadcastStates)
		}
	})

	t.Run("leaves a single Active alone", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24"})
		b := newAATestMember("node-b", "host-b", StatusPassive, nil)
		h, stub := newAPTestChecker("node-a", a, b)

		if h.enforceSingleActive(h.members.Members) {
			t.Error("expected no demotion with a single Active node")
		}
		if len(stub.demoted) != 0 {
			t.Errorf("expected no demotions, got %v", stub.demoted)
		}
	})

	t.Run("only the coordinator consolidates", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24"})
		b := newAATestMember("node-b", "host-b", StatusActive, []string{"10.0.0.2/24"})
		// node-a is the lowest-ID healthy node, so node-b must not act.
		h, stub := newAPTestChecker("node-b", a, b)

		if h.enforceSingleActive(h.members.Members) {
			t.Error("expected a non-coordinator to leave consolidation alone")
		}
		if len(stub.demoted) != 0 {
			t.Errorf("expected no demotions from a non-coordinator, got %v", stub.demoted)
		}
	})

	t.Run("waits out the startup grace period", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24"})
		b := newAATestMember("node-b", "host-b", StatusActive, []string{"10.0.0.2/24"})
		h, stub := newAPTestChecker("node-a", a, b)
		h.reconcileCycles = reconcileGraceCycles - 1

		if h.enforceSingleActive(h.members.Members) {
			t.Error("expected no consolidation before the grace period elapses")
		}
		if len(stub.demoted) != 0 {
			t.Errorf("expected no demotions during grace period, got %v", stub.demoted)
		}
	})

	// Two records of Active and one node that is: the other has just handed the group over, and
	// this node has not heard yet. Demoting by the record took it from the node that had it.
	t.Run("a node that says it is not Active is not consolidated onto", func(t *testing.T) {
		for _, role := range []MemberStatus{StatusPassive, StatusMaintenance} {
			a := newAATestMember("node-a", "host-a", StatusPassive, nil)
			b := newAATestMember("node-b", "host-b", StatusActive, []string{"10.0.0.1/24", "10.0.0.2/24"})
			c := newAATestMember("node-c", "host-c", StatusActive, nil)
			h, stub := newAPTestChecker("node-a", a, b, c)
			h.deepCheck = func(m *Member) (membershipVerdict, MemberStatus) {
				if m == b {
					return membershipConfirmed, role
				}
				return membershipConfirmed, StatusActive
			}
			if h.enforceSingleActive(h.members.Members) || len(stub.demoted) != 0 {
				t.Errorf("%v demoted, and only node-c is Active", stub.demoted)
			}

			// With a third that is Active as well there is something to settle, among those two.
			d := newAATestMember("node-d", "host-d", StatusActive, []string{"10.0.0.1/24"})
			h, stub = newAPTestChecker("node-a", a, b, c, d)
			h.deepCheck = func(m *Member) (membershipVerdict, MemberStatus) {
				if m == b {
					return membershipConfirmed, role
				}
				return membershipConfirmed, StatusActive
			}
			if !h.enforceSingleActive(h.members.Members) || len(stub.demoted) != 1 || stub.demoted[0] != "node-c" {
				t.Errorf("%v demoted, want node-c: node-d holds more", stub.demoted)
			}
			// What is broadcast after it is a decision. The record would make node-b Active, and its
			// answer would demote it if it has been promoted since.
			if got, told := stub.broadcastStates["node-b"]; told || stub.decided != 1 {
				t.Errorf("node-b was told that it is %s, and nothing was decided for it", StatusToString(got))
			}
		}
	})

	t.Run("one that does not answer, or does not say, may be serving", func(t *testing.T) {
		for _, verdict := range []membershipVerdict{membershipUnverified, membershipConfirmed} {
			a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24", "10.0.0.2/24"})
			b := newAATestMember("node-b", "host-b", StatusActive, nil)
			h, stub := newAPTestChecker("node-a", a, b)
			h.deepCheck = func(*Member) (membershipVerdict, MemberStatus) { return verdict, StatusUnknown }
			if !h.enforceSingleActive(h.members.Members) || len(stub.demoted) != 1 || stub.demoted[0] != "node-b" {
				t.Errorf("verdict %v: %v demoted, want node-b", verdict, stub.demoted)
			}
		}
	})

	t.Run("a rejected demotion is not reported as consolidated", func(t *testing.T) {
		a := newAATestMember("node-a", "host-a", StatusActive, []string{"10.0.0.1/24"})
		b := newAATestMember("node-b", "host-b", StatusActive, []string{"10.0.0.2/24", "10.0.0.3/24"})
		h, stub := newAPTestChecker("node-a", a, b)
		stub.makePassiveFails = true

		if h.enforceSingleActive(h.members.Members) {
			t.Error("expected a failed demotion to report no change so the next cycle retries")
		}
		if a.Status != StatusActive {
			t.Errorf("expected node-a to stay Active after a rejected demotion, got %s", StatusToString(a.Status))
		}
		if stub.broadcastLeader != "" {
			t.Error("expected no state broadcast when nothing was demoted")
		}
	})
}
