package server

import (
	"slices"
	"testing"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/rpc"
)

// A group that was taken off the Active and is assigned to it again is served at once, and not
// only when the protection of its release runs out, which took 70 to 85s (#151).
func TestAnAssignmentEndsTheReleaseProtectionOfItsGroup(t *testing.T) {
	const iface = "pulseha-none0"
	const again, leaving = "10.0.0.1/24", "10.0.0.2/24"
	for _, tc := range []struct {
		name, mode, node string
		protected        []string
	}{
		{"assigned to this node", "active-passive", "a", []string{leaving}},
		{"assigned to another node", "active-passive", "b", []string{again, leaving}},
		// There the coordinator decides who holds it.
		{"active-active", "active-active", "a", []string{again, leaving}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, members := newConfigSyncTestServer(t, "a", "b")
			s.ipMonitor = membership.NewIPMonitor(members, s.logger)
			t.Cleanup(s.ipMonitor.Stop)
			s.config.Pulse.Mode = tc.mode
			s.config.Groups = map[string][]string{"again": {again}, "other": {leaving}}
			for _, id := range []string{"a", "b"} {
				s.config.Nodes[id].IPGroups = map[string][]string{iface: {"other"}}
			}

			// The other group's address is still in the config: its removal is under way.
			if _, err := s.BringDownIP(t.Context(), &rpc.DownIpRequest{Iface: iface, Ips: []string{again, leaving}}); err != nil {
				t.Fatal(err)
			}
			if _, released := s.ipMonitor.RestorableIPs(iface, []string{again, leaving}); len(released) != 2 {
				t.Fatalf("released = %v, want both protected before the assignment", released)
			}
			resp, err := s.AssignGroupToNode(t.Context(), &rpc.AssignGroupRequest{GroupName: "again", NodeId: tc.node, Interface: iface})
			if err != nil || !resp.Success {
				t.Fatalf("assign: %v %v", resp, err)
			}
			if _, released := s.ipMonitor.RestorableIPs(iface, []string{again, leaving}); !slices.Equal(released, tc.protected) {
				t.Errorf("released = %v, want %v still protected", released, tc.protected)
			}
		})
	}
}
