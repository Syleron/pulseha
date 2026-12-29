package server

import (
	"context"
	"net"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/utils"
	rpc "github.com/syleron/pulseha/rpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func describe(t *testing.T, s *Server, node string) *rpc.DescribeNodeResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := s.DescribeNode(ctx, &rpc.DescribeNodeRequest{NodeId: node})
	if err != nil {
		t.Fatalf("DescribeNode(%q): %v", node, err)
	}
	return resp
}

func checkReport(t *testing.T, resp *rpc.DescribeNodeResponse) {
	t.Helper()
	r := resp.Report
	if r == nil {
		t.Fatalf("no report: %s", resp.ReportError)
	}
	if r.Version != utils.Version || r.Build != utils.Build {
		t.Errorf("version %q build %q, want %q and %q", r.Version, r.Build, utils.Version, utils.Build)
	}
	if runtime.GOOS != "linux" {
		return // the rest is read from /proc
	}
	if r.CpuPercent == nil || r.GetCpuPercent() < 0 || r.GetCpuPercent() > 100 || r.GetCpuCount() < 1 {
		t.Errorf("CPU: %v of %v", r.CpuPercent, r.CpuCount)
	}
	if r.Load == nil {
		t.Error("no load")
	}
	if r.GetMemoryUsedBytes() == 0 || r.GetMemoryUsedBytes() > r.GetMemoryTotalBytes() {
		t.Errorf("memory: %d used of %d", r.GetMemoryUsedBytes(), r.GetMemoryTotalBytes())
	}
	if r.GetDaemonMemoryBytes() == 0 || r.GetUptimeSeconds() == 0 {
		t.Errorf("daemon memory %d, uptime %d", r.GetDaemonMemoryBytes(), r.GetUptimeSeconds())
	}
}

func TestDescribeTheLocalNode(t *testing.T) {
	s := newVotingServer(t, "a")
	s.startedAt = time.Now().Add(-time.Hour)
	s.config.Nodes["a"].Capacity = 7
	s.config.Nodes["a"].Maintenance = true
	s.config.Nodes["a"].IPGroups = map[string][]string{"eth1": {"web", "mail"}, "eth0": {"admin"}, "eth2": {}}
	s.config.Nodes["a"].TLSCert = mintIdentityInto(t, t.TempDir(), "a")
	s.memberList.GetMemberByID("a").SetStatus(membership.StatusMaintenance)

	resp := describe(t, s, "")
	if !resp.Success || resp.Member.NodeId != "a" {
		t.Fatalf("described %v (%s), want node a", resp.Member, resp.Message)
	}
	if resp.Capacity != 7 || !resp.Maintenance || resp.Mode != "active-active" ||
		resp.Member.Status != rpc.MemberStatusEnum_MEMBER_STATUS_MAINTENANCE {
		t.Errorf("got %v", resp)
	}
	var groups []string
	for _, on := range resp.Interfaces {
		groups = append(groups, on.Iface+"="+strings.Join(on.Groups, ","))
	}
	if want := []string{"eth0=admin", "eth1=mail,web"}; !slices.Equal(groups, want) {
		t.Errorf("groups %v, want %v", groups, want)
	}
	expires, err := time.Parse(time.RFC3339, resp.CertificateExpires)
	if err != nil || expires.Before(time.Now().AddDate(0, 11, 0)) {
		t.Errorf("certificate expires %q", resp.CertificateExpires)
	}
	checkReport(t, resp)
	if up := resp.Report.DaemonUptimeSeconds; up < 3600 || up > 3660 {
		t.Errorf("the daemon has run for %ds, want an hour", up)
	}
}

func TestDescribeAnotherNodeAsksIt(t *testing.T) {
	a, b := newVotingServer(t, "a"), newVotingServer(t, "b")
	b.startedAt = time.Now().Add(-time.Hour) // so that the report is b's and not a's
	setVoterAddress(t, a, "b", serveNode(t, b))
	a.memberList.GetMemberByID("b").Hostname = "the-other-one"

	for _, name := range []string{"b", "the-other-one"} {
		resp := describe(t, a, name)
		if !resp.Success || resp.Member.NodeId != "b" {
			t.Fatalf("%q described %v (%s), want node b", name, resp.Member, resp.Message)
		}
		checkReport(t, resp)
		if resp.Report.DaemonUptimeSeconds < 3600 {
			t.Errorf("the report is not node b's: %v", resp.Report)
		}
	}
}

// olderNode does not know ReportNode, like any build from before it.
type olderNode struct{ rpc.UnimplementedServerServer }

// silentNode never answers.
type silentNode struct{ rpc.UnimplementedServerServer }

func (silentNode) ReportNode(ctx context.Context, _ *rpc.ReportNodeRequest) (*rpc.NodeReport, error) {
	<-ctx.Done()
	return nil, status.FromContextError(ctx.Err()).Err()
}

func TestDescribeANodeThatGivesNoReport(t *testing.T) {
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()

	stranger := newVotingServer(t, "b")
	stranger.config.Pulse.ClusterToken = "another-cluster"

	for _, tt := range []struct{ name, addr, want string }{
		{"older version", serveVoter(t, olderNode{}), "older version"},
		{"down", closed.Addr().String(), "could not be asked"},
		{"silent", serveVoter(t, silentNode{}), "did not answer within 5s"},
		{"of another cluster", serveNode(t, stranger), "invalid cluster credentials"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newVotingServer(t, "a")
			setVoterAddress(t, s, "b", tt.addr)
			s.config.Nodes["b"].Capacity = 3

			resp := describe(t, s, "b")
			if resp.Report != nil || !strings.Contains(resp.ReportError, tt.want) {
				t.Errorf("report %v, reason %q; want no report and %q", resp.Report, resp.ReportError, tt.want)
			}
			if !resp.Success || resp.Member.NodeId != "b" || resp.Capacity != 3 {
				t.Errorf("what the cluster knows of the node is missing: %v", resp)
			}
		})
	}
}

func TestDescribeRefusesWhatItCannotFind(t *testing.T) {
	s := newVotingServer(t, "a")
	if resp := describe(t, s, "nobody"); resp.Success || !strings.Contains(resp.Message, "nobody") {
		t.Errorf("described a node that does not exist: %v", resp)
	}

	s.config.Nodes = map[string]*config.Node{}
	if resp := describe(t, s, ""); resp.Success || resp.Message != "no cluster configured" {
		t.Errorf("described a node without a cluster: %v", resp)
	}
}

func TestReportNodeAnswersOnlyMembers(t *testing.T) {
	s := newVotingServer(t, "a")
	for _, tt := range []struct {
		id, token string
		want      codes.Code
	}{
		{"b", "vote-test-secret", codes.OK},
		{"b", "wrong", codes.PermissionDenied},
		{"b", "", codes.PermissionDenied},
		{"nobody", "vote-test-secret", codes.PermissionDenied},
		{"", "vote-test-secret", codes.PermissionDenied},
	} {
		report, err := s.ReportNode(context.Background(), &rpc.ReportNodeRequest{InitiatorId: tt.id, ClusterToken: tt.token})
		if status.Code(err) != tt.want || (err != nil && report != nil) {
			t.Errorf("id %q token %q: %v, %v; want %v", tt.id, tt.token, report, err, tt.want)
		}
	}
}

// Under required TLS the certificate says who asks, and a token does not make up for it.
func TestReportNodeOverTLS(t *testing.T) {
	s, strangerDir, strangerCfg := authorisationTestServer(t)
	c := dialAs(t, strangerDir, strangerCfg, serveWithAuthorisation(t, s))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ask := func(id string) error {
		_, err := c.Server().ReportNode(ctx, &rpc.ReportNodeRequest{InitiatorId: id, ClusterToken: s.config.Pulse.ClusterToken})
		return err
	}
	if err := ask(s.config.Pulse.LocalNode); status.Code(err) != codes.PermissionDenied {
		t.Errorf("a certificate the cluster does not name got %v", err)
	}

	joined := *s.config.Nodes[s.config.Pulse.LocalNode]
	joined.Hostname, joined.TLSCert = "stranger", strangerCfg.Nodes["uuid-stranger"].TLSCert
	s.Lock()
	s.config.Nodes["uuid-stranger"] = &joined
	s.Unlock()
	s.memberList.UpdateConfig(s.config)

	if err := ask("uuid-stranger"); err != nil {
		t.Errorf("a member was refused: %v", err)
	}
	if err := ask(s.config.Pulse.LocalNode); status.Code(err) != codes.PermissionDenied {
		t.Errorf("a member that says it is another one got %v", err)
	}
}

// A node that hangs must not hold up everything else for as long as it is waited for.
func TestDescribeDoesNotHoldTheLockWhileAsking(t *testing.T) {
	s := newVotingServer(t, "a")
	asked := make(chan struct{})
	setVoterAddress(t, s, "b", serveVoter(t, askedNode{asked: asked}))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.DescribeNode(ctx, &rpc.DescribeNodeRequest{NodeId: "b"})
	}()
	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("node b was not asked")
	}
	if !s.TryLock() {
		t.Error("the server is locked while another node is being asked")
	} else {
		s.Unlock()
	}
	cancel()
	<-done
}

type askedNode struct {
	rpc.UnimplementedServerServer
	asked chan struct{}
}

func (n askedNode) ReportNode(ctx context.Context, req *rpc.ReportNodeRequest) (*rpc.NodeReport, error) {
	close(n.asked)
	return silentNode{}.ReportNode(ctx, req)
}
