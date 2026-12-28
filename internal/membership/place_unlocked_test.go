package membership

import (
	"context"
	"io"
	"maps"
	"net"
	"slices"
	"testing"
	"time"

	log "github.com/charmbracelet/log"
	"github.com/syleron/pulseha/packages/client"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
	"google.golang.org/grpc"
)

// slowPlacer is a node that has been asked to bring addresses up and has not finished:
// a real one answers only once it has announced them, about four seconds later.
type slowPlacer struct {
	rpc.UnimplementedServerServer
	id     string
	asked  chan<- string
	finish <-chan struct{}
}

func (p *slowPlacer) BringUpIP(ctx context.Context, _ *rpc.UpIpRequest) (*rpc.UpIpResponse, error) {
	p.asked <- p.id
	select {
	case <-p.finish:
	case <-ctx.Done():
	}
	return &rpc.UpIpResponse{Success: true}, nil
}

// slowCluster is an active-active list as the coordinator "local" sees it, where b and c
// take addresses and stay busy with them until finish is closed. "gone" held both.
func slowCluster(t *testing.T, ips []string) (ml *MemberList, asked chan string, finish chan struct{}) {
	t.Helper()
	cfg := newAATestConfig(map[string][]string{"group": ips})
	cfg.Pulse.LocalNode = "local"
	asked, finish = make(chan string, 8), make(chan struct{})
	members := []*Member{newAATestMember("gone", "host-gone", StatusUnknown, ips)}
	for _, id := range []string{"b", "c"} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := grpc.NewServer()
		rpc.RegisterServerServer(srv, &slowPlacer{id: id, asked: asked, finish: finish})
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(srv.Stop)
		host, port, _ := net.SplitHostPort(ln.Addr().String())
		cfg.Nodes[id] = &config.Node{IP: host, Port: port, IPGroups: map[string][]string{"eth0": {"group"}}}
		members = append(members, newAATestMember(id, "host-"+id, StatusActive, nil))
	}
	return newAATestMemberList(cfg, members...), asked, finish
}

// One node at a time, each waiting for the last to finish announcing, the last node's
// addresses were down for four seconds times the number of nodes. And the list stayed
// locked throughout, so the coordinator could not answer a health check, which looks the
// caller up in it: past fo_limit another node took over and placed the same addresses
// again, and they were up on two nodes at once.
func TestPlacementAsksEveryNodeAtOnceAndLeavesTheListFree(t *testing.T) {
	ips := []string{"10.0.0.1/24", "10.0.0.2/24"}
	ml, asked, finish := slowCluster(t, ips)
	ml.Members["gone"].SetActiveIPs(nil)
	placed := make(chan error, 1)
	go func() {
		placed <- ml.Place(map[string][]string{"b": ips[:1], "c": ips[1:]}, func() {})
	}()

	var got []string
	for range 2 {
		select {
		case id := <-asked:
			got = append(got, id)
		case <-time.After(5 * time.Second):
			close(finish)
			t.Fatalf("only %v asked while the first was still busy", got)
		}
	}

	free := make(chan []string, 1)
	go func() { free <- append(ml.GetMemberByID("b").GetActiveIPs(), ml.GetMemberByID("c").GetActiveIPs()...) }()
	select {
	case held := <-free:
		// Recorded before any of it is up, so nothing else counts them as orphaned.
		if slices.Sort(held); !slices.Equal(held, ips) {
			t.Errorf("recorded while they come up: %v, want %v", held, ips)
		}
	case <-time.After(2 * time.Second):
		t.Error("the member list is locked while addresses come up")
	}

	select {
	case err := <-placed:
		t.Errorf("returned %v before the addresses were up", err)
	default:
	}
	close(finish)
	if err := <-placed; err != nil {
		t.Error(err)
	}
}

// tellingServer notes how many nodes had been asked for addresses when it was told to
// broadcast.
type tellingServer struct {
	stubServer
	asked chan string
	after []int
}

func (s *tellingServer) BroadcastClusterState(states map[string]MemberStatus, epoch int64, leaderID string, leases map[string]string) error {
	s.after = append(s.after, len(s.asked))
	return s.stubServer.BroadcastClusterState(states, epoch, leaderID, leases)
}

// Found on the docker rig: four Passive nodes were given addresses at once. Each became
// Active, saw another do the same, and broadcast the rest as it last knew them, Passive.
// Three of the four were demoted and dropped what they had just brought up.
func TestNodesBecomingActiveAreToldOfEachOtherBeforeTheyAreAsked(t *testing.T) {
	ips := []string{"10.0.0.1/24", "10.0.0.2/24"}
	for _, tc := range []struct {
		was  MemberStatus
		told bool
	}{
		{StatusPassive, true},
		// Nobody changes status. The broadcast would only wait, on a failover for the
		// node that is gone, while the addresses are down.
		{StatusActive, false},
	} {
		t.Run(StatusToString(tc.was), func(t *testing.T) {
			ml, asked, finish := slowCluster(t, ips)
			close(finish)
			ml.Members["b"].SetStatus(tc.was)
			ml.Members["c"].SetStatus(tc.was)
			h := NewHealthChecker(ml, log.New(io.Discard))
			server := &tellingServer{asked: asked}
			h.server = server

			if !h.redistributeOrphanedIPs(ml.MembersSnapshot()) {
				t.Fatal("nothing was redistributed")
			}

			if len(asked) != 2 {
				t.Fatalf("%d nodes were asked, want 2", len(asked))
			}
			if !tc.told {
				if len(server.after) != 0 {
					t.Error("broadcast although no node changed status")
				}
				return
			}
			if !slices.Equal(server.after, []int{0}) {
				t.Fatalf("broadcasts came after %v nodes had been asked, want one, after none", server.after)
			}
			if got := server.broadcastStates; got["b"] != StatusActive || got["c"] != StatusActive {
				t.Errorf("told the peers %v", got)
			}
		})
	}
}

// The list lock used to keep a config reload out while a node was being sent addresses.
// Only meaningful under -race.
func TestAConfigReloadDuringPlacementIsNotARace(t *testing.T) {
	ips := []string{"10.0.0.1/24", "10.0.0.2/24"}
	ml, _, finish := slowCluster(t, ips)
	close(finish)
	ml.Members["gone"].SetActiveIPs(nil)
	cfg := ml.Config()

	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				ml.UpdateConfig(&config.Config{Pulse: cfg.Pulse, Groups: cfg.Groups, Nodes: cfg.Nodes})
				ml.DropClients()
			}
		}
	}()
	for range 10 {
		if err := ml.Place(map[string][]string{"b": ips[:1], "c": ips[1:]}, func() {}); err != nil {
			t.Error(err)
		}
		ml.GetMemberByID("b").SetActiveIPs(nil)
		ml.GetMemberByID("c").SetActiveIPs(nil)
	}
	close(stop)
	<-stopped
}

// Addresses for one node can be asked for from two places at once. Only meaningful in full
// under -race.
func TestCallersAtOnceShareOneConnection(t *testing.T) {
	ml, _, finish := slowCluster(t, []string{"10.0.0.1/24"})
	close(finish)
	b := ml.GetMemberByID("b")
	got := make(chan *client.Client, 20)
	for range cap(got) {
		go func() {
			c, err := b.initializeClient()
			if err != nil {
				t.Error(err)
			}
			got <- c
		}()
	}
	for range cap(got) {
		if c := <-got; c == nil || c != b.Client {
			t.Errorf("a caller was given connection %p, want the one kept, %p", c, b.Client)
		}
	}

	// And one of them while the connection is being dropped.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = b.initializeClient()
	}()
	b.dropClient()
	<-done
}

// While peers are told who is becoming Active, up to 2s if one is down, the cluster moves
// on. Both of these were found in review.
func TestWhatChangesWhilePeersAreToldIsNotPlacedAsPlanned(t *testing.T) {
	ips := []string{"10.0.0.1/24", "10.0.0.2/24"}
	for _, tc := range []struct {
		name      string
		meanwhile func(ml *MemberList)
		want      []string
	}{
		// It overwrote the claim, and the same pass then counted the node as empty.
		{"the node reports it holds nothing", func(ml *MemberList) {
			ml.GetMemberByID("b").SetActiveIPs(nil)
		}, ips},
		// Its group could not be found, and the node was asked for none of its share.
		{"one address leaves the config", func(ml *MemberList) {
			cfg := ml.Config()
			ml.UpdateConfig(&config.Config{Pulse: cfg.Pulse, Groups: map[string][]string{"group": ips[1:]}, Nodes: cfg.Nodes})
		}, ips[1:]},
		{"the node is unassigned from the group", func(ml *MemberList) {
			cfg := ml.Config()
			nodes := maps.Clone(cfg.Nodes)
			b := *nodes["b"]
			b.IPGroups = nil
			nodes["b"] = &b
			ml.UpdateConfig(&config.Config{Pulse: cfg.Pulse, Groups: cfg.Groups, Nodes: nodes})
		}, nil},
		{"the node enters maintenance", func(ml *MemberList) {
			ml.GetMemberByID("b").SetClaim(Claim{Status: StatusMaintenance})
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ml, asked, finish := slowCluster(t, ips)
			close(finish)
			ml.Members["gone"].SetActiveIPs(nil)
			b := ml.Members["b"]
			b.SetStatus(StatusPassive)

			if err := ml.Place(map[string][]string{"b": slices.Clone(ips)}, func() { tc.meanwhile(ml) }); err != nil {
				t.Fatal(err)
			}

			if got := b.GetActiveIPs(); !slices.Equal(got, tc.want) {
				t.Errorf("b was given %v, want %v", got, tc.want)
			}
			if want := min(len(tc.want), 1); len(asked) != want {
				t.Errorf("b was asked %d times, want %d", len(asked), want)
			}
		})
	}
}

func TestAwaitPlacement(t *testing.T) {
	ips := []string{"10.0.0.1/24", "10.0.0.2/24"}
	ml, asked, finish := slowCluster(t, ips)
	if err := ml.AwaitPlacement(t.Context()); err != nil {
		t.Fatalf("before any placement: %v", err)
	}
	ml.Members["gone"].SetActiveIPs(nil)
	go func() { _ = ml.Place(map[string][]string{"b": ips}, func() {}) }()
	<-asked

	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := ml.AwaitPlacement(short); err == nil {
		t.Error("did not wait for the placement")
	}
	removed := make(chan error, 1)
	go func() { removed <- ml.RemoveMember("gone") }()
	select {
	case err := <-removed:
		t.Error("a member was removed in the middle of the placement")
		removed <- err
	case <-time.After(100 * time.Millisecond):
	}
	close(finish)
	if err := ml.AwaitPlacement(t.Context()); err != nil {
		t.Errorf("after it finished: %v", err)
	}
	if err := <-removed; err != nil {
		t.Error(err)
	}
}

// Placing at once here makes `node remove` of a running node report success while the peers
// pull the node back into their configs, and voting then fails (docs/TEST-PLAN.md #129).
func TestRemovingANodeStillAsksOneNodeAtATime(t *testing.T) {
	ips := []string{"10.0.0.1/24", "10.0.0.2/24"}
	ml, asked, finish := slowCluster(t, ips)
	removed := make(chan error, 1)
	go func() { removed <- ml.RemoveMember("gone") }()
	<-asked
	select {
	case id := <-asked:
		t.Errorf("%s was asked while the first was still busy", id)
	case <-time.After(300 * time.Millisecond):
	}
	close(finish)
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 {
		t.Errorf("%d more nodes were asked, want 1", len(asked))
	}
}
