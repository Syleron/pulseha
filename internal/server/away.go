package server

import (
	"context"
	"maps"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/syleron/pulseha/internal/client"
	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/network"
	"github.com/syleron/pulseha/packages/pulselock"
	"github.com/syleron/pulseha/rpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// awayBeat is how often the daemon notes that it is running.
	awayBeat = 250 * time.Millisecond
	// awayRetry is how long to wait before asking again.
	awayRetry = 500 * time.Millisecond
	// awaySettling is the least time a node goes on asking once it is back. A member that
	// last asked while this node was away can still begin to take its addresses over.
	awaySettling = 2 * time.Second
	// awayAskTimeout bounds asking one member what it holds, the connection included.
	awayAskTimeout = time.Second
	// awayAnnounceLimit is how long a member is waited for that announces what this node
	// has given up to it. An announcement goes on for some 4 seconds.
	awayAnnounceLimit = 10 * time.Second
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
	// asked is when settling was last tried, and heardAt when a majority first answered,
	// for the pause heardGen. Used only by the one that is settling.
	asked    time.Time
	heardAt  time.Time
	heardGen uint64
	// announcing is how many members are announcing what this node has given up to them,
	// and announceBy when the last of them is no longer waited for.
	announcing int
	announceBy time.Time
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
	g.heardAt = time.Time{}
	if g.gen == gen {
		g.paused = false
	}
}

// heardFor is how long a majority has been answering, counted from the first call after this
// node was away.
func (g *awayGuard) heardFor(now time.Time, gen uint64) time.Duration {
	if g.heardAt.IsZero() || g.heardGen != gen {
		g.heardAt, g.heardGen = now, gen
	}
	return now.Sub(g.heardAt)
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
// An address moved during that is announced from two nodes at once, and clients lost it for
// as long. Lapses by itself either way.
func (s *Server) CatchingUp() bool {
	now := time.Now()
	return s.away.beingAnnounced(now) || s.away.justPaused(now)
}

func (g *awayGuard) beingAnnounced(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.announcing > 0 && now.Before(g.announceBy)
}

// announce counts one more member as announcing, until the returned function is called.
func (g *awayGuard) announce(now time.Time) (done func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.announcing++
	g.announceBy = now.Add(awayAnnounceLimit)
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.announcing--
	}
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
	interval := time.Duration(cfg.Pulse.HealthCheckInterval) * time.Millisecond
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
	silentFor := failoverLimit
	if interval >= failoverLimit {
		// Members are heard once an interval, so between two checks nobody has been.
		silentFor += interval
	}
	heard := 1
	for id := range others {
		if m := s.memberList.GetMemberByID(id); m != nil {
			if last := m.GetHealthStatus().LastResponse; !last.IsZero() && now.Sub(last) <= silentFor {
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

	// Asking can take as long as the slowest member. An address moved here meanwhile is still
	// in the answer of the one that had it, and is on nobody else any more.
	mine := local.GetActiveIPs()

	// Asked whether or not a majority is in sight. The health checks can take several
	// passes to see a member again, and an answer to this shows it sooner.
	claims, unable := s.askWhatTheyHold(localID, token, others)
	if len(claims)+unable+1 < majority {
		g.heardAt = time.Time{}
		return
	}

	// Asking takes long enough for the mode to be switched. The other members give up what they
	// serve then, for the one Active that stays, and that can be this node: if it gives the same
	// address up here, nobody has it. What is still wrong is for the Coordinator, as above.
	if s.currentMode() != "active-active" {
		return
	}

	// A member that did not answer may be the one that took over. And what could not be
	// given up yet can be a moment later. Neither is waited for longer than the others
	// would wait for this node.
	heardFor := g.heardFor(now, gen)
	done := heardFor >= min(max(awaySettling, 2*interval), failoverLimit) &&
		len(claims)+unable == len(others)
	if served := servedElsewhere(localID, away, mine, claims, witnessID != ""); len(served) > 0 {
		released := s.giveUp(localID, away, served, witnessID != "")
		if witnessID == "" { // witnessWatch does it otherwise
			// Counted as announcing before this node counts as settled, so CatchingUp has
			// no gap between.
			s.announceServed(released)
		}
		done = done && countAddresses(released) == countAddresses(served)
	}
	if done || heardFor >= failoverLimit {
		g.settled(gen)
	}
}

func (s *Server) currentMode() string {
	cfg := s.currentConfig()
	cfg.Lock()
	defer cfg.Unlock()
	return cfg.Pulse.Mode
}

// giveUp releases the addresses other members serve, by member, and returns the ones that
// are released.
//
// With a Witness nothing is released that it has not ruled on. The node that holds the
// address too asks it as well, and may be giving the address up at this moment because of a
// Ruling: two that decide, by different rules, can both let go.
func (s *Server) giveUp(localID string, away rpc.AwayEnum, served map[string][]string, witness bool) map[string][]string {
	s.logger.Warn("AWAY: other members serve addresses this node has up; it was away",
		"was", away, "served", served, "witnessDecides", witness)
	if witness {
		s.witnessWatch(context.Background(), localID, "active-active")
	} else {
		for _, ips := range served {
			if s.releaseOwn(context.Background(), localID, ips) == nil {
				continue
			}
			// One that cannot be released must not keep the rest up.
			for _, ip := range ips {
				if err := s.releaseOwn(context.Background(), localID, []string{ip}); err != nil {
					s.logger.Error("AWAY: could not release an address another member serves", "address", ip, "error", err)
				}
			}
		}
	}
	local := s.memberList.GetMemberByID(localID)
	if local == nil {
		return nil
	}
	released := make(map[string][]string, len(served))
	for id, ips := range served {
		for _, ip := range ips {
			if !holds(local.GetActiveIPs(), ip) {
				released[id] = append(released[id], ip)
			}
		}
	}
	return released
}

func countAddresses(byMember map[string][]string) (n int) {
	for _, ips := range byMember {
		n += len(ips)
	}
	return n
}

// askWhatTheyHold is claimsOf, and records what each of them answered.
func (s *Server) askWhatTheyHold(localID, token string, others map[string]config.Node) (claims []*rpc.MemberClaim, unable int) {
	known := make(map[string][]string, len(others))
	for id := range others {
		if m := s.memberList.GetMemberByID(id); m != nil {
			known[id] = m.GetActiveIPs()
		}
	}
	claims, unable = s.claimsOf(context.Background(), localID, token, others)
	for _, c := range claims {
		m := s.memberList.GetMemberByID(c.GetNodeId())
		if m == nil {
			continue
		}
		m.SetLastResponse(time.Now())
		// What this node knows of the others is as old as its own list. Also from one that
		// was away too: it has them up, and as the Coordinator this node would take an
		// address that nobody seems to hold for a lost one. Not what was recorded since it
		// was asked: that is newer.
		if statusOf(c) == membership.StatusActive && slices.Equal(m.GetActiveIPs(), known[c.GetNodeId()]) {
			m.SetActiveIPs(c.GetActiveIps())
		}
	}
	return claims, unable
}

// LearnWhatOthersHold asks every other member what it holds and records it. It reports whether
// all of them said so. The Witness holds nothing and is not asked. Neither is a member that is
// Unknown: waiting for it would hold up the takeover of its addresses.
func (s *Server) LearnWhatOthersHold() bool {
	cfg := s.currentConfig()
	cfg.Lock()
	localID, token := cfg.Pulse.LocalNode, cfg.Pulse.ClusterToken
	others := make(map[string]config.Node, len(cfg.Nodes))
	for id, node := range cfg.Nodes {
		if id != localID && node != nil && !node.IsWitness() {
			others[id] = *node
		}
	}
	cfg.Unlock()
	all := len(others)
	maps.DeleteFunc(others, func(id string, _ config.Node) bool {
		m := s.memberList.GetMemberByID(id)
		return m != nil && m.GetStatus() == membership.StatusUnknown
	})
	claims, _ := s.askWhatTheyHold(localID, token, others)
	return len(claims) == all
}

// ReleaseRemoved takes addresses down on this node that are in no group any more.
func (s *Server) ReleaseRemoved(ips []string) {
	inventory, err := network.BuildIPInventory()
	if err != nil {
		s.logger.Error("Cannot release removed addresses without knowing where they are up", "error", err)
		return
	}
	heldOn := ipInventoryLookup(inventory)
	byIface := make(map[string][]string)
	var gone []string
	for _, ip := range ips {
		if held, iface := heldOn(ip); held {
			byIface[iface] = append(byIface[iface], ip)
		} else {
			gone = append(gone, ip)
		}
	}
	if len(gone) > 0 {
		s.recordVerifiedIPs(s.currentConfig().Pulse.LocalNode, gone, false)
	}
	for iface, ips := range byIface {
		// It logs what it could not take down, and that is tried again.
		_, _ = s.BringDownIP(context.Background(), &rpc.DownIpRequest{Iface: iface, Ips: ips})
	}
}

// claimsOf asks each member what it holds, all at once. It returns the answers that came,
// and how many members are on a build that cannot say: waiting for those is no use.
//
// On a connection of its own: the pooled one may have been made before this node was cut
// off, and can wait a long time before it tries the member again.
func (s *Server) claimsOf(ctx context.Context, localID, token string, members map[string]config.Node) (claims []*rpc.MemberClaim, unable int) {
	var (
		mu pulselock.Mutex
		wg sync.WaitGroup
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
			mu.Lock()
			defer mu.Unlock()
			switch {
			case status.Code(err) == codes.Unimplemented:
				unable++
			case err != nil || !resp.GetSuccess() || resp.GetSelf().GetNodeId() != id:
				s.logger.Debug("AWAY: a member did not say what it holds", "node", id,
					"message", resp.GetMessage(), "error", err)
			default:
				claims = append(claims, resp.GetSelf())
			}
		}(id, node)
	}
	wg.Wait()
	return claims, unable
}

// servedElsewhere is which of mine another member serves as well and this node has to give
// up, by that member. With a Witness it is all of them, for the Witness to rule on.
func servedElsewhere(localID string, away rpc.AwayEnum, mine []string, claims []*rpc.MemberClaim, witness bool) map[string][]string {
	served := make(map[string][]string)
	for _, ip := range mine {
		for _, c := range claims {
			if statusOf(c) != membership.StatusActive || !witness && !givesWay(localID, away, c) {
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
// with.
func givesWay(localID string, away rpc.AwayEnum, claim *rpc.MemberClaim) bool {
	if away != claim.GetAway() {
		return away > claim.GetAway()
	}
	return localID > claim.GetNodeId()
}

// holds reports whether ip is one of ips, however either is written.
func holds(ips []string, ip string) bool {
	return slices.ContainsFunc(ips, func(held string) bool { return bareAddress(held) == bareAddress(ip) })
}

func bareAddress(ip string) string {
	if addr, err := netip.ParseAddr(withoutMask(ip)); err == nil {
		return addr.String()
	}
	return withoutMask(ip)
}

// onlyHeld is req with only the addresses this node has, or nil if there are none.
func (s *Server) onlyHeld(req *rpc.UpIpRequest) *rpc.UpIpRequest {
	local := s.memberList.GetMemberByID(s.currentConfig().Pulse.LocalNode)
	if local == nil {
		return nil
	}
	has := local.GetActiveIPs()
	held := slices.DeleteFunc(slices.Clone(req.Ips), func(ip string) bool { return !holds(has, ip) })
	if len(held) == 0 {
		return nil
	}
	return &rpc.UpIpRequest{Iface: req.Iface, Ips: held}
}

// announceServed has each member announce the addresses this node has just given up to it.
// It announced them when it took them over, but this node was still answering for them after
// that, so the segment may have learned them from here again.
func (s *Server) announceServed(served map[string][]string) {
	cfg := s.currentConfig()
	for id, ips := range served {
		ips, err := canonicalTransferIPs(ips)
		if err != nil {
			s.logger.Warn("AWAY: cannot have the released addresses announced", "node", id, "error", err)
			continue
		}
		plan, err := planIPTransfer(cfg, id, ips)
		if err != nil {
			s.logger.Warn("AWAY: cannot tell where a member serves the released addresses", "node", id, "error", err)
			continue
		}
		for iface, ips := range plan {
			done := s.away.announce(time.Now())
			go func() {
				defer done()
				if err := s.announceOnNode(cfg, id, iface, ips); err != nil {
					s.logger.Warn("AWAY: a member did not announce all the addresses it took over", "node", id, "error", err)
				}
			}()
		}
	}
}

// announceOnNode has a member announce the addresses that are up on it. Bringing up an
// address that is up already only announces it; one the member has given to another since is
// left alone, unless its build is too old to look.
func (s *Server) announceOnNode(cfg *config.Config, nodeID, iface string, ips []string) error {
	node := cfg.Nodes[nodeID]
	if node == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), bringUpTimeoutFor(len(ips)))
	defer cancel()
	c, err := client.New()
	if err != nil {
		return err
	}
	defer c.Close()
	if err := s.dialPeer(c, node.IP, node.Port); err != nil {
		return err
	}
	resp, err := c.Server().BringUpIP(ctx, &rpc.UpIpRequest{Iface: iface, Ips: ips, OnlyHeld: true})
	if err != nil {
		return err
	}
	_, err = validatedIPResult(ips, resp.GetSuccess(), resp.GetVerificationVersion(), resp.GetVerifiedIps(), resp.GetFailedIps(), resp.GetMessage())
	return err
}
