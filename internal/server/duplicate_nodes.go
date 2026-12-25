package server

import (
	"cmp"
	"slices"

	"github.com/syleron/pulseha/packages/config"
	"github.com/syleron/pulseha/packages/utils"
)

// sameMachine reports whether two entries describe one node: the same hostname,
// or the same address and port. Unset fields match nothing.
func sameMachine(a, b *config.Node) bool {
	return a.Hostname != "" && a.Hostname == b.Hostname ||
		a.IP != "" && utils.FormatIPv6(a.IP) == utils.FormatIPv6(b.IP) && a.Port == b.Port
}

// replacementFor returns the id under which nodes names the machine old
// describes, or "" if it does not name it.
func replacementFor(old *config.Node, nodes map[string]*config.Node) string {
	for id, node := range nodes {
		if node != nil && !isPlaceholderID(id, node) && sameMachine(old, node) {
			return id
		}
	}
	return ""
}

func isPlaceholderID(id string, node *config.Node) bool {
	return id == "" || id == "peer" || id == node.Hostname
}

// duplicateNodes returns the ids to drop so that each machine is named once.
//
// The order of preference is fixed, so members holding the same config agree on
// the result: the local id first, then real ids before placeholders, then the
// lowest id.
func duplicateNodes(nodes map[string]*config.Node, localID string) []string {
	ids := make([]string, 0, len(nodes))
	for id, node := range nodes {
		if node != nil {
			ids = append(ids, id)
		}
	}
	rank := func(id string) int {
		switch {
		case id == localID:
			return 0
		case !isPlaceholderID(id, nodes[id]):
			return 1
		}
		return 2
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a, b))
	})
	var kept, dropped []string
	for _, id := range ids {
		if slices.ContainsFunc(kept, func(k string) bool { return sameMachine(nodes[k], nodes[id]) }) {
			dropped = append(dropped, id)
		} else {
			kept = append(kept, id)
		}
	}
	return dropped
}
