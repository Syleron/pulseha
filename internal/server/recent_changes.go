package server

import (
	"cmp"
	"slices"
	"strings"

	"github.com/syleron/pulseha/packages/config"
)

// Two nodes that change the config at the same moment give their changes the same version.
// One of the two configs wins on every node, whole, and the change in the other was lost after
// its caller had been told that it was made (END-3918, END-2747). Repairing a pair assigns a
// group on each node, so there both changes matter.
//
// The config therefore says at which version each group, each floating IP and each assignment
// was last changed, and by whom (config.RecentChanges). A node that takes over a config compares
// it with its own, change by change: what it holds and the sender had not heard of is made again
// on top of that config, and published as the next version, as it does for who is a member
// (ADR-0009). The newer change wins, so a node never has to know what its peers have seen. See
// ADR-0012.

// maxRecentChanges bounds the list. The oldest go first, and Since then covers them.
const maxRecentChanges = 1000

// subject is what a change is about: a group, a floating IP, or a group on an interface of a
// node. An address is one subject whichever group it is in, since it is never in two.
type subject struct {
	address           string
	node, iface, name string // name is that of the group
}

func aGroup(name string) subject     { return subject{name: name} }
func anAddress(ip string) subject    { return subject{address: ip} }
func (x subject) isGroup() bool      { return x.address == "" && x.node == "" }
func (x subject) isAssignment() bool { return x.node != "" }

// anAssignment is group on one interface of one node.
func anAssignment(node, iface, group string) subject {
	return subject{node: node, iface: iface, name: group}
}

func subjectOf(c config.ConfigChange) subject {
	if c.Address != "" {
		return anAddress(c.Address)
	}
	return anAssignment(c.Node, c.Interface, c.Group)
}

// in returns whether cfg has x, and the group that it is or is in.
func (x subject) in(cfg *config.Config) (present bool, group string) {
	switch {
	case x.isAssignment():
		node := cfg.Nodes[x.node]
		return node != nil && slices.Contains(node.IPGroups[x.iface], x.name), x.name
	case x.isGroup():
		_, exists := cfg.Groups[x.name]
		return exists, x.name
	}
	for name, ips := range cfg.Groups {
		if slices.Contains(ips, x.address) && (!present || name < group) {
			present, group = true, name
		}
	}
	return present, group
}

// madeIn reports whether cfg is as c left it.
func madeIn(cfg *config.Config, c config.ConfigChange) bool {
	present, group := subjectOf(c).in(cfg)
	return present == c.Present && (!present || group == c.Group)
}

// possibleIn reports whether cfg has what c needs: the group, and a node that may hold it.
func possibleIn(cfg *config.Config, c config.ConfigChange) bool {
	x := subjectOf(c)
	if !c.Present || x.isGroup() {
		return true
	}
	if x.isAssignment() {
		if node := cfg.Nodes[x.node]; node == nil || node.IsWitness() {
			return false
		}
	}
	_, exists := cfg.Groups[c.Group]
	return exists
}

// makeIn changes cfg as c says.
func makeIn(cfg *config.Config, c config.ConfigChange) {
	x := subjectOf(c)
	switch {
	case x.isAssignment():
		if node := cfg.Nodes[x.node]; node != nil {
			setAssigned(node, x.iface, x.name, c.Present)
		}
	case x.isGroup():
		if c.Present {
			if cfg.Groups == nil {
				cfg.Groups = map[string][]string{}
			}
			cfg.Groups[x.name] = []string{}
			return
		}
		delete(cfg.Groups, x.name)
		for _, node := range cfg.Nodes {
			if node == nil {
				continue
			}
			for iface := range node.IPGroups {
				setAssigned(node, iface, x.name, false)
			}
		}
	default:
		for name, ips := range cfg.Groups {
			if slices.Contains(ips, x.address) {
				// Not nil when it empties: a group marshals as [] rather than null.
				cfg.Groups[name] = slices.DeleteFunc(slices.Clone(ips), func(ip string) bool { return ip == x.address })
			}
		}
		if c.Present {
			cfg.Groups[c.Group] = append(slices.Clone(cfg.Groups[c.Group]), x.address)
		}
	}
}

// setAssigned puts group on iface of node or takes it off.
func setAssigned(node *config.Node, iface, group string, assigned bool) {
	groups := slices.DeleteFunc(slices.Clone(node.IPGroups[iface]), func(g string) bool { return g == group })
	if assigned {
		groups = append(groups, group)
	}
	if node.IPGroups == nil {
		node.IPGroups = map[string][]string{}
	}
	if len(groups) == 0 {
		delete(node.IPGroups, iface)
		return
	}
	node.IPGroups[iface] = groups
}

// changeTo returns the entry of x in changes, if it has one.
func changeTo(changes *config.RecentChanges, x subject) (config.ConfigChange, bool) {
	if changes != nil {
		for _, c := range changes.Changes {
			if subjectOf(c) == x {
				return c, true
			}
		}
	}
	return config.ConfigChange{}, false
}

// withChange returns changes with c in place of what it said of the same subject. The list is
// never edited in place: a config that is being sent shares it.
func withChange(changes *config.RecentChanges, c config.ConfigChange) *config.RecentChanges {
	next := &config.RecentChanges{Since: changes.Since, Changes: make([]config.ConfigChange, 0, len(changes.Changes)+1)}
	for _, old := range changes.Changes {
		if subjectOf(old) != subjectOf(c) {
			next.Changes = append(next.Changes, old)
		}
	}
	at, _ := slices.BinarySearchFunc(next.Changes, c, func(a, b config.ConfigChange) int {
		return cmp.Or(cmp.Compare(a.Version, b.Version), strings.Compare(a.Node, b.Node),
			strings.Compare(a.Interface, b.Interface), strings.Compare(a.Address, b.Address), strings.Compare(a.Group, b.Group))
	})
	next.Changes = slices.Insert(next.Changes, at, c)
	if extra := len(next.Changes) - maxRecentChanges; extra > 0 {
		next.Since = max(next.Since, next.Changes[extra-1].Version)
		next.Changes = next.Changes[extra:]
	}
	return next
}

// noteChange notes that cfg, held at version held until now, has just had each of xs changed
// by origin. The caller holds the server lock and the config's, and publishes cfg next.
func noteChange(cfg *config.Config, held int64, origin string, xs ...subject) {
	if cfg.RecentChanges == nil {
		cfg.RecentChanges = &config.RecentChanges{Since: held}
	}
	for _, x := range xs {
		// Above what it replaces even if the clock has started again below it.
		last := cfg.RecentChanges.Since
		if old, known := changeTo(cfg.RecentChanges, x); known {
			last = old.Version
		}
		c := config.ConfigChange{Node: x.node, Interface: x.iface, Address: x.address, Version: max(held, last) + 1, Origin: origin}
		c.Present, c.Group = x.in(cfg)
		cfg.RecentChanges = withChange(cfg.RecentChanges, c)
	}
}

// recordHere is noteChange for a change that a command on this node has just made to the
// config in use. The caller holds both locks.
func (s *Server) recordHere(xs ...subject) {
	noteChange(s.config, s.loadConfigStamp().version, s.config.Pulse.LocalNode, xs...)
}

// recordOtherChanges brings the list up to date with what changed something in it without
// saying so, before cfg is published: removing a node, an edit of the file.
// It also starts the list, without which cfg would pass for one from an older build.
func recordOtherChanges(cfg *config.Config, held int64, origin string) {
	if cfg.RecentChanges == nil {
		cfg.RecentChanges = &config.RecentChanges{Since: held}
	}
	for _, c := range cfg.RecentChanges.Changes {
		if !madeIn(cfg, c) {
			noteChange(cfg, held, origin, subjectOf(c))
		}
	}
}

// keepNewerChanges makes the changes in held again that incoming had not heard of, and
// returns those that made a difference: they have to be published. incoming is about to be
// taken over at version, and no other goroutine has it yet.
func keepNewerChanges(held *config.RecentChanges, incoming *config.Config, version int64) []config.ConfigChange {
	// A build without the list says what the config is and not when it changed: everything is
	// as its config has it, at its version.
	if incoming.RecentChanges == nil {
		incoming.RecentChanges = &config.RecentChanges{Since: version}
	}
	if held == nil {
		return nil
	}
	// Against the list as it came, which the changes made again do not move.
	theirs := incoming.RecentChanges
	var newer, others []config.ConfigChange
	for _, mine := range held.Changes {
		x := subjectOf(mine)
		if other, known := changeTo(theirs, x); known {
			// Two nodes changed it at the same moment: the same one wins everywhere.
			if cmp.Or(cmp.Compare(mine.Version, other.Version), strings.Compare(mine.Origin, other.Origin)) <= 0 {
				continue
			}
		} else if mine.Version < theirs.Since {
			continue
		}
		// The groups first: what is added to one or assigned needs it.
		if x.isGroup() {
			newer = append(newer, mine)
		} else {
			others = append(others, mine)
		}
	}
	var again []config.ConfigChange
	for _, mine := range append(newer, others...) {
		if !possibleIn(incoming, mine) {
			continue // the group or the node was deleted meanwhile
		}
		incoming.RecentChanges = withChange(incoming.RecentChanges, mine)
		if !madeIn(incoming, mine) {
			makeIn(incoming, mine)
			again = append(again, mine)
		}
	}
	return again
}

// describeChanges is for the log.
func describeChanges(changes []config.ConfigChange) []string {
	out := make([]string, 0, len(changes))
	for _, c := range changes {
		x := subjectOf(c)
		verbs := [2]string{"deleted", "created"}
		words := []string{"group", c.Group}
		if x.isAssignment() {
			verbs, words = [2]string{"unassigned", "assigned"}, []string{c.Group, c.Node, c.Interface}
		} else if !x.isGroup() {
			verbs, words = [2]string{"removed", "added to " + c.Group}, []string{c.Address}
		}
		verb := verbs[0]
		if c.Present {
			verb = verbs[1]
		}
		out = append(out, strings.Join(slices.Insert(words, len(words), verb), " "))
	}
	return out
}
