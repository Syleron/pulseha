package server

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/rpc"
	"google.golang.org/grpc"
)

// meetingPeer answers a ConfigSync only once every other peer has been sent one too.
type meetingPeer struct {
	rpc.UnimplementedServerServer
	meeting *sync.WaitGroup
	met     chan struct{}
	once    sync.Once
	missed  chan<- struct{}
}

func (p *meetingPeer) ConfigSync(ctx context.Context, _ *rpc.ConfigSyncRequest) (*rpc.ConfigSyncResponse, error) {
	p.once.Do(p.meeting.Done)
	select {
	case <-p.met:
	case <-ctx.Done():
		p.missed <- struct{}{}
	}
	return &rpc.ConfigSyncResponse{Success: true}, nil
}

// The health-check pass waits for its state broadcasts, and makes two when a member
// goes. Peer after peer, each one that was down cost it another 2s.
func TestAStateBroadcastGoesToEveryPeerAtOnce(t *testing.T) {
	peerIDs := []string{"node-b", "node-c", "node-d"}
	s, _ := newConfigSyncTestServer(t, "node-a", peerIDs...)

	var meeting sync.WaitGroup
	meeting.Add(len(peerIDs))
	met := make(chan struct{})
	go func() { meeting.Wait(); close(met) }()
	missed := make(chan struct{}, len(peerIDs))

	for _, id := range peerIDs {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		srv := grpc.NewServer()
		rpc.RegisterServerServer(srv, &meetingPeer{meeting: &meeting, met: met, missed: missed})
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(srv.Stop)
		host, port, _ := net.SplitHostPort(ln.Addr().String())
		pointAt(s, id, host, port)
	}

	if err := s.BroadcastClusterState(map[string]membership.MemberStatus{
		"node-a": membership.StatusActive,
	}, 1, "node-a", nil); err != nil {
		t.Fatalf("BroadcastClusterState: %v", err)
	}
	select {
	case <-met:
	case <-time.After(5 * time.Second):
		t.Fatal("not every peer was sent the broadcast")
	}
	if len(missed) != 0 {
		t.Errorf("%d peers gave up waiting for the others to be sent it", len(missed))
	}
}
