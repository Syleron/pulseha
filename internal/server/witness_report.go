package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/utils"
	"github.com/syleron/pulseha/rpc"
)

// convergence is clusterEpoch and leaderID as one immutable value, so the
// Witness Report can read the pair without the server lock and without
// straddling an adopt that moves one and not yet the other.
type convergence struct {
	epoch  int64
	leader string
}

// publishConvergenceLocked republishes clusterEpoch and leaderID. Called, with
// the server lock held, after every write to either.
func (s *Server) publishConvergenceLocked() {
	s.published.Store(&convergence{epoch: s.clusterEpoch, leader: s.leaderID})
}

// reportedConvergence is the epoch and Elected Node this node would report,
// read without the server lock. The vote floor is folded in exactly as
// GetClusterEpoch folds it.
func (s *Server) reportedConvergence() (int64, string) {
	var c convergence
	if p := s.published.Load(); p != nil {
		c = *p
	}
	return max(c.epoch, s.voteEpochFloor.Load()), c.leader
}

const (
	// witnessAskTimeout bounds a node's question to the Witness. The Witness
	// spends at most half of what is left of it on each peer, so a peer that
	// does not answer comes back as not visible, inside the asker's deadline,
	// rather than as a Witness that did not answer at all -- which is a
	// different tier (ADR-0008).
	witnessAskTimeout = 2 * time.Second

	// witnessPeerTimeoutDefault is the Witness's budget for a peer when the
	// asker sent no deadline at all.
	witnessPeerTimeoutDefault = witnessAskTimeout / 2

	// witnessConnectTimeout is how long the Witness gets to accept a connection
	// when that is all that is asked of it, and witnessDownAfter how many times in
	// a row it has to fail to before it is taken to be down. More than one,
	// because a single lost packet costs more than this to resend.
	witnessConnectTimeout = 300 * time.Millisecond
	witnessDownAfter      = 3
)

// witnessPeerBudget is how long the Witness may wait on one peer, given the
// asker's context: strictly inside what remains of the asker's deadline.
func witnessPeerBudget(ctx context.Context, now time.Time) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return witnessPeerTimeoutDefault
	}
	return min(deadline.Sub(now)/2, witnessPeerTimeoutDefault)
}

// ownClaim is this node's Claim as it would report it. It takes the local
// member's lock and nothing else: the member list's read lock to find the
// member, the published convergence pair for the epoch, and awayGuard's own.
func (s *Server) ownClaim(localID string) *rpc.MemberClaim {
	epoch, elected := s.reportedConvergence()
	out := &rpc.MemberClaim{NodeId: localID, ClusterEpoch: epoch, ElectedNode: elected}
	// One that is stopping or leaving is letting its addresses go one by one. Whoever holds
	// one of them too must not give way to it.
	if local := s.memberList.GetMemberByID(localID); local != nil && !s.stopping.Load() && !s.dropping.Load() {
		c := local.Claim()
		out.Status = rpc.MemberStatusEnum(c.Status)
		out.ActiveIps = c.ActiveIPs
	}
	out.Away = s.away.now(time.Now())
	return out
}

// WitnessReport answers what this node can see.
//
// Every member answers with its own Claim; that is what the Witness's round-trip
// to a peer receives, and why the proof that a peer is alive is the peer
// reporting itself. The cluster's Witness additionally asks every configured
// member other than itself and the asker, there and then, and reports each as
// visible with its Claim or as not visible.
//
// Deliberately takes no server lock, because the node answering may be in the
// middle of its own election: an answer that waited behind that would turn a
// live node into a "not visible" one (ADR-0003/0004, risk #5 on END-2631).
func (s *Server) WitnessReport(ctx context.Context, req *rpc.WitnessReportRequest) (*rpc.WitnessReportResponse, error) {
	cfg := s.clusterSnapshot()()
	if cfg == nil {
		return &rpc.WitnessReportResponse{Success: false, Message: "no cluster configured"}, nil
	}
	cfg.Lock()
	localID := cfg.Pulse.LocalNode
	token := cfg.Pulse.ClusterToken
	askerKnown := cfg.Nodes[req.GetNodeId()] != nil
	localIsWitness := cfg.Nodes[localID].IsWitness()
	mode := cfg.Pulse.Mode
	peers := make(map[string]config.Node, len(cfg.Nodes))
	for id, node := range cfg.Nodes {
		if id != localID && id != req.GetNodeId() && node != nil {
			peers[id] = *node
		}
	}
	cfg.Unlock()

	// A refusal says who is refusing, so that the Witness can tell a member that is
	// up and out of step from one that is gone. The id is not a secret: a refused
	// health check carries it too.
	refuse := func(why string) (*rpc.WitnessReportResponse, error) {
		return &rpc.WitnessReportResponse{Success: false, Message: why, Self: &rpc.MemberClaim{NodeId: localID}}, nil
	}
	if req.GetClusterToken() == "" || !tokensEqual(req.GetClusterToken(), token) {
		return refuse("cluster token mismatch")
	}
	if !askerKnown {
		return refuse("asker is not a member of this cluster")
	}

	resp := &rpc.WitnessReportResponse{
		Success:                true,
		Self:                   s.ownClaim(localID),
		FromWitness:            localIsWitness,
		WitnessProtocolVersion: witnessProtocolVersion,
	}
	if !localIsWitness {
		return resp, nil
	}
	resp.Peers = s.observePeers(ctx, localID, token, peers)
	now := time.Now()
	current := s.rulingsFor(mode, req.GetClaim(), resp.Peers)
	s.witnessHistory.remember(now, current)
	resp.Rulings = append(current, s.witnessHistory.settledFor(now, s.witnessHoldDown(), req.GetNodeId(), current)...)
	return resp, nil
}

// observePeers asks each peer for its own Claim, concurrently, each within the
// budget the asker's deadline leaves. A peer is visible only if it answered,
// successfully and under its own ID.
//
// Nothing here falls back on what the health checker last saw. That memory
// would still describe a SIGSTOPped Active as serving, and a report built from
// it would keep the survivor from promoting while the address answers nobody.
func (s *Server) observePeers(ctx context.Context, localID, token string, peers map[string]config.Node) []*rpc.PeerView {
	budget := witnessPeerBudget(ctx, time.Now())
	ids := make([]string, 0, len(peers))
	for id := range peers {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	views := make([]*rpc.PeerView, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id string, node config.Node) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, budget)
			defer cancel()
			claim, err := s.askPeerForClaim(pctx, localID, token, id, &node)
			if err != nil {
				views[i] = &rpc.PeerView{NodeId: id, Reason: err.Error(), Refused: errors.Is(err, errPeerRefused)}
				return
			}
			views[i] = &rpc.PeerView{NodeId: id, Visible: true, Claim: claim}
		}(i, id, peers[id])
	}
	wg.Wait()
	return views
}

// errPeerRefused is askPeerForClaim's answer for a peer that replied as itself and
// would not report. It is up, so it must never be read as gone.
var errPeerRefused = errors.New("peer refused")

// askPeerForClaim is one round-trip: the peer's own Claim, or why there is none.
func (s *Server) askPeerForClaim(ctx context.Context, localID, token, id string, node *config.Node) (*rpc.MemberClaim, error) {
	peer, err := s.witnessPathClient(id, *node)
	if err != nil {
		return nil, err
	}
	resp, err := peer.Server().WitnessReport(ctx, &rpc.WitnessReportRequest{NodeId: localID, ClusterToken: token})
	switch {
	case err != nil:
		return nil, err
	case resp.GetSelf().GetNodeId() != id:
		// Whatever answered on that address is not the member this view names.
		return nil, fmt.Errorf("answered as %q: %s", resp.GetSelf().GetNodeId(), resp.GetMessage())
	case !resp.GetSuccess():
		return nil, fmt.Errorf("%w: %s", errPeerRefused, resp.GetMessage())
	}
	return resp.GetSelf(), nil
}

// errNoWitness is askWitness's answer for a cluster that has none configured,
// which is not a failure: it is tier 3, today's behaviour.
var errNoWitness = errors.New("no Witness configured")

// errWitnessNotTrusted is askWitness's answer while some leg of the Witness
// path is not verified TLS. Treated as silence, like any other failure to get
// a Report, but distinct so it can be said plainly.
var errWitnessNotTrusted = errors.New("the Witness is configured but not trusted: " +
	"every member needs a published certificate and a witness_address, or tls_mode=required")

// errWitnessDown is askWitness's answer for a Witness that has not been accepting
// connections and still does not.
var errWitnessDown = errors.New("the Witness is not accepting connections")

// configuredWitness is the cluster's Witness, or "" when it has none. The caller
// holds the config lock.
func configuredWitness(nodes map[string]*config.Node) (string, config.Node) {
	for id, node := range nodes {
		if node.IsWitness() {
			return id, *node
		}
	}
	return "", config.Node{}
}

// witnessAccepts reports whether something accepts a connection where the Witness
// is reached. It says only that asking is worth the time: a frozen daemon accepts
// too, and nothing is decided on it (ADR-0008).
func witnessAccepts(witness config.Node) bool {
	addr := strings.TrimSpace(witness.WitnessAddress)
	if addr == "" {
		addr = net.JoinHostPort(utils.SanitizeIPv6(witness.IP), witness.Port)
	}
	conn, err := net.DialTimeout("tcp", addr, witnessConnectTimeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// noteWitnessReach is a node's tick on whether the Witness can be reached, so that
// a promotion does not spend witnessAskTimeout finding out that it is switched off.
func (s *Server) noteWitnessReach(cfg *config.Config) {
	cfg.Lock()
	id, witness := configuredWitness(cfg.Nodes)
	cfg.Unlock()
	if id == "" || witnessAccepts(witness) {
		s.witnessMisses.Store(0)
		return
	}
	if s.witnessMisses.Add(1) == witnessDownAfter {
		// The connection is as dead as the Witness, and gRPC waits longer and
		// longer before trying one again. A Witness that is back is dialled afresh.
		key := witnessClientKey(id, strings.TrimSpace(witness.WitnessAddress))
		s.dropWitnessClients(func(k string) bool { return k == key })
	}
}

// askWitness asks the configured Witness what it can see, within
// witnessAskTimeout. An error means there is no usable report -- no Witness, or
// one that did not answer or did not answer as itself -- and the caller must
// treat it as the Witness being silent.
func (s *Server) askWitness(ctx context.Context) (*rpc.WitnessReportResponse, error) {
	cfg := s.clusterSnapshot()()
	if cfg == nil {
		return nil, errNoWitness
	}
	cfg.Lock()
	localID := cfg.Pulse.LocalNode
	token := cfg.Pulse.ClusterToken
	witnessID, witness := configuredWitness(cfg.Nodes)
	trusted := witnessPathTrusted(cfg.Nodes, cfg.Pulse.TLSRequired())
	cfg.Unlock()
	if witnessID == "" || witnessID == localID {
		return nil, errNoWitness
	}
	// Configured but not trusted arbitrates nothing. A Report that crossed an
	// unverified leg -- this node to the Witness, or the Witness to a peer --
	// could have been written by anyone on that network, and acting on it would
	// hand them a way to fence a serving node (ADR-0008).
	if !trusted {
		return nil, errWitnessNotTrusted
	}
	if s.witnessMisses.Load() >= witnessDownAfter && !witnessAccepts(witness) {
		return nil, errWitnessDown
	}

	ctx, cancel := context.WithTimeout(ctx, witnessAskTimeout)
	defer cancel()
	peer, err := s.witnessPathClient(witnessID, witness)
	if err != nil {
		return nil, err
	}
	resp, err := peer.Server().WitnessReport(ctx, &rpc.WitnessReportRequest{
		NodeId:       localID,
		ClusterToken: token,
		Claim:        s.ownClaim(localID),
	})
	switch {
	case err != nil:
		return nil, err
	case !resp.GetSuccess():
		return nil, fmt.Errorf("witness refused: %s", resp.GetMessage())
	case !resp.GetFromWitness() || resp.GetSelf().GetNodeId() != witnessID:
		return nil, fmt.Errorf("the configured Witness %s did not answer as the Witness", witnessID)
	}
	return resp, nil
}
