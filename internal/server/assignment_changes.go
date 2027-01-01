package server

import (
	"cmp"
	"slices"
	"strings"

	"github.com/syleron/pulseha/packages/config"
)

// Two nodes that change the config at the same moment give their changes the same version.
// One of the two configs wins on every node, whole, and the change in the other was lost after
// its caller had been told that it was made (END-3918). Repairing a pair assigns a group on
// each node, so there both changes matter.
//
// The config therefore says at which version each assignment was last changed, and by whom
// (config.AssignmentChanges). A node that takes over a config compares it with its own, change
// by change: what it holds and the sender had not heard of is made again on top of that config,
// and published as the next version, as it does for who is a member (ADR-0009). The newer
// change wins, so a node never has to know what its peers have seen. See ADR-0012.

// maxAssignmentChanges bounds the list. The oldest go first, and Since then covers them.
const maxAssignmentChanges = 1000

// groupAssignment is one group on one interface of one node.
type groupAssignment struct {
	node, iface, group string
}

func assignmentOf(c config.AssignmentChange) groupAssignment {
	return groupAssignment{c.Node, c.Interface, c.Group}
}

// in reports whether cfg has the assignment.
func (a groupAssignment) in(cfg *config.Config) bool {
	node := cfg.Nodes[a.node]
	return node != nil && slices.Contains(node.IPGroups[a.iface], a.group)
}

// possibleIn reports whether cfg has the node and the group, and the node may hold it.
func (a groupAssignment) possibleIn(cfg *config.Config) bool {
	node := cfg.Nodes[a.node]
	_, exists := cfg.Groups[a.group]
	return exists && node != nil && !node.IsWitness()
}

// set puts the assignment into cfg or takes it out.
func (a groupAssignment) set(cfg *config.Config, assigned bool) {
	node := cfg.Nodes[a.node]
	groups := slices.DeleteFunc(slices.Clone(node.IPGroups[a.iface]), func(g string) bool { return g == a.group })
	if assigned {
		groups = append(groups, a.group)
	}
	if node.IPGroups == nil {
		node.IPGroups = map[string][]string{}
	}
	if len(groups) == 0 {
		delete(node.IPGroups, a.iface)
		return
	}
	node.IPGroups[a.iface] = groups
}

// changeTo returns the entry of a in changes, if it has one.
func changeTo(changes *config.AssignmentChanges, a groupAssignment) (config.AssignmentChange, bool) {
	if changes != nil {
		for _, c := range changes.Changes {
			if assignmentOf(c) == a {
				return c, true
			}
		}
	}
	return config.AssignmentChange{}, false
}

// withChange returns changes with c in place of what it said of that assignment. The list is
// never edited in place: a config that is being sent shares it.
func withChange(changes *config.AssignmentChanges, c config.AssignmentChange) *config.AssignmentChanges {
	next := &config.AssignmentChanges{Since: changes.Since}
	for _, old := range changes.Changes {
		if assignmentOf(old) != assignmentOf(c) {
			next.Changes = append(next.Changes, old)
		}
	}
	next.Changes = append(next.Changes, c)
	slices.SortFunc(next.Changes, func(a, b config.AssignmentChange) int {
		return cmp.Or(cmp.Compare(a.Version, b.Version), strings.Compare(a.Node, b.Node),
			strings.Compare(a.Interface, b.Interface), strings.Compare(a.Group, b.Group))
	})
	if extra := len(next.Changes) - maxAssignmentChanges; extra > 0 {
		next.Since = max(next.Since, next.Changes[extra-1].Version)
		next.Changes = next.Changes[extra:]
	}
	return next
}

// recordAssignment notes that cfg, held at version held until now, has just had a changed by
// origin. The caller holds the server lock and the config's, and publishes cfg next.
func recordAssignment(cfg *config.Config, a groupAssignment, held int64, origin string) {
	if cfg.AssignmentChanges == nil {
		cfg.AssignmentChanges = &config.AssignmentChanges{Since: held}
	}
	// Above what it replaces even if the clock has started again below it.
	last := cfg.AssignmentChanges.Since
	if old, known := changeTo(cfg.AssignmentChanges, a); known {
		last = old.Version
	}
	cfg.AssignmentChanges = withChange(cfg.AssignmentChanges, config.AssignmentChange{
		Node: a.node, Interface: a.iface, Group: a.group,
		Assigned: a.in(cfg), Version: max(held, last) + 1, Origin: origin,
	})
}

// recordOtherAssignments brings the list up to date with what changed assignments without
// saying so, before cfg is published: deleting a group, removing a node, an edit of the file.
// It also starts the list, without which cfg would pass for one from an older build.
func recordOtherAssignments(cfg *config.Config, held int64, origin string) {
	if cfg.AssignmentChanges == nil {
		cfg.AssignmentChanges = &config.AssignmentChanges{Since: held}
	}
	for _, c := range cfg.AssignmentChanges.Changes {
		if a := assignmentOf(c); a.in(cfg) != c.Assigned {
			recordAssignment(cfg, a, held, origin)
		}
	}
}

// keepNewerAssignments makes the changes in held again that incoming had not heard of, and
// returns those that made a difference: they have to be published. incoming is about to be
// taken over at version, and no other goroutine has it yet.
func keepNewerAssignments(held *config.AssignmentChanges, incoming *config.Config, version int64) []config.AssignmentChange {
	// A build without the list says what the assignments are and not when they changed: they
	// are as its config has them, at its version.
	if incoming.AssignmentChanges == nil {
		incoming.AssignmentChanges = &config.AssignmentChanges{Since: version}
	}
	if held == nil {
		return nil
	}
	theirs := incoming.AssignmentChanges
	var again []config.AssignmentChange
	for _, mine := range held.Changes {
		a := assignmentOf(mine)
		if other, known := changeTo(theirs, a); known {
			// Two nodes changed it at the same moment: the same one wins everywhere.
			if cmp.Or(cmp.Compare(mine.Version, other.Version), strings.Compare(mine.Origin, other.Origin)) <= 0 {
				continue
			}
		} else if mine.Version < theirs.Since {
			continue
		}
		if mine.Assigned && !a.possibleIn(incoming) {
			continue // the group or the node was deleted meanwhile
		}
		incoming.AssignmentChanges = withChange(incoming.AssignmentChanges, mine)
		if a.in(incoming) != mine.Assigned {
			a.set(incoming, mine.Assigned)
			again = append(again, mine)
		}
	}
	return again
}

// describeAssignments is for the log.
func describeAssignments(changes []config.AssignmentChange) []string {
	out := make([]string, 0, len(changes))
	for _, c := range changes {
		verb := "unassigned"
		if c.Assigned {
			verb = "assigned"
		}
		out = append(out, strings.Join([]string{c.Group, verb, c.Node, c.Interface}, " "))
	}
	return out
}
