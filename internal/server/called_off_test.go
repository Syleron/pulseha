package server

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/rpc"
)

// What a promotion leaves behind when it is called off, and what a handoff leaves behind when the
// node it was for is lost (docs/TEST-PLAN.md #136).

// stuckPeer answers nothing sensible, and does not release: a daemon that hangs.
type stuckPeer struct {
	rpc.UnimplementedServerServer
	onMakePassive func()
}

func (p *stuckPeer) HealthCheck(context.Context, *rpc.HealthCheckRequest) (*rpc.HealthCheckResponse, error) {
	return nil, errors.New("stuck")
}

func (p *stuckPeer) MakePassive(context.Context, *rpc.MakePassiveRequest) (*rpc.MakePassiveResponse, error) {
	if p.onMakePassive != nil {
		p.onMakePassive()
	}
	return nil, errors.New("stuck")
}

// promisedTo is whom s has promised the group, without asking: asking can end the promise.
func promisedTo(s *Server) string {
	s.handoff.mu.Lock()
	defer s.handoff.mu.Unlock()
	return s.handoff.target
}

// me hands over to other, which says it is Active and is lost before anything else happens.
func TestAPromiseDoesNotOutliveTheNewActive(t *testing.T) {
	for _, kind := range []string{seen, decided, unsaid} {
		s := newDemotedServer(t, "active-passive")
		s.noteDemotedForHandoff("other")
		other := s.memberList.GetMemberByID("other")

		hear(t, s, "other", kind, s.GetClusterEpoch()+1, map[string]membership.MemberStatus{"other": membership.StatusPassive})
		if got := s.HandoffInProgress(); got != "other" {
			t.Fatalf("%q: the promise ended before anybody was Active: %q", kind, got)
		}
		hear(t, s, "other", kind, s.GetClusterEpoch()+1, map[string]membership.MemberStatus{"other": membership.StatusActive})
		other.SetStatus(membership.StatusUnknown)
		if got := s.HandoffInProgress(); got != "" {
			t.Errorf("%q: still holding off elections for %q, which was Active and is lost", kind, got)
		}
	}
}

// The same when a health check is what shows that the other one is Active.
func TestAHealthCheckEndsThePromiseToo(t *testing.T) {
	s, _ := newSelfPromotionServer(t, rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE)
	s.noteDemotedForHandoff(selfPromotePeer)
	h := membership.NewHealthChecker(s.memberList, s.logger)
	h.SetServerReference(s)
	go h.Start(50 * time.Millisecond)
	t.Cleanup(h.Stop)
	waitFor(t, 10*time.Second, func() bool {
		return s.memberList.GetMemberByID(selfPromotePeer).GetStatus() == membership.StatusActive
	}, "setup: never saw the peer Active")
	waitFor(t, time.Second, func() bool { return promisedTo(s) == "" }, "the promise is kept although the peer is seen Active")
}

// b asks a stuck a to release. By the time a has failed to, b has been elected by another promotion.
func TestAPromotionCalledOffLateDoesNotUndoTheOneThatFinished(t *testing.T) {
	servers := handoffCluster(t, "", "a", "b", "c")
	b := servers["b"]
	own := b.memberList.GetMemberByID("b")
	asked := false
	setVoterAddress(t, b, "a", serveVoter(t, &stuckPeer{onMakePassive: func() { asked = true; own.SetStatus(membership.StatusActive) }}))
	b.memberList.GetMemberByID("a").SetStatus(membership.StatusUnknown)
	epoch := b.GetClusterEpoch()

	b.performPromotionAsync("b", nil, false)

	if !asked {
		t.Fatal("setup: a was not asked")
	}
	if got := ownRoleOf(b); got != membership.StatusActive {
		t.Errorf("b is %v: it dropped the group it had just taken", got)
	}
	if got := b.GetClusterEpoch(); got != epoch {
		t.Errorf("epoch %d -> %d: a promotion that changed nothing was broadcast", epoch, got)
	}
}

// forcedCluster is a, b and c, where b sees neither of the others. c hangs.
func forcedCluster(t *testing.T, active string) map[string]*Server {
	servers := handoffCluster(t, active, "a", "b", "c")
	b := servers["b"]
	setVoterAddress(t, b, "c", serveVoter(t, &stuckPeer{}))
	for _, id := range []string{"a", "c"} {
		b.memberList.GetMemberByID(id).SetStatus(membership.StatusUnknown)
	}
	return servers
}

// An operator forces b. The others are asked in no fixed order, so more than once.
func TestAForcedPromotionThatCannotFinishLeavesTheActiveAlone(t *testing.T) {
	for i := range 8 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			servers := forcedCluster(t, "a")
			servers["b"].performPromotionAsync("b", nil, true)
			if a, b := ownRoleOf(servers["a"]), ownRoleOf(servers["b"]); a != membership.StatusActive || b != membership.StatusPassive {
				t.Errorf("a is %v and b %v; want a still Active", a, b)
			}
			if got := promisedTo(servers["a"]); got != "" {
				t.Errorf("a holds off elections for %q, which is not taking over", got)
			}
		})
	}
}

// Nobody is Active, and a is only a bystander. Its promise would keep it from taking over.
func TestAPromotionThatIsCalledOffLeavesNoPromise(t *testing.T) {
	for i := range 8 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			servers := forcedCluster(t, "")
			servers["b"].performPromotionAsync("b", nil, true)
			if got := ownRoleOf(servers["b"]); got != membership.StatusPassive {
				t.Fatalf("setup: b is %v", got)
			}
			if got := promisedTo(servers["a"]); got != "" {
				t.Errorf("a holds off elections for %q, which is not taking over", got)
			}
		})
	}
}

// The control for both: with c answering, the forced promotion goes through.
func TestAForcedPromotionStillDemotesAnActiveItCouldNotSee(t *testing.T) {
	servers := handoffCluster(t, "a", "a", "b", "c")
	b := servers["b"]
	for _, id := range []string{"a", "c"} {
		b.memberList.GetMemberByID(id).SetStatus(membership.StatusUnknown)
	}
	b.performPromotionAsync("b", nil, true)
	for id, want := range map[string]membership.MemberStatus{"a": membership.StatusPassive, "b": membership.StatusActive, "c": membership.StatusPassive} {
		if got := ownRoleOf(servers[id]); got != want {
			t.Errorf("%s is %v, want %v", id, got, want)
		}
	}
}

// b forces c, which cannot be reached, and finds a Active only when it asks. a gets the group back.
func TestAnActiveFoundOnlyWhenAskedGetsTheGroupBack(t *testing.T) {
	servers := handoffCluster(t, "a", "a", "b", "c")
	b := servers["b"]
	b.config.Nodes["c"].IP, b.config.Nodes["c"].Port = "127.0.0.1", "1"
	b.memberList.GetMemberByID("a").SetStatus(membership.StatusUnknown)
	b.performPromotionAsync("c", nil, true)
	if a, c := ownRoleOf(servers["a"]), ownRoleOf(servers["c"]); a != membership.StatusActive || c != membership.StatusPassive {
		t.Errorf("a is %v and c %v after the promotion failed; want a Active again", a, c)
	}
}
