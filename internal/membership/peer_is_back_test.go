package membership

import (
	"net"
	"testing"
)

// A network cut leaves a peer unresolved, because no deep check can be completed during it. When
// it has healed the peer answers a dial again, and used to be held Unknown even so until the next
// scheduled deep check, up to five cycles away. In active-passive both sides of the cut are Active
// by then, and every address was on two nodes for that long.

// cutPeer is a peer whose port can be taken away and given back, as a cut does.
type cutPeer struct {
	t      *testing.T
	member *Member
	l      net.Listener
}

func newCutPeer(t *testing.T, member *Member) *cutPeer {
	p := &cutPeer{t: t, member: member}
	member.IP, member.Port = "127.0.0.1", "0"
	p.heal()
	_, member.Port, _ = net.SplitHostPort(p.l.Addr().String())
	t.Cleanup(p.cut)
	return p
}

func (p *cutPeer) cut() { _ = p.l.Close() }

func (p *cutPeer) heal() {
	p.t.Helper()
	l, err := net.Listen("tcp", net.JoinHostPort(p.member.IP, p.member.Port))
	if err != nil {
		p.t.Fatalf("listening again: %v", err)
	}
	p.l = l
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
}

func TestAPeerThatIsBackIsAskedAtOnce(t *testing.T) {
	for _, mode := range []string{"active-passive", "active-active"} {
		// A cut can heal at any moment between two scheduled deep checks.
		for after := 0; after < 5; after++ {
			t.Run(mode+"/"+string(rune('0'+after)), func(t *testing.T) {
				h, member, verdict := newLatchTestChecker(t)
				h.members.Config().Pulse.Mode = mode
				peer := newCutPeer(t, member)

				runCycles(h, 5)
				if got := statusOf(member); got == StatusUnknown {
					t.Fatalf("the peer is %s before the cut", StatusToString(got))
				}

				peer.cut()
				*verdict = membershipUnverified
				runCycles(h, 10+after)
				if got := statusOf(member); got != StatusUnknown || !h.membershipUnresolved[member.ID] {
					t.Fatalf("during the cut the peer is %s, unresolved %v; want unknown and unresolved",
						StatusToString(got), h.membershipUnresolved[member.ID])
				}

				peer.heal()
				*verdict = membershipConfirmed
				runCycles(h, 1)
				if got := statusOf(member); got == StatusUnknown {
					t.Error("the peer is still unknown one check after the cut has healed")
				}
			})
		}
	}
}

// Asking takes up to two seconds when the daemon behind the port is wedged, and holds the whole
// pass up for that long. So it is done once for a peer that is back, and not on every cycle.
func TestAPeerThatIsBackButWedgedIsAskedOnce(t *testing.T) {
	h, member, _ := newLatchTestChecker(t)
	peer := newCutPeer(t, member)
	asked := 0
	h.deepCheck = func(*Member) (membershipVerdict, MemberStatus) {
		asked++
		return membershipUnverified, StatusUnknown
	}

	peer.cut()
	runCycles(h, 10)
	if !h.membershipUnresolved[member.ID] {
		t.Fatal("the peer is not unresolved after ten checks during the cut")
	}

	peer.heal()
	asked = 0
	runCycles(h, 4) // none of them scheduled: the tenth was
	if asked != 1 {
		t.Errorf("asked %d times in the four checks after the peer came back, want once", asked)
	}
	if got := statusOf(member); got != StatusUnknown {
		t.Errorf("the peer is %s though it never said anything, want unknown", StatusToString(got))
	}
}

// A dial says nothing about which cluster answered, so being back does not clear a rejection:
// the peer is asked, and stays out if it still says so.
func TestARejectedPeerThatIsBackIsStillAsked(t *testing.T) {
	h, member, verdict := newLatchTestChecker(t)
	peer := newCutPeer(t, member)

	*verdict = membershipRejected
	runCycles(h, 5)
	peer.cut()
	*verdict = membershipUnverified
	runCycles(h, 5)

	peer.heal()
	*verdict = membershipRejected
	runCycles(h, 1)
	if got := statusOf(member); got != StatusUnknown || !h.membershipCheckFailed[member.ID] {
		t.Errorf("a peer that still rejects this node is %s, rejected %v; want unknown and rejected",
			StatusToString(got), h.membershipCheckFailed[member.ID])
	}
}
