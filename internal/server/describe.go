package server

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/syleron/pulseha/internal/client"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/osStat/cpu"
	"github.com/syleron/pulseha/packages/osStat/load"
	"github.com/syleron/pulseha/packages/osStat/memory"
	"github.com/syleron/pulseha/packages/osStat/uptime"
	"github.com/syleron/pulseha/packages/utils"
	rpc "github.com/syleron/pulseha/rpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

const (
	// cpuSample is how long a node watches its CPUs for a report.
	cpuSample = 500 * time.Millisecond
	// nodeReportTimeout is how long another node has to send its report, which
	// includes cpuSample.
	nodeReportTimeout = 5 * time.Second
)

// DescribeNode implements CLI.DescribeNode. What this node knows of the target is
// answered in any case: a node that does not answer is one worth describing.
//
// Only for pulsectl on this node. The CLI service is on the cluster listener too,
// where a cluster without TLS would give anyone the report that ReportNode gives
// only to members.
func (s *Server) DescribeNode(ctx context.Context, req *rpc.DescribeNodeRequest) (*rpc.DescribeNodeResponse, error) {
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil && p.Addr.Network() != "unix" {
		return nil, status.Error(codes.PermissionDenied, "a node is described only on the node that is asked, not over the network")
	}
	resp, target := s.describeFromConfig(req.NodeId)
	if !resp.Success {
		return resp, nil
	}

	// Without the server lock, because this takes up to nodeReportTimeout.
	report, err := s.reportOf(ctx, target)
	if err != nil {
		resp.ReportError = err.Error()
	}
	if report != nil {
		resp.Report = report
		if report.Held != nil {
			resp.Member.ActiveIps = report.Held.Ips
		}
	}
	return resp, nil
}

// reportTarget is who to ask for a report, and as whom.
type reportTarget struct {
	local             bool
	ip, port          string
	initiator, secret string
}

// describeFromConfig answers with what this node knows of the node named by
// identifier, a UUID or hostname; empty is this node.
func (s *Server) describeFromConfig(identifier string) (*rpc.DescribeNodeResponse, reportTarget) {
	s.RLock()
	defer s.RUnlock()

	refuse := func(message string) (*rpc.DescribeNodeResponse, reportTarget) {
		return &rpc.DescribeNodeResponse{Message: message}, reportTarget{}
	}
	if !s.config.ClusterCheck() {
		return refuse("no cluster configured")
	}
	localID, err := s.config.GetLocalNodeUUID()
	if err != nil {
		return refuse("failed to resolve local node: " + err.Error())
	}

	id := identifier
	if id == "" {
		id = localID
	}
	if s.config.Nodes[id] == nil {
		if member := s.memberList.GetMemberByIdentifier(id); member != nil {
			id = member.ID
		}
	}
	node := s.config.Nodes[id]
	if node == nil {
		return refuse(fmt.Sprintf("node %s not found in config", identifier))
	}

	described := &rpc.Member{Hostname: node.Hostname, NodeId: id, Ip: node.IP, Port: node.Port}
	s.describeWitnessLocked(described)
	if member := s.memberList.GetMemberByID(id); member != nil {
		described = s.describeMemberLocked(member, s.config.Pulse.Mode == "active-active")
	}
	return &rpc.DescribeNodeResponse{
		Success:            true,
		Member:             described,
		Mode:               s.config.Pulse.Mode,
		Maintenance:        node.Maintenance,
		Capacity:           int32(node.Capacity),
		Interfaces:         interfaceGroups(node),
		CertificateExpires: certificateExpiry(node.TLSCert),
	}, reportTarget{
		local: id == localID, ip: node.IP, port: node.Port,
		initiator: localID, secret: s.config.Pulse.ClusterToken,
	}
}

// interfaceGroups is node's group assignments, sorted by interface.
func interfaceGroups(node *config.Node) []*rpc.InterfaceGroups {
	var on []*rpc.InterfaceGroups
	for iface, groups := range node.IPGroups {
		if len(groups) > 0 {
			on = append(on, &rpc.InterfaceGroups{Iface: iface, Groups: slices.Sorted(slices.Values(groups))})
		}
	}
	slices.SortFunc(on, func(a, b *rpc.InterfaceGroups) int { return strings.Compare(a.Iface, b.Iface) })
	return on
}

// certificateExpiry is when the certificate in the config ends, "" if there is
// none that can be read.
func certificateExpiry(pemCert string) string {
	block, _ := pem.Decode([]byte(pemCert))
	if block == nil {
		return ""
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return ""
	}
	return cert.NotAfter.Format(time.RFC3339)
}

// reportOf returns target's own report. The error is worded for the operator.
func (s *Server) reportOf(ctx context.Context, target reportTarget) (*rpc.NodeReport, error) {
	if target.local {
		return s.ownReport(ctx), nil
	}
	ctx, cancel := context.WithTimeout(ctx, nodeReportTimeout)
	defer cancel()

	c, err := client.New()
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if err := s.dialPeer(c, target.ip, target.port); err != nil {
		return nil, err
	}
	report, err := c.Server().ReportNode(ctx, &rpc.ReportNodeRequest{
		InitiatorId: target.initiator, ClusterToken: target.secret,
	})
	switch status.Code(err) {
	case codes.OK:
		return report, nil
	case codes.Unimplemented:
		return nil, fmt.Errorf("the node runs an older version of PulseHA, which cannot report this")
	case codes.DeadlineExceeded:
		return nil, fmt.Errorf("the node did not answer within %s", nodeReportTimeout)
	default:
		return nil, fmt.Errorf("the node could not be asked: %s", status.Convert(err).Message())
	}
}

// ReportNode answers a member that describes this node.
func (s *Server) ReportNode(ctx context.Context, req *rpc.ReportNodeRequest) (*rpc.NodeReport, error) {
	cfg, err := s.voteConfig()
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	if err := verifyMember(ctx, cfg, req.InitiatorId, req.ClusterToken); err != nil {
		return nil, err
	}
	return s.ownReport(ctx), nil
}

// ownReport is this node's report. It takes cpuSample, so not with a lock held.
func (s *Server) ownReport(ctx context.Context) *rpc.NodeReport {
	report := &rpc.NodeReport{
		Version:             utils.Version,
		Build:               utils.Build,
		DaemonUptimeSeconds: int64(time.Since(s.startedAt).Seconds()),
	}
	unread := func(what string, err error) {
		s.logger.Debug("Left out of this node's report", "value", what, "error", err)
	}

	if held, err := s.heldFloatingIPs(); err != nil {
		unread("held addresses", err)
	} else {
		report.Held = &rpc.HeldAddresses{Ips: held}
	}
	if percent, count, err := cpu.Usage(ctx, cpuSample); err != nil {
		unread("cpu", err)
	} else {
		cpus := int32(count)
		report.CpuPercent, report.CpuCount = &percent, &cpus
	}
	if avg, err := load.Get(); err != nil {
		unread("load", err)
	} else {
		report.Load = &rpc.LoadAverage{One: avg.One, Five: avg.Five, Fifteen: avg.Fifteen}
	}
	if mem, err := memory.Get(); err != nil {
		unread("memory", err)
	} else {
		report.MemoryTotalBytes, report.MemoryUsedBytes = &mem.Total, &mem.Used
	}
	if resident, err := memory.OfThisProcess(); err != nil {
		unread("daemon memory", err)
	} else {
		report.DaemonMemoryBytes = &resident
	}
	if up, err := uptime.Get(); err != nil {
		unread("uptime", err)
	} else {
		seconds := int64(up.Seconds())
		report.UptimeSeconds = &seconds
	}
	return report
}

// heldFloatingIPs is which of the cluster's floating IPs are on this node's
// interfaces, sorted.
func (s *Server) heldFloatingIPs() ([]string, error) {
	cfg, err := s.voteConfig()
	if err != nil {
		return nil, err
	}
	lookup, err := s.localAddresses()
	if err != nil {
		return nil, err
	}
	var held []string
	for _, ips := range cfg.Groups {
		for _, ip := range ips {
			address, _, _ := strings.Cut(ip, "/")
			if on, _, err := lookup(address); err != nil {
				return nil, err
			} else if on {
				held = append(held, ip)
			}
		}
	}
	slices.Sort(held)
	return slices.Compact(held), nil
}
