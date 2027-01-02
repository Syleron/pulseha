package server

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

const (
	awayNo     = rpc.AwayEnum_AWAY_NO
	awayCutOff = rpc.AwayEnum_AWAY_CUT_OFF
	awayPaused = rpc.AwayEnum_AWAY_PAUSED
)

// newAwayCluster serves an active-active cluster of the given members over gRPC, each
// holding what claims says. release records instead of touching an interface.
func newAwayCluster(t *testing.T, claims map[string][]string) map[string]*Server {
	t.Helper()
	servers, addresses := map[string]*Server{}, map[string]string{}
	for id := range claims {
		s := newVotingServer(t, id)
		for other := range s.config.Nodes {
			if _, in := claims[other]; !in {
				delete(s.config.Nodes, other)
				s.memberList.ForgetMember(other)
			}
		}
		s.config.Pulse.Mode = "active-active"
		s.config.Pulse.FailOverLimit = 5000
		s.memberList.UpdateConfig(s.config)
		for other := range claims {
			s.memberList.GetMemberByID(other).SetStatus(membership.StatusActive)
		}
		s.memberList.GetMemberByID(id).SetClaim(membership.Claim{Status: membership.StatusActive, ActiveIPs: claims[id]})
		s.releaseSelf = func(_ context.Context, ips []string) error {
			s.recordVerifiedIPs(id, ips, false)
			return nil
		}
		servers[id], addresses[id] = s, serveNode(t, s)
	}
	for _, s := range servers {
		for id, addr := range addresses {
			setVoterAddress(t, s, id, addr)
		}
	}
	return servers
}

// makeAway puts s in the state it is in when it comes back.
func makeAway(s *Server, away rpc.AwayEnum) {
	g := &s.away
	g.mu.Lock()
	defer g.mu.Unlock()
	g.paused, g.cutOff = away == awayPaused, away == awayCutOff
}

// settleNow is settleIfAway when a majority has been answering long enough to settle.
func settleNow(s *Server, now time.Time) {
	s.away.heardAt, s.away.heardGen = now.Add(-awaySettling), s.away.generation()
	s.settleIfAway(now)
}

func heldBy(s *Server, id string) []string {
	ips := s.memberList.GetMemberByID(id).GetActiveIPs()
	slices.Sort(ips)
	return ips
}

func TestANodeThatWasAwayGivesUpWhatOthersServeNow(t *testing.T) {
	const x, y, z = "10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"
	for name, away := range map[string]rpc.AwayEnum{"paused": awayPaused, "cut off": awayCutOff} {
		t.Run(name, func(t *testing.T) {
			// a has the lowest id, so it is the Coordinator, and gives way all the same.
			servers := newAwayCluster(t, map[string][]string{"a": {x, y, z}, "b": {x}, "c": {y}})
			a := servers["a"]
			makeAway(a, away)

			settleNow(a, time.Now())

			if got := heldBy(a, "a"); !slices.Equal(got, []string{z}) {
				t.Errorf("a holds %v; want only %s, which nobody took over", got, z)
			}
			if got := a.away.now(time.Now()); got != awayNo {
				t.Errorf("still %v after settling", got)
			}
			// What a knows of the others decides what it does next as Coordinator.
			if b, c := heldBy(a, "b"), heldBy(a, "c"); !slices.Equal(b, []string{x}) || !slices.Equal(c, []string{y}) {
				t.Errorf("a has b holding %v and c holding %v; want what they answered", b, c)
			}
		})
	}
}

// The control for the test above: the same overlap on a node that was not away is for the
// Coordinator, not for this node to act on.
func TestANodeThatWasNotAwayReleasesNothing(t *testing.T) {
	const x = "10.0.0.1/24"
	a := newAwayCluster(t, map[string][]string{"a": {x}, "b": {x}, "c": nil})["a"]
	for _, id := range []string{"b", "c"} {
		a.memberList.GetMemberByID(id).SetLastResponse(time.Now())
	}
	a.settleIfAway(time.Now())
	if got := heldBy(a, "a"); len(got) != 1 {
		t.Errorf("a holds %v; want it untouched", got)
	}
}

// With too few members answering, nothing says anybody took over: a node that let go would
// leave the address nowhere.
func TestANodeThatCannotAskAMajorityKeepsWhatItHas(t *testing.T) {
	const x = "10.0.0.1/24"
	a := newAwayCluster(t, map[string][]string{"a": {x}, "b": nil, "c": nil})["a"]
	reach := map[string]string{"b": a.config.Nodes["b"].Port, "c": a.config.Nodes["c"].Port}
	for _, id := range []string{"b", "c"} {
		a.config.Nodes[id].Port = "1"
	}
	makeAway(a, awayPaused)

	a.settleIfAway(time.Now())
	if got := a.away.now(time.Now()); got != awayPaused {
		t.Fatalf("settled as %v with nobody to ask", got)
	}
	if got := heldBy(a, "a"); len(got) != 1 {
		t.Fatalf("a holds %v; want it untouched", got)
	}
	// However long it takes: the wait for the rest starts with a majority.
	for _, later := range []time.Duration{2 * time.Second, 10 * time.Second} {
		at := time.Now().Add(later)
		if a.settleIfAway(at); a.away.now(at) != awayPaused {
			t.Fatalf("settled after %v with nobody to ask", later)
		}
	}
	a.away.asked = time.Now()

	for id, port := range reach {
		a.config.Nodes[id].Port = port
	}
	settleNow(a, time.Now())
	if got := a.away.now(time.Now()); got != awayPaused {
		t.Errorf("asked again within %v", awayRetry)
	}
	a.away.asked = time.Time{}
	settleNow(a, time.Now())
	if got := a.away.now(time.Now()); got != awayNo {
		t.Errorf("still %v with everybody answering", got)
	}
}

func TestAReleaseThatFailsIsTriedAgain(t *testing.T) {
	const x = "10.0.0.1/24"
	a := newAwayCluster(t, map[string][]string{"a": {x}, "b": {x}, "c": nil})["a"]
	release := a.releaseSelf
	a.releaseSelf = func(context.Context, []string) error { return errors.New("still up") }
	a.config.Groups = map[string][]string{"web": {x}}
	a.config.Nodes["b"].IPGroups = map[string][]string{"eth7": {"web"}}
	makeAway(a, awayPaused)

	settleNow(a, time.Now())
	if a.away.beingAnnounced(time.Now()) {
		t.Error("b was asked to announce an address this node still has up")
	}
	if got := a.away.now(time.Now()); got != awayPaused {
		t.Fatalf("settled as %v although the address is still up", got)
	}
	a.releaseSelf = release
	a.settleIfAway(time.Now().Add(awayRetry))
	if got := heldBy(a, "a"); len(got) != 0 {
		t.Errorf("a still holds %v", got)
	}
}

// In a pair each side lost the other, so both are back at once and both ask. Whatever the
// order, one of them keeps the address.
func TestAPairThatLostEachOtherKeepsEveryAddressOnce(t *testing.T) {
	const x = "10.0.0.1/24"
	for _, tc := range []struct {
		a, b rpc.AwayEnum
		keep string
	}{
		{awayCutOff, awayCutOff, "a"},
		{awayPaused, awayCutOff, "b"},
		{awayCutOff, awayPaused, "a"},
		{awayPaused, awayPaused, "a"},
	} {
		for _, order := range []string{"a first", "b first", "both at once"} {
			t.Run(tc.a.String()+" "+tc.b.String()+" "+order, func(t *testing.T) {
				servers := newAwayCluster(t, map[string][]string{"a": {x}, "b": {x}})
				a, b := servers["a"], servers["b"]
				makeAway(a, tc.a)
				makeAway(b, tc.b)
				switch order {
				case "a first":
					a.settleIfAway(time.Now())
					b.settleIfAway(time.Now())
				case "b first":
					b.settleIfAway(time.Now())
					a.settleIfAway(time.Now())
				default:
					var wg sync.WaitGroup
					wg.Add(2)
					go func() { defer wg.Done(); a.settleIfAway(time.Now()) }()
					go func() { defer wg.Done(); b.settleIfAway(time.Now()) }()
					wg.Wait()
				}
				if on := map[string]int{"a": len(heldBy(a, "a")), "b": len(heldBy(b, "b"))}; on["a"]+on["b"] != 1 || on[tc.keep] != 1 {
					t.Errorf("held %v; want it once, on %s", on, tc.keep)
				}
			})
		}
	}
}

func TestAtMostOneSideGivesWay(t *testing.T) {
	all := []rpc.AwayEnum{awayNo, awayCutOff, awayPaused}
	for _, a := range all {
		for _, b := range all {
			aGives := givesWay("a", a, &rpc.MemberClaim{NodeId: "b", Away: b})
			bGives := givesWay("b", b, &rpc.MemberClaim{NodeId: "a", Away: a})
			if aGives == bGives {
				t.Errorf("a %v, b %v: a gives way %v, b gives way %v; want exactly one", a, b, aGives, bGives)
			}
		}
	}
	// An older build says nothing about being away, and never gives way by itself.
	if !givesWay("a", awayCutOff, &rpc.MemberClaim{NodeId: "b"}) {
		t.Error("kept an address a member of an older build holds")
	}
}

func TestStandingStillIsNoticed(t *testing.T) {
	start := time.Now()
	g := &awayGuard{}
	if gap := g.noteBeat(start); gap != 0 {
		t.Fatalf("the first beat found a pause of %v", gap)
	}
	if g.noteBeat(start.Add(time.Hour)); g.now(start.Add(time.Hour)) != awayNo {
		t.Error("a pause found before the failover limit is known")
	}
	g = &awayGuard{}
	g.noteBeat(start)
	g.observe(5*time.Second, true)

	if at := start.Add(2400 * time.Millisecond); g.now(at) != awayNo || g.noteBeat(at) != 0 {
		t.Error("2.4s taken for a pause; half the failover limit is 2.5s")
	}
	at := start.Add(7 * time.Second)
	if got := g.now(at); got != awayPaused {
		t.Errorf("before the beat that notices it the node says %v; want paused", got)
	}
	if gap := g.noteBeat(at); gap != 4600*time.Millisecond {
		t.Errorf("pause of %v; want 4.6s", gap)
	}
	if got := g.now(at); got != awayPaused {
		t.Errorf("after the beat the node says %v; want paused", got)
	}

	// Paused again while settling the first one: that one is not settled.
	gen := g.generation()
	at = at.Add(5 * time.Second)
	g.noteBeat(at)
	if g.settled(gen); g.now(at) != awayPaused {
		t.Error("settling an earlier pause ended a later one")
	}
	if g.settled(g.generation()); g.now(at) != awayNo {
		t.Error("still paused after settling")
	}
}

// A suspended machine's monotonic clock can stand still with it, and the wall clock can be
// set back while the daemon is paused. Neither hides the pause.
func TestAPauseThatOnlyOneClockSawIsNoticed(t *testing.T) {
	const pause = 10 * time.Second
	beat := time.Now()
	woke := beat.Add(pause) // moves both clocks

	suspended := withMonotonic(woke, -pause)
	if mono, wall := suspended.Sub(beat), suspended.Round(0).Sub(beat.Round(0)); mono != 0 || wall != pause {
		t.Fatalf("fixture: %v by the monotonic clock and %v by the wall clock; want 0s and %v", mono, wall, pause)
	}
	if got := stoodStill(beat, suspended); got != pause {
		t.Errorf("suspended: stood still for %v; want %v", got, pause)
	}

	setBack := withMonotonic(beat, pause)
	if mono, wall := setBack.Sub(beat), setBack.Round(0).Sub(beat.Round(0)); mono != pause || wall != 0 {
		t.Fatalf("fixture: %v by the monotonic clock and %v by the wall clock; want %v and 0s", mono, wall, pause)
	}
	if got := stoodStill(beat, setBack); got != pause {
		t.Errorf("clock set back: stood still for %v; want %v", got, pause)
	}
}

// withMonotonic moves only the monotonic reading of at. The time package has no way to do
// that; the reading is the second field of a Time.
func withMonotonic(at time.Time, by time.Duration) time.Time {
	*(*int64)(unsafe.Add(unsafe.Pointer(&at), unsafe.Sizeof(uint64(0)))) += int64(by)
	return at
}

// The beat has to go on while settling waits for something, or the wait is taken for a pause.
func TestTheBeatDoesNotWaitForSettling(t *testing.T) {
	g := &awayGuard{}
	g.observe(1600*time.Millisecond, true)
	release := make(chan struct{})
	var once sync.Once
	g.start(func(time.Time) { <-release })
	defer once.Do(func() { close(release) })
	defer g.stop()
	time.Sleep(1500 * time.Millisecond)
	if got := g.now(time.Now()); got != awayNo {
		t.Errorf("reads %v while settling is waiting", got)
	}
}

func TestLosingTheMajorityIsBeingCutOffUntilSettled(t *testing.T) {
	const x = "10.0.0.1/24"
	a := newAwayCluster(t, map[string][]string{"a": {x}, "b": {x}, "c": nil})["a"]
	ports := map[string]string{}
	for _, id := range []string{"b", "c"} {
		ports[id] = a.config.Nodes[id].Port
		a.config.Nodes[id].Port = "1"
	}
	now := time.Now()
	a.memberList.GetMemberByID("b").SetLastResponse(now.Add(-4 * time.Second))
	a.settleIfAway(now)
	if got := a.away.now(now); got != awayNo {
		t.Fatalf("reads %v with b heard inside the failover limit", got)
	}
	now = now.Add(2 * time.Second)
	a.settleIfAway(now)
	if got := a.away.now(now); got != awayCutOff {
		t.Fatalf("reads %v with nobody heard for the failover limit; want cut off", got)
	}
	// Back, before any health check has seen it.
	for id, port := range ports {
		a.config.Nodes[id].Port = port
	}
	now = now.Add(awayRetry)
	settleNow(a, now)
	if got := heldBy(a, "a"); len(got) != 0 || a.away.now(now) != awayNo {
		t.Errorf("a holds %v and reads %v; want nothing, and settled", got, a.away.now(now))
	}
	// Their answers count as hearing them, or the next look finds it cut off again.
	a.settleIfAway(now)
	if got := a.away.now(now); got != awayNo {
		t.Errorf("reads %v right after settling with both of them", got)
	}
}

func TestActivePassiveIsLeftToItsOwnRule(t *testing.T) {
	const x = "10.0.0.1/24"
	a := newAwayCluster(t, map[string][]string{"a": {x}, "b": {x}, "c": nil})["a"]
	a.config.Pulse.Mode = "active-passive"
	a.memberList.GetMemberByID("b").SetLastResponse(time.Now())
	makeAway(a, awayPaused)
	a.settleIfAway(time.Now())
	if got := heldBy(a, "a"); len(got) != 1 {
		t.Errorf("a holds %v; want it untouched", got)
	}
	if got := a.away.now(time.Now()); got != awayNo {
		t.Errorf("reads %v; want settled, or a later switch of mode would find it away", got)
	}
}

// The others learn what this node holds from its own report, so the report has to wait
// until this node knows itself.
func TestANodeThatJustPausedDoesNotReportWhatItHeld(t *testing.T) {
	const x = "10.0.0.1/24"
	servers := newAwayCluster(t, map[string][]string{"a": {x}, "b": nil, "c": nil})
	a, b := servers["a"], servers["b"]
	states := map[string]membership.MemberStatus{"a": membership.StatusActive, "b": membership.StatusActive, "c": membership.StatusActive}

	a.away.observe(5*time.Second, true)
	a.away.mu.Lock()
	a.away.paused, a.away.pausedAt = true, time.Now()
	a.away.mu.Unlock()
	if !a.CatchingUp() {
		t.Error("not catching up right after a pause")
	}
	if err := a.BroadcastClusterState(states, 5, "a", nil); err != nil {
		t.Fatal(err)
	}
	if got := heldBy(b, "a"); len(got) != 0 {
		t.Errorf("b was told a holds %v", got)
	}

	// With nobody to ask it cannot stay quiet for good.
	a.away.mu.Lock()
	a.away.pausedAt = time.Now().Add(-6 * time.Second)
	a.away.mu.Unlock()
	if a.CatchingUp() {
		t.Error("still just paused after the failover limit")
	}
	if err := a.BroadcastClusterState(states, 6, "a", nil); err != nil {
		t.Fatal(err)
	}
	if got := heldBy(b, "a"); len(got) != 1 {
		t.Errorf("b has a holding %v; want its report", got)
	}
}

// keeperPeer holds addresses and records what it is asked to bring up.
type keeperPeer struct {
	rpc.UnimplementedServerServer
	claim *rpc.MemberClaim
	up    chan *rpc.UpIpRequest
	hold  chan struct{} // while open, the announcement goes on
}

func (p *keeperPeer) WitnessReport(context.Context, *rpc.WitnessReportRequest) (*rpc.WitnessReportResponse, error) {
	return &rpc.WitnessReportResponse{Success: true, Self: p.claim}, nil
}

func (p *keeperPeer) BringUpIP(_ context.Context, req *rpc.UpIpRequest) (*rpc.UpIpResponse, error) {
	p.up <- req
	if p.hold != nil {
		<-p.hold
	}
	return &rpc.UpIpResponse{Success: true, VerificationVersion: ipVerificationVersion, VerifiedIps: req.Ips}, nil
}

// This node answered for the address after the other had announced it, so it is announced
// once more, and only after this node has let go.
func TestTheMemberThatTookOverAnnouncesAgain(t *testing.T) {
	const x, y = "10.0.0.1/24", "10.0.0.2/24"
	a := newAwayCluster(t, map[string][]string{"a": {x, y}, "b": nil})["a"]
	peer := &keeperPeer{up: make(chan *rpc.UpIpRequest, 4), hold: make(chan struct{}),
		claim: &rpc.MemberClaim{NodeId: "b", Status: rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE, ActiveIps: []string{x}}}
	setVoterAddress(t, a, "b", serveVoter(t, peer))
	a.config.Groups = map[string][]string{"web": {x, y}}
	a.config.Nodes["b"].IPGroups = map[string][]string{"eth7": {"web"}}
	released := false
	release := a.releaseSelf
	a.releaseSelf = func(ctx context.Context, ips []string) error {
		if len(peer.up) != 0 {
			t.Error("announced before this node had let go")
		}
		released = true
		return release(ctx, ips)
	}
	makeAway(a, awayPaused)

	settleNow(a, time.Now())
	if !released {
		t.Fatal("nothing released")
	}
	select {
	case req := <-peer.up:
		if req.Iface != "eth7" || !slices.Equal(req.Ips, []string{x}) || !req.OnlyHeld {
			t.Errorf("asked for %v on %s, only what is up %v; want only %s on eth7, if it is up", req.Ips, req.Iface, req.OnlyHeld, x)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the member that took over was not asked to announce")
	}

	// Moving the address now would have two nodes announcing it.
	if a.away.now(time.Now()) != awayNo || !a.CatchingUp() {
		t.Error("done catching up while the other member is still announcing")
	}
	if a.away.beingAnnounced(time.Now().Add(awayAnnounceLimit)) {
		t.Error("a member that never finishes announcing is waited for without end")
	}
	close(peer.hold)
	for end := time.Now().Add(5 * time.Second); a.CatchingUp(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("still catching up after the announcement")
		}
	}
}

// A Witness holds nothing and a node alone has nobody to ask.
func TestTheWitnessAndANodeAloneAreNeverAway(t *testing.T) {
	s := newVotingServer(t, "a")
	s.config.Nodes = map[string]*config.Node{"a": s.config.Nodes["a"]}
	s.memberList.UpdateConfig(s.config)
	makeAway(s, awayCutOff)
	s.settleIfAway(time.Now())
	if got := s.away.now(time.Now()); got != awayNo {
		t.Errorf("a node alone reads %v", got)
	}

	_, _, w := newWitnessTrio(t, "")
	w.settleIfAway(time.Now())
	if got := w.away.now(time.Now()); got != awayNo {
		t.Errorf("the Witness reads %v", got)
	}
}

// A member that is not Active serves nothing, whatever its list still says: giving way to
// it would leave the address nowhere.
func TestOnlyAnActiveMemberIsGivenWayTo(t *testing.T) {
	const x = "10.0.0.1/24"
	claim := &rpc.MemberClaim{NodeId: "b", ActiveIps: []string{x}}
	for status, want := range map[rpc.MemberStatusEnum]int{
		rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE:      1,
		rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE:     0,
		rpc.MemberStatusEnum_MEMBER_STATUS_MAINTENANCE: 0,
	} {
		claim.Status = status
		if got := servedElsewhere("a", awayPaused, []string{x}, []*rpc.MemberClaim{claim}, false); len(got["b"]) != want {
			t.Errorf("b %v: gives up %v; want %d addresses", status, got, want)
		}
	}
}

// Another node can have been given a member's address meanwhile. Its answer is not that
// member's, and does not help to a majority.
func TestAnAnswerFromAnotherNodeDoesNotCount(t *testing.T) {
	const x = "10.0.0.1/24"
	a := newAwayCluster(t, map[string][]string{"a": {x}, "b": nil, "c": nil})["a"]
	peer := &keeperPeer{claim: &rpc.MemberClaim{NodeId: "z", Status: rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE, ActiveIps: []string{x}}}
	setVoterAddress(t, a, "b", serveVoter(t, peer))
	a.config.Nodes["c"].Port = "1"
	makeAway(a, awayPaused)
	settleNow(a, time.Now())
	if got := heldBy(a, "a"); len(got) != 1 || a.away.now(time.Now()) != awayPaused {
		t.Errorf("a holds %v and reads %v; want it untouched, and still paused", got, a.away.now(time.Now()))
	}
}

// All of it hangs on the daemon starting the beat with its health checks.
func TestTheDaemonSettlesByItselfUntilItStops(t *testing.T) {
	const x = "10.0.0.1/24"
	a := newAwayCluster(t, map[string][]string{"a": {x}, "b": {x}, "c": nil})["a"]
	a.ipMonitor = nil // it would act on the machine's own interfaces
	makeAway(a, awayPaused)
	a.startHealthChecker(a.config)
	stopped := false
	defer func() {
		if !stopped {
			a.Stop()
		}
	}()
	for end := time.Now().Add(5 * time.Second); a.away.now(time.Now()) != awayNo; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("still away 5s after the daemon started its health checks")
		}
	}
	if got := heldBy(a, "a"); len(got) != 0 {
		t.Errorf("a still holds %v", got)
	}

	a.Stop()
	stopped = true
	a.away.mu.Lock()
	defer a.away.mu.Unlock()
	select {
	case <-a.away.stopCh:
	default:
		t.Error("the beat goes on after Stop")
	}
}

// newRuledPair is a pair with a Witness, both holding x: a stood still, and b took over.
func newRuledPair(t *testing.T, x string) (a, b, w *Server) {
	t.Helper()
	a, b, w = newWitnessTrio(t, "")
	w.config.Pulse.Mode = "active-active"
	for id, s := range map[string]*Server{"a": a, "b": b} {
		s.config.Pulse.FailOverLimit = 5000
		s.memberList.GetMemberByID(id).SetClaim(membership.Claim{Status: membership.StatusActive, ActiveIPs: []string{x}})
		s.releaseSelf = func(_ context.Context, ips []string) error {
			s.recordVerifiedIPs(id, ips, false)
			return nil
		}
	}
	setVoterAddress(t, a, "b", serveVoter(t, b))
	setVoterAddress(t, b, "a", serveVoter(t, a))
	a.config.Groups = map[string][]string{"web": {x}}
	a.config.Nodes["b"].IPGroups = map[string][]string{"eth7": {"web"}}
	a.memberList.GetMemberByID("b").SetStatus(membership.StatusUnknown)
	b.memberList.GetMemberByID("a").SetStatus(membership.StatusUnknown)
	makeAway(a, awayPaused)
	return a, b, w
}

// The node that took over asks the Witness at the same moment as the one that woke up. The
// Witness may not have seen the takeover yet. When each node decided by a rule of its own,
// both let go.
func TestWithAWitnessOnlyTheWitnessDecides(t *testing.T) {
	const x = "10.0.0.1/32"
	for _, history := range []string{"a", "b", ""} {
		for _, first := range []string{"a", "b", "a while b releases"} {
			t.Run("history "+history+", first "+first, func(t *testing.T) {
				a, b, w := newRuledPair(t, x)
				if history != "" {
					w.witnessHistory.record("active-active", []*rpc.MemberClaim{{NodeId: history, Status: rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE, ActiveIps: []string{x}}})
				}
				switch first {
				case "a":
					settleNow(a, time.Now())
					b.witnessLoopTick()
				case "b":
					b.witnessLoopTick()
					settleNow(a, time.Now())
				default:
					release := b.releaseSelf
					b.releaseSelf = func(ctx context.Context, ips []string) error {
						a.settleIfAway(time.Now()) // b still claims x here
						return release(ctx, ips)
					}
					b.witnessLoopTick()
					settleNow(a, time.Now())
				}
				if onA, onB := heldBy(a, "a"), heldBy(b, "b"); len(onA) != 0 || len(onB) != 1 {
					t.Errorf("a holds %v and b %v; want it on b, which did not stand still", onA, onB)
				}
			})
		}
	}
}

// An older Witness does not know that a node stood still and can rule for it. What it says
// holds all the same.
func TestTheRulingHoldsEvenForTheNodeThatStoodStill(t *testing.T) {
	const x = "10.0.0.1/32"
	a, b, w := newRuledPair(t, x)
	w.witnessHistory.record("active-active", []*rpc.MemberClaim{{NodeId: "a", Status: rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE, ActiveIps: []string{x}}})
	makeAway(a, awayCutOff) // which the Witness makes nothing of, as an older one of a pause
	a.settleIfAway(time.Now())
	if got := heldBy(a, "a"); len(got) != 1 || a.away.now(time.Now()) != awayCutOff {
		t.Errorf("a holds %v and reads %v; want it to keep what the Witness left it, and look again", got, a.away.now(time.Now()))
	}
	b.witnessLoopTick()
	settleNow(a, time.Now().Add(awayRetry))
	if onA, onB := heldBy(a, "a"), heldBy(b, "b"); len(onA) != 1 || len(onB) != 0 || a.away.now(time.Now()) != awayNo {
		t.Errorf("a holds %v, b %v, a reads %v; want it on a, and settled", onA, onB, a.away.now(time.Now()))
	}
}

// Without an answer from the Witness it cannot be decided here, and not be waited for
// without end either.
func TestASilentWitnessIsNotWaitedForWithoutEnd(t *testing.T) {
	const x = "10.0.0.1/32"
	a, _, w := newRuledPair(t, x)
	w.stopWitnessListener()
	now := time.Now()
	a.settleIfAway(now)
	if got := heldBy(a, "a"); len(got) != 1 || a.away.now(now) != awayPaused {
		t.Fatalf("a holds %v and reads %v; want it untouched, and still paused", got, a.away.now(now))
	}
	now = now.Add(5 * time.Second)
	if a.settleIfAway(now); a.away.now(now) != awayNo {
		t.Error("still away after the failover limit; the Coordinator has to settle it")
	}
}

// By its own rule a would keep the address, having the lower id. Every overlap is for the
// Witness, also one this node would win.
func TestTheWitnessDecidesWhatThisNodeWouldKeep(t *testing.T) {
	const x = "10.0.0.1/32"
	a, b, w := newRuledPair(t, x)
	makeAway(b, awayPaused)
	w.witnessHistory.record("active-active", []*rpc.MemberClaim{{NodeId: "b", Status: rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE, ActiveIps: []string{x}}})
	a.settleIfAway(time.Now())
	b.settleIfAway(time.Now())
	if onA, onB := heldBy(a, "a"), heldBy(b, "b"); len(onA) != 0 || len(onB) != 1 {
		t.Errorf("a holds %v and b %v; want it on b, as ruled", onA, onB)
	}
}

func TestANodeThatStoodStillIsNotTheKeeper(t *testing.T) {
	claim := func(id string, away rpc.AwayEnum) *rpc.MemberClaim {
		return &rpc.MemberClaim{NodeId: id, Away: away, Status: rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE, ActiveIps: []string{"x"}}
	}
	for _, tc := range []struct {
		a, b          rpc.AwayEnum
		history, want string
	}{
		{awayPaused, awayNo, "a", "b"},
		{awayPaused, awayNo, "", "b"},
		{awayNo, awayPaused, "b", "a"},
		{awayPaused, awayPaused, "b", "b"},
		{awayPaused, awayPaused, "", "a"},
		{awayCutOff, awayNo, "a", "a"}, // cut off says nothing about who held it
	} {
		got := computeRulings("active-active", []*rpc.MemberClaim{claim("a", tc.a), claim("b", tc.b)}, "", map[string]string{"x": tc.history})
		if len(got) != 1 || got[0].Keeper != tc.want || !slices.Equal(got[0].Contenders, []string{"a", "b"}) {
			t.Errorf("a %v, b %v, history %q: %v; want %s to keep it", tc.a, tc.b, tc.history, got, tc.want)
		}
	}
}

// A node that stops lets its addresses go one by one and answers questions meanwhile.
func TestNobodyGivesWayToANodeThatIsGoing(t *testing.T) {
	const x = "10.0.0.1/24"
	for _, how := range []string{"stop", "leave"} {
		t.Run(how, func(t *testing.T) {
			servers := newAwayCluster(t, map[string][]string{"a": {x}, "b": {x}})
			a, b := servers["a"], servers["b"]
			b.ipMonitor, b.healthCheck = nil, nil
			b.config.Groups = map[string][]string{"web": {x}}
			b.config.Nodes["b"].IPGroups = map[string][]string{"eth7": {"web"}}
			makeAway(a, awayPaused)
			b.releaseIP = func(_, _ string) error {
				a.settleIfAway(time.Now())
				return nil
			}
			if how == "stop" {
				b.Stop()
			} else {
				b.leaveCluster()
			}
			if got := heldBy(a, "a"); len(got) != 1 {
				t.Error("a gave the address up to a node that was letting it go")
			}
		})
	}
}

// The member that says nothing may be the one that took over.
func TestAMemberThatDoesNotAnswerIsAskedAgain(t *testing.T) {
	const x = "10.0.0.1/24"
	for _, answers := range []bool{true, false} {
		a := newAwayCluster(t, map[string][]string{"a": {x}, "b": {x}, "c": nil})["a"]
		reach := a.config.Nodes["b"].Port
		a.config.Nodes["b"].Port = "1"
		makeAway(a, awayPaused)
		now := time.Now()
		a.settleIfAway(now)
		if got := a.away.now(now); got != awayPaused {
			t.Fatalf("settled as %v with b not heard", got)
		}
		if answers {
			a.config.Nodes["b"].Port = reach
			now = now.Add(2 * time.Second)
			settleNow(a, now)
			if got := heldBy(a, "a"); len(got) != 0 || a.away.now(now) != awayNo {
				t.Errorf("a holds %v and reads %v; want nothing, and settled", got, a.away.now(now))
			}
			continue
		}
		now = now.Add(4900 * time.Millisecond)
		if a.settleIfAway(now); a.away.now(now) != awayPaused {
			t.Error("stopped waiting for b before the failover limit")
		}
		// A pause that came meanwhile starts the wait again.
		a.away.mu.Lock()
		a.away.gen++
		a.away.mu.Unlock()
		now = now.Add(awayRetry)
		if a.settleIfAway(now); a.away.now(now) != awayPaused {
			t.Error("the wait went on from before the second pause")
		}
		now = now.Add(5 * time.Second)
		if a.settleIfAway(now); a.away.now(now) != awayNo {
			t.Error("still waiting for b after the failover limit")
		}
		if got := heldBy(a, "a"); len(got) != 1 {
			t.Errorf("a holds %v; nobody said they serve it", got)
		}
	}
}

// A member of a build before WitnessReport cannot say what it holds. Waiting for it would
// keep this node quiet, and its Coordinator idle, for nothing.
func TestAMemberThatCannotSayIsNotWaitedFor(t *testing.T) {
	const x = "10.0.0.1/24"
	a := newAwayCluster(t, map[string][]string{"a": {x}, "b": nil})["a"]
	setVoterAddress(t, a, "b", serveVoter(t, &struct{ rpc.UnimplementedServerServer }{}))
	makeAway(a, awayPaused)
	settleNow(a, time.Now())
	if got := heldBy(a, "a"); len(got) != 1 || a.away.now(time.Now()) != awayNo {
		t.Errorf("a holds %v and reads %v; want it untouched, and settled", got, a.away.now(time.Now()))
	}
}

// A group can have been taken off this node while it was away, and then its address cannot be
// mapped to an interface. The others have to come down all the same.
func TestOneAddressThatCannotBeReleasedDoesNotKeepTheRestUp(t *testing.T) {
	const x, y = "10.0.0.1/24", "10.0.0.2/24"
	a := newAwayCluster(t, map[string][]string{"a": {x, y}, "b": {x, y}})["a"]
	release := a.releaseSelf
	a.releaseSelf = func(ctx context.Context, ips []string) error {
		if slices.Contains(ips, y) {
			return errors.New("group not assigned to any interface")
		}
		return release(ctx, ips)
	}
	makeAway(a, awayPaused)
	now := time.Now()
	settleNow(a, now)
	if got := heldBy(a, "a"); !slices.Equal(got, []string{y}) || a.away.now(now) != awayPaused {
		t.Errorf("a holds %v and reads %v; want only %s, and still paused", got, a.away.now(now), y)
	}
	now = now.Add(5 * time.Second)
	if a.settleIfAway(now); a.away.now(now) != awayNo {
		t.Error("tries without end")
	}
}

func TestAnAddressIsRecognisedHoweverItIsWritten(t *testing.T) {
	const written, canonical = "2001:DB8::1/64", "2001:db8::1/64"
	a := newAwayCluster(t, map[string][]string{"a": {written}, "b": nil})["a"]
	peer := &keeperPeer{up: make(chan *rpc.UpIpRequest, 1),
		claim: &rpc.MemberClaim{NodeId: "b", Status: rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE, ActiveIps: []string{canonical}}}
	setVoterAddress(t, a, "b", serveVoter(t, peer))
	a.config.Groups = map[string][]string{"web": {written}}
	a.config.Nodes["b"].IPGroups = map[string][]string{"eth7": {"web"}}
	makeAway(a, awayPaused)
	a.settleIfAway(time.Now())
	if got := heldBy(a, "a"); len(got) != 0 {
		t.Errorf("a still holds %v", got)
	}
	select {
	case req := <-peer.up:
		if !slices.Equal(req.Ips, []string{canonical}) {
			t.Errorf("asked to announce %v; want %s", req.Ips, canonical)
		}
	case <-time.After(5 * time.Second):
		t.Error("not announced")
	}
}

// A request to announce must not put an address back that has moved on since.
func TestAskedToAnnounceANodeTakesNothingOn(t *testing.T) {
	const x = "10.0.0.1/32"
	b := newAwayCluster(t, map[string][]string{"a": nil, "b": nil})["b"]
	resp, err := b.BringUpIP(context.Background(), &rpc.UpIpRequest{Iface: "eth7", Ips: []string{x}, OnlyHeld: true})
	if err != nil || resp.GetSuccess() || !strings.Contains(resp.GetMessage(), "any more") {
		t.Errorf("answered %v, %v; want it refused without trying", resp, err)
	}
	if got := heldBy(b, "b"); len(got) != 0 {
		t.Errorf("b claims %v after being asked to announce", got)
	}
}

// Members are heard once an interval. When that is longer than the failover limit, a
// healthy node must not read as cut off between two checks.
func TestSlowHealthChecksAreNotBeingCutOff(t *testing.T) {
	a := newAwayCluster(t, map[string][]string{"a": nil, "b": nil, "c": nil})["a"]
	a.config.Pulse.FailOverLimit, a.config.Pulse.HealthCheckInterval = 1000, 5000
	now := time.Now()
	for _, id := range []string{"b", "c"} {
		a.memberList.GetMemberByID(id).SetLastResponse(now)
		a.config.Nodes[id].Port = "1"
	}
	a.away.asked = now.Add(time.Hour) // only the look is tested
	if a.settleIfAway(now.Add(5500 * time.Millisecond)); a.away.now(now) != awayNo {
		t.Error("cut off although the next health check is only just due")
	}
	if a.settleIfAway(now.Add(6500 * time.Millisecond)); a.away.now(now) != awayCutOff {
		t.Error("not cut off after an interval and the failover limit")
	}
}

// The other member last asked while this node was away, and takes over a moment after it
// has said that it holds nothing.
func TestATakeoverThatBeginsWhenThisNodeIsBackIsSeen(t *testing.T) {
	const x = "10.0.0.1/24"
	servers := newAwayCluster(t, map[string][]string{"a": {x}, "b": nil})
	a, b := servers["a"], servers["b"]
	makeAway(a, awayPaused)
	now := time.Now()
	a.settleIfAway(now)
	if got := a.away.now(now); got != awayPaused {
		t.Fatalf("reads %v after the first answer", got)
	}
	b.memberList.GetMemberByID("b").SetActiveIPs([]string{x})
	now = now.Add(awayRetry)
	if a.settleIfAway(now); len(heldBy(a, "a")) != 0 {
		t.Error("a still holds the address b took over")
	}
	if a.settleIfAway(now.Add(awaySettling)); a.away.now(now) != awayNo {
		t.Error("not settled with nothing left to settle")
	}
}

// In a pair the other lost this node, and so was cut off as well. What it holds is not lost:
// this node took it for that and brought it up again.
func TestWhatACutOffMemberHoldsIsNotTakenForLost(t *testing.T) {
	const x, y = "10.0.0.1/24", "10.0.0.2/24"
	servers := newAwayCluster(t, map[string][]string{"a": nil, "b": {x, y}})
	a, b := servers["a"], servers["b"]
	a.memberList.GetMemberByID("b").SetActiveIPs([]string{y})
	makeAway(a, awayPaused)
	makeAway(b, awayCutOff)
	a.settleIfAway(time.Now())
	if got := heldBy(a, "b"); !slices.Equal(got, []string{x, y}) {
		t.Errorf("a has b holding %v; want both", got)
	}
}

// silentAddress accepts connections and says nothing, as a frozen daemon does.
func silentAddress(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().String()
}

// While this node waits for a member that does not answer, the Coordinator can move an address
// here. The one that had it said so before it let go, and nobody else has it now.
func TestAnAddressMovedHereWhileAskingIsKept(t *testing.T) {
	const x, y = "10.0.0.1/24", "10.0.0.2/24"
	for _, away := range []rpc.AwayEnum{awayPaused, awayCutOff} {
		servers := newAwayCluster(t, map[string][]string{"a": nil, "b": {x, y}, "c": nil})
		a, b := servers["a"], servers["b"]
		setVoterAddress(t, a, "c", silentAddress(t))
		makeAway(a, away)
		done := make(chan struct{})
		go func() { defer close(done); a.settleIfAway(time.Now()) }()
		time.Sleep(300 * time.Millisecond) // b has answered
		b.recordVerifiedIPs("b", []string{x}, false)
		a.recordVerifiedIPs("a", []string{x}, true)
		a.recordVerifiedIPs("b", []string{x}, false)
		a.recordVerifiedIPs("b", []string{y}, true)
		<-done
		if got := heldBy(a, "a"); !slices.Equal(got, []string{x}) {
			t.Errorf("%v: a holds %v; want what was moved here", away, got)
		}
		if got := heldBy(a, "b"); !slices.Equal(got, []string{y}) {
			t.Errorf("%v: a has b holding %v; want what was recorded since b answered", away, got)
		}
	}
}

// The cluster becomes active-passive while a, which was away, waits for a member that does not
// answer. a is the Active that stays, and b has just given x up for it.
func TestAModeSwitchWhileAskingLeavesTheAddressUp(t *testing.T) {
	const x = "10.0.0.1/24"
	for _, away := range []rpc.AwayEnum{awayPaused, awayCutOff} {
		for _, mode := range []string{"active-passive", "active-active"} {
			servers := newAwayCluster(t, map[string][]string{"a": {x}, "b": {x}, "c": nil})
			a := servers["a"]
			setVoterAddress(t, a, "c", silentAddress(t))
			makeAway(a, away)
			done := make(chan struct{})
			go func() { defer close(done); a.settleIfAway(time.Now()) }()
			time.Sleep(300 * time.Millisecond) // b has answered
			a.config.Lock()
			a.config.Pulse.Mode = mode
			a.config.Unlock()
			<-done
			// The control: without the switch, a gives up what b serves.
			if got, kept := heldBy(a, "a"), mode == "active-passive"; (len(got) == 1) != kept {
				t.Errorf("%v, now %s: a holds %v; want it kept: %v", away, mode, got, kept)
			}
		}
	}
}

// A link that comes and goes: what was heard before it went says nothing about now.
func TestLosingTheMajorityAgainStartsTheWaitAgain(t *testing.T) {
	const x = "10.0.0.1/24"
	a := newAwayCluster(t, map[string][]string{"a": {x}, "b": {x}, "c": nil})["a"]
	c := a.config.Nodes["c"].Port
	a.config.Nodes["b"].Port = "1" // it took over, and is not heard in time
	makeAway(a, awayCutOff)
	now := time.Now()
	a.settleIfAway(now)
	a.config.Nodes["c"].Port = "1"
	a.settleIfAway(now.Add(3 * time.Second))
	a.config.Nodes["c"].Port = c
	now = now.Add(20 * time.Second)
	if a.settleIfAway(now); a.away.now(now) != awayCutOff {
		t.Error("settled on the first answer after the majority was back")
	}
}

// The loop on the Witness's tick can be told of the Ruling before settling is. Then settling
// finds nothing to give up, and the keeper need not know that there was a Ruling at all.
func TestTheKeeperAnnouncesWhicheverWayTheRulingCame(t *testing.T) {
	const x = "10.0.0.1/32"
	for _, first := range []string{"the loop", "settling"} {
		a, _, _ := newRuledPair(t, x)
		peer := &keeperPeer{up: make(chan *rpc.UpIpRequest, 4),
			claim: &rpc.MemberClaim{NodeId: "b", Status: rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE, ActiveIps: []string{x}}}
		setVoterAddress(t, a, "b", serveVoter(t, peer))
		if first == "the loop" {
			a.witnessLoopTick()
		}
		settleNow(a, time.Now())
		if len(heldBy(a, "a")) != 0 {
			t.Fatalf("%s: not released", first)
		}
		select {
		case req := <-peer.up:
			if !slices.Equal(req.Ips, []string{x}) || !req.OnlyHeld {
				t.Errorf("%s: asked for %v, only what is up %v", first, req.Ips, req.OnlyHeld)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: b was not asked to announce", first)
		}
		time.Sleep(100 * time.Millisecond)
		if len(peer.up) != 0 {
			t.Errorf("%s: asked twice", first)
		}
	}
}

// What a Ruling took from this node is held back for the peer that kept it. Once that is
// gone it serves nothing, and the address was held back for good.
func TestAnAddressIsNotHeldBackForAKeeperThatIsGone(t *testing.T) {
	const x = "10.0.0.1/32"
	a, b, _ := newRuledPair(t, x)
	a.witnessLoopTick()
	if len(heldBy(a, "a")) != 0 || !a.WitnessHeldBack()[x] {
		t.Fatal("not ruled out")
	}
	age := func() {
		a.witnessFence.mu.Lock()
		defer a.witnessFence.mu.Unlock()
		a.witnessFence.keeperSeen = time.Now().Add(-time.Minute)
	}
	age()
	a.setPeerServing(nil)
	a.memberList.GetMemberByID("b").SetStatus(membership.StatusUnknown)
	a.witnessLoopTick()
	a.setPeerServing(nil) // held back for that as well, which is not what is tested
	if !a.WitnessHeldBack()[x] {
		t.Error("not held back although the Witness sees b")
	}
	age()
	b.stopWitnessListener()
	a.witnessLoopTick()
	if a.WitnessHeldBack()[x] {
		t.Error("still held back with b gone")
	}
}

func TestOnlyWhatThisNodeHasIsAnnounced(t *testing.T) {
	const x, y = "10.0.0.1/32", "10.0.0.2/32"
	a := newAwayCluster(t, map[string][]string{"a": {x}, "b": nil})["a"]
	got := a.onlyHeld(&rpc.UpIpRequest{Iface: "eth7", Ips: []string{x, y}, OnlyHeld: true})
	if got == nil || got.Iface != "eth7" || !slices.Equal(got.Ips, []string{x}) {
		t.Errorf("announces %v; want only %s on eth7", got, x)
	}
}

// What a Coordinator that has only started asks before it places anything.
func TestLearnWhatOthersHold(t *testing.T) {
	const x, y, z = "10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"
	fresh := func() *Server {
		a := newAwayCluster(t, map[string][]string{"a": nil, "b": {x, y}, "c": {z}})["a"]
		if len(heldBy(a, "b"))+len(heldBy(a, "c")) != 0 {
			t.Fatal("setup: a knows already")
		}
		return a
	}

	a := fresh()
	if !a.LearnWhatOthersHold() {
		t.Error("everybody answered, and it says not")
	}
	if b, c := heldBy(a, "b"), heldBy(a, "c"); !slices.Equal(b, []string{x, y}) || !slices.Equal(c, []string{z}) {
		t.Errorf("a has b holding %v and c holding %v; want what they answered", b, c)
	}

	for name, addr := range map[string]string{"hangs": silentAddress(t), "is down": "127.0.0.1:1",
		"is on a build that cannot say": serveVoter(t, &rpc.UnimplementedServerServer{})} {
		a := fresh()
		setVoterAddress(t, a, "c", addr)
		if a.LearnWhatOthersHold() {
			t.Errorf("c %s, and it says that everybody answered", name)
		}
	}

	// Waiting for a member that is known to be down would hold up the takeover.
	a = fresh()
	setVoterAddress(t, a, "c", silentAddress(t))
	a.memberList.GetMemberByID("c").SetStatus(membership.StatusUnknown)
	start := time.Now()
	if a.LearnWhatOthersHold() {
		t.Error("c is down, and it says that everybody answered")
	}
	if took := time.Since(start); took > awayAskTimeout/2 {
		t.Errorf("waited %s for a member that is down", took)
	}
	if b := heldBy(a, "b"); !slices.Equal(b, []string{x, y}) {
		t.Errorf("a has b holding %v", b)
	}
}
