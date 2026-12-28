package server

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/syleron/pulseha/internal/client"
	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/pulselock"
	"github.com/syleron/pulseha/rpc"
)

const (
	// awayBeat is how often the daemon notes that it is running.
	awayBeat = 250 * time.Millisecond
	// awayRetry is how long to wait before asking again when too few members answered.
	awayRetry = time.Second
	// awayAskTimeout bounds asking one member what it holds, the connection included.
	awayAskTimeout = time.Second
)

// awayGuard is whether this node has been out of the cluster: its daemon stood still, or
// it could not reach a majority. The others may have taken over its addresses meanwhile,
// and in active-active nothing told it so. It went on serving them until the Coordinator
// had seen a steady view for three checks and took the second copy away: 3 to 5 seconds
// with an address on two nodes, more if a rebalance came first.
//
// So the node that was away asks, as soon as it is back, and gives up what another member
// serves now. ADR-0010.
type awayGuard struct {
	mu pulselock.Mutex
	// beat is when the daemon last noted that it was running; zero until it has.
	beat time.Time
	// limit is how long without a beat counts as having stood still; zero until known.
	limit time.Duration
	// paused and cutOff are set until settled. pausedAt is when the pause was noticed,
	// and gen tells a pause that came while settling from the one being settled.
	paused, cutOff bool
	pausedAt       time.Time
	gen            uint64

	stopCh   chan struct{}
	over     bool
	settling atomic.Bool
	// asked is when settling was last tried. Used only by the one that is settling.
	asked time.Time
	// announcing is how many members are announcing what this node has given up to them.
	announcing atomic.Int32
}

// stoodStill is how much time passed between two moments by whichever clock says more. The
// monotonic clock does not count time a machine was suspended, and the wall clock can be
// set. Taking too much for a pause costs one question to each member.
func stoodStill(from, to time.Time) time.Duration {
	return max(to.Sub(from), to.Round(0).Sub(from.Round(0)))
}

// noteBeat records that the daemon is running at now, and whether it had stood still
// before. It returns for how long, or zero.
func (g *awayGuard) noteBeat(now time.Time) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	gap := time.Duration(0)
	if g.overdueLocked(now) {
		gap = stoodStill(g.beat, now)
		g.paused, g.pausedAt = true, now
		g.gen++
	}
	g.beat = now
	return gap
}

func (g *awayGuard) overdueLocked(now time.Time) bool {
	return !g.beat.IsZero() && g.limit > 0 && stoodStill(g.beat, now) >= g.limit
}

// now is what this node reports about itself. It looks at the time since the last beat as
// well, because a question that waited for a paused daemon can be answered before the beat
// that notices the pause.
func (g *awayGuard) now(now time.Time) rpc.AwayEnum {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case g.paused || g.overdueLocked(now):
		return rpc.AwayEnum_AWAY_PAUSED
	case g.cutOff:
		return rpc.AwayEnum_AWAY_CUT_OFF
	}
	return rpc.AwayEnum_AWAY_NO
}

// observe takes in the failover limit and whether a majority is in sight. A node that was
// cut off stays so until it has settled, which needs the majority back.
//
// Half the failover limit counts as standing still: the others count from the last answer
// they had, which can be from well before the pause.
func (g *awayGuard) observe(failoverLimit time.Duration, majority bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.limit = failoverLimit / 2
	if !majority {
		g.cutOff = true
	}
}

func (g *awayGuard) generation() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.gen
}

// settled ends being away, unless the daemon has stood still again since gen.
func (g *awayGuard) settled(gen uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cutOff = false
	if g.gen == gen {
		g.paused = false
	}
}

// start runs the beat, and settle beside it, until stop. The beat does nothing that can
// wait: one held up by a lock would look like a pause.
func (g *awayGuard) start(settle func(now time.Time)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopCh != nil || g.over {
		return
	}
	stop := make(chan struct{})
	g.stopCh = stop
	go func() {
		ticker := time.NewTicker(awayBeat)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
			g.noteBeat(time.Now())
			if g.settling.CompareAndSwap(false, true) {
				go func() {
					defer g.settling.Store(false)
					settle(time.Now())
				}()
			}
		}
	}()
}

func (g *awayGuard) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopCh != nil && !g.over {
		close(g.stopCh)
	}
	g.over = true
}

// CatchingUp reports whether this node has yet to learn what changed while its daemon stood
// still, or has just given addresses up and the members that serve them are still announcing.
// An announcement goes on for some 4 seconds. An address moved during it is announced from
// two nodes at once, and clients lost it for as long.
func (s *Server) CatchingUp() bool {
	return s.away.announcing.Load() > 0 || s.away.justPaused(time.Now())
}

// justPaused reports whether this daemon stood still and has not yet asked the others what
// changed. It lapses after the failover limit: with nobody there to ask, what this node
// knows is the best there is.
func (g *awayGuard) justPaused(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.overdueLocked(now) || g.paused && now.Sub(g.pausedAt) < 2*g.limit
}

// settleIfAway keeps awayGuard up to date and, once this node is back, settles what it
// holds with the others.
func (s *Server) settleIfAway(now time.Time) {
	cfg := s.clusterSnapshot()()
	if cfg == nil || s.memberList == nil {
		return
	}
	g := &s.away
	gen := g.generation()

	cfg.Lock()
	localID := cfg.Pulse.LocalNode
	token := cfg.Pulse.ClusterToken
	activeActive := cfg.Pulse.Mode == "active-active"
	failoverLimit := time.Duration(cfg.Pulse.FailOverLimit) * time.Millisecond
	witnessID, _ := configuredWitness(cfg.Nodes)
	members := votingMembers(cfg)
	others := make(map[string]config.Node, len(members))
	for _, id := range members {
		if id != localID && cfg.Nodes[id] != nil {
			others[id] = *cfg.Nodes[id]
		}
	}
	cfg.Unlock()

	if len(others) == 0 || len(others) == len(members) {
		// Alone, or the Witness: nobody takes over from either.
		g.settled(gen)
		return
	}
	majority := len(members)/2 + 1
	heard := 1
	for id := range others {
		if m := s.memberList.GetMemberByID(id); m != nil {
			if last := m.GetHealthStatus().LastResponse; !last.IsZero() && now.Sub(last) <= failoverLimit {
				heard++
			}
		}
	}
	g.observe(failoverLimit, heard >= majority)

	away := g.now(now)
	if away == rpc.AwayEnum_AWAY_NO {
		return
	}
	local := s.memberList.GetMemberByID(localID)
	if local == nil {
		return
	}
	if !activeActive || local.GetStatus() != membership.StatusActive {
		// Nothing to give up. In active-passive two Actives are for the Coordinator, which
		// may keep either (enforceSingleActive).
		if heard >= majority {
			g.settled(gen)
		}
		return
	}
	if now.Sub(g.asked) < awayRetry {
		return
	}
	g.asked = now

	// Asked whether or not a majority is in sight. The health checks can take several
	// passes to see a member again, and an answer to this shows it sooner.
	claims := s.claimsOf(context.Background(), localID, token, others)
	for _, c := range claims {
		m := s.memberList.GetMemberByID(c.GetNodeId())
		if m == nil {
			continue
		}
		m.SetLastResponse(time.Now())
		// What this node knows of the others is as old as its own list.
		if c.GetAway() == rpc.AwayEnum_AWAY_NO && statusOf(c) == membership.StatusActive {
			m.SetActiveIPs(c.GetActiveIps())
		}
	}
	if len(claims)+1 < majority {
		return
	}
	served := servedElsewhere(localID, away, local.GetActiveIPs(), claims, witnessID != "")
	if len(served) > 0 {
		var release []string
		for _, ips := range served {
			release = append(release, ips...)
		}
		s.logger.Warn("AWAY: other members took over addresses while this node was away; releasing them",
			"was", away, "count", len(release), "addresses", release)
		if err := s.releaseOwn(context.Background(), localID, release); err != nil {
			s.logger.Error("AWAY: could not release addresses another member serves; trying again", "error", err)
			return
		}
	}
	// Counted as announcing before it counts as settled, so CatchingUp has no gap between.
	s.announceServed(served)
	g.settled(gen)
}

// claimsOf asks each member what it holds, all at once, and returns the answers that came.
//
// On a connection of its own: the pooled one may have been made before this node was cut
// off, and can wait a long time before it tries the member again.
func (s *Server) claimsOf(ctx context.Context, localID, token string, members map[string]config.Node) []*rpc.MemberClaim {
	var (
		mu     pulselock.Mutex
		wg     sync.WaitGroup
		claims []*rpc.MemberClaim
	)
	ctx, cancel := context.WithTimeout(ctx, awayAskTimeout)
	defer cancel()
	for id, node := range members {
		wg.Add(1)
		go func(id string, node config.Node) {
			defer wg.Done()
			c, err := client.New()
			if err != nil {
				return
			}
			defer c.Close()
			if err := s.dialPeer(c, node.IP, node.Port); err != nil {
				return
			}
			resp, err := c.Server().WitnessReport(ctx, &rpc.WitnessReportRequest{NodeId: localID, ClusterToken: token})
			if err != nil || !resp.GetSuccess() || resp.GetSelf().GetNodeId() != id {
				s.logger.Debug("AWAY: a member did not say what it holds", "node", id,
					"message", resp.GetMessage(), "error", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			claims = append(claims, resp.GetSelf())
		}(id, node)
	}
	wg.Wait()
	return claims
}

// servedElsewhere is which of mine this node has to give up, by the member that serves
// each now.
func servedElsewhere(localID string, away rpc.AwayEnum, mine []string, claims []*rpc.MemberClaim, witness bool) map[string][]string {
	served := make(map[string][]string)
	for _, ip := range mine {
		for _, c := range claims {
			if statusOf(c) != membership.StatusActive || !givesWay(localID, away, c, witness) {
				continue
			}
			if holds(c.GetActiveIps(), ip) {
				served[c.GetNodeId()] = append(served[c.GetNodeId()], ip)
				break
			}
		}
	}
	return served
}

// givesWay reports whether this node gives up an address that the member making claim holds
// too: if it was further away. Both sides ask this, and at most one of them gets yes.
//
// Two nodes that lost each other were both cut off, and neither can say who should have the
// address. Then the lower id keeps it, which is whom the Coordinator would have left it
// with. Unless there is a Witness: that saw who held it, and rules (ADR-0008). Its ruling can
// go against either, so a node that was only cut off leaves the matter to it.
func givesWay(localID string, away rpc.AwayEnum, claim *rpc.MemberClaim, witness bool) bool {
	if witness && away == rpc.AwayEnum_AWAY_CUT_OFF {
		return false
	}
	if away != claim.GetAway() {
		return away > claim.GetAway()
	}
	return localID > claim.GetNodeId()
}

func holds(ips []string, ip string) bool {
	for _, held := range ips {
		if withoutMask(held) == withoutMask(ip) {
			return true
		}
	}
	return false
}

// announceServed has each member announce the addresses this node has just given up to it.
// It announced them when it took them over, but this node was still answering for them after
// that, so the segment may have learned them from here again.
func (s *Server) announceServed(served map[string][]string) {
	cfg := s.currentConfig()
	for id, ips := range served {
		plan, err := planIPTransfer(cfg, id, ips)
		if err != nil {
			s.logger.Warn("AWAY: cannot tell where a member serves the released addresses", "node", id, "error", err)
			continue
		}
		for iface, ips := range plan {
			s.away.announcing.Add(1)
			go func() {
				defer s.away.announcing.Add(-1)
				// Bringing up an address that is up already only announces it.
				if err := s.bringIPsOnNodeUp(id, iface, ips); err != nil {
					s.logger.Warn("AWAY: a member did not announce the addresses it took over", "node", id, "error", err)
				}
			}()
		}
	}
}
