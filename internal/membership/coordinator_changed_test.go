package membership

import (
	"io"
	"testing"
	"time"

	log "github.com/charmbracelet/log"
	"github.com/syleron/pulseha/internal/quorum"
	"github.com/syleron/pulseha/packages/config"
)

// Placing addresses takes some 4 seconds. A node that was only frozen can be back by then,
// and be the Coordinator again. The one that stood in for it went on to rebalance on the same
// pass, and moved addresses while they were still being announced.
func TestACoordinatorThatIsNoLongerOneDoesNotRebalance(t *testing.T) {
	ips := []string{"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24", "10.0.0.4/24"}
	for _, tc := range []struct {
		back      string // the node that is back, before or after b0, this one, in the order of ids
		rebalance bool
	}{{"a", false}, {"z", true}} {
		t.Run(tc.back, func(t *testing.T) {
			ml, asked, finish := slowCluster(t, ips)
			back := newAATestMember(tc.back, "host-"+tc.back, StatusUnknown, nil)
			for id, m := range map[string]*Member{"b0": newAATestMember("b0", "host-local", StatusActive, nil), tc.back: back} {
				m.config.Store(ml.Config())
				ml.Members[id] = m
			}
			cfg := ml.Config()
			cfg.Pulse.LocalNode, cfg.Pulse.Mode = "b0", "active-active"
			cfg.Nodes["b0"] = &config.Node{}
			cfg.Nodes[tc.back] = &config.Node{IPGroups: map[string][]string{"eth0": {"group"}}}
			// Behind this node in the order of ids, or it is not the Coordinator to begin with.
			for _, id := range []string{"b", "c"} {
				m := ml.Members[id]
				delete(ml.Members, id)
				cfg.Nodes["x"+id] = cfg.Nodes[id]
				delete(cfg.Nodes, id)
				m.ID = "x" + id
				ml.Members[m.ID] = m
			}
			h := NewHealthChecker(ml, log.New(io.Discard))
			stub := &stubServer{members: ml}
			stub.quorum = quorum.NewQuorumManager(cfg, h.logger)
			stub.vote = func(id string) error {
				for _, voter := range []string{"b0", "xb", "xc"} {
					_ = stub.quorum.CastVote(id, voter, quorum.VoteDecisionYes)
				}
				return nil
			}
			h.server = stub
			h.reconcileCycles, h.checksWithoutChange = reconcileGraceCycles, viewStableCycles
			go func() {
				<-asked
				back.SetLastResponse(time.Now())
				back.SetStatus(StatusActive)
				close(finish)
			}()

			h.reconcileActiveActive(ml.MembersSnapshot())

			if got := len(back.GetActiveIPs()) > 0; got != tc.rebalance {
				t.Errorf("%s is back: rebalanced %v, want %v", tc.back, got, tc.rebalance)
			}
		})
	}
}
