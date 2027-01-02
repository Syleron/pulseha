package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/syleron/pulseha/internal/client"
	"github.com/syleron/pulseha/packages/utils"
	rpc "github.com/syleron/pulseha/rpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newNodeDescribeCmd() *cobra.Command {
	var nodeID string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "describe",
		Short: "Show one node in detail",
		Long: `Show what the cluster knows of a node, and the node's own report of its
PulseHA version, CPU, load, memory and uptime.
A node that does not answer is still described, without its own report.
Omit --node-id to describe the local node.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := client.New()
			if err != nil {
				return err
			}
			defer c.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			resp, err := c.CLI().DescribeNode(ctx, &rpc.DescribeNodeRequest{NodeId: nodeID})
			if status.Code(err) == codes.Unimplemented {
				return errors.New("the PulseHA daemon on this node is an older version than pulsectl and cannot describe nodes")
			}
			if err != nil {
				return fmt.Errorf("RPC error: %w", err)
			}
			if !resp.Success {
				return errors.New(resp.Message)
			}

			description := translateDescription(resp)
			if jsonOutput {
				output, err := json.MarshalIndent(description, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), string(output))
				return nil
			}
			printDescription(cmd.OutOrStdout(), description)
			return nil
		},
	}

	cmd.Flags().StringVar(&nodeID, "node-id", "", "Node ID (UUID) or hostname of the node to describe; defaults to local node if omitted")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output in JSON format")
	return cmd
}

// nodeDescription is the --json output. ActiveIPs is null when they are not known.
type nodeDescription struct {
	client.Member
	Mode        string              `json:"mode"`
	Maintenance bool                `json:"maintenance"`
	Capacity    int32               `json:"capacity"` // 0 is no limit
	Interfaces  map[string][]string `json:"interfaces"`
	// CertificateExpires is for information: PulseHA trusts the node whatever the date.
	CertificateExpires string `json:"certificate_expires,omitempty"`

	// Report is nil when the node gave none, and ReportError then says why.
	Report      *nodeReport `json:"report"`
	ReportError string      `json:"report_error,omitempty"`
}

// nodeReport is what the node says of itself. What it could not read is null.
type nodeReport struct {
	Version             string       `json:"version"`
	Build               string       `json:"build"`
	DaemonUptimeSeconds int64        `json:"daemon_uptime_seconds"`
	DaemonMemoryBytes   *uint64      `json:"daemon_memory_bytes"`
	UptimeSeconds       *int64       `json:"uptime_seconds"`
	CPUPercent          *float64     `json:"cpu_percent"`
	CPUCount            *int32       `json:"cpu_count"`
	Load                *loadAverage `json:"load"`
	MemoryTotalBytes    *uint64      `json:"memory_total_bytes"`
	MemoryUsedBytes     *uint64      `json:"memory_used_bytes"`
}

type loadAverage struct {
	One     float64 `json:"1m"`
	Five    float64 `json:"5m"`
	Fifteen float64 `json:"15m"`
}

func translateDescription(resp *rpc.DescribeNodeResponse) nodeDescription {
	d := nodeDescription{
		Member:             translateMember(resp.Member),
		Mode:               resp.Mode,
		Maintenance:        resp.Maintenance,
		Capacity:           resp.Capacity,
		Interfaces:         make(map[string][]string),
		CertificateExpires: resp.CertificateExpires,
		ReportError:        resp.ReportError,
	}
	if d.ActiveIPs == nil && !activeIPsUnknown(resp) {
		d.IPs, d.ActiveIPs = []string{}, []string{}
	}
	for _, on := range resp.Interfaces {
		d.Interfaces[on.Iface] = on.Groups
	}
	if r := resp.Report; r != nil {
		d.Report = &nodeReport{
			Version:             r.Version,
			Build:               r.Build,
			DaemonUptimeSeconds: r.DaemonUptimeSeconds,
			DaemonMemoryBytes:   r.DaemonMemoryBytes,
			UptimeSeconds:       r.UptimeSeconds,
			CPUPercent:          r.CpuPercent,
			CPUCount:            r.CpuCount,
			MemoryTotalBytes:    r.MemoryTotalBytes,
			MemoryUsedBytes:     r.MemoryUsedBytes,
		}
		if r.Load != nil {
			d.Report.Load = &loadAverage{One: r.Load.One, Five: r.Load.Five, Fifteen: r.Load.Fifteen}
		}
	}
	return d
}

// activeIPsUnknown reports whether no addresses means that nobody could say. In
// active-passive a node does not know what the Active holds; the Active has to say.
func activeIPsUnknown(resp *rpc.DescribeNodeResponse) bool {
	if resp.Report.GetHeld() != nil || len(resp.Member.ActiveIps) > 0 {
		return false
	}
	switch resp.Member.Status {
	case rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE, rpc.MemberStatusEnum_MEMBER_STATUS_UNKNOWN:
		return true
	}
	return false
}

func printDescription(w io.Writer, d nodeDescription) {
	fmt.Fprintf(w, "\nNode: %s\n", d.Hostname)
	fmt.Fprintf(w, "Node ID: %s\n", d.NodeID)
	fmt.Fprintf(w, "Address: %s:%s\n", utils.FormatIPv6(d.IP), d.Port)

	fmt.Fprintf(w, "\nCluster:\n")
	fmt.Fprintf(w, "  Mode: %s\n", d.Mode)
	fmt.Fprintf(w, "  Status: %s\n", d.Status)
	if d.Witness {
		fmt.Fprintf(w, "  %s\n", witnessLine(d.Member, nil))
	}
	fmt.Fprintf(w, "  Maintenance: %s\n", yesNo(d.Maintenance))
	// Also for a node that is down, where status leaves it out: how long it has
	// been gone is what one describes such a node for.
	last := "N/A"
	if d.LastResponse != "" {
		last = formatLastResponse(d.LastResponse)
	}
	fmt.Fprintf(w, "  Last Response: %s\n", last)
	held := "N/A"
	if d.ActiveIPs != nil {
		held = fmt.Sprint(len(d.ActiveIPs))
	}
	// Only active-active places addresses by it.
	if d.Mode == "active-active" {
		limit := "no limit"
		if d.Capacity > 0 {
			limit = fmt.Sprintf("limit %d", d.Capacity)
		}
		held += " (" + limit + ")"
	}
	fmt.Fprintf(w, "  Active IPs: %s\n", held)
	for _, ip := range d.ActiveIPs {
		fmt.Fprintf(w, "    - %s\n", ip)
	}
	if len(d.Interfaces) == 0 {
		fmt.Fprintf(w, "  Groups: None\n")
	} else {
		fmt.Fprintf(w, "  Groups:\n")
		ifaces := make([]string, 0, len(d.Interfaces))
		for iface := range d.Interfaces {
			ifaces = append(ifaces, iface)
		}
		slices.Sort(ifaces)
		for _, iface := range ifaces {
			fmt.Fprintf(w, "    - %s: %s\n", iface, strings.Join(d.Interfaces[iface], ", "))
		}
	}
	fmt.Fprintf(w, "  TLS Certificate: %s\n", certificateLine(d.CertificateExpires))

	if d.Report == nil {
		fmt.Fprintf(w, "\nNo report from the node itself: %s\n", d.ReportError)
		return
	}
	r := d.Report
	fmt.Fprintf(w, "\nPulseHA:\n")
	fmt.Fprintf(w, "  Version: %s\n", r.Version)
	fmt.Fprintf(w, "  Build: %s\n", r.Build)
	fmt.Fprintf(w, "  Running For: %s\n", formatSeconds(&r.DaemonUptimeSeconds))
	fmt.Fprintf(w, "  Memory: %s\n", formatBytes(r.DaemonMemoryBytes))

	fmt.Fprintf(w, "\nMachine:\n")
	fmt.Fprintf(w, "  CPU: %s\n", cpuLine(r))
	if r.Load == nil {
		fmt.Fprintf(w, "  Load: N/A\n")
	} else {
		fmt.Fprintf(w, "  Load: %.2f, %.2f, %.2f (1, 5 and 15 minutes)\n", r.Load.One, r.Load.Five, r.Load.Fifteen)
	}
	fmt.Fprintf(w, "  Memory: %s\n", memoryLine(r))
	fmt.Fprintf(w, "  Uptime: %s\n", formatSeconds(r.UptimeSeconds))
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func certificateLine(expires string) string {
	t, err := time.Parse(time.RFC3339, expires)
	if err != nil {
		return "None"
	}
	return fmt.Sprintf("until %s (PulseHA keeps trusting it after that)", t.Local().Format("2006-01-02"))
}

func cpuLine(r *nodeReport) string {
	if r.CPUPercent == nil || r.CPUCount == nil {
		return "N/A"
	}
	plural := "s"
	if *r.CPUCount == 1 {
		plural = ""
	}
	return fmt.Sprintf("%.1f%% of %d CPU%s", *r.CPUPercent, *r.CPUCount, plural)
}

func memoryLine(r *nodeReport) string {
	if r.MemoryUsedBytes == nil || r.MemoryTotalBytes == nil || *r.MemoryTotalBytes == 0 {
		return "N/A"
	}
	return fmt.Sprintf("%s of %s (%.0f%%)", formatBytes(r.MemoryUsedBytes), formatBytes(r.MemoryTotalBytes),
		100*float64(*r.MemoryUsedBytes)/float64(*r.MemoryTotalBytes))
}

func formatBytes(b *uint64) string {
	if b == nil {
		return "N/A"
	}
	if *b >= 1<<30 {
		return fmt.Sprintf("%.1f GiB", float64(*b)/(1<<30))
	}
	return fmt.Sprintf("%.1f MiB", float64(*b)/(1<<20))
}

func formatSeconds(seconds *int64) string {
	if seconds == nil {
		return "N/A"
	}
	d := time.Duration(*seconds) * time.Second
	if days := d / (24 * time.Hour); days > 0 {
		return fmt.Sprintf("%dd %s", days, d%(24*time.Hour))
	}
	return d.String()
}
