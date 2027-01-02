package server

import (
	"context"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

var unusablePorts = []string{"99999", "65536", "-1", "abc", "http", " 8080", "80.5", "00"}

// The cluster was created and saved before its listener was started, so a port
// that cannot be listened on left a cluster behind that nobody could reach, and
// a second try was refused because of it (docs/TEST-PLAN.md #145).
func TestCreateClusterRefusesAnUnusablePort(t *testing.T) {
	s := newCreateClusterTestServer(t)
	for _, port := range unusablePorts {
		resp, err := s.CreateCluster(context.Background(), &rpc.CreateClusterRequest{
			BindIp: "127.0.0.1", BindPort: port, Mode: "active-passive",
		})
		if err != nil {
			t.Fatalf("CreateCluster: %v", err)
		}
		if resp.Success || !strings.Contains(resp.Message, "bind port") {
			t.Errorf("port %q: success %v, message %q", port, resp.Success, resp.Message)
		}
		if cfg := s.currentConfig(); cfg.ClusterCheck() || cfg.Pulse.ClusterToken != "" {
			t.Errorf("port %q was refused and still left a cluster", port)
		}
	}
	if saved, _ := os.ReadFile(config.CONFIG_LOCATION); strings.Contains(string(saved), "bind_port") {
		t.Errorf("a refused cluster was saved: %s", saved)
	}

	resp, err := s.CreateCluster(context.Background(), &rpc.CreateClusterRequest{
		BindIp: "127.0.0.1", BindPort: "0", Mode: "active-passive",
	})
	if err != nil || !resp.Success {
		t.Fatalf("a usable port after the refused ones: %v %v", resp, err)
	}
}

// The same for an address that another program has, or that this node does not.
func TestCreateClusterRefusesAnAddressItCannotListenOn(t *testing.T) {
	s := newCreateClusterTestServer(t)
	other, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	_, port, _ := net.SplitHostPort(other.Addr().String())

	create := func(ip string) *rpc.CreateClusterResponse {
		t.Helper()
		resp, err := s.CreateCluster(context.Background(), &rpc.CreateClusterRequest{
			BindIp: ip, BindPort: port, Mode: "active-passive",
		})
		if err != nil {
			t.Fatalf("CreateCluster: %v", err)
		}
		return resp
	}
	for _, ip := range []string{"127.0.0.1", "192.0.2.1"} {
		if resp := create(ip); resp.Success || !strings.Contains(resp.Message, "bind preflight failed") {
			t.Errorf("%s: success %v, message %q", ip, resp.Success, resp.Message)
		}
		if cfg := s.currentConfig(); cfg.ClusterCheck() || cfg.Pulse.ClusterToken != "" {
			t.Errorf("%s was refused and still left a cluster", ip)
		}
	}
	if saved, _ := os.ReadFile(config.CONFIG_LOCATION); strings.Contains(string(saved), "bind_port") {
		t.Errorf("a refused cluster was saved: %s", saved)
	}

	other.Close()
	if resp := create("127.0.0.1"); !resp.Success {
		t.Fatalf("once the port is free: %s", resp.Message)
	}
}

// Leaving stops the listener with reconfigureMu held. A create that did not wait
// for it would find its own old port in use.
func TestCreateClusterWaitsForTheClusterItLeaves(t *testing.T) {
	s := newCreateClusterTestServer(t)
	old, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(old.Addr().String())
	leaving := make(chan struct{})
	go func() {
		s.reconfigureMu.Lock()
		close(leaving)
		time.Sleep(100 * time.Millisecond)
		old.Close()
		s.reconfigureMu.Unlock()
	}()
	<-leaving
	resp, err := s.CreateCluster(context.Background(), &rpc.CreateClusterRequest{
		BindIp: "127.0.0.1", BindPort: port, Mode: "active-passive",
	})
	if err != nil || !resp.Success {
		t.Fatalf("create while leaving: %v %v", resp, err)
	}
}

func TestAJoinWithAnUnusablePortIsRefused(t *testing.T) {
	ports := append([]string{"0"}, unusablePorts...)

	t.Run("by the cluster", func(t *testing.T) {
		s := newRemoveIPTestServer(t)
		before := s.memberList.GetMemberCount()
		for _, port := range append([]string{""}, ports...) {
			resp, err := s.HandleNodeJoin(context.Background(), &rpc.JoinRequest{
				Hostname: "node-2", NodeId: "would-be-node", BindIp: "192.0.2.2", BindPort: port, Token: "irrelevant",
			})
			if err != nil {
				t.Fatalf("HandleNodeJoin: %v", err)
			}
			if resp.Success || !strings.Contains(resp.Message, "bind port") {
				t.Errorf("port %q: success %v, message %q", port, resp.Success, resp.Message)
			}
		}
		if got := s.memberList.GetMemberCount(); got != before || s.currentConfig().Nodes["would-be-node"] != nil {
			t.Error("a refused join left a member behind")
		}
	})

	// Before it asks the cluster: nothing listens at the target.
	t.Run("by the joining node", func(t *testing.T) {
		s := newCreateClusterTestServer(t)
		for _, port := range ports {
			resp, err := s.InitiateJoin(context.Background(), &rpc.InitiateJoinRequest{
				TargetHost: "127.0.0.1", TargetPort: "1", BindIp: "127.0.0.1", BindPort: port,
			})
			if err != nil {
				t.Fatalf("InitiateJoin: %v", err)
			}
			if resp.Success || !strings.Contains(resp.Message, "bind port") {
				t.Errorf("port %q: success %v, message %q", port, resp.Success, resp.Message)
			}
		}
	})
}
