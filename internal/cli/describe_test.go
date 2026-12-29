package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	rpc "github.com/syleron/pulseha/rpc"
	"google.golang.org/protobuf/proto"
)

func describedNode() *rpc.DescribeNodeResponse {
	return &rpc.DescribeNodeResponse{
		Success: true,
		Member: &rpc.Member{
			Hostname: "lb-1", NodeId: "id-1", Ip: "10.0.0.1", Port: "9083",
			Status:    rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE,
			ActiveIps: []string{"10.1.0.1/24", "10.1.0.2/24"},
		},
		Mode:     "active-active",
		Capacity: 5,
		Interfaces: []*rpc.InterfaceGroups{
			{Iface: "eth1", Groups: []string{"mail", "web"}},
			{Iface: "eth0", Groups: []string{"admin"}},
		},
		CertificateExpires: "2028-12-28T12:00:00Z",
		Report: &rpc.NodeReport{
			Version: "9.9.9", Build: "abcdef0", DaemonUptimeSeconds: 90061,
			DaemonMemoryBytes: proto.Uint64(50 << 20),
			UptimeSeconds:     proto.Int64(59),
			CpuPercent:        proto.Float64(12.34), CpuCount: proto.Int32(4),
			Load:             &rpc.LoadAverage{One: 0.5, Five: 0.25, Fifteen: 0.1},
			MemoryTotalBytes: proto.Uint64(4 << 30), MemoryUsedBytes: proto.Uint64(1 << 30),
		},
	}
}

func printed(resp *rpc.DescribeNodeResponse) string {
	var out bytes.Buffer
	printDescription(&out, translateDescription(resp))
	return out.String()
}

func wantLines(t *testing.T, out string, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !strings.Contains(out, line+"\n") {
			t.Errorf("no line %q in:\n%s", line, out)
		}
	}
}

func TestDescribePrintsTheNodeAndItsReport(t *testing.T) {
	out := printed(describedNode())
	wantLines(t, out,
		"Node: lb-1",
		"Address: 10.0.0.1:9083",
		"  Status: Active",
		"  Maintenance: no",
		"  Last Response: N/A",
		"  Active IPs: 2 (limit 5)",
		"    - 10.1.0.2/24",
		"    - eth0: admin\n    - eth1: mail, web",
		"  TLS Certificate: until 2028-12-28 (PulseHA keeps trusting it after that)",
		"  Version: 9.9.9",
		"  Running For: 1d 1h1m1s",
		"  Memory: 50.0 MiB",
		"  CPU: 12.3% of 4 CPUs",
		"  Load: 0.50, 0.25, 0.10 (1, 5 and 15 minutes)",
		"  Memory: 1.0 GiB of 4.0 GiB (25%)",
		"  Uptime: 59s",
	)
}

func TestDescribePrintsANodeThatGaveNoReport(t *testing.T) {
	resp := describedNode()
	resp.Report, resp.ReportError = nil, "the node did not answer within 5s"
	resp.Member.Status = rpc.MemberStatusEnum_MEMBER_STATUS_UNKNOWN
	resp.Member.LastResponse = time.Now().Add(-time.Hour).Format(time.RFC3339)
	resp.Capacity, resp.Interfaces, resp.CertificateExpires = 0, nil, ""
	resp.Maintenance = true

	out := printed(resp)
	wantLines(t, out,
		"  Status: Unknown",
		"  Active IPs: 2 (no limit)",
		"  Groups: None",
		"  Maintenance: yes",
		"  TLS Certificate: None",
		"No report from the node itself: the node did not answer within 5s",
	)
	if !strings.Contains(out, "(1h0m") {
		t.Errorf("does not say how long the node has been gone:\n%s", out)
	}
	if strings.Contains(out, "Machine:") {
		t.Errorf("prints a machine nobody reported on:\n%s", out)
	}
}

// In active-passive only the Active knows what it holds, so "0" would be wrong
// for one that could not be asked.
func TestDescribeDoesNotSayAnUnaskedActiveHoldsNothing(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status rpc.MemberStatusEnum
		report *rpc.NodeReport
		print  string
		json   string
	}{
		{"active, not asked", rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE, nil, "N/A", `"active_ips":null`},
		{"down", rpc.MemberStatusEnum_MEMBER_STATUS_UNKNOWN, nil, "N/A", `"active_ips":null`},
		{"active, says none", rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE, &rpc.NodeReport{Held: &rpc.HeldAddresses{}}, "0", `"active_ips":[]`},
		{"active, could not read them", rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE, &rpc.NodeReport{}, "N/A", `"active_ips":null`},
		{"passive, not asked", rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE, nil, "0", `"active_ips":[]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := describedNode()
			resp.Mode, resp.Report = "active-passive", tt.report
			resp.Member.Status, resp.Member.ActiveIps = tt.status, nil
			wantLines(t, printed(resp), "  Active IPs: "+tt.print) // no limit: only active-active has one
			output, err := json.Marshal(translateDescription(resp))
			if err != nil || !strings.Contains(string(output), tt.json) {
				t.Errorf("want %s in %s (%v)", tt.json, output, err)
			}
		})
	}
}

// Zero would read as an idle machine.
func TestDescribeDoesNotShowAnUnreadValueAsZero(t *testing.T) {
	resp := describedNode()
	resp.Report = &rpc.NodeReport{Version: "9.9.9"}

	wantLines(t, printed(resp), "  CPU: N/A", "  Load: N/A", "  Memory: N/A", "  Uptime: N/A")

	output, err := json.Marshal(translateDescription(resp))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(output, &got); err != nil {
		t.Fatal(err)
	}
	report := got["report"].(map[string]any)
	for _, field := range []string{"cpu_percent", "load", "memory_used_bytes", "uptime_seconds"} {
		if value, there := report[field]; !there || value != nil {
			t.Errorf("%s is %v (present: %v), want null", field, value, there)
		}
	}
	if got["hostname"] != "lb-1" || got["status"] != "Active" {
		t.Errorf("the member's own fields are not at the top level: %s", output)
	}
}

func TestDescribeAWitness(t *testing.T) {
	resp := describedNode()
	resp.Member.Witness, resp.Member.WitnessTrusted = true, true
	resp.Member.Status = rpc.MemberStatusEnum_MEMBER_STATUS_WITNESS
	wantLines(t, printed(resp), "  Status: Witness", "  Witness: arbitrating")

	resp.Member.Status = rpc.MemberStatusEnum_MEMBER_STATUS_UNKNOWN
	if out := printed(resp); !strings.Contains(out, "  Witness: down") {
		t.Errorf("does not say that the Witness is down:\n%s", out)
	}
}
