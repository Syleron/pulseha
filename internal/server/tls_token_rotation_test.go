// PulseHA - HA Cluster Daemon
// Copyright (C) 2017-2021  Andrew Zak <andrew@linux.com>
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published
// by the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package server

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	log "github.com/charmbracelet/log"

	"github.com/syleron/pulseha/internal/clustertls"
	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/rpc"
)

// The switch to tls_mode=required rotates the cluster token, and the new token
// never crosses the wire in clear (END-3614).
//
// The token went over plaintext in every join, health check and config sync for
// as long as the cluster was permissive, so the token the cluster is about to
// rely on has to be a new one. The order is the point. The flip itself is
// pushed in clear and carries the whole config, so a token minted before it
// would be compromised on arrival.
//
// The peer here serves plaintext and stays that way. It receives the flip,
// which is what makes it a fair witness: every payload it ever gets is one an
// attacker on the path would read. After the flip this node dials on TLS, which
// this peer cannot answer, so the broadcaster's attempts to deliver the new
// token have to fail rather than fall back.
func TestTheSwitchToRequiredRotatesTheTokenAndNeverSendsItInClear(t *testing.T) {
	peer, addr := startRecordingPeer(t)
	s := newPropagationTestServer(t, addr)
	s.config.Pulse.ClusterToken = "token-seen-in-plaintext"
	s.startConfigBroadcaster()
	t.Cleanup(s.stopConfigBroadcaster)
	stopListenerOnCleanup(t, s)

	localPEM := installNodeIdentity(t, "local-node")
	publishCertificates(t, s, localPEM)

	resp, err := s.UpdateConfig(context.Background(), &rpc.UpdateConfigRequest{
		Key:   "tls_mode",
		Value: config.TLSModeRequired,
	})
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if !resp.Success {
		t.Fatalf("the flip was refused: %s", resp.Message)
	}

	newToken := s.currentConfig().Pulse.ClusterToken
	if newToken == "" || newToken == "token-seen-in-plaintext" {
		t.Fatalf("cluster token = %q after the switch to required; it has to be a new one, "+
			"because the old one crossed the wire in clear while the cluster was permissive",
			newToken)
	}

	// The peer did get the flip, so it is a real witness of what went in clear.
	if ok, seen := awaitPulseValue(t, peer, "tls_mode", config.TLSModeRequired, 10*time.Second); !ok {
		t.Fatalf("the plaintext peer never received the flip (last value seen: %v)", seen)
	}

	// Give the broadcaster time to try, and fail, to reach the plaintext peer
	// with the rotated config.
	time.Sleep(1500 * time.Millisecond)
	for i, payload := range peer.received() {
		if strings.Contains(string(payload), newToken) {
			t.Fatalf("payload %d sent to a plaintext peer carries the new cluster token; "+
				"the rotation has to happen after the flip has gone out, and reach the "+
				"peers over TLS or not at all", i)
		}
	}

	// The token is what is saved, not only what is in memory.
	reloaded, err := s.currentConfig().Reload()
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if reloaded.Pulse.ClusterToken != newToken {
		t.Errorf("token on disk = %q, want the rotated %q", reloaded.Pulse.ClusterToken, newToken)
	}

	// And the token it replaced is retired, so peers that have not heard yet are
	// not read as a different cluster in the meantime.
	if !s.memberList.IsRetiredClusterToken("token-seen-in-plaintext", time.Now()) {
		t.Error("the replaced token is not retired; peers still holding it will read " +
			"as a foreign cluster until the broadcast lands")
	}
}

// Going back to permissive leaves the token alone. Only the switch to required
// has an exposed token to replace, and rotating on the way down would send the
// new one into a cluster that is about to stop encrypting.
func TestTheFlipBackToPermissiveKeepsTheToken(t *testing.T) {
	s := newPropagationTestServer(t)
	s.config.Pulse.ClusterToken = "the-shared-secret"
	localPEM := installNodeIdentity(t, "local-node")
	s.config.Nodes[s.config.Pulse.LocalNode].TLSCert = localPEM
	s.config.Pulse.TLSMode = config.TLSModeRequired
	if err := s.config.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	s.memberList.UpdateConfig(s.config)
	stopListenerOnCleanup(t, s)

	resp, err := s.UpdateConfig(context.Background(), &rpc.UpdateConfigRequest{
		Key:   "tls_mode",
		Value: config.TLSModePermissive,
	})
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if !resp.Success {
		t.Fatalf("the flip back was refused: %s", resp.Message)
	}
	if got := s.currentConfig().Pulse.ClusterToken; got != "the-shared-secret" {
		t.Errorf("token = %q after going back to permissive, want it unchanged", got)
	}
}

// For the moment a rotation takes to reach every peer, the nodes hold different
// tokens. A peer still on the old one health-checks this node with it, and must
// be answered as a member, with its own token echoed, rather than as a stranger
// -- a refusal latches on the peer as "different cluster" and can fail this
// node over. Echoing the new token instead would read to the peer as a
// mismatch just the same, and hand the new token to a holder of the old.
//
// The negative controls are the same request after the grace, and a token this
// node never held: both are still refused.
func TestHealthCheckAnswersAPeerStillOnTheRetiredToken(t *testing.T) {
	s := newPropagationTestServer(t)
	s.config.Pulse.ClusterToken = "token-new"
	s.memberList.UpdateConfig(s.config)
	localID := s.config.Pulse.LocalNode

	check := func(token string) *rpc.HealthCheckResponse {
		t.Helper()
		resp, err := s.HealthCheck(context.Background(), &rpc.HealthCheckRequest{
			NodeId: localID, ClusterToken: token,
		})
		if err != nil {
			t.Fatalf("HealthCheck: %v", err)
		}
		return resp
	}

	s.memberList.RetireClusterToken("token-old", time.Now().Add(membership.RetiredClusterTokenGrace))

	if resp := check("token-old"); !resp.Success || resp.ClusterToken != "token-old" {
		t.Errorf("retired token within the grace: success=%v echo=%q, want success and "+
			"the peer's own token echoed", resp.Success, resp.ClusterToken)
	}
	if resp := check("token-new"); !resp.Success || resp.ClusterToken != "token-new" {
		t.Errorf("current token: success=%v echo=%q, want success and the current token",
			resp.Success, resp.ClusterToken)
	}
	if resp := check("token-foreign"); resp.Success {
		t.Error("a token this node never held was accepted")
	}

	s.memberList.RetireClusterToken("token-old", time.Now().Add(-time.Second))
	if resp := check("token-old"); resp.Success {
		t.Error("the retired token was still accepted after its grace ran out")
	}
}

// The receiving side of a rotation. A node that adopts a new token from a
// ConfigSync retires the one it held, because the other peers that have not
// yet received the broadcast are still on it.
func TestAConfigSyncThatChangesTheTokenRetiresTheOldOne(t *testing.T) {
	s := newPropagationTestServer(t)
	s.config.Pulse.ClusterToken = "token-old"
	if err := s.config.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	s.memberList.UpdateConfig(s.config)
	stopListenerOnCleanup(t, s)

	payload := func() []byte {
		s.Lock()
		defer s.Unlock()
		clone := &config.Config{
			Pulse:   s.config.Pulse,
			Groups:  s.config.Groups,
			Plugins: s.config.Plugins,
			Nodes:   map[string]*config.Node{},
		}
		clone.Pulse.ClusterToken = "token-new"
		for id, n := range s.config.Nodes {
			copied := *n
			clone.Nodes[id] = &copied
		}
		b, err := json.Marshal(clone)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	}()

	resp, err := s.ConfigSync(context.Background(), &rpc.ConfigSyncRequest{Config: payload})
	if err != nil {
		t.Fatalf("ConfigSync: %v", err)
	}
	if !resp.Success {
		t.Fatalf("ConfigSync refused: %s", resp.Message)
	}
	s.awaitAsyncReconfigures()

	if got := s.currentConfig().Pulse.ClusterToken; got != "token-new" {
		t.Fatalf("token = %q after the sync, want the sender's %q", got, "token-new")
	}
	if !s.memberList.IsRetiredClusterToken("token-old", time.Now()) {
		t.Error("the token this node held before the sync was not retired")
	}
}

// A new cluster starts on tls_mode=required, with its node's certificate already
// in the config, and hands out a join token that pins it (END-3614).
//
// A cluster of one meets the switch's preconditions as soon as it exists, so
// there is nothing to stage, and anything else leaves every new pair in
// plaintext until somebody remembers to switch it. The token has to carry the
// fingerprint: the bare secret would send a joiner at a TLS listener in clear,
// to be refused.
func TestANewClusterStartsOnRequired(t *testing.T) {
	s := newCreateClusterTestServer(t)
	localPEM := installNodeIdentity(t, "local-node")

	resp, err := s.CreateCluster(context.Background(), &rpc.CreateClusterRequest{
		BindIp: "127.0.0.1", BindPort: "0", Mode: "active-passive",
	})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	if !resp.Success {
		t.Fatalf("CreateCluster refused: %s", resp.Message)
	}

	cfg := s.currentConfig()
	if cfg.Pulse.TLSMode != config.TLSModeRequired {
		t.Errorf("tls_mode = %q, want %q", cfg.Pulse.TLSMode, config.TLSModeRequired)
	}
	if got := cfg.Nodes[resp.NodeId]; got == nil || got.TLSCert != localPEM {
		t.Error("the node's certificate is not in its config entry, so the cluster's " +
			"trust set does not name the only node in it")
	}
	if !s.grpcServerTLS {
		t.Error("the cluster listener is serving plaintext on a cluster created as required")
	}

	secret, fingerprint, pinned := clustertls.ParseJoinToken(resp.Token)
	if !pinned {
		t.Fatalf("the join token %q pins nothing; a joiner would dial the TLS listener "+
			"in clear and be refused", resp.Token)
	}
	if secret != cfg.Pulse.ClusterToken {
		t.Error("the join token does not carry the cluster's secret")
	}
	if want, _ := clustertls.Fingerprint(localPEM); fingerprint != want {
		t.Errorf("fingerprint = %q, want this node's own %q", fingerprint, want)
	}
}

// The test harness runs with no certificates, and is the one place a cluster
// still starts permissive for want of one. Pinned so that a change to that rule
// is a decision rather than an accident: outside PULSEHA_TEST the same state
// refuses the create.
func TestANewClusterWithNoKeypairInTestModeStartsPermissive(t *testing.T) {
	s := newCreateClusterTestServer(t)
	s.certDir = t.TempDir() // empty

	resp, err := s.CreateCluster(context.Background(), &rpc.CreateClusterRequest{
		BindIp: "127.0.0.1", BindPort: "0", Mode: "active-passive",
	})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	if !resp.Success {
		t.Fatalf("CreateCluster refused: %s", resp.Message)
	}
	if got := s.currentConfig().Pulse.TLSMode; got != config.TLSModePermissive {
		t.Errorf("tls_mode = %q, want %q", got, config.TLSModePermissive)
	}
	if _, _, pinned := clustertls.ParseJoinToken(resp.Token); pinned {
		t.Error("a permissive cluster handed out a pinned token")
	}
}

// newCreateClusterTestServer is a Server with no cluster yet, built the way the
// daemon builds one, and torn down when the test ends.
func newCreateClusterTestServer(t *testing.T) *Server {
	t.Helper()

	t.Setenv("PULSEHA_TEST", "true")
	prevLocation := config.CONFIG_LOCATION
	config.CONFIG_LOCATION = filepath.Join(t.TempDir(), "config.json")
	t.Cleanup(func() { config.CONFIG_LOCATION = prevLocation })

	cfg, err := config.New()
	if err != nil {
		t.Fatalf("config.New: %v", err)
	}
	logger := log.New(io.Discard)
	ml := membership.NewMemberList(cfg, logger)
	hc := membership.NewHealthChecker(ml, logger)
	s := NewServer(cfg, logger, ml, hc)
	t.Cleanup(func() {
		hc.Stop()
		if s.ipMonitor != nil {
			s.ipMonitor.Stop()
		}
	})
	stopListenerOnCleanup(t, s)
	return s
}
