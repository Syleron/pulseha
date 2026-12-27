package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

// busyPeer is still bringing up what it was sent until finish is closed.
type busyPeer struct {
	rpc.UnimplementedServerServer
	asked, finish chan struct{}
}

func (p *busyPeer) BringUpIP(context.Context, *rpc.UpIpRequest) (*rpc.UpIpResponse, error) {
	p.asked <- struct{}{}
	<-p.finish
	return &rpc.UpIpResponse{Success: true}, nil
}

func (p *busyPeer) CoordinateRemoval(context.Context, *rpc.CoordinateRemovalRequest) (*rpc.CoordinateRemovalResponse, error) {
	return &rpc.CoordinateRemovalResponse{Success: true}, nil
}

// Found in review. The list lock used to make these wait for the coordinator to finish
// sharing addresses out. Run in the middle of it, `group remove-ip` found the address not
// there yet and reported success, and it then came up, in no group, where nothing would
// ever take it down.
func TestCommandsWaitForAPlacementAndHealthChecksDoNot(t *testing.T) {
	for name, command := range map[string]func(s *Server) bool{
		"remove-ip": func(s *Server) bool {
			r, err := s.RemoveIPFromGroup(t.Context(), &rpc.RemoveIPFromGroupRequest{GroupName: "group", Ip: "10.0.0.2/32"})
			return err == nil && r != nil // whether it is gone needs a kernel: TestActiveActiveBringUpKernel
		},
		"unassign": func(s *Server) bool {
			r, err := s.UnassignGroupFromNode(t.Context(), &rpc.UnassignGroupRequest{GroupName: "group", NodeId: "a", Interface: "none0"})
			return err == nil && r.Success
		},
		"leave": func(s *Server) bool {
			r, err := s.Leave(t.Context(), &rpc.LeaveRequest{NodeId: "a"})
			return err == nil && r.Success
		},
		"demote": func(s *Server) bool {
			r, err := s.MakePassive(t.Context(), &rpc.MakePassiveRequest{NodeId: "a"})
			return err == nil && r != nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			prevLocation := config.CONFIG_LOCATION
			config.CONFIG_LOCATION = filepath.Join(t.TempDir(), "config.json")
			t.Cleanup(func() { config.CONFIG_LOCATION = prevLocation })
			s := newVotingServer(t, "a")
			t.Cleanup(s.ipMonitor.Stop)
			peer := &busyPeer{asked: make(chan struct{}, 4), finish: make(chan struct{})}
			setVoterAddress(t, s, "b", serveVoter(t, peer))
			s.config.Pulse.HealthCheckInterval, s.config.Pulse.FailOverInterval = 1000, 5000
			s.config.Pulse.FailOverLimit = 10000
			s.config.Nodes["a"].IPGroups = map[string][]string{"none0": {"group"}}
			s.config.Nodes["b"].IPGroups = map[string][]string{"eth0": {"group"}}
			s.memberList.GetMemberByID("a").SetStatus(membership.StatusActive)
			placed := make(chan error, 1)
			go func() {
				placed <- s.memberList.Place(map[string][]string{"b": {"10.0.0.1/32"}}, func() {})
			}()
			<-peer.asked

			done := make(chan bool, 1)
			go func() { done <- command(s) }()
			checked := make(chan error, 1)
			go func() {
				_, err := s.HealthCheck(t.Context(), &rpc.HealthCheckRequest{NodeId: "b"})
				checked <- err
			}()
			select {
			case err := <-checked:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(2 * time.Second):
				t.Error("a health check waited for the placement")
			}
			select {
			case <-done:
				t.Error("the command ran in the middle of the placement")
			case <-time.After(200 * time.Millisecond):
			}

			close(peer.finish)
			if err := <-placed; err != nil {
				t.Error(err)
			}
			select {
			case ok := <-done:
				if !ok {
					t.Error("the command failed once the placement was over")
				}
			case <-time.After(10 * time.Second):
				t.Error("the command never finished")
			}
		})
	}
}
