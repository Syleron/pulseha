package server

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/syleron/pulseha/internal/membership"
	"github.com/syleron/pulseha/rpc"
)

// Found on three lab nodes in active-active: "c" was reset and still had its address
// up when the others were given it.
func TestAFailedNodesAddressesAreAskedAboutBeforeTheyAreSharedOut(t *testing.T) {
	const one, two, three = "10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"
	holds := func(held ...string) func(string, string) (string, bool, error) {
		return func(_, ip string) (string, bool, error) {
			return "02:42:ac:11:00:02", slices.Contains(held, ip), nil
		}
	}
	cannotTell := func(string, string) (string, bool, error) { return "", false, errors.New("no arping") }
	oneAtATime := &earlierBuild{holder: "10.0.0.2 on eth1 by 02:42:ac:11:00:02", unchecked: []string{"10.0.0.3"}}

	for _, tc := range []struct {
		name        string
		reset       bool
		here, there func(string, string) (string, bool, error)
		peer        rpc.ServerServer
		want        []string
	}{
		{name: "nothing held", reset: true, here: holds(), there: holds()},
		{name: "held here", reset: true, here: holds("10.0.0.1"), there: holds(), want: []string{one}},
		{name: "all held there", reset: true, here: holds(), there: holds("10.0.0.2", "10.0.0.3"), want: []string{two, three}},
		{name: "held on each", reset: true, here: holds("10.0.0.1"), there: holds("10.0.0.3"), want: []string{one, three}},
		{name: "the other cannot tell", reset: true, here: holds("10.0.0.2"), there: cannotTell, want: []string{two}},
		{name: "nobody can tell", reset: true, here: cannotTell, there: cannotTell},
		{name: "the other stops at the first, the rest free", reset: true, here: holds(), peer: oneAtATime, want: []string{two}},
		{name: "the other stops at the first", reset: true, here: holds("10.0.0.3"), peer: oneAtATime, want: []string{two, three}},
		// Proxy ARP answers for everything; an ordinary failure asks nothing.
		{name: "nobody was reset", here: holds("10.0.0.1"), there: holds("10.0.0.2", "10.0.0.3")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, b := newVotingServer(t, "a"), newVotingServer(t, "b")
			s.config.Groups = map[string][]string{"group": {one, two, three}}
			s.config.Nodes["a"].IPGroups = map[string][]string{"eth0": {"group"}}
			s.config.Nodes["b"].IPGroups = map[string][]string{"eth1": {"group"}}
			s.probeAddedIP, b.probeAddedIP = tc.here, tc.there
			var peer rpc.ServerServer = b
			if tc.peer != nil {
				peer = tc.peer
			}
			setVoterAddress(t, s, "b", serveVoter(t, peer))
			if tc.reset {
				putResetNodeAt(t, s, "c", "c-reset", resetPlaintext)
			}
			s.memberList.GetMemberByID("c").SetStatus(membership.StatusUnknown)

			held := s.AddressesHeldByStranger(map[string][]string{"a": {one}, "b": {two, three}})

			if got := slices.Sorted(maps.Keys(held)); !slices.Equal(got, tc.want) {
				t.Errorf("held = %v, want %v", got, tc.want)
			}
		})
	}
}

// earlierBuild stopped at the first address answered for, and named only that one.
type earlierBuild struct {
	rpc.UnimplementedServerServer
	holder    string
	unchecked []string
}

func (e *earlierBuild) FindAddressHolder(context.Context, *rpc.FindAddressHolderRequest) (*rpc.FindAddressHolderResponse, error) {
	return &rpc.FindAddressHolderResponse{Holder: e.holder, UncheckedIps: e.unchecked, Reason: "context canceled"}, nil
}
