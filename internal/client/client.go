package client

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	log "github.com/charmbracelet/log"
	"github.com/google/uuid"
	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/utils"
	"github.com/syleron/pulseha/rpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type Client struct {
	Connection *grpc.ClientConn
	server     rpc.ServerClient
	cliClient  rpc.CLIClient
	intercept  grpc.UnaryClientInterceptor
}

// ProtoFunction represents available RPC functions
type ProtoFunction int

const (
	SendConfigSync ProtoFunction = 1 + iota
	SendJoin
	SendLeave
	SendMakePassive
	SendBringUpIP
	SendBringDownIP
	SendHealthCheck
	SendPromote
	SendLogs
	SendRemove
	SendCreateGroup
	SendAddIPToGroup
	SendRemoveIPFromGroup
	SendAssignGroupToNode
	SendUnassignGroupFromNode
	SendDeleteGroup
	SendListGroups
	SendCreateCluster
	SendToken
	SendReadConfig
	SendSetMaintenance
)

var protoFunctions = []string{
	"ConfigSync",
	"Join",
	"Leave",
	"MakePassive",
	"BringUpIP",
	"BringDownIP",
	"HealthCheck",
	"Promote",
	"Logs",
	"Remove",
	"CreateGroup",
	"AddIPToGroup",
	"RemoveIPFromGroup",
	"AssignGroupToNode",
	"UnassignGroupFromNode",
	"DeleteGroup",
	"ListGroups",
	"CreateCluster",
	"Token",
	"ReadConfig",
	"SetMaintenance",
}

func (p ProtoFunction) String() string {
	return protoFunctions[p-1]
}

// New creates a new client connected to the daemon's CLI Unix socket.
func New() (*Client, error) {
	conn, err := grpc.NewClient(
		"unix://"+config.CLI_SOCKET_PATH,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(explainCLIErrors(config.CLI_SOCKET_PATH)),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to CLI socket %s: %v", config.CLI_SOCKET_PATH, err)
	}

	return &Client{
		Connection: conn,
		server:     rpc.NewServerClient(conn),
		cliClient:  rpc.NewCLIClient(conn),
	}, nil
}

// GetProtoFuncList defines the available RPC commands
func (c *Client) GetProtoFuncList() map[string]interface{} {
	return map[string]interface{}{
		"ConfigSync": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.server.ConfigSync(ctx, data.(*rpc.ConfigSyncRequest))
		},
		"Join": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.cliClient.Join(ctx, data.(*rpc.JoinRequest))
		},
		"Leave": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.cliClient.Leave(ctx, data.(*rpc.LeaveRequest))
		},
		"MakePassive": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.server.MakePassive(ctx, data.(*rpc.MakePassiveRequest))
		},
		"BringUpIP": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.server.BringUpIP(ctx, data.(*rpc.UpIpRequest))
		},
		"BringDownIP": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.server.BringDownIP(ctx, data.(*rpc.DownIpRequest))
		},
		"HealthCheck": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.server.HealthCheck(ctx, data.(*rpc.HealthCheckRequest))
		},
		"Promote": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.cliClient.Promote(ctx, data.(*rpc.PromoteRequest))
		},
		"Logs": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.server.Logs(ctx, data.(*rpc.LogsRequest))
		},
		"Remove": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.server.Remove(ctx, data.(*rpc.RemoveRequest))
		},
		"CreateGroup": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.cliClient.CreateGroup(ctx, data.(*rpc.CreateGroupRequest))
		},
		"AddIPToGroup": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.cliClient.AddIPToGroup(ctx, data.(*rpc.AddIPToGroupRequest))
		},
		"RemoveIPFromGroup": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.cliClient.RemoveIPFromGroup(ctx, data.(*rpc.RemoveIPFromGroupRequest))
		},
		"AssignGroupToNode": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.cliClient.AssignGroupToNode(ctx, data.(*rpc.AssignGroupRequest))
		},
		"UnassignGroupFromNode": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.cliClient.UnassignGroupFromNode(ctx, data.(*rpc.UnassignGroupRequest))
		},
		"DeleteGroup": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.cliClient.DeleteGroup(ctx, data.(*rpc.DeleteGroupRequest))
		},
		"ListGroups": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.cliClient.ListGroups(ctx, data.(*rpc.ListGroupsRequest))
		},
		"CreateCluster": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.cliClient.CreateCluster(ctx, data.(*rpc.CreateClusterRequest))
		},
		"Token": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.cliClient.Token(ctx, data.(*rpc.TokenRequest))
		},
		"ReadConfig": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.cliClient.ReadConfig(ctx, data.(*rpc.ReadConfigRequest))
		},
		"SetMaintenance": func(ctx context.Context, data interface{}) (interface{}, error) {
			return c.cliClient.SetMaintenance(ctx, data.(*rpc.SetMaintenanceRequest))
		},
	}
}

// Connect creates a new client connection, over TLS when the caller supplies a
// configuration and in clear when it does not.
//
// The caller decides, and passes the decision rather than a flag, because the
// only place that can build cluster credentials is the one holding the cluster
// config -- this package has no idea which certificates a cluster trusts. Nil is
// plaintext, which is every cluster that has not been flipped to `tls_mode:
// required` (ADR-0005).
//
// What was here before took a `tlsEnabled bool` and built the configuration
// itself, from a CA on disk that nothing distributed, with InsecureSkipVerify
// set -- so `true` could not work and all 17 call sites passed `false` (#111).
// It also looked for its files at `CertDir+"pulseha.crt"`, which with no
// separator is not a path any file has ever been written to: proof that the
// branch had never once run.
func (c *Client) Connect(ip string, port string, tlsConfig *tls.Config) error {
	var err error
	ip = utils.FormatIPv6(ip)
	previousConn := c.Connection

	creds := insecure.NewCredentials()
	if tlsConfig != nil {
		creds = credentials.NewTLS(tlsConfig)
	}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(creds)}
	if c.intercept != nil {
		opts = append(opts, grpc.WithUnaryInterceptor(c.intercept))
	}
	c.Connection, err = grpc.NewClient(ip+":"+port, opts...)
	if err != nil {
		log.Error("GRPC client connection error", "error", err)
		return fmt.Errorf("could not connect to host: %v", err)
	}

	// Close previous connection after successfully dialing new target to avoid leaking sockets.
	if previousConn != nil {
		previousConn.Close()
	}

	c.server = rpc.NewServerClient(c.Connection)
	c.cliClient = rpc.NewCLIClient(c.Connection)
	// This package's logger is charmbracelet's default one, which nothing calls
	// SetLevel on, so this line cannot reach the journal at any logging_level.
	// Deliberately not the place to record whether a dial was encrypted -- see
	// Server.dialPeer, which has the daemon's logger (#61).
	log.Debug("Client:Connect() Connection made", "address", ip+":"+port)
	return nil
}

// Intercept puts i around every call on the connections Connect makes from now on.
func (c *Client) Intercept(i grpc.UnaryClientInterceptor) { c.intercept = i }

// Close terminates the client connection
func (c *Client) Close() {
	log.Debug("Client:Close() Connection closed")
	if c.Connection != nil {
		c.Connection.Close()
	}
}

// Send sends an RPC command over the client connection
func (c *Client) Send(funcName ProtoFunction, data interface{}) (interface{}, error) {
	log.Debug("Client:Send() Sending", "function", funcName.String())
	funcList := c.GetProtoFuncList()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return funcList[funcName.String()].(func(context.Context, interface{}) (interface{}, error))(
		ctx, data,
	)
}

// Add this method to expose the server client
func (c *Client) Server() rpc.ServerClient {
	return c.server
}

// Add this method to expose the CLI client
func (c *Client) CLI() rpc.CLIClient {
	return c.cliClient
}

// ClusterStatus represents the current state of the cluster
type ClusterStatus struct {
	Members       []Member    `json:"members"`
	Groups        []GroupInfo `json:"groups"`
	Mode          string      `json:"mode"`
	ClusterHealth string      `json:"cluster_health"`
}

type Member struct {
	Hostname     string   `json:"hostname"`
	NodeID       string   `json:"node_id"`
	IP           string   `json:"ip"`
	Port         string   `json:"port"`
	Status       string   `json:"status"`
	IPs          []string `json:"ips"`
	ActiveIPs    []string `json:"active_ips"`
	LastResponse string   `json:"last_response"`
	Latency      string   `json:"latency"`
	// Witness is the member's role, not its status: a Witness that is down
	// reports Status "Unknown" and still has this set.
	Witness bool `json:"witness,omitempty"`
	// WitnessAddress is where the member is reached on the Witness path; empty
	// when it is reached on its bind address.
	WitnessAddress string `json:"witness_address,omitempty"`
	// WitnessTrusted, on the Witness, is whether every leg of the Witness path is
	// verified TLS. False is "configured but not trusted": it arbitrates nothing.
	WitnessTrusted bool `json:"witness_trusted,omitempty"`
}

// GroupInfo represents a floating IP group
type GroupInfo struct {
	Name        string            `json:"name"`
	IPs         []string          `json:"ips"`
	Assignments []GroupAssignment `json:"assignments"`
}

// GroupAssignment represents a group assignment to a node interface
type GroupAssignment struct {
	NodeID    string `json:"node_id"`
	Interface string `json:"interface"`
}

// CreateCluster initializes a new cluster
func (c *Client) CreateCluster(bindIP, bindPort, mode string) error {
	r, err := c.Send(
		SendCreateCluster,
		&rpc.CreateClusterRequest{
			BindIp:   bindIP,
			BindPort: bindPort,
			Mode:     mode,
		},
	)
	if err != nil {
		return err
	}
	response := r.(*rpc.CreateClusterResponse)
	if !response.Success {
		return errors.New(response.Message)
	}
	fmt.Println(response.Message)
	return nil
}

// Token gets the current cluster token or generates a new one
func (c *Client) Token(regenerate bool) (*rpc.TokenResponse, error) {
	r, err := c.Send(
		SendToken,
		&rpc.TokenRequest{
			Regenerate: regenerate,
		},
	)
	if err != nil {
		return nil, err
	}
	response := r.(*rpc.TokenResponse)
	return response, nil
}

// JoinCluster joins an existing cluster
func (c *Client) JoinCluster(address, token, bindIP, bindPort string) error {
	return c.JoinClusterWithNodeID(address, token, bindIP, bindPort, "")
}

// JoinClusterWithNodeID allows specifying a custom node ID
func (c *Client) JoinClusterWithNodeID(address, token, bindIP, bindPort, customNodeID string) error {
	return c.JoinClusterAs(address, token, bindIP, bindPort, customNodeID, false)
}

// JoinClusterAs is JoinClusterWithNodeID with the role to join in. witness joins
// this node as the cluster's Witness, which is fixed for as long as it stays in
// the cluster.
func (c *Client) JoinClusterAs(address, token, bindIP, bindPort, customNodeID string, witness bool) error {
	// Split address into host and port if port is specified
	host, port := address, "8080"
	if strings.Contains(address, ":") {
		parts := strings.Split(address, ":")
		if len(parts) == 2 {
			host = parts[0]
			port = parts[1]
		}
	}

	// Get local hostname
	hostname, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("failed to get hostname: %v", err)
	}
	_ = hostname // server validates/records

	// Determine node ID (server expects a node_id); generate if not provided
	nodeID := customNodeID
	if nodeID == "" {
		nodeID = uuid.New().String()
	}

	// No default here. The daemon defaults an omitted bind port to the port the
	// cluster was reached on, which it knows and this does not -- filling in 8080
	// first shadowed that entirely, so `--address host:9083` with no --bind-port
	// produced a node listening on a port the appliance firewall does not open
	// (#114). A default applied by the layer that cannot know the right answer is
	// the same mistake as #110's, one flow over.

	// Ask local daemon to initiate join with target via dedicated RPC
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	respJoin, err := c.CLI().InitiateJoin(ctx, &rpc.InitiateJoinRequest{
		TargetHost: host,
		TargetPort: port,
		Token:      token,
		BindIp:     bindIP,
		BindPort:   bindPort,
		NodeId:     nodeID,
		Witness:    witness,
	})
	if err != nil {
		return fmt.Errorf("join initiate failed: %v", err)
	}
	if respJoin != nil && !respJoin.Success {
		if respJoin.Message != "" {
			return errors.New(respJoin.Message)
		}
		return fmt.Errorf("join initiate failed")
	}

	// Bounded synchronous confirmation: wait up to 20s for the node to appear locally; also confirm via remote if needed
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
		resp, sErr := c.CLI().Status(ctx2, &rpc.StatusRequest{})
		cancel2()
		if sErr == nil && resp != nil {
			for _, m := range resp.Members {
				if m.NodeId == nodeID {
					fmt.Printf("Successfully joined cluster: %s (%s:%s) [id=%s]\n", m.Hostname, utils.FormatIPv6(m.Ip),
						m.Port, m.NodeId)
					printJoinedInMaintenance(m)
					return nil
				}
			}
		}
		// If local daemon hasn't reflected yet, confirm membership directly from the target node
		ctx3, cancel3 := context.WithTimeout(context.Background(), 2*time.Second)
		remoteConn, dErr := grpc.Dial(host+":"+port, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if dErr == nil {
			defer remoteConn.Close()
			remoteCLI := rpc.NewCLIClient(remoteConn)
			rResp, rErr := remoteCLI.Status(ctx3, &rpc.StatusRequest{})
			if rErr == nil && rResp != nil {
				for _, m := range rResp.Members {
					if m.NodeId == nodeID {
						fmt.Printf("Joined cluster (confirmed by %s); local daemon will reflect shortly. Node ID: %s\n",
							host, nodeID)
						printJoinedInMaintenance(m)
						cancel3()
						return nil
					}
				}
			}
		}
		cancel3()
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("join did not complete within 20s; run 'pulsectl status' or check pulseha logs")
}

// LeaveCluster removes this node from the cluster
func (c *Client) LeaveCluster() error {
	// Empty NodeId indicates local node; server will resolve and handle
	_, err := c.CLI().Leave(context.Background(), &rpc.LeaveRequest{})
	if err != nil {
		return err
	}
	return nil
}

// GetClusterStatus returns the current cluster status
func (c *Client) GetClusterStatus() (*ClusterStatus, error) {
	resp, err := c.CLI().Status(context.Background(), &rpc.StatusRequest{})
	if err != nil {
		return nil, err
	}

	status := &ClusterStatus{
		Members: make([]Member, len(resp.Members)),
		Groups:  make([]GroupInfo, 0),
		Mode:    "active-passive",
	}

	for i, m := range resp.Members {
		// Map enum to string
		statusStr := "Unknown"
		switch m.Status {
		case rpc.MemberStatusEnum_MEMBER_STATUS_ACTIVE:
			statusStr = "Active"
		case rpc.MemberStatusEnum_MEMBER_STATUS_PASSIVE:
			statusStr = "Passive"
		case rpc.MemberStatusEnum_MEMBER_STATUS_MAINTENANCE:
			statusStr = "Maintenance"
		case rpc.MemberStatusEnum_MEMBER_STATUS_STANDBY:
			statusStr = "Standby"
		case rpc.MemberStatusEnum_MEMBER_STATUS_WITNESS:
			statusStr = "Witness"
		case rpc.MemberStatusEnum_MEMBER_STATUS_UNKNOWN:
			statusStr = "Unknown"
		}
		status.Members[i] = Member{
			Hostname:     m.Hostname,
			Status:       statusStr,
			IPs:          m.ActiveIps,
			ActiveIPs:    m.ActiveIps,
			LastResponse: m.LastResponse,
			Latency:      m.Latency,
			IP:           m.Ip,
			Port:         m.Port,
			Witness:      m.Witness,

			WitnessAddress: m.WitnessAddress,
			WitnessTrusted: m.WitnessTrusted,
		}

		// Log the latency for debugging
		log.Debug("Member latency from RPC", "hostname", m.Hostname, "latency", m.Latency)
	}

	// Populate groups from server response (authoritative)
	for _, g := range resp.Groups {
		group := GroupInfo{
			Name:        g.Name,
			IPs:         g.Ips,
			Assignments: make([]GroupAssignment, 0, len(g.Assignments)),
		}
		for _, a := range g.Assignments {
			group.Assignments = append(group.Assignments, GroupAssignment{NodeID: a.NodeId, Interface: a.Interface})
		}
		status.Groups = append(status.Groups, group)
	}

	return status, nil
}

// CreateGroup creates a new IP group
func (c *Client) CreateGroup(name string) error {
	r, err := c.Send(
		SendCreateGroup,
		&rpc.CreateGroupRequest{
			Name: name,
		},
	)
	if err != nil {
		return err
	}
	response := r.(*rpc.CreateGroupResponse)
	if !response.Success {
		return errors.New(response.Message)
	}
	fmt.Println(response.Message)
	return nil
}

// PromoteNode promotes a node to active state
func (c *Client) PromoteNode(hostname string, ips []string) error {
	// Resolve node_id via authoritative Status RPC rather than local file
	resp, err := c.CLI().Status(context.Background(), &rpc.StatusRequest{})
	if err != nil {
		return fmt.Errorf("failed to get cluster status: %v", err)
	}
	var nodeID string
	for _, m := range resp.Members {
		if m.Hostname == hostname {
			nodeID = m.NodeId
			break
		}
	}
	if nodeID == "" {
		return fmt.Errorf("failed to resolve node_id for hostname %s", hostname)
	}
	_, err = c.CLI().Promote(context.Background(), &rpc.PromoteRequest{
		NodeId: nodeID,
		Ips:    ips,
	})
	return err
}

// GetConfig returns the daemon's live configuration via gRPC.
func (c *Client) GetConfig() (*config.Config, error) {
	r, err := c.Send(SendReadConfig, &rpc.ReadConfigRequest{})
	if err != nil {
		return nil, fmt.Errorf("failed to read config: %v", err)
	}
	resp := r.(*rpc.ReadConfigResponse)
	if !resp.Success {
		return nil, fmt.Errorf("failed to read config: %s", resp.Message)
	}
	var cfg config.Config
	if err := json.Unmarshal(resp.Config, &cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %v", err)
	}
	return &cfg, nil
}

// SetClusterMode changes the cluster operation mode
func (c *Client) SetClusterMode(mode string) error {
	resp, err := c.CLI().SetMode(context.Background(), &rpc.SetModeRequest{Mode: mode})
	if err != nil {
		return fmt.Errorf("failed to set cluster mode: %v", err)
	}
	if !resp.Success {
		return fmt.Errorf("failed to set cluster mode: %s", resp.Message)
	}
	return nil
}

// AddIPToGroup adds an IP to a group. With verifyUnused the daemon refuses an
// address another host on the segment already answers for.
func (c *Client) AddIPToGroup(groupName, ip string, verifyUnused bool) error {
	r, err := c.Send(
		SendAddIPToGroup,
		&rpc.AddIPToGroupRequest{
			GroupName:    groupName,
			Ip:           ip,
			VerifyUnused: verifyUnused,
		},
	)
	if err != nil {
		return err
	}
	response := r.(*rpc.AddIPToGroupResponse)

	// Display any warnings
	for _, warning := range response.Warnings {
		fmt.Printf("Warning: %s\n", warning)
	}

	if !response.Success {
		return errors.New(response.Message)
	}
	fmt.Println(response.Message)
	return nil
}

// RemoveIPFromGroup removes an IP from a group
func (c *Client) RemoveIPFromGroup(groupName, ip string) error {
	r, err := c.Send(
		SendRemoveIPFromGroup,
		&rpc.RemoveIPFromGroupRequest{
			GroupName: groupName,
			Ip:        ip,
		},
	)
	if err != nil {
		return err
	}
	response := r.(*rpc.RemoveIPFromGroupResponse)

	// Display any warnings
	for _, warning := range response.Warnings {
		fmt.Printf("Warning: %s\n", warning)
	}

	if !response.Success {
		return errors.New(response.Message)
	}
	fmt.Println(response.Message)
	return nil
}

// AssignGroupToNode assigns a group to a node's interface
func (c *Client) AssignGroupToNode(groupName, nodeID, iface string) error {
	r, err := c.Send(
		SendAssignGroupToNode,
		&rpc.AssignGroupRequest{
			GroupName: groupName,
			NodeId:    nodeID,
			Interface: iface,
		},
	)
	if err != nil {
		return err
	}
	response := r.(*rpc.AssignGroupResponse)
	if !response.Success {
		return errors.New(response.Message)
	}
	fmt.Println(response.Message)
	return nil
}

// ListGroups lists all IP groups
func (c *Client) ListGroups(jsonOutput bool) (string, []*rpc.GroupInfo, error) {
	r, err := c.Send(
		SendListGroups,
		&rpc.ListGroupsRequest{
			JsonOutput: jsonOutput,
		},
	)
	if err != nil {
		return "", nil, err
	}
	response := r.(*rpc.ListGroupsResponse)
	if !response.Success {
		return "", nil, errors.New(response.Message)
	}
	return response.JsonData, response.Groups, nil
}

// UnassignGroupFromNode removes a group assignment from a node's interface
func (c *Client) UnassignGroupFromNode(groupName, nodeID, iface string) error {
	resp, err := c.CLI().UnassignGroupFromNode(context.Background(), &rpc.UnassignGroupRequest{
		GroupName: groupName,
		NodeId:    nodeID,
		Interface: iface,
	})
	if err != nil {
		return err
	}

	// The response was discarded whole until #107 — warnings and Success alike —
	// so every refusal this handler can return reached the operator as rc=0 and no
	// output: a group that does not exist, a node_id that does not, a config that
	// could not be saved. Same shape as the defect underneath it, at the last
	// layer that could have reported it.
	for _, w := range resp.Warnings {
		fmt.Printf("Warning: %s\n", w)
	}

	if !resp.Success {
		return errors.New(resp.Message)
	}
	fmt.Println(resp.Message)
	return nil
}

// DeleteGroup removes a group and optionally its assignments
func (c *Client) DeleteGroup(groupName string, force bool) error {
	resp, err := c.CLI().DeleteGroup(context.Background(), &rpc.DeleteGroupRequest{
		GroupName: groupName,
		Force:     force,
	})
	if err != nil {
		return err
	}

	for _, w := range resp.Warnings {
		fmt.Printf("Warning: %s\n", w)
	}

	if !resp.Success {
		return errors.New(resp.Message)
	}

	fmt.Printf("%s\n", resp.Message)
	return nil
}

// printJoinedInMaintenance explains the state a freshly joined node is actually
// in, when that state is maintenance.
//
// HandleNodeJoin parks every joining node deliberately (94ffa13), so it cannot
// take floating IPs before an operator has said which ones it should serve. That
// is the right default, and it was communicated nowhere: `cluster join` reported
// success, `pulsectl status` then reported the cluster degraded, no README or
// docs page mentioned the follow-up, and the two facts had to be connected by
// whoever hit it (#115).
//
// Driven off the member's reported status rather than an assumption that joins
// park nodes. The CLI already holds the member it just confirmed, so this says
// what is true of that node -- and if the default ever changes the message stops
// appearing on its own, instead of becoming a confident lie.
func printJoinedInMaintenance(m *rpc.Member) {
	if m == nil || m.Status != rpc.MemberStatusEnum_MEMBER_STATUS_MAINTENANCE {
		return
	}

	fmt.Printf("\nThis node is in maintenance mode and will not take floating IPs yet.\n")
	fmt.Printf("`pulsectl status` reports the cluster as degraded until it leaves \u2014 that is\n")
	fmt.Printf("expected after a join, not a failure.\n\n")
	fmt.Printf("  1. assign the groups it should serve:\n")
	fmt.Printf("       pulsectl group assign --group <name> --node-id %s --interface <iface>\n", m.NodeId)
	fmt.Printf("  2. bring it out of maintenance:\n")
	fmt.Printf("       pulsectl node maintenance --disable --node-id %s\n", m.NodeId)
}

// cliError is a CLI-socket error reworded for the operator reading it. It keeps
// the original gRPC status through GRPCStatus, so status.Code(err) and
// status.FromError still see the code a caller may branch on; only the text a
// person reads changes.
type cliError struct {
	st  *status.Status
	msg string
}

func (e *cliError) Error() string              { return e.msg }
func (e *cliError) GRPCStatus() *status.Status { return e.st }

// explainCLIError turns a gRPC error from the daemon's CLI socket into one an
// operator can act on (GitHub #19).
//
// With the daemon down, every pulsectl command printed `rpc error: code =
// Unavailable desc = connection error: desc = "transport: Error while dialing:
// dial unix …: connect: no such file or directory"` — the one useful fact last,
// behind three layers of transport wording. The failures an operator meets here
// are few and each has a next step, so each gets a sentence that names it. Any
// other error is the daemon's own refusal, and its own words are kept, without
// the wrapper.
func explainCLIError(socket string, err error) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	desc := st.Message()
	var msg string
	switch st.Code() {
	case codes.Unavailable:
		switch {
		case strings.Contains(desc, "no such file or directory"):
			msg = fmt.Sprintf("cannot reach the PulseHA daemon: its socket %s does not exist. "+
				"Is the daemon running? (systemctl status pulseha)", socket)
		case strings.Contains(desc, "connection refused"):
			msg = fmt.Sprintf("cannot reach the PulseHA daemon: nothing is listening on %s. "+
				"The daemon is not running, or is still starting. (systemctl status pulseha)", socket)
		case strings.Contains(desc, "permission denied"):
			msg = fmt.Sprintf("cannot reach the PulseHA daemon: permission denied on %s. "+
				"Run pulsectl as root (sudo pulsectl …).", socket)
		default:
			msg = fmt.Sprintf("cannot reach the PulseHA daemon at %s: %s", socket, desc)
		}
	case codes.DeadlineExceeded:
		msg = "the PulseHA daemon did not answer in time; it may be busy or stuck. " +
			"Check its log (journalctl -t pulseha)."
	case codes.Unimplemented:
		msg = "the PulseHA daemon does not support this command; pulsectl and pulseha " +
			"may be different versions (" + desc + ")"
	default:
		msg = desc
	}
	return &cliError{st: st, msg: msg}
}

// explainCLIErrors applies explainCLIError to every call made on the CLI socket.
// Installed only on the connection New makes: a peer connection made by Connect
// gets none, because the daemon reads those errors' codes and transport text
// itself, and they are logged, not shown.
func explainCLIErrors(socket string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		return explainCLIError(socket, invoker(ctx, method, req, reply, cc, opts...))
	}
}
