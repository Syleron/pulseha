package server

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/charmbracelet/log"
	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/rpc"
)

// Found on three lab nodes. "b" is the Active, "c" was reset and "a" is promoted by
// an operator. An Active that carries none of the group says nothing about who
// still holds its addresses.
func TestTakingOverFromAnActiveThatDoesNotCarryTheAddresses(t *testing.T) {
	const mac = "02:42:ac:11:00:02"
	for _, tc := range []struct {
		name          string
		activeCarries []string // groups
		reset, force  bool
		held          bool
		asked         []string
		promoted      bool
		logged        string
	}{
		{name: "carries nothing, held", reset: true, held: true, asked: []string{"10.0.0.1", "10.0.0.2"}, logged: "Aborting promotion - another host"},
		{name: "carries nothing, free", reset: true, asked: []string{"10.0.0.1", "10.0.0.2"}, promoted: true},
		{name: "carries nothing, held, forced", reset: true, held: true, force: true, asked: []string{"10.0.0.1", "10.0.0.2"}, promoted: true, logged: "Forced promotion although"},
		// Its own address is expected to answer.
		{name: "carries some, the rest free", activeCarries: []string{"one"}, reset: true, asked: []string{"10.0.0.2"}, promoted: true},
		{name: "carries some, the rest held", activeCarries: []string{"one"}, reset: true, held: true, asked: []string{"10.0.0.2"}, logged: "Aborting promotion - another host"},
		{name: "carries all", activeCarries: []string{"one", "two"}, reset: true, held: true, promoted: true},
		// Proxy ARP answers for everything; without a stranger nothing is asked.
		{name: "nobody was reset", held: true, promoted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newOverlappingPromotion(t, nil)
			var out bytes.Buffer
			s.logger = log.New(&out)
			s.config.Groups = map[string][]string{"one": {"10.0.0.1/32"}, "two": {"10.0.0.2/32"}}
			s.config.Nodes["a"].IPGroups = map[string][]string{"eth-none": {"one", "two"}}
			s.config.Nodes["b"].IPGroups = map[string][]string{"eth-none": tc.activeCarries}
			active := &demotionRecorder{}
			setVoterAddress(t, s, "b", serveVoter(t, active))
			s.memberList.GetMemberByID("b").SetStatus(membership.StatusActive)
			if !tc.reset {
				s.config.Nodes["c"].Port = "1"
			}

			var mu sync.Mutex
			var asked []string
			s.probeAddedIP = func(_, ip string) (string, bool, error) {
				mu.Lock()
				defer mu.Unlock()
				asked = append(asked, ip)
				return mac, tc.held, nil
			}
			before := s.GetClusterEpoch()

			s.performPromotionAsync("a", nil, tc.force)

			// The probe stops at the first holder, so with one it may ask about fewer.
			slices.Sort(asked)
			for _, ip := range asked {
				if !slices.Contains(tc.asked, ip) {
					t.Errorf("asked about %s", ip)
				}
			}
			if !tc.held && !slices.Equal(asked, tc.asked) || len(tc.asked) > 0 && len(asked) == 0 {
				t.Errorf("asked about %v, want %v", asked, tc.asked)
			}
			if got := active.demoted(); got != tc.promoted {
				t.Errorf("the Active was demoted: %v, want %v", got, tc.promoted)
			}
			if tc.logged != "" && !strings.Contains(out.String(), tc.logged) {
				t.Errorf("logged %q, want %q", out.String(), tc.logged)
			}
			if tc.promoted {
				return
			}
			if got := s.memberList.GetMemberByID("b").GetStatus(); got != membership.StatusActive {
				t.Errorf("the Active is %v after a refused takeover", got)
			}
			if after := s.GetClusterEpoch(); after != before {
				t.Errorf("cluster epoch %d -> %d for a takeover that did not happen", before, after)
			}
			if s.HandoffInProgress() != "" {
				t.Error("the refused takeover still holds elections off")
			}
		})
	}
}

// demotionRecorder is an Active that lets go when told to.
type demotionRecorder struct {
	rpc.UnimplementedServerServer
	mu   sync.Mutex
	told bool
}

func (d *demotionRecorder) demoted() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.told
}

func (d *demotionRecorder) MakePassive(context.Context, *rpc.MakePassiveRequest) (*rpc.MakePassiveResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.told = true
	return &rpc.MakePassiveResponse{Success: true}, nil
}
